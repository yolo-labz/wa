package domain

import (
	"errors"
	"fmt"
	"strings"
)

// DraftExpiryWindow is the FR-043 sweep horizon: drafts auto-transition to
// expired 30 minutes after creation if no approve/reject decision lands.
const DraftExpiryWindow = 30 * 60 // seconds

// DraftState enumerates the lifecycle states of a Draft. Terminal states
// are approved, rejected, expired; pending_review is the only live state.
type DraftState uint8

// DraftState values. Zero is invalid.
const (
	DraftPendingReview DraftState = iota + 1
	DraftApproved
	DraftRejected
	DraftExpired
)

// String returns the canonical lowercase name used on the wire.
func (s DraftState) String() string {
	switch s {
	case DraftPendingReview:
		return "pending_review"
	case DraftApproved:
		return "approved"
	case DraftRejected:
		return "rejected"
	case DraftExpired:
		return "expired"
	default:
		return "unknown"
	}
}

// IsValid reports whether s is one of the four declared states.
func (s DraftState) IsValid() bool {
	return s == DraftPendingReview || s == DraftApproved || s == DraftRejected || s == DraftExpired
}

// IsTerminal reports whether s is a terminal state (no further transitions
// permitted). Only pending_review is non-terminal.
func (s DraftState) IsTerminal() bool {
	return s == DraftApproved || s == DraftRejected || s == DraftExpired
}

// DraftKind enumerates the draftable operation kinds per FR-040.
type DraftKind uint8

// DraftKind values. Zero is invalid.
const (
	DraftKindSend DraftKind = iota + 1
	DraftKindSendMedia
	DraftKindReact
	DraftKindMarkRead
	DraftKindScheduleSend
	DraftKindGroupAddParticipant
	DraftKindGroupCreate
)

// String returns the canonical lowercase name used on the wire.
func (k DraftKind) String() string {
	switch k {
	case DraftKindSend:
		return "send"
	case DraftKindSendMedia:
		return "send_media"
	case DraftKindReact:
		return "react"
	case DraftKindMarkRead:
		return "mark_read"
	case DraftKindScheduleSend:
		return "schedule_send"
	case DraftKindGroupAddParticipant:
		return "group_add_participant"
	case DraftKindGroupCreate:
		return "group_create"
	default:
		return "unknown"
	}
}

// IsValid reports whether k is one of the seven declared kinds.
func (k DraftKind) IsValid() bool {
	return k >= DraftKindSend && k <= DraftKindGroupCreate
}

// AlwaysDraft reports whether this kind MUST be drafted regardless of any
// contact-level `approval: auto` allowlist override per FR-041. Group
// create and group add-participant are always-draft by policy; the
// "first-send to a JID never messaged before in this profile" case is
// resolved at the use-case layer, not here.
func (k DraftKind) AlwaysDraft() bool {
	return k == DraftKindGroupCreate || k == DraftKindGroupAddParticipant
}

// DraftDecider is the identity of whoever transitioned a draft. The sweeper
// uses "timeout"; interactive flows use "cli", "skill" or "admin".
type DraftDecider string

// Canonical DraftDecider values.
const (
	DraftDeciderCLI     DraftDecider = "cli"
	DraftDeciderSkill   DraftDecider = "skill"
	DraftDeciderAdmin   DraftDecider = "admin"
	DraftDeciderTimeout DraftDecider = "timeout"
)

// IsValid reports whether d is a declared decider.
func (d DraftDecider) IsValid() bool {
	return d == DraftDeciderCLI || d == DraftDeciderSkill || d == DraftDeciderAdmin || d == DraftDeciderTimeout
}

// ErrDraftState is the categorical error for all draft transition failures.
// The socket layer maps this to JSON-RPC -32109 draft_state (FR-044).
var ErrDraftState = errors.New("domain: invalid draft state transition")

// ErrDraftInvariant indicates a Draft failed a structural invariant
// (empty id, malformed timestamps, unknown kind, missing decider).
var ErrDraftInvariant = errors.New("domain: draft invariant violation")

// DraftOutcome is what is known about the send an approval released. Empty
// means no send was ever attempted: an undecided, rejected or expired draft,
// or one approved by a daemon that predates approve-sends. Such a row is
// never sent later.
type DraftOutcome string

// Canonical DraftOutcome values.
const (
	// DraftOutcomeUncertain: the message may have gone out. Approve writes it
	// together with the claim, so a crash before the real outcome is stored
	// already reads as uncertain and nothing has to repair the row.
	DraftOutcomeUncertain DraftOutcome = "uncertain"
	// DraftOutcomeAccepted: the transport accepted the message. That is not a
	// delivery or read receipt.
	DraftOutcomeAccepted DraftOutcome = "accepted"
	// DraftOutcomeFailed: the sender did not write the message frame.
	DraftOutcomeFailed DraftOutcome = "failed"
)

// DraftUnsettledDetail is the OutcomeDetail of a claimed draft whose send has
// not recorded a result.
const DraftUnsettledDetail = "no result recorded: the send is still running or was interrupted; check the chat, do not resend"

// DraftResult is what the send an approval released came to.
type DraftResult struct {
	Outcome    DraftOutcome
	MessageID  MessageID // set when accepted; on uncertain, when the transport knew it
	AcceptedAt int64     // unix seconds; accepted only
	Detail     string    // why, for uncertain and failed
}

// DraftSummary is a queue entry without the message, file path or reason.
type DraftSummary struct {
	ID, Target           string
	Kind                 DraftKind
	State                DraftState
	ExpiresAt, DecidedAt int64
	Outcome              DraftOutcome
}

// Draft is the aggregate covering every operation the daemon surfaces to a
// human reviewer before the adapter side-effect fires. Exactly one
// PayloadJSON carries the RPC params minus the idempotencyKey per FR-040.
type Draft struct {
	ID          string
	Profile     string
	Kind        DraftKind
	PayloadJSON string
	TargetJID   JID // zero for group.create per data-model.md
	State       DraftState
	CreatedAt   int64
	ExpiresAt   int64
	DecidedAt   int64
	DecidedBy   DraftDecider
	Reason      string
	Result      DraftResult // zero until approved
}

// Validate enforces the structural invariants of a newly-constructed or
// freshly-loaded Draft row. It does NOT enforce transition legality; use
// Approve, Reject, ExpireAt for those. Each helper holds one family of
// schema invariants and checks them in the original order.
func (d Draft) Validate() error {
	if err := d.validateFields(); err != nil {
		return err
	}
	if err := d.validateLifecycle(); err != nil {
		return err
	}
	return d.validateTarget()
}

// validateFields checks the identity, enum and payload fields.
func (d Draft) validateFields() error {
	if strings.TrimSpace(d.ID) == "" {
		return fmt.Errorf("%w: id is empty", ErrDraftInvariant)
	}
	if strings.TrimSpace(d.Profile) == "" {
		return fmt.Errorf("%w: profile is empty", ErrDraftInvariant)
	}
	if !d.Kind.IsValid() {
		return fmt.Errorf("%w: kind %d", ErrDraftInvariant, d.Kind)
	}
	if !d.State.IsValid() {
		return fmt.Errorf("%w: state %d", ErrDraftInvariant, d.State)
	}
	if strings.TrimSpace(d.PayloadJSON) == "" {
		return fmt.Errorf("%w: payload_json is empty", ErrDraftInvariant)
	}
	return nil
}

// validateLifecycle checks the timestamps and the terminal-state decision.
func (d Draft) validateLifecycle() error {
	if d.CreatedAt <= 0 {
		return fmt.Errorf("%w: created_at %d must be positive", ErrDraftInvariant, d.CreatedAt)
	}
	if d.ExpiresAt != d.CreatedAt+DraftExpiryWindow {
		return fmt.Errorf("%w: expires_at %d must equal created_at+%d", ErrDraftInvariant, d.ExpiresAt, DraftExpiryWindow)
	}
	if d.State.IsTerminal() {
		if d.DecidedAt <= 0 {
			return fmt.Errorf("%w: terminal state %s missing decided_at", ErrDraftInvariant, d.State)
		}
		if d.State != DraftExpired && !d.DecidedBy.IsValid() {
			return fmt.Errorf("%w: terminal state %s missing decided_by", ErrDraftInvariant, d.State)
		}
	}
	return nil
}

// validateTarget checks that only group_create has a zero target_jid.
func (d Draft) validateTarget() error {
	if d.Kind == DraftKindGroupCreate && !d.TargetJID.IsZero() {
		return fmt.Errorf("%w: group_create must have zero target_jid", ErrDraftInvariant)
	}
	if d.Kind != DraftKindGroupCreate && d.TargetJID.IsZero() {
		return fmt.Errorf("%w: kind %s requires target_jid", ErrDraftInvariant, d.Kind)
	}
	return nil
}

// NewDraft constructs a pending_review draft with ExpiresAt derived from
// CreatedAt. It validates the result before returning.
func NewDraft(id, profile string, kind DraftKind, payloadJSON string, target JID, now int64) (Draft, error) {
	d := Draft{
		ID:          id,
		Profile:     profile,
		Kind:        kind,
		PayloadJSON: payloadJSON,
		TargetJID:   target,
		State:       DraftPendingReview,
		CreatedAt:   now,
		ExpiresAt:   now + DraftExpiryWindow,
	}
	if err := d.Validate(); err != nil {
		return Draft{}, err
	}
	return d, nil
}

// Approve transitions pending_review → approved and claims the draft's one
// send: the result is uncertain until the caller stores the real one. A
// second approve, any transition from a terminal state, and a draft past
// ExpiresAt that the sweeper has not reached yet all return ErrDraftState.
func (d Draft) Approve(at int64, by DraftDecider) (Draft, error) {
	if d.State != DraftPendingReview {
		return d, fmt.Errorf("%w: cannot approve from %s", ErrDraftState, d.State)
	}
	if !by.IsValid() || by == DraftDeciderTimeout {
		return d, fmt.Errorf("%w: approve requires an interactive decider, got %q", ErrDraftState, by)
	}
	if at < d.CreatedAt {
		return d, fmt.Errorf("%w: decided_at %d before created_at %d", ErrDraftInvariant, at, d.CreatedAt)
	}
	if at >= d.ExpiresAt {
		return d, fmt.Errorf("%w: cannot approve, expired at %d", ErrDraftState, d.ExpiresAt)
	}
	d.State = DraftApproved
	d.DecidedAt = at
	d.DecidedBy = by
	d.Result = DraftResult{Outcome: DraftOutcomeUncertain, Detail: DraftUnsettledDetail}
	return d, nil
}

// Reject transitions pending_review → rejected, recording an optional
// human-readable reason.
func (d Draft) Reject(at int64, by DraftDecider, reason string) (Draft, error) {
	if d.State != DraftPendingReview {
		return d, fmt.Errorf("%w: cannot reject from %s", ErrDraftState, d.State)
	}
	if !by.IsValid() || by == DraftDeciderTimeout {
		return d, fmt.Errorf("%w: reject requires an interactive decider, got %q", ErrDraftState, by)
	}
	if at < d.CreatedAt {
		return d, fmt.Errorf("%w: decided_at %d before created_at %d", ErrDraftInvariant, at, d.CreatedAt)
	}
	if at >= d.ExpiresAt {
		return d, fmt.Errorf("%w: cannot reject, expired at %d", ErrDraftState, d.ExpiresAt)
	}
	d.State = DraftRejected
	d.DecidedAt = at
	d.DecidedBy = by
	d.Reason = reason
	return d, nil
}

// ExpireAt transitions any non-terminal state → expired. The sweeper calls
// this once it observes at >= ExpiresAt. Terminal inputs are idempotent
// no-ops (returned unchanged, no error), which simplifies sweeper retries.
func (d Draft) ExpireAt(at int64) (Draft, error) {
	if d.State.IsTerminal() {
		return d, nil
	}
	if at < d.ExpiresAt {
		return d, fmt.Errorf("%w: cannot expire at %d before expires_at %d", ErrDraftState, at, d.ExpiresAt)
	}
	d.State = DraftExpired
	d.DecidedAt = at
	d.DecidedBy = DraftDeciderTimeout
	return d, nil
}
