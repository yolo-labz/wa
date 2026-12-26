package app

import (
	"cmp"
	"errors"
	"math"

	"github.com/yolo-labz/wa/v2/internal/domain"
)

// Wire-code literals for the sentinel translation below. They mirror the
// named constants in internal/adapters/primary/socket/errcodes.go, which
// remains the documentation home for the code bands; TestRPCWireMatchesSocketCodes
// in that package pins the two together so neither can drift.
const (
	wireUpstreamError          int32 = -32000
	wireBackpressure           int32 = -32001
	wireJobNotFound            int32 = -32021
	wireExecDeadline           int32 = -32022
	wireSendUncertain          int32 = -32023
	wireIdempotencyInFlight    int32 = -32024
	wireUnauthorized           int32 = -32099
	wireInvalidParams          int32 = -32602
	wirePolicyRefused          int32 = -32100
	wireDraftState             int32 = -32109
	wireIdempotencyCollision   int32 = -32101
	wireMediaTooLarge          int32 = -32201
	wireUnsupportedMessageType int32 = -32300
	wireMediaNotCached         int32 = -32301
	wireMessageUnknown         int32 = -32302
	wireMessageIDAmbiguous     int32 = -32303
	wireMediaGone              int32 = -32304
	wireMediaRetryUnavailable  int32 = -32305
	wireInternalError          int32 = -32603
)

// MsgInternalError is the only body a -32603 ever carries. Exported because
// the REST adapter has its own -32603 sites (panic recovery, media route I/O
// failures) that never reach RPCWire; without a shared constant the same code
// went out as "Internal error" from the dispatcher and "internal error" from
// the routes, so a client could not match on it. One code, one string.
const MsgInternalError = "Internal error"

// RPCWire maps a dispatcher error to the (code, message, reason) row that
// crosses the JSON-RPC boundary, for every primary transport. The code is int32 to
// match jrpc2.Code's underlying type, so the socket adapter converts without
// narrowing.
//
// It exists because this translation used to live only in the socket
// adapter's toRPCError, and the REST adapter reimplemented a subset of it —
// errors.As over the codedError interface and nothing else. The sentinels
// below (domain.ErrMediaNotCached, ErrNotAllowlisted, domain.ErrBlocked, …)
// are plain errors.New values with no RPCCode method, so over `--remote`
// every one of them collapsed to -32603 "internal error". An allowlist
// refusal, an unknown message id and a genuine daemon fault were
// indistinguishable to a remote caller. One table, both transports.
//
// Message policy is part of the contract, not incidental formatting:
//   - ErrNotAllowlisted returns a CONSTANT message (FR-050) so the wire body
//     is byte-identical for any refused (jid, method) pair — no JID probing.
//   - Every other typed error carries err.Error(), which names the offending
//     id/field. Untyped errors never do: they fall to the constant
//     "Internal error" so sqlite paths and upstream detail stay server-side.
//
// The reason rides as error.data.reason on every row, the internal one
// included (FR-116-10): codes collide, so it is what a consumer keys on.
func RPCWire(err error) (code int32, msg string, reason domain.ErrorReason) {
	if err == nil {
		return 0, "", ""
	}

	// A classified send outcome takes precedence over any wrapped
	// transport cause. Its text must never cross the wire.
	if errors.Is(err, domain.ErrSendUncertain) {
		return wireSendUncertain, sendUncertainMessage(err), domain.ReasonSendUncertain
	}
	var draftFailed *draftSendFailedError
	if errors.As(err, &draftFailed) {
		return wireInternalError, draftFailed.Error(), domain.ReasonInternal
	}
	return rpcWireUnclassified(err)
}

func rpcWireUnclassified(err error) (code int32, msg string, reason domain.ErrorReason) {
	switch {
	case errors.Is(err, domain.ErrMessageTooLarge):
		return wireMediaTooLarge, detail("MediaTooLarge", err), domain.ReasonMediaTooLarge
	case errors.Is(err, domain.ErrIdempotencyCollision):
		return wireIdempotencyCollision, detail("IdempotencyCollision", err), domain.ReasonInvalidParams
	case errors.Is(err, domain.ErrOutsideEditWindow),
		errors.Is(err, domain.ErrPastMuteTimestamp),
		errors.Is(err, domain.ErrBlocked),
		errors.Is(err, domain.ErrNotAdmin),
		errors.Is(err, domain.ErrEmptyGroupPatch),
		errors.Is(err, domain.ErrBroadcastForbidden):
		return wirePolicyRefused, detail("PolicyRefused", err), domain.ReasonPolicyRefused
	case errors.Is(err, ErrNotAllowlisted):
		// FR-050: constant body, no detail. Must stay ahead of the
		// codedError branch below, which would otherwise surface the
		// sentinel's own -32012.
		return wirePolicyRefused, "PolicyRefused", domain.ReasonNotAllowlisted
	case errors.Is(err, domain.ErrUpstreamError):
		// -32000 is a shared slot with PeerCredRejected / ProtocolMismatch
		// per the JSON-RPC v2 contract; the message disambiguates.
		return wireUpstreamError, "upstream_error: " + err.Error(), domain.ReasonUpstreamError
	}
	if code, msg, reason := mediaLookupWire(err); code != 0 {
		return code, msg, reason
	}

	// Errors carrying their own code (rpcErr, sockettest.RPCError, …).
	// The message is the coded error's OWN text, not the wrapped chain —
	// preserving the wire strings the socket adapter has always emitted.
	var coded interface {
		error
		RPCCode() int
	}
	if errors.As(err, &coded) {
		// RPCCode is an int; JSON-RPC codes are int32. A value outside that
		// range is not a code this daemon defines, so it degrades to the
		// opaque internal error rather than wrapping around.
		c := coded.RPCCode()
		if c < math.MinInt32 || c > math.MaxInt32 {
			return wireInternalError, MsgInternalError, domain.ReasonInternal
		}
		// The reason comes from the same coded value as the code; one
		// without a reason (a test fake) or outside the enum is internal,
		// never inferred from the code or the text.
		r, _ := coded.(interface{ RPCReason() domain.ErrorReason })
		if r == nil {
			return int32(c), coded.Error(), domain.ReasonInternal
		}
		return int32(c), coded.Error(), domain.ParseErrorReason(string(r.RPCReason()))
	}

	return execOrInternal(err)
}

func mediaLookupWire(err error) (int32, string, domain.ErrorReason) {
	switch {
	case errors.Is(err, domain.ErrMediaUnsupported):
		return wireUnsupportedMessageType, detail("UnsupportedMessageType", err), domain.ReasonMediaUnsupported
	case errors.Is(err, domain.ErrMediaNotCached):
		return wireMediaNotCached, detail("MediaNotCached", err), domain.ReasonMediaNotCached
	case errors.Is(err, domain.ErrMessageUnknown):
		return wireMessageUnknown, detail("MessageUnknown", err), domain.ReasonMessageNotFound
	case errors.Is(err, domain.ErrMessageIDAmbiguous):
		return wireMessageIDAmbiguous, detail("MessageIDAmbiguous", err), domain.ReasonInvalidParams
	case errors.Is(err, domain.ErrMediaGone):
		return wireMediaGone, detail("MediaGone", err), domain.ReasonMediaGone
	case errors.Is(err, domain.ErrMediaRetryUnavailable):
		return wireMediaRetryUnavailable, detail("MediaRetryUnavailable", err), domain.ReasonMediaRetryUnavailable
	default:
		return 0, "", ""
	}
}

// sendUncertainMessage names the message id and withholds the cause (an ack
// timeout is not detail worth the wire).
func sendUncertainMessage(err error) string {
	id := "unknown"
	if d := WireData(err, domain.ReasonSendUncertain); d.MessageID != "" {
		id = d.MessageID
	}
	return "SendUncertain: message " + id + " may have been delivered; do not resend"
}

// WireData is the error.data member for an RPCWire row: its reason, plus the
// message id of a send_uncertain outcome (the one row whose caller needs it).
func WireData(err error, reason domain.ErrorReason) domain.ErrorData {
	d := domain.ErrorData{Reason: reason}
	var u *domain.SendUncertainError
	if errors.As(err, &u) {
		d.MessageID = string(u.MessageID)
	}
	return d
}

// RPCWireErrors returns one error per RPCWire row: every sentinel the switch
// above matches, then every registered coded error. The FR-116-10 tests walk
// it, so a row cannot ship without a reason.
func RPCWireErrors() []error {
	sentinels := []error{
		domain.ErrMessageTooLarge, domain.ErrIdempotencyCollision, domain.ErrOutsideEditWindow,
		domain.ErrPastMuteTimestamp, domain.ErrBlocked, domain.ErrNotAdmin, domain.ErrEmptyGroupPatch,
		domain.ErrBroadcastForbidden, ErrNotAllowlisted, domain.ErrUpstreamError, domain.ErrMediaUnsupported,
		domain.ErrMediaNotCached, domain.ErrMessageUnknown, domain.ErrMessageIDAmbiguous, domain.ErrSendUncertain,
		domain.ErrMediaGone, domain.ErrMediaRetryUnavailable,
	}
	out := make([]error, 0, len(sentinels)+len(execWire)+len(rpcErrCatalog))
	out = append(out, sentinels...)
	for _, w := range execWire {
		out = append(out, w.err)
	}
	for _, e := range rpcErrCatalog {
		out = append(out, e.Err)
	}
	return out
}

// execWire maps the executor's refusals (FR-116-16), plain errors in
// executor.go, and a refused draft decision to their wire rows; a row
// without msg carries detail.
var execWire = []struct {
	err       error
	code      int32
	name, msg string
	reason    domain.ErrorReason
}{
	{ErrExecCapacity, wireBackpressure, "CapacityExceeded", "", domain.ReasonCapacityExceeded},
	{ErrJobNotFound, wireJobNotFound, "", "job not found", domain.ReasonJobNotFound}, // a foreign id reads as an unknown one
	{ErrExecDeadline, wireExecDeadline, "DeadlineExceeded", "", domain.ReasonTimedOut},
	{domain.ErrIdempotencyInFlight, wireIdempotencyInFlight, "IdempotencyInFlight", "", domain.ReasonTimedOut},
	{ErrAsyncNotJob, wireInvalidParams, "InvalidParams", "", domain.ReasonInvalidParams},
	{ErrUnclassifiedMethod, wireInvalidParams, "InvalidParams", "", domain.ReasonInvalidParams},
	{domain.ErrDraftState, wireDraftState, "DraftState", "", domain.ReasonInvalidParams},
	{ErrPrincipalInvalid, wireUnauthorized, "", "unauthorized", domain.ReasonScopeInsufficient},
	{ErrInternal, wireInternalError, "", MsgInternalError, domain.ReasonInternal}, // a recovered panic; its text stays in the log
}

// execOrInternal is an executor refusal's row, else the opaque internal
// row every untyped error gets.
func execOrInternal(err error) (code int32, msg string, reason domain.ErrorReason) {
	for _, w := range execWire {
		if errors.Is(err, w.err) {
			return w.code, cmp.Or(w.msg, detail(w.name, err)), w.reason
		}
	}
	return wireInternalError, MsgInternalError, domain.ReasonInternal
}

// detail formats a typed error as "<Name>: <full error chain>". The chain is
// what names the offending id — "MediaNotCached: mediaadapter: 3BB9…: …" —
// so a caller can tell WHICH input was rejected without a second round trip.
func detail(name string, err error) string {
	return name + ": " + err.Error()
}
