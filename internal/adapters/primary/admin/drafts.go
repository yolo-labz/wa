package admin

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yolo-labz/wa/v2/internal/app"
	"github.com/yolo-labz/wa/v2/internal/domain"
)

// DraftReader has no mutation methods. Only the dispatcher can decide a draft.
type DraftReader interface {
	Review(ctx context.Context, profile string, now int64, offset, limit int) ([]domain.DraftSummary, error)
	Get(ctx context.Context, profile, id string) (domain.Draft, error)
}

const (
	draftPageSize  = 20
	draftUncertain = "Send uncertain: check the chat, do not send again."
)

type draftRow struct {
	ID, Kind, Recipient, When, Status string
}

func draftStatus(state domain.DraftState, outcome domain.DraftOutcome) string {
	switch state {
	case domain.DraftPendingReview:
		return "Awaiting review"
	case domain.DraftRejected:
		return "Rejected. Nothing sent."
	case domain.DraftExpired:
		return "Expired. Nothing sent."
	case domain.DraftApproved:
		switch outcome {
		case domain.DraftOutcomeAccepted:
			return "Approved. WhatsApp accepted the message. Delivery is not confirmed."
		case domain.DraftOutcomeFailed:
			return "Approved. Send failed before transmission."
		case "":
			return "Approved before sending was enabled. No send attempted."
		}
	}
	return draftUncertain
}

func (s *Server) drafts(w http.ResponseWriter, r *http.Request, sess *session, _ string) {
	if s.cfg.Drafts == nil {
		http.Error(w, "Drafts unavailable.", http.StatusServiceUnavailable)
		return
	}
	if id := r.URL.Query().Get("id"); id != "" {
		d, ok := s.loadDraft(w, r, id)
		if ok {
			s.renderDraft(w, sess, d, false, http.StatusOK)
		}
		return
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 || offset > 1<<30 {
		http.Error(w, "Invalid page.", http.StatusBadRequest)
		return
	}
	rows, err := s.cfg.Drafts.Review(r.Context(), s.cfg.Profile, time.Now().Unix(), offset, draftPageSize)
	if err != nil {
		http.Error(w, "Drafts unavailable.", http.StatusServiceUnavailable)
		return
	}
	var open, recent []draftRow
	for _, d := range rows {
		row := draftRow{ID: d.ID, Kind: d.Kind.String(), Recipient: MaskJID(d.Target), Status: draftStatus(d.State, d.Outcome)}
		if d.State == domain.DraftPendingReview {
			row.When = unixTime(d.ExpiresAt)
			open = append(open, row)
		} else {
			row.When = unixTime(d.DecidedAt)
			recent = append(recent, row)
		}
	}
	s.render(w, http.StatusOK, "drafts.html", map[string]any{
		"Profile": s.cfg.Profile, "Open": open[:min(len(open), draftPageSize)], "Recent": recent,
		"More": len(open) > draftPageSize, "Next": offset + draftPageSize, "Offset": offset,
	})
}

func (s *Server) loadDraft(w http.ResponseWriter, r *http.Request, id string) (domain.Draft, bool) {
	if s.cfg.Drafts != nil && id != "" {
		d, err := s.cfg.Drafts.Get(r.Context(), s.cfg.Profile, id)
		if err == nil {
			// Do not offer an action in the gap before the expiry sweep.
			if d.State == domain.DraftPendingReview && time.Now().Unix() >= d.ExpiresAt {
				d.State = domain.DraftExpired
			}
			return d, true
		}
	}
	http.Error(w, "Draft unavailable. Return to the drafts list.", http.StatusNotFound)
	return domain.Draft{}, false
}

// Bind each form to the session, step and exact proposal. Only the second
// page carries a send proof. No message content travels back in form fields.
func (s *Server) draftProof(sess *session, d domain.Draft, send bool) string {
	prefix := fmt.Sprintf("draft:%t:%s:%q:%q:%d:%q:%d:", send, sess.csrf, d.Profile, d.ID, d.Kind, d.TargetJID.String(), d.ExpiresAt)
	return s.mac(prefix + d.PayloadJSON)
}

func (s *Server) renderDraft(w http.ResponseWriter, sess *session, d domain.Draft, confirm bool, status int) {
	p, err := app.PreviewDraft(d)
	if confirm && err != nil {
		http.Error(w, "Cannot confirm a draft without a valid preview.", http.StatusConflict)
		return
	}
	filename := p.Path[strings.LastIndexAny(p.Path, "/\\")+1:]
	s.render(w, status, "draft.html", map[string]any{
		"Profile": s.cfg.Profile, "ID": d.ID, "Target": d.TargetJID.String(), "Kind": d.Kind.String(),
		"Valid": err == nil, "Body": p.Body, "Filename": filename, "Caption": p.Caption,
		"Status": draftStatus(d.State, d.Result.Outcome), "Receipt": d.Result.MessageID,
		"Expires": unixTime(d.ExpiresAt), "Pending": d.State == domain.DraftPendingReview,
		"CSRF": sess.csrf, "Confirm": confirm, "Proof": s.draftProof(sess, d, confirm),
	})
}

func (s *Server) draftPost(step string) http.HandlerFunc {
	return s.authed(func(w http.ResponseWriter, r *http.Request, sess *session, _ string) {
		if !csrfOK(w, r, sess) {
			return
		}
		d, ok := s.loadDraft(w, r, r.PostFormValue("id"))
		if !ok {
			return
		}
		if d.State != domain.DraftPendingReview {
			s.renderDraft(w, sess, d, false, http.StatusConflict)
			return
		}
		want := s.draftProof(sess, d, step == "approve")
		if !hmac.Equal([]byte(want), []byte(r.PostFormValue("proof"))) {
			http.Error(w, "Missing confirmation or changed draft. Review the draft again.", http.StatusConflict)
			return
		}
		if step == "confirm" {
			s.renderDraft(w, sess, d, true, http.StatusOK)
			return
		}
		s.decideDraft(w, r, sess, d, step)
	})
}

func (s *Server) decideDraft(w http.ResponseWriter, r *http.Request, sess *session, d domain.Draft, step string) {
	act := domain.AuditDraftReject
	if step == "approve" {
		act = domain.AuditDraftApprove
	}
	ctx := app.WithRemoteCaller(r.Context(), "admin")
	if s.cfg.RPC == nil {
		http.Error(w, "Draft decisions unavailable.", http.StatusServiceUnavailable)
		return
	}
	if !s.intent(ctx, w, act, sess.tokenID, domain.JID{}) {
		return
	}
	// The admin listener normally stops writing at 10 s. A send can take
	// 45 s before the dispatcher promotes it to a still-running job.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.SendReturnDeadline + app.ReturnDeadline))
	params, _ := json.Marshal(map[string]string{"id": d.ID})
	_, rpcErr := s.cfg.RPC.Handle(ctx, "draft."+step, params)

	// Even a disconnected browser owes an outcome. Neither an RPC error
	// nor a nil error (possibly a job envelope) proves what was sent.
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), app.ReturnDeadline)
	defer cancel()
	current, err := s.cfg.Drafts.Get(finish, s.cfg.Profile, d.ID)
	decision, message, status := draftDecision(step, current, err, rpcErr)
	complete := s.outcome(finish, act, sess.tokenID, domain.JID{}, decision, "draftId="+d.ID)
	if !complete {
		status = http.StatusServiceUnavailable
	}
	s.render(w, status, "draft-result.html", map[string]any{
		"Profile": s.cfg.Profile, "ID": d.ID, "Status": message, "Receipt": current.Result.MessageID, "AuditIncomplete": !complete,
	})
}

func draftDecision(step string, d domain.Draft, readErr, rpcErr error) (string, string, int) {
	if readErr != nil {
		return draftUnread(step)
	}
	if errors.Is(rpcErr, domain.ErrDraftState) && d.State == domain.DraftPendingReview && time.Now().Unix() >= d.ExpiresAt {
		d.State = domain.DraftExpired
	}
	msg := draftStatus(d.State, d.Result.Outcome)
	switch {
	case errors.Is(rpcErr, domain.ErrDraftState) || d.State == domain.DraftExpired:
		return "conflict", msg, http.StatusConflict
	case d.State == domain.DraftApproved && step == "approve":
		return string(d.Result.Outcome), msg, http.StatusOK
	case d.State == domain.DraftRejected && step == "reject":
		return "rejected", msg, http.StatusOK
	case d.State.IsTerminal():
		return "conflict", msg, http.StatusConflict
	case daemonRefused(rpcErr):
		return "refused", "The daemon refused this decision. The draft is still pending.", http.StatusConflict
	}
	return draftUnread(step)
}

// draftUnread is the answer when the draft cannot be read, or when the daemon's answer does not settle it.
func draftUnread(step string) (string, string, int) {
	if step == "approve" {
		return "uncertain", draftUncertain, http.StatusAccepted
	}
	return "unknown", "Rejection not confirmed. Check the draft status.", http.StatusAccepted
}

// daemonRefused reports an error from the daemon that rules out a send: anything but an unknown outcome, or a context that ended.
func daemonRefused(err error) bool {
	return err != nil && !errors.Is(err, domain.ErrSendUncertain) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}
