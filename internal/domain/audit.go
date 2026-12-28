package domain

import (
	"strings"
	"time"
)

// AuditAction is the audit-log enum, distinct from the policy Action
// enum. Every constant carries the Audit prefix per the data-model.md
// defensive-naming convention.
type AuditAction uint8

// AuditAction values. Zero is invalid.
const (
	AuditSend AuditAction = iota + 1
	AuditReceive
	AuditPair
	AuditGrant
	AuditRevoke
	AuditPanic
	AuditHistoryComplete
	AuditStreamDrop
	AuditMigration
	AuditIdempotencyCollision
	// Feature 018 Tier 2 additions. Stable integer values must not be
	// reordered: they are persisted in audit.log and read by forensic
	// tooling. Append new kinds at the end.
	AuditEdit
	AuditBlock
	AuditUnblock
	AuditLeaveGroup
	AuditPrivacyChange
	AuditLogoutAll
	AuditGroupCreate
	AuditGroupParticipantsPatch
	AuditGroupInviteJoin
	AuditDisappearingSet
	AuditProfileEdit
	// Feature 018 Tier 3 / FR-038 operator surface.
	AuditReload
	// AuditLogout — single-device server-side unlink. Feature 110f
	// (`wa pair --reset`). Distinct from AuditLogoutAll: this only
	// unlinks the current daemon's device, not the whole account.
	AuditLogout
	// AuditDraftCreate — a draft entered the human-review queue via the
	// draft.create method (feature 111 M1: MCP draft-gated sends). The
	// event Source carries the originating surface ("mcp", "socket").
	AuditDraftCreate
	// AuditAllowCheck — an allow.check pre-flight decision (FR-116-14):
	// read-only, but audited so probing is visible.
	AuditAllowCheck
	// AuditMediaRead — the MCP media tools listed or fetched media
	// (FR-116-15); Source is "mcp".
	AuditMediaRead
	// AuditJobAdminAccess — an admin read or cancelled another
	// principal's job (FR-116-16 admin override).
	AuditJobAdminAccess
	// AuditAdminLogin / AuditAdminLogout — spec 116 SR-116-08: the admin
	// web UI's own session, recorded with Source "admin" as an intent row
	// before the effect and an outcome row after it.
	AuditAdminLogin
	AuditAdminLogout
	// AuditTokenIssue / AuditTokenRevoke — spec 116 FR-116-05: admin UI
	// token management. Detail names the token id, never the secret.
	AuditTokenIssue
	AuditTokenRevoke
	// AuditPairStart / AuditPairCancel / AuditPairSuccessAfterCancel —
	// spec 116 SR-116-06: admin UI pairing. Cancel's detail is the cause;
	// no row ever carries the QR payload.
	AuditPairStart
	AuditPairCancel
	AuditPairSuccessAfterCancel
	// AuditUnlink — spec 116 FR-116-03: the admin UI's typed-confirm
	// session.logout; an intent row before, an outcome row after.
	AuditUnlink
	// Admin review records intent before dispatch and the result afterwards.
	AuditDraftApprove
	AuditDraftReject
)

// AuditForAction maps an allowlist Action to the audit kind that records it.
//
// It exists because the safety gate audits EVERY refused action through one
// recorder, and that recorder used to hardcode AuditSend. On 02/11/2026 that
// made a refused `message.revoke` read as a refused SEND in audit.log, so the
// log could not name the check that refused — the operator chased the send
// path for two sessions while the real gate was the allowlist row's missing
// `revoke` action. A forensic log that reports the wrong action is worse than
// no log: it is confidently misleading.
//
// Actions without an audit-kind twin (read, presence, chat_state, the group
// membership writes, group.add/remove) keep AuditSend, which is what those
// rows have always carried — changing them adds kinds for no incident.
func AuditForAction(a Action) AuditAction {
	if kind, ok := auditForAction[a]; ok {
		return kind
	}
	return AuditSend
}

// auditForAction holds only the actions that HAVE a distinct audit kind.
var auditForAction = map[Action]AuditAction{
	ActionSend:        AuditSend,
	ActionRevoke:      AuditRevoke,
	ActionEdit:        AuditEdit,
	ActionBlock:       AuditBlock,
	ActionProfileEdit: AuditProfileEdit,
	ActionLogoutAll:   AuditLogoutAll,
	ActionLogout:      AuditLogout,
	ActionGroupCreate: AuditGroupCreate,
	ActionGroupLeave:  AuditLeaveGroup,
	ActionPrivacySet:  AuditPrivacyChange,
}

// auditActionNames is the canonical lowercase wire tag for each
// AuditAction constant. Indexed by integer value; position 0 is the
// invalid zero. Table form instead of a large switch keeps gocyclo
// bounded as new audit kinds are appended per feature.
var auditActionNames = [...]string{
	0:                                "unknown",
	int(AuditSend):                   "send",
	int(AuditReceive):                "receive",
	int(AuditPair):                   "pair",
	int(AuditGrant):                  "grant",
	int(AuditRevoke):                 "revoke",
	int(AuditPanic):                  "panic",
	int(AuditHistoryComplete):        "history_complete",
	int(AuditStreamDrop):             "stream_drop",
	int(AuditMigration):              "migration",
	int(AuditIdempotencyCollision):   "idempotency_collision",
	int(AuditEdit):                   "edit",
	int(AuditBlock):                  "block",
	int(AuditUnblock):                "unblock",
	int(AuditLeaveGroup):             "leave_group",
	int(AuditPrivacyChange):          "privacy_change",
	int(AuditLogoutAll):              "logout_all",
	int(AuditGroupCreate):            "group_create",
	int(AuditGroupParticipantsPatch): "group_participants_patch",
	int(AuditGroupInviteJoin):        "group_invite_join",
	int(AuditDisappearingSet):        "disappearing_set",
	int(AuditProfileEdit):            "profile_edit",
	int(AuditReload):                 "reload",
	int(AuditLogout):                 "logout",
	int(AuditDraftCreate):            "draft_create",
	int(AuditAllowCheck):             "allow_check",
	int(AuditMediaRead):              "media_read",
	int(AuditJobAdminAccess):         "job_admin_access",
	int(AuditAdminLogin):             "admin_login",
	int(AuditAdminLogout):            "admin_logout",
	int(AuditTokenIssue):             "token_issue",
	int(AuditTokenRevoke):            "token_revoke",
	int(AuditPairStart):              "pair_start",
	int(AuditPairCancel):             "pair_cancel",
	int(AuditPairSuccessAfterCancel): "pair_success_after_cancel",
	int(AuditUnlink):                 "session_unlink",
	int(AuditDraftApprove):           "draft_approve",
	int(AuditDraftReject):            "draft_reject",
}

// String returns the canonical lowercase name of the audit action.
func (a AuditAction) String() string {
	if int(a) < len(auditActionNames) {
		if name := auditActionNames[a]; name != "" {
			return name
		}
	}
	return "unknown"
}

// AuditEvent is a single entry in the append-only audit log. It is a
// pure value and is stamped at construction time via NewAuditEvent — the
// only sanctioned use of time.Now() in internal/domain.
//
// Source identifies the originating component ("rest", "socket",
// "internal", "migration", …) per OWASP A09:2025. Spec 016 FR-015 /
// T051. An empty Source is rendered as "internal" downstream so the
// audit log never has missing-attribution rows.
type AuditEvent struct {
	ID       EventID
	TS       time.Time
	Actor    string
	Action   AuditAction
	Subject  JID
	Decision string
	Detail   string
	Source   string
}

// NewAuditEvent constructs an AuditEvent stamped with time.Now().
//
// The Source field defaults to "internal" — call NewAuditEventFrom for
// a richer attribution string. Callers in primary adapters should use
// NewAuditEventFrom to flow the wire-source through.
func NewAuditEvent(actor string, action AuditAction, subject JID, decision string, detail string) AuditEvent {
	return NewAuditEventFrom("internal", actor, action, subject, decision, detail)
}

// NewAuditEventFrom is NewAuditEvent with an explicit Source. Spec 016
// FR-015 / T051. source must not be the empty string; callers use
// "rest", "socket", "internal", "migration", "watchAllowlist", …
func NewAuditEventFrom(source, actor string, action AuditAction, subject JID, decision string, detail string) AuditEvent {
	if source == "" {
		source = "internal"
	}
	return AuditEvent{
		TS:       time.Now().UTC(),
		Actor:    actor,
		Action:   action,
		Subject:  subject,
		Decision: decision,
		Detail:   detail,
		Source:   source,
	}
}

// String returns a deterministic single-line JSON-ish representation
// suitable for log output. It is hand-rolled to avoid pulling
// encoding/json into the domain package.
func (e AuditEvent) String() string {
	var b strings.Builder
	b.WriteString(`{"id":`)
	writeJSONString(&b, e.ID.String())
	b.WriteString(`,"ts":`)
	writeJSONString(&b, e.TS.UTC().Format(time.RFC3339Nano))
	b.WriteString(`,"actor":`)
	writeJSONString(&b, e.Actor)
	b.WriteString(`,"action":`)
	writeJSONString(&b, e.Action.String())
	b.WriteString(`,"subject":`)
	writeJSONString(&b, e.Subject.String())
	b.WriteString(`,"decision":`)
	writeJSONString(&b, e.Decision)
	b.WriteString(`,"detail":`)
	writeJSONString(&b, e.Detail)
	if e.Source != "" {
		b.WriteString(`,"source":`)
		writeJSONString(&b, e.Source)
	}
	b.WriteString(`}`)
	return b.String()
}

// hexDigits is the lowercase hex alphabet used for JSON \u00xx escapes.
const hexDigits = "0123456789abcdef"

func writeJSONString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for i := range len(s) {
		c := s[i]
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 {
				b.WriteString(`\u00`)
				b.WriteByte(hexDigits[c>>4])
				b.WriteByte(hexDigits[c&0xf])
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
}
