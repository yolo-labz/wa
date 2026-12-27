package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/yolo-labz/wa/v2/internal/domain"
	"github.com/yolo-labz/wa/v2/internal/observability"
)

// sendParams is the JSON-RPC params for the "send" method.
//
// Humanize (roadmap 2.3) opts into the pre-send hygiene flow: composing
// presence → jittered human-scale delay → paused presence → send. Off by
// default; composes with the rate limiter (the token is consumed at
// request time), never replaces it.
type sendParams struct {
	To       string `json:"to"`
	Body     string `json:"body"`
	Humanize bool   `json:"humanize,omitempty"`
	// Mentions lists identities to @mention (bare phone numbers or canonical
	// JIDs). When present the daemon sends an ExtendedTextMessage with
	// ContextInfo.MentionedJID and appends any missing `@<number>` token to
	// the body so WhatsApp renders each as a tappable, notifying mention.
	// Omitted → the send is a plain Conversation, byte-identical to before.
	Mentions []string `json:"mentions,omitempty"`
	// FollowCanonical opts in to retargeting the send when the server says
	// the recipient is reachable under a different JID (-32020). Default
	// false, deliberately: send is the one irreversible operation here, and
	// a message that lands on the wrong recipient cannot be recalled. Issue
	// #354, on top of #357 which made the refusal name the working JID.
	FollowCanonical bool `json:"followCanonical,omitempty"`
}

// sendMediaParams is the JSON-RPC params for the "sendMedia" method.
//
// Exactly one of Path, Bytes, SHA256 selects the payload source (spec 197
// "media byte seam"). Path keeps the original daemon-filesystem behaviour;
// Bytes lets a remote client inline the payload (Go's encoding/json decodes
// a JSON string into []byte via base64 automatically); SHA256 references an
// object already in the daemon's media store. The domain value enforces the
// XOR + size cap via SourceValidate.
type sendMediaParams struct {
	To      string `json:"to"`
	Path    string `json:"path,omitempty"`
	Caption string `json:"caption,omitempty"`
	Mime    string `json:"mime,omitempty"`
	// Filename is the display filename for document sends. Bytes/SHA256
	// sources have no daemon-visible path, so without it the recipient sees
	// an unopenable ".bin" attachment; its extension also feeds MIME
	// resolution when `mime` is absent.
	Filename string `json:"filename,omitempty"`
	// Bytes is the inline payload, base64-encoded on the wire (Go's
	// encoding/json maps a JSON string ↔ []byte through base64).
	Bytes []byte `json:"bytes,omitempty"`
	// SHA256 is the lowercase-hex content handle into the media store.
	SHA256 string `json:"sha256,omitempty"`
	// Humanize opts into the roadmap-2.3 pre-send hygiene flow (see
	// sendParams.Humanize). Delay scales with caption length.
	Humanize bool `json:"humanize,omitempty"`
	// PTT sends an audio payload as a push-to-talk voice note (a playable
	// waveform bubble) instead of an audio file row. Requires an explicit
	// audio/* `mime` — see domain.MediaMessage.AudioValidate.
	PTT bool `json:"ptt,omitempty"`
	// Seconds is the voice-note duration hint the recipient's client shows
	// before downloading. wa has no duration probe, so the caller supplies it.
	Seconds int `json:"seconds,omitempty"`
}

// reactParams is the JSON-RPC params for the "react" method.
type reactParams struct {
	Chat      string `json:"chat"`
	MessageID string `json:"messageId"`
	Emoji     string `json:"emoji"`
}

// sendResult is the JSON-RPC result for "send" and "sendMedia".
type sendResult struct {
	MessageID string `json:"messageId"`
	Timestamp int64  `json:"timestamp"`
	// ResolvedTo names the JID actually messaged when followCanonical
	// retargeted the send. Omitted on every ordinary send, so a caller can
	// treat its presence as "this went somewhere other than what I asked
	// for" and persist the correction.
	ResolvedTo string `json:"resolvedTo,omitempty"`
}

// handleSend implements the "send" JSON-RPC method: parse params, run
// safety pipeline, call MessageSender.Send with a TextMessage, audit.
// Wrapped in the FR-034a idempotency sidecar — a non-empty
// `idempotencyKey` in params replays the cached bytes on retry; a mismatched
// hash under the same key yields -32101 idempotency_collision.
func (d *Dispatcher) handleSend(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	return d.idempotentCall(ctx, "send", raw, func(ctx context.Context) (json.RawMessage, error) {
		return d.doSend(ctx, raw)
	})
}

func (d *Dispatcher) doSend(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var p sendParams
	if err := parseParams(raw, &p); err != nil {
		return nil, err
	}
	res, err := d.sendText(ctx, p, nil)
	if err != nil {
		return nil, err
	}
	return marshalResult(res)
}

// claimFunc runs after every policy gate and immediately before the
// transport. An error stops the send. draft.approve uses it to take the
// draft's one send; a plain send passes nil.
type claimFunc func(context.Context) error

func (d *Dispatcher) sendText(ctx context.Context, p sendParams, claim claimFunc) (sendResult, error) {
	if p.To == "" || p.Body == "" {
		return sendResult{}, ErrInvalidParams
	}

	jid, err := domain.Parse(p.To)
	if err != nil {
		return sendResult{}, ErrInvalidJID
	}

	mentions, err := parseMentions(p.Mentions)
	if err != nil {
		return sendResult{}, err
	}

	ctx, span := observability.StartSend(ctx, d.profile, "send", p.To)
	defer span.End()

	// Safety pipeline: allowlist + rate limiter + block-list.
	jid, resolvedTo, err := d.guardSendFollowing(ctx, jid, p.FollowCanonical)
	if err != nil {
		return sendResult{}, err
	}
	// Humanize runs after EVERY policy gate: a refused send must not leak
	// a typing indicator to the target.
	if p.Humanize {
		if err := d.humanizeBeforeSend(ctx, jid, len(p.Body)); err != nil {
			return sendResult{}, err
		}
	}

	msg := domain.TextMessage{Recipient: jid, Body: p.Body, Mentions: mentions}
	res, err := d.transmit(ctx, "send", jid, msg, claim)
	res.ResolvedTo = resolvedTo
	return res, err
}

// transmit is the tail of a guarded send: claim, transport, audit.
func (d *Dispatcher) transmit(ctx context.Context, method string, jid domain.JID, msg domain.Message, claim claimFunc) (sendResult, error) {
	if claim != nil {
		if err := claim(ctx); err != nil {
			return sendResult{}, err
		}
	}
	id, err := d.sender.Send(ctx, msg)
	if err != nil {
		if claim != nil {
			err = d.draftTransportError(ctx, id, err)
		}
		d.recordAudit(ctx, jid, "error", auditErrDetail(err))
		return sendResult{}, fmt.Errorf("%s: %w", method, err)
	}
	d.recordAudit(ctx, jid, "ok", string(id))
	return sendResult{MessageID: string(id), Timestamp: time.Now().Unix()}, nil
}

// handleSendMedia implements the "sendMedia" JSON-RPC method.
// Wrapped in the FR-034a idempotency sidecar.
func (d *Dispatcher) handleSendMedia(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	return d.idempotentCall(ctx, "sendMedia", raw, func(ctx context.Context) (json.RawMessage, error) {
		return d.doSendMedia(ctx, raw)
	})
}

func (d *Dispatcher) doSendMedia(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var p sendMediaParams
	if err := parseParams(raw, &p); err != nil {
		return nil, err
	}
	res, err := d.sendMediaMessage(ctx, p, nil)
	if err != nil {
		return nil, err
	}
	return marshalResult(res)
}

func (d *Dispatcher) sendMediaMessage(ctx context.Context, p sendMediaParams, claim claimFunc) (sendResult, error) {
	if p.To == "" {
		return sendResult{}, ErrInvalidParams
	}
	path, err := d.confinePath(ctx, "sendMedia", p.Path)
	if err != nil {
		return sendResult{}, err
	}

	mime := p.Mime
	if mime == "" {
		// Domain.Validate requires a non-empty mime, so substitute the
		// generic sentinel. The whatsmeow adapter treats it as "detect":
		// filename/path extension, store-sniffed type, then magic bytes
		// (resolveOutboundMime). An explicit non-generic mime always wins.
		mime = "application/octet-stream"
	}

	msg := domain.MediaMessage{
		Path:     path,
		Mime:     mime,
		Caption:  p.Caption,
		Filename: p.Filename,
		Bytes:    p.Bytes,
		SHA256:   p.SHA256,
		PTT:      p.PTT,
		Seconds:  p.Seconds,
	}
	// Surface the payload-source XOR + size cap as ErrInvalidParams (-32602)
	// at the param boundary, BEFORE the safety/rate-limit pipeline: >1 source
	// or oversize inline bytes is a malformed request that must not consume a
	// rate-limit token, and is distinct from the adapter-side -32016 too-large
	// on the wire. Recipient is set after this check (SourceValidate ignores it).
	if err := msg.SourceValidate(); err != nil {
		return sendResult{}, ErrInvalidParams
	}
	// Same boundary, same reason, for the audio-shape hints: `ptt` on an
	// image is a malformed request, not a policy refusal. Checking it here
	// rather than letting Send's Validate catch it keeps the caller's error
	// at -32602 instead of an opaque adapter-side wrap, and refuses before
	// the request costs a rate-limit token or an upload.
	if err := msg.AudioValidate(); err != nil {
		return sendResult{}, ErrInvalidParams
	}

	jid, err := domain.Parse(p.To)
	if err != nil {
		return sendResult{}, ErrInvalidJID
	}
	msg.Recipient = jid

	ctx, span := observability.StartSend(ctx, d.profile, "sendMedia", p.To)
	defer span.End()

	if err := d.guardSend(ctx, jid); err != nil {
		return sendResult{}, err
	}
	// Humanize runs after EVERY policy gate (see sendText). Delay scales
	// with the caption — the only typed content on a media send.
	if p.Humanize {
		if err := d.humanizeBeforeSend(ctx, jid, len(p.Caption)); err != nil {
			return sendResult{}, err
		}
	}

	return d.transmit(ctx, "sendMedia", jid, msg, claim)
}

// handleReact implements the "react" JSON-RPC method.
// Wrapped in the FR-034a idempotency sidecar.
func (d *Dispatcher) handleReact(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	return d.idempotentCall(ctx, "react", raw, func(ctx context.Context) (json.RawMessage, error) {
		return d.doReact(ctx, raw)
	})
}

func (d *Dispatcher) doReact(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var p reactParams
	if err := parseParams(raw, &p); err != nil {
		return nil, err
	}
	if p.Chat == "" || p.MessageID == "" {
		return nil, ErrInvalidParams
	}

	jid, err := domain.Parse(p.Chat)
	if err != nil {
		return nil, ErrInvalidJID
	}

	ctx, span := observability.StartSend(ctx, d.profile, "react", p.Chat)
	defer span.End()

	if err := d.guardSend(ctx, jid); err != nil {
		return nil, err
	}

	msg := domain.ReactionMessage{
		Recipient: jid,
		TargetID:  domain.MessageID(p.MessageID),
		Emoji:     p.Emoji,
	}
	_, err = d.sender.Send(ctx, msg)
	if err != nil {
		d.recordAudit(ctx, jid, "error", auditErrDetail(err))
		return nil, fmt.Errorf("react: %w", err)
	}

	d.recordAudit(ctx, jid, "ok", "")

	return json.Marshal(struct{}{})
}

// guardSend runs the two policy gates every outbound handler shares: the
// allowlist + rate-limiter check (checkSafetyAndAudit, which also runs the
// deliverability probe and audits denials) and the block-list check. Returns
// the first gate error (already audited) or nil when the send may proceed.
// Extracted so doSend / doSendMedia / doReact express the gate once instead of
// repeating the identical block.
func (d *Dispatcher) guardSend(ctx context.Context, jid domain.JID) error {
	if err := d.checkSafetyAndAudit(ctx, jid, domain.ActionSend); err != nil {
		return err
	}
	if err := d.ensureNotBlocked(ctx, jid); err != nil {
		d.recordAudit(ctx, jid, "denied:blocked", "")
		return err
	}
	return nil
}

// guardSendFollowing runs guardSend and, when the caller opted in and the
// server reported the recipient moved (-32020), re-runs it against the
// canonical JID. Returns the JID to actually send to, the resolvedTo value
// for the result (empty unless a follow happened), and the gate error.
//
// The re-run is the whole point and is not a formality. A followed send is
// a send to a DIFFERENT recipient, so it must be authorised as one: the
// allowlist, the rate limiter, the block list and the deliverability probe
// all key on the JID, and #357 refused to make following the default
// precisely because retargeting under the hood would route a real message
// to a JID no policy layer ever approved. Opting in changes who the CALLER
// is willing to reach; it does not change who the DAEMON is willing to
// message. A canonical JID that is not allowlisted is refused exactly like
// any other.
func (d *Dispatcher) guardSendFollowing(ctx context.Context, jid domain.JID, follow bool) (domain.JID, string, error) {
	err := d.guardSend(ctx, jid)
	if err == nil {
		return jid, "", nil
	}
	var moved *recipientMovedErr
	if !follow || !errors.As(err, &moved) {
		return jid, "", err
	}
	canonical, parseErr := domain.Parse(moved.CanonicalJID())
	if parseErr != nil {
		// The server handed back something we cannot address. Surface the
		// original refusal rather than inventing a different failure.
		return jid, "", err
	}
	if guardErr := d.guardSend(ctx, canonical); guardErr != nil {
		return jid, "", guardErr
	}
	return canonical, canonical.String(), nil
}

// checkSafetyAndAudit runs the safety pipeline and records an audit entry
// on denial. Returns nil if the action is allowed.
func (d *Dispatcher) checkSafetyAndAudit(ctx context.Context, jid domain.JID, action domain.Action) error {
	err := d.safety.Check(jid, action)
	if err == nil {
		// Pre-send deliverability gate. The allowlist gates POLICY ("am I
		// allowed to message this JID"); it does NOT gate DELIVERABILITY
		// ("is this a real WhatsApp account"). A send to a fabricated /
		// scraped phone number was silently accepted (whatsmeow mints a
		// local message id) and never delivered. Only gates outbound sends.
		if action == domain.ActionSend {
			if waErr := d.ensureOnWhatsApp(ctx, jid); waErr != nil {
				d.recordAudit(ctx, jid, "denied:not-on-whatsapp", "")
				return waErr
			}
		}
		return nil
	}

	// Determine the denial reason for the audit entry.
	var decision string
	metrics := observability.GetMetrics()
	switch {
	case errors.Is(err, ErrNotAllowlisted):
		decision = "denied:allowlist"
		metrics.RecordAllowlistRefusal(action.String())
	case errors.Is(err, ErrWarmupActive):
		decision = "denied:warmup"
		metrics.RecordRateLimitRefusal(action.String())
	case errors.Is(err, ErrRateLimited):
		decision = "denied:rate"
		metrics.RecordRateLimitRefusal(action.String())
	default:
		decision = "denied:unknown"
	}

	// The audit row must name the action that was REFUSED. Recording every
	// denial as AuditSend is what made a refused message.revoke look like a
	// refused send on 02/11/2026, sending the operator down the send path.
	d.recordSafetyAudit(ctx, jid, action, decision)
	return err
}

// ensureOnWhatsApp is the pre-send deliverability gate (ErrNotOnWhatsApp,
// ErrRecipientMoved). It blocks ONLY when the recipient is a phone-number
// JID (`@s.whatsapp.net`) that the server confirms has no WhatsApp
// account, or that the server routes under a different JID.
// @lid and group JIDs are skipped — they came from a real thread and are
// already reachable. The gate is fail-open by design: a nil checker (not
// wired) or any check error returns nil, so a transient IsOnWhatsApp
// failure never blocks a legitimate send — it only converts a *confirmed*
// non-account into a hard error instead of a silent fake-success.
func (d *Dispatcher) ensureOnWhatsApp(ctx context.Context, jid domain.JID) error {
	if d.onWhatsApp == nil || !jid.IsUser() {
		return nil
	}
	canonical, on, err := d.onWhatsApp.IsOnWhatsApp(ctx, jid.User())
	if err != nil {
		// The upstream error itself can contain the phone number or a raw stanza.
		log := d.log
		if log == nil {
			log = slog.Default()
		}
		log.WarnContext(ctx, "IsOnWhatsApp lookup failed; continuing send",
			"jid_hash", observability.HashJID(jid.String()), "cause", lookupFailureKind(err))
		return nil
	}
	if !on {
		return ErrNotOnWhatsApp
	}
	// Registered, but not under the JID we were handed. Sending to the
	// requested one fails later with an opaque error, so refuse here and
	// name the JID that works. Compared on the user segment only: the
	// server answers a phone query with a phone JID, and a same-number
	// reply must not be read as a move. Issue #354.
	if !canonical.IsZero() && canonical.IsUser() && canonical.User() != jid.User() {
		return RecipientMoved(jid.String(), canonical.String())
	}
	return nil
}

func lookupFailureKind(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return fmt.Sprintf("%T", err)
	}
}

// auditErrDetail collapses an upstream error to its typed class for
// the audit log (SEC-04): whatsmeow error strings frequently embed
// message bodies and recipient JIDs, and audit.log is append-only and
// never rotates — raw strings would persist leaked content forever.
// The full error still reaches the daemon log (bounded, rotatable) via
// the dispatcher error path; the audit row records only the code.
func auditErrDetail(err error) string {
	if errors.Is(err, domain.ErrSendUncertain) {
		return "send_uncertain"
	}
	var coder codedError
	if errors.As(err, &coder) {
		return fmt.Sprintf("code=%d", coder.RPCCode())
	}
	return "internal"
}

// recordAudit records an audit event; errors are logged but do not fail
// the caller's request (FR-037).
// recordSafetyAudit records a REFUSED safety check under the action that was
// refused (see domain.AuditForAction). Kept separate from recordAudit so the
// success paths of the send family keep their existing audit shape.
func (d *Dispatcher) recordSafetyAudit(
	ctx context.Context, jid domain.JID, action domain.Action, decision string,
) {
	evt := domain.NewAuditEvent(
		"dispatcher", domain.AuditForAction(action), jid, decision, "action="+action.String(),
	)
	if err := d.audit.Record(ctx, evt); err != nil {
		d.log.Error("audit write failed", "err", err)
	}
}

func (d *Dispatcher) recordAudit(ctx context.Context, jid domain.JID, decision, detail string) {
	evt := domain.NewAuditEvent("dispatcher", domain.AuditSend, jid, decision, detail)
	if err := d.audit.Record(ctx, evt); err != nil {
		d.log.Error("audit write failed", "err", err)
	}
}

// parseMentions normalises raw mention params (bare phone numbers or
// canonical JIDs) into domain JIDs via domain.Parse (a bare number becomes
// <number>@s.whatsapp.net). An unparseable entry OR a non-addressable one
// (group/channel — cannot be @mentioned) fails the whole call with
// ErrInvalidJID rather than silently dropping a mention (no silent fallbacks,
// CLAUDE.md rule 12). Rejecting here — before the safety/rate-limit gate —
// keeps a bad mention from consuming a rate-limit token and gives it the same
// error timing as a malformed string; TextMessage.Validate re-checks
// addressability as defense-in-depth. Empty input returns a nil slice, keeping
// the no-mention path a plain Conversation.
func parseMentions(raw []string) ([]domain.JID, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]domain.JID, 0, len(raw))
	for _, s := range raw {
		j, err := domain.Parse(s)
		if err != nil {
			return nil, ErrInvalidJID
		}
		if !j.IsAddressable() {
			return nil, ErrInvalidJID
		}
		out = append(out, j)
	}
	return out, nil
}

// parseParams unmarshals raw JSON params into dst. Returns ErrInvalidParams
// on nil/empty input or JSON parse errors.
func parseParams(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		return ErrInvalidParams
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return ErrInvalidParams
	}
	return nil
}

// marshalResult is a convenience wrapper for json.Marshal.
func marshalResult(v any) (json.RawMessage, error) {
	return json.Marshal(v)
}
