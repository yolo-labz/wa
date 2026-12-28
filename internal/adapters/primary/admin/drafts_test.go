package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yolo-labz/wa/v2/internal/adapters/secondary/memory"
	"github.com/yolo-labz/wa/v2/internal/adapters/secondary/sqlitedrafts"
	"github.com/yolo-labz/wa/v2/internal/adapters/secondary/sqlitetokens"
	"github.com/yolo-labz/wa/v2/internal/app"
	"github.com/yolo-labz/wa/v2/internal/domain"
)

const (
	draftURL  = "/admin/drafts"
	draftTo   = "5511999999999@s.whatsapp.net"
	draftBody = "\n  synthetic <script>never()</script> & \"quoted\"\nlast line  "
)

type draftSender struct {
	*memory.Adapter
	err error
}

func (s *draftSender) Send(ctx context.Context, m domain.Message) (domain.MessageID, error) {
	if s.err != nil {
		return "", s.err
	}
	return s.Adapter.Send(ctx, m)
}

type draftRig struct {
	*fixture
	store  *sqlitedrafts.Store
	sender *draftSender
	root   string
	cookie *http.Cookie
	csrf   string
}

// Use the production reader and dispatcher. Only the transport and the
// daemon's other ports are in memory. The admin session uses a temporary DB.
func newDraftRig(t *testing.T) *draftRig {
	t.Helper()
	f := newFixture(t)
	store, err := sqlitedrafts.Open(t.Context(), filepath.Join(t.TempDir(), "drafts.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ad := memory.New(nil)
	ad.Grant(domain.MustJID(draftTo), domain.ActionSend)
	sender := &draftSender{Adapter: ad}
	root := t.TempDir()
	d := app.NewDispatcher(app.DispatcherConfig{
		Sender: sender, Events: ad, Contacts: ad, Groups: ad, Session: ad, Allowlist: ad, Audit: ad, History: ad, Pairer: ad,
		Drafts: store, Profile: "default", RemotePathRoot: root, Logger: f.s.cfg.Log, SessionCreated: time.Now().Add(-30 * 24 * time.Hour),
	})
	t.Cleanup(func() { _ = d.Close() })
	f.s.cfg.Drafts, f.s.cfg.RPC = store, d
	cookie, csrf := f.login(t, f.issue(t, "ops", sqlitetokens.ScopeAdmin, 0).Raw)
	return &draftRig{fixture: f, store: store, sender: sender, root: root, cookie: cookie, csrf: csrf}
}

func (f *draftRig) put(t *testing.T, id, path string) domain.Draft {
	t.Helper()
	kind := domain.DraftKindSend
	p := app.DraftPayload{To: draftTo, Body: draftBody}
	if path != "" {
		kind = domain.DraftKindSendMedia
		p.Body, p.Path, p.Caption = "", path, draftBody
	}
	raw, _ := json.Marshal(p)
	d, err := domain.NewDraft(id, "default", kind, string(raw), domain.MustJID(draftTo), time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.Put(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	return d
}

func (f *draftRig) get(path string) *httptest.ResponseRecorder {
	return f.do(req{path: path, cookies: []*http.Cookie{f.cookie}})
}

func (f *draftRig) post(step, id, proof string) *httptest.ResponseRecorder {
	return f.do(req{
		method: http.MethodPost, path: draftURL + "/" + step, cookies: []*http.Cookie{f.cookie},
		form: url.Values{"id": {id}, "csrf": {f.csrf}, "proof": {proof}},
	})
}

func draftKey(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	m := regexp.MustCompile(`name="proof" value="([a-f0-9]+)"`).FindStringSubmatch(rec.Body.String())
	if rec.Code != http.StatusOK || m == nil {
		t.Fatalf("missing action on %d page: %s", rec.Code, rec.Body)
	}
	return m[1]
}

func (f *draftRig) confirm(t *testing.T, id string) string {
	t.Helper()
	review := draftKey(t, f.get(draftURL+"?id="+id))
	return draftKey(t, f.post("confirm", id, review))
}

func TestAdminDraftApproval(t *testing.T) {
	f := newDraftRig(t)
	f.put(t, "one", "")
	if !strings.Contains(f.get("/admin").Body.String(), draftURL) {
		t.Fatal("missing home link")
	}
	index := f.get(draftURL).Body.String()
	if !strings.Contains(index, "?id=one") || strings.Contains(index, draftTo) || strings.Contains(index, "synthetic") {
		t.Fatal("missing review link or unmasked content on index")
	}
	view := f.get(draftURL + "?id=one")
	key := draftKey(t, view)
	if strings.Contains(view.Body.String(), draftURL+"/approve") || f.post("approve", "one", key).Code != http.StatusConflict {
		t.Fatal("review bypassed confirmation")
	}
	confirm := f.post("confirm", "one", key)
	for _, rec := range []*httptest.ResponseRecorder{view, confirm} {
		body := rec.Body.String()
		if !strings.Contains(body, draftTo) || !strings.Contains(body, html.EscapeString(draftBody)) || strings.Contains(body, "<script>") ||
			!strings.Contains(body, "width=device-width") || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unsafe or incomplete preview: %s", body)
		}
	}
	if !strings.Contains(confirm.Body.String(), "real WhatsApp message") || len(f.sender.Sent()) != 0 || len(f.audit.decisions(domain.AuditDraftApprove)) != 0 {
		t.Fatal("confirmation must warn and have no side effects")
	}
	proof := draftKey(t, confirm)
	rec := f.post("approve", "one", proof)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "WhatsApp accepted") || !strings.Contains(rec.Body.String(), "mem-msg-1") {
		t.Fatalf("approval = %d %s", rec.Code, rec.Body)
	}
	if again := f.post("approve", "one", proof); again.Code != http.StatusConflict || strings.Contains(again.Body.String(), "<form") {
		t.Fatal("repeat approval not refused")
	}
	got := f.sender.Sent()
	if len(got) != 1 {
		t.Fatalf("sent %d times", len(got))
	}
	msg, ok := got[0].(domain.TextMessage)
	if !ok || msg.Body != draftBody || msg.Recipient.String() != draftTo {
		t.Fatal("the approved content differs from what was sent")
	}
	d, err := f.store.Get(t.Context(), "default", "one")
	if err != nil || d.DecidedBy != domain.DraftDeciderAdmin || d.Result.Outcome != domain.DraftOutcomeAccepted {
		t.Fatalf("receipt: %s/%s %v", d.DecidedBy, d.Result.Outcome, err)
	}
	if got := f.audit.decisions(domain.AuditDraftApprove); !slices.Equal(got, []string{"intent", "accepted"}) {
		t.Fatalf("admin audit = %v", got)
	}
	if !strings.Contains(f.get(draftURL).Body.String(), "WhatsApp accepted") {
		t.Fatal("missing recent outcome")
	}
}

func TestAdminDraftMedia(t *testing.T) {
	f := newDraftRig(t)
	name := "test-<sample>&.txt"
	path := filepath.Join(f.root, name)
	if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.put(t, "media", path)
	view := f.get(draftURL + "?id=media")
	confirm := f.post("confirm", "media", draftKey(t, view))
	for _, rec := range []*httptest.ResponseRecorder{view, confirm} {
		body := rec.Body.String()
		if !strings.Contains(body, html.EscapeString(name)) || !strings.Contains(body, html.EscapeString(draftBody)) || strings.Contains(body, f.root) {
			t.Fatalf("media preview: %s", body)
		}
	}
	rec := f.post("approve", "media", draftKey(t, confirm))
	got := f.sender.Sent()
	if rec.Code != http.StatusOK || len(got) != 1 {
		t.Fatalf("media dispatch: %d %s", rec.Code, rec.Body)
	}
	m, ok := got[0].(domain.MediaMessage)
	if !ok || m.Caption != draftBody || filepath.Base(m.Path) != name || m.Recipient.String() != draftTo {
		t.Fatal("media changed")
	}
	f.put(t, "outside", filepath.Join(t.TempDir(), "private-name"))
	out := f.post("approve", "outside", f.confirm(t, "outside"))
	if out.Code != http.StatusConflict || len(f.sender.Sent()) != 1 || strings.Contains(f.logs.String(), "private-name") {
		t.Fatal("media confinement or log privacy changed")
	}
}

func TestAdminDraftSessionAndAudit(t *testing.T) {
	f := newDraftRig(t)
	f.put(t, "one", "")
	if f.do(req{path: draftURL}).Code != http.StatusSeeOther || f.do(req{path: draftURL + "?id=one"}).Code != http.StatusSeeOther {
		t.Fatal("public draft page")
	}
	key := draftKey(t, f.get(draftURL+"?id=one"))
	proof := f.confirm(t, "one")
	for _, step := range []string{"confirm", "approve", "reject"} {
		r := req{method: http.MethodPost, path: draftURL + "/" + step, form: url.Values{"id": {"one"}, "csrf": {f.csrf}, "proof": {key}}}
		if step == "approve" {
			r.form.Set("proof", proof)
		}
		if f.do(r).Code != http.StatusForbidden || f.get(r.path).Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s missing session or GET guard", step)
		}
		r.cookies = []*http.Cookie{f.cookie}
		r.hdr = map[string]string{"Origin": "https://example.invalid"}
		if f.do(r).Code != http.StatusForbidden {
			t.Fatalf("%s accepted wrong origin", step)
		}
		r.hdr = nil
		r.form.Del("csrf")
		if f.do(r).Code != http.StatusForbidden {
			t.Fatalf("%s missing CSRF guard", step)
		}
	}
	f.audit.setFail(true)
	if f.post("approve", "one", proof).Code != http.StatusServiceUnavailable || f.post("reject", "one", key).Code != http.StatusServiceUnavailable {
		t.Fatal("intent failure did not block mutation")
	}
	f.audit.setFail(false)
	rec := f.post("reject", "one", key)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Rejected") || len(f.sender.Sent()) != 0 {
		t.Fatalf("reject = %d %s", rec.Code, rec.Body)
	}
	if got := f.audit.decisions(domain.AuditDraftReject); !slices.Equal(got, []string{"intent", "rejected"}) {
		t.Fatalf("reject audit = %v", got)
	}
	if after := f.post("approve", "one", proof); after.Code != http.StatusConflict || !strings.Contains(after.Body.String(), "Rejected") {
		t.Fatal("stale confirmation after rejection")
	}
}

func TestAdminDraftStaleConfirmation(t *testing.T) {
	f := newDraftRig(t)
	d := f.put(t, "one", "")
	f.put(t, "two", "")
	proof := f.confirm(t, "one")
	if f.post("approve", "two", proof).Code != http.StatusConflict {
		t.Fatal("confirmation reused with another recipient or draft")
	}
	d.PayloadJSON = strings.Replace(d.PayloadJSON, "synthetic", "replacement", 1)
	if err := f.store.Put(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	if f.post("approve", "one", proof).Code != http.StatusConflict {
		t.Fatal("changed message accepted")
	}
	proof = f.confirm(t, "one")
	d.ExpiresAt = time.Now().Unix()
	d.CreatedAt = d.ExpiresAt - domain.DraftExpiryWindow
	if err := f.store.Put(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	if rec := f.post("approve", "one", proof); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Expired") || strings.Contains(rec.Body.String(), "<form") {
		t.Fatal("unswept expired draft actionable")
	}
	if len(f.sender.Sent()) != 0 || len(f.audit.decisions(domain.AuditDraftApprove)) != 0 {
		t.Fatal("stale confirmation reached dispatcher")
	}
}

func TestAdminDraftInvalidPreview(t *testing.T) {
	f := newDraftRig(t)
	d := f.put(t, "one", "")
	d.PayloadJSON = strings.Replace(d.PayloadJSON, draftTo, groupJID, 1)
	if err := f.store.Put(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	view := f.get(draftURL + "?id=one")
	if strings.Contains(view.Body.String(), "/confirm") || strings.Contains(view.Body.String(), "synthetic") {
		t.Fatal("offered a misleading preview")
	}
	key := draftKey(t, view) // The reject form must not unlock approval.
	if f.post("confirm", "one", key).Code != http.StatusConflict || f.post("reject", "one", key).Code != http.StatusOK {
		t.Fatal("an invalid draft must only allow rejection")
	}
}

func TestAdminDraftUnsettledDecision(t *testing.T) {
	// The executor can return a job envelope with no error before a claim.
	d := domain.Draft{State: domain.DraftPendingReview, ExpiresAt: time.Now().Add(time.Minute).Unix()}
	for _, err := range []error{nil, context.DeadlineExceeded, context.Canceled, domain.ErrSendUncertain} {
		decision, msg, status := draftDecision("approve", d, nil, err)
		if decision != "uncertain" || msg != draftUncertain || status != http.StatusAccepted {
			t.Fatalf("unsettled approval (%v): %s %q %d", err, decision, msg, status)
		}
	}
}

func TestAdminDraftApprovedWithoutOutcome(t *testing.T) {
	d := domain.Draft{State: domain.DraftApproved}
	if got := draftStatus(d.State, d.Result.Outcome); got != draftUncertain {
		t.Errorf("approved without outcome: status %q, want %q", got, draftUncertain)
	}
	decision, msg, status := draftDecision("approve", d, nil, nil)
	if decision != "uncertain" || msg != draftUncertain || status != http.StatusAccepted {
		t.Fatalf("approved without outcome: %q %q %d", decision, msg, status)
	}
}

func TestAdminDraftUncertain(t *testing.T) {
	f := newDraftRig(t)
	f.put(t, "one", "")
	f.sender.err = domain.NewSendUncertain("U-1", errors.New(draftBody))
	proof := f.confirm(t, "one")
	for _, rec := range []*httptest.ResponseRecorder{
		f.post("approve", "one", proof), f.get(draftURL), f.get(draftURL + "?id=one"), f.post("approve", "one", proof),
	} {
		body := rec.Body.String()
		if !strings.Contains(body, "check the chat, do not send again") || strings.Contains(body, "<form") || strings.Contains(body, "Retry") {
			t.Fatalf("unsafe uncertain result: %s", body)
		}
	}
	if got := f.audit.decisions(domain.AuditDraftApprove); !slices.Equal(got, []string{"intent", "uncertain"}) {
		t.Fatalf("audit = %v", got)
	}
	if strings.Contains(f.logs.String()+fmt.Sprint(f.audit.events, f.sender.AuditEntries()), "synthetic") {
		t.Fatal("content leaked into log or audit")
	}
}

func TestAdminDraftOutcomeAuditFailure(t *testing.T) {
	f := newDraftRig(t)
	f.put(t, "one", "")
	f.s.cfg.Audit = &failAfter{inner: f.audit, ok: 1}
	rec := f.post("approve", "one", f.confirm(t, "one"))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "audit_incomplete") || !strings.Contains(rec.Body.String(), "accepted") ||
		!strings.Contains(f.get("/admin").Body.String(), "audit_incomplete") || len(f.sender.Sent()) != 1 {
		t.Fatalf("lost outcome or audit failure: %d %s", rec.Code, rec.Body)
	}
}
