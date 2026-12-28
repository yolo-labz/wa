package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yolo-labz/wa/v2/internal/domain"
)

// draftView is the on-wire shape of a Draft row.
type draftView struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Target    string `json:"target,omitempty"`
	Payload   string `json:"payload"`
	State     string `json:"state"`
	CreatedAt int64  `json:"createdAt"`
	ExpiresAt int64  `json:"expiresAt"`
	DecidedAt int64  `json:"decidedAt,omitempty"`
	DecidedBy string `json:"decidedBy,omitempty"`
	Reason    string `json:"reason,omitempty"`
	// Outcome is what is known about the send an approval released:
	// "accepted" (WhatsApp's server took the message; NOT a delivery or read
	// receipt), "uncertain" (it may have gone out: check the chat, never
	// resend) or "failed" (the message frame was not written).
	// Absent on an approved draft means no send was attempted: a daemon
	// from before approve-sends approved it, and it is never sent later.
	Outcome       string `json:"outcome,omitempty"`
	MessageID     string `json:"messageId,omitempty"`
	AcceptedAt    int64  `json:"acceptedAt,omitempty"` // unix seconds, "accepted" only
	OutcomeDetail string `json:"outcomeDetail,omitempty"`
}

func viewDraft(d domain.Draft) draftView {
	return draftView{
		ID:        d.ID,
		Kind:      d.Kind.String(),
		Target:    jidString(d.TargetJID),
		Payload:   d.PayloadJSON,
		State:     d.State.String(),
		CreatedAt: d.CreatedAt,
		ExpiresAt: d.ExpiresAt,
		DecidedAt: d.DecidedAt,
		DecidedBy: string(d.DecidedBy),
		Reason:    d.Reason,

		Outcome:       string(d.Result.Outcome),
		MessageID:     string(d.Result.MessageID),
		AcceptedAt:    d.Result.AcceptedAt,
		OutcomeDetail: draftOutcomeDetail(d.Result),
	}
}

// draftListParams is the JSON-RPC params for "draft.list".
type draftListParams struct {
	State string `json:"state,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

// handleDraftList implements "draft.list".
func (d *Dispatcher) handleDraftList(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	if d.drafts == nil {
		return nil, ErrMethodNotFound
	}
	p := draftListParams{State: "pending_review", Limit: 50}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, ErrInvalidParams
		}
	}
	if p.Limit <= 0 {
		p.Limit = 50
	}
	if p.Limit > 200 {
		p.Limit = 200
	}
	state, err := parseDraftState(p.State)
	if err != nil {
		return nil, err
	}
	rows, err := d.drafts.List(ctx, d.profile, state, p.Limit)
	if err != nil {
		return nil, fmt.Errorf("draft.list: %w", err)
	}
	out := make([]draftView, 0, len(rows))
	for _, r := range rows {
		out = append(out, viewDraft(r))
	}
	return marshalResult(struct {
		Drafts []draftView `json:"drafts"`
	}{out})
}

// draftGetParams is the JSON-RPC params for "draft.get".
type draftGetParams struct {
	ID string `json:"id"`
}

// handleDraftGet implements "draft.get".
func (d *Dispatcher) handleDraftGet(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	if d.drafts == nil {
		return nil, ErrMethodNotFound
	}
	var p draftGetParams
	if err := parseParams(raw, &p); err != nil {
		return nil, err
	}
	if p.ID == "" {
		return nil, ErrInvalidParams
	}
	row, err := d.drafts.Get(ctx, d.profile, p.ID)
	if err != nil {
		return nil, fmt.Errorf("draft.get: %w", err)
	}
	return marshalResult(struct {
		Draft draftView `json:"draft"`
	}{viewDraft(row)})
}

// draftDecisionParams is shared by "draft.approve" / "draft.reject".
type draftDecisionParams struct {
	ID     string `json:"id"`
	By     string `json:"by,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// handleDraftApprove implements "draft.approve": it sends the stored message
// through the same path as "send" / "sendMedia", at most once.
//
// Order: every policy gate, then the claim (pending_review → approved, a
// compare-and-set), then the transport, then the outcome. A refusal therefore
// leaves the draft pending_review, a lost race sends nothing, and a crash
// after the claim leaves the row approved/uncertain, which nothing re-sends.
// A send error after the claim carries the same outcome as draft.get.
func (d *Dispatcher) handleDraftApprove(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	p, by, err := d.parseDraftDecision(ctx, raw)
	if err != nil {
		return nil, err
	}
	draft, err := d.drafts.Get(ctx, d.profile, p.ID)
	if err != nil {
		return nil, fmt.Errorf("draft.approve: %w", err)
	}
	// A decided or expired draft is refused here, before it costs a
	// rate-limit token. The claim below checks again and is what counts.
	if draft.State == domain.DraftApproved && draft.Result.Outcome == "" {
		return nil, fmt.Errorf("%w: already approved; no send was attempted", domain.ErrDraftState)
	}
	if _, err := draft.Approve(time.Now().Unix(), by); err != nil {
		return nil, fmt.Errorf("draft.approve: %w", err)
	}
	claimed := false
	res, sendErr := d.sendDraft(ctx, draft, func(ctx context.Context) error {
		row, err := d.drafts.Approve(ctx, d.profile, p.ID, time.Now(), by)
		if err != nil {
			return err
		}
		draft, claimed = row, true
		return nil
	})
	if claimed {
		draft = d.settleDraft(ctx, draft, res, sendErr)
	}
	if sendErr != nil {
		return nil, fmt.Errorf("draft.approve: %w", sendErr)
	}
	return marshalResult(struct {
		Draft draftView `json:"draft"`
	}{viewDraft(draft)})
}

// sendDraft sends exactly the stored payload to the stored target. A payload
// with a field this path would drop, or one addressed to anyone but the
// draft's target, is refused rather than sent differently from what the
// reviewer read.
func (d *Dispatcher) sendDraft(ctx context.Context, draft domain.Draft, claim claimFunc) (sendResult, error) {
	p, err := PreviewDraft(draft)
	if err != nil {
		return sendResult{}, err
	}
	if draft.Kind == domain.DraftKindSend {
		return d.sendText(ctx, sendParams{To: p.To, Body: p.Body}, claim)
	}
	return d.sendMediaMessage(ctx, sendMediaParams{To: p.To, Path: p.Path, Mime: p.Mime, Caption: p.Caption}, claim)
}

// PreviewDraft decodes the stored proposal exactly as approval will. The
// admin page never approximates an unsupported operation or a different JID.
func PreviewDraft(draft domain.Draft) (DraftPayload, error) {
	var p DraftPayload
	dec := json.NewDecoder(strings.NewReader(draft.PayloadJSON))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, InvalidParams("the stored draft payload is not sendable")
	}
	if to, err := domain.Parse(p.To); err != nil || to != draft.TargetJID {
		return p, InvalidParams("the stored draft payload does not address the draft's target")
	}
	switch draft.Kind {
	case domain.DraftKindSend:
		if p.Path != "" || p.Mime != "" || p.Caption != "" {
			return p, InvalidParams("the text draft includes media fields")
		}
		if p.Body == "" {
			return p, ErrInvalidParams
		}
	case domain.DraftKindSendMedia:
		if p.Body != "" && p.Body != p.Caption {
			return p, InvalidParams("the media draft body does not match its caption")
		}
		if p.Path == "" {
			return p, ErrInvalidParams
		}
	default:
		return p, InvalidParams("a " + draft.Kind.String() + " draft cannot be approved: only send and send_media can")
	}
	return p, nil
}

const (
	draftFailedDetail    = "the message frame was not written"
	draftUncertainDetail = "the send could not be confirmed; check the chat, do not resend"
)

func draftOutcomeDetail(r domain.DraftResult) string {
	switch r.Outcome {
	case domain.DraftOutcomeUncertain:
		if r.Detail == domain.DraftUnsettledDetail {
			return domain.DraftUnsettledDetail
		}
		return draftUncertainDetail
	case domain.DraftOutcomeFailed:
		return draftFailedDetail
	default:
		return ""
	}
}

type draftSendFailedError struct{ cause error }

func (e *draftSendFailedError) Error() string { return draftFailedDetail }

func (e *draftSendFailedError) Unwrap() error { return e.cause }

// draftTransportError runs only after a successful claim. An error that
// cannot prove no frame was written must never invite a retry.
func (d *Dispatcher) draftTransportError(ctx context.Context, id domain.MessageID, err error) error {
	outcome := domain.DraftOutcomeUncertain
	cause := err
	var uncertain *domain.SendUncertainError
	if errors.As(err, &uncertain) {
		if uncertain.MessageID != "" {
			id = uncertain.MessageID
		}
		if uncertain.Cause != nil {
			cause = uncertain.Cause
		}
	}
	publicErr := domain.NewSendUncertain(id, err)
	var preWire *domain.SendNotTransmittedError
	if !mayHaveSent(err) && errors.As(err, &preWire) {
		outcome = domain.DraftOutcomeFailed
		publicErr = &draftSendFailedError{cause: err}
	}
	// A transport error can quote the message or media path.
	if transportOf(ctx) == "admin" {
		d.log.ErrorContext(ctx, "draft.approve: transport error", "outcome", string(outcome), "class", auditErrDetail(cause))
	} else {
		d.log.ErrorContext(ctx, "draft.approve: transport error", "outcome", string(outcome), "err", cause)
	}
	return publicErr
}

// settleDraft records the outcome of a claimed send. The write outlives the
// caller's cancel and a shutdown. If it fails the stored row stays uncertain,
// which is safe, and the caller still gets the outcome that was observed.
func (d *Dispatcher) settleDraft(ctx context.Context, draft domain.Draft, res sendResult, cause error) domain.Draft {
	r := domain.DraftResult{Outcome: domain.DraftOutcomeAccepted, MessageID: domain.MessageID(res.MessageID), AcceptedAt: res.Timestamp}
	if cause != nil {
		r = domain.DraftResult{Outcome: domain.DraftOutcomeFailed}
		var uncertain *domain.SendUncertainError
		if errors.As(cause, &uncertain) {
			r.Outcome = domain.DraftOutcomeUncertain
			r.MessageID = uncertain.MessageID
		}
		r.Detail = draftOutcomeDetail(r)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	draft.Result = r // the claim made this caller the row's only writer
	if err := d.drafts.Put(ctx, draft); err != nil {
		d.log.ErrorContext(ctx, "draft.approve: outcome not stored; the draft stays uncertain",
			"draftId", draft.ID, "outcome", string(r.Outcome), "err", err)
	}
	return draft
}

// handleDraftReject implements "draft.reject".
func (d *Dispatcher) handleDraftReject(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	p, by, err := d.parseDraftDecision(ctx, raw)
	if err != nil {
		return nil, err
	}
	row, err := d.drafts.Reject(ctx, d.profile, p.ID, time.Now(), by, p.Reason)
	if err != nil {
		return nil, fmt.Errorf("draft.reject: %w", err)
	}
	return marshalResult(struct {
		Draft draftView `json:"draft"`
	}{viewDraft(row)})
}

func parseDraftState(s string) (domain.DraftState, error) {
	switch s {
	case "", "pending_review":
		return domain.DraftPendingReview, nil
	case "approved":
		return domain.DraftApproved, nil
	case "rejected":
		return domain.DraftRejected, nil
	case "expired":
		return domain.DraftExpired, nil
	}
	return 0, ErrInvalidParams
}

func (d *Dispatcher) parseDraftDecision(ctx context.Context, raw json.RawMessage) (draftDecisionParams, domain.DraftDecider, error) {
	var p draftDecisionParams
	if d.drafts == nil {
		return p, "", ErrMethodNotFound
	}
	if err := parseParams(raw, &p); err != nil {
		return p, "", err
	}
	if p.ID == "" {
		return p, "", ErrInvalidParams
	}
	// Only the server can attribute a decision to the admin UI. The
	// public by parameter still accepts just cli and skill.
	if transportOf(ctx) == "admin" {
		return p, domain.DraftDeciderAdmin, nil
	}
	switch domain.DraftDecider(p.By) {
	case "", domain.DraftDeciderCLI:
		return p, domain.DraftDeciderCLI, nil
	case domain.DraftDeciderSkill:
		return p, domain.DraftDeciderSkill, nil
	default:
		return p, "", ErrInvalidParams
	}
}

// draftCreateParams is the JSON-RPC params for "draft.create" (feature
// 111 M1). A draft is a SEND PROPOSAL: creating one never touches the
// network and is deliberately NOT allowlist-gated — the human approval
// (draft.approve → send pipeline) is where allowlist + rate limits
// apply. Origin tags the creating surface ("mcp", "socket", …) and
// flows into the audit record's Source field.
type draftCreateParams struct {
	To      string `json:"to"`
	Body    string `json:"body,omitempty"`
	Path    string `json:"path,omitempty"`
	Caption string `json:"caption,omitempty"`
	Origin  string `json:"origin,omitempty"`
}

// newDraftID mints a random 128-bit id encoded as 32 hex chars,
// mirroring newScheduleID. Collisions are astronomically unlikely.
func newDraftID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("drf-%x", time.Now().UnixNano())
	}
	return "drf-" + hex.EncodeToString(b[:])
}

// newDraftPayload builds the payload that draft.approve will send. It refuses
// a media draft whose body is not its caption: approve would refuse it too, so
// nobody could ever approve it.
func newDraftPayload(p draftCreateParams, target domain.JID) (domain.DraftKind, DraftPayload, error) {
	payload := DraftPayload{To: target.String(), Body: p.Body}
	if p.Path == "" {
		if p.Body == "" {
			return 0, payload, ErrInvalidParams
		}
		return domain.DraftKindSend, payload, nil
	}
	if p.Body != "" && p.Body != p.Caption {
		return 0, payload, InvalidParams("the text of a media draft goes in caption; leave body empty")
	}
	payload.Path = p.Path
	payload.Mime = "application/octet-stream"
	payload.Caption = p.Caption
	return domain.DraftKindSendMedia, payload, nil
}

// handleDraftCreate implements "draft.create": enqueue a human-review
// draft for a text or media send. The draft expires per the domain
// default if nobody decides; approval routes through the normal send
// pipeline where allowlist and rate limits are enforced.
func (d *Dispatcher) handleDraftCreate(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	if d.drafts == nil {
		return nil, ErrMethodNotFound
	}
	var p draftCreateParams
	if err := parseParams(raw, &p); err != nil {
		return nil, err
	}
	target, err := domain.Parse(p.To)
	if err != nil {
		return nil, ErrInvalidParams
	}
	if p.Path, err = d.confinePath(ctx, "draft.create", p.Path); err != nil {
		return nil, err
	}
	kind, payload, err := newDraftPayload(p, target)
	if err != nil {
		return nil, err
	}
	enc, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("draft.create: marshal payload: %w", err)
	}
	draft, err := domain.NewDraft(newDraftID(), d.profile, kind, string(enc), target, time.Now().Unix())
	if err != nil {
		return nil, fmt.Errorf("draft.create: %w", err)
	}
	if err := d.drafts.Put(ctx, draft); err != nil {
		return nil, fmt.Errorf("draft.create: persist: %w", err)
	}
	if d.audit != nil {
		source := p.Origin
		if source == "" {
			source = "socket"
		}
		evt := domain.NewAuditEventFrom(source, d.profile, domain.AuditDraftCreate,
			target, "created", "draftId="+draft.ID+" kind="+kind.String())
		if err := d.audit.Record(ctx, evt); err != nil && d.log != nil {
			d.log.Warn("draft.create: audit record failed", "error", err, "draftId", draft.ID)
		}
	}
	return marshalResult(struct {
		Draft draftView `json:"draft"`
	}{viewDraft(draft)})
}
