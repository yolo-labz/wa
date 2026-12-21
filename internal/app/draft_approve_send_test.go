package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/yolo-labz/wa/v2/internal/adapters/secondary/memory"
	"github.com/yolo-labz/wa/v2/internal/adapters/secondary/sqlitedrafts"
	"github.com/yolo-labz/wa/v2/internal/app"
	"github.com/yolo-labz/wa/v2/internal/domain"
)

// scriptedSender is the fake transport: it records every message that
// reaches it and answers with send, or accepts when send is nil.
type scriptedSender struct {
	*memory.Adapter
	mu   sync.Mutex
	got  []domain.Message
	send func(context.Context) (domain.MessageID, error)
}

func (s *scriptedSender) Send(ctx context.Context, m domain.Message) (domain.MessageID, error) {
	s.mu.Lock()
	s.got = append(s.got, m)
	s.mu.Unlock()
	if s.send != nil {
		return s.send(ctx)
	}
	return "WAID-1", nil
}

func (s *scriptedSender) sent() []domain.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]domain.Message(nil), s.got...)
}

// approveRig is a dispatcher over a real drafts.db and the fake transport.
type approveRig struct {
	d       *app.Dispatcher
	store   app.DraftStore
	sender  *scriptedSender
	adapter *memory.Adapter
}

func newApproveRig(t *testing.T, tweak func(*app.DispatcherConfig)) *approveRig {
	t.Helper()
	store, err := sqlitedrafts.Open(context.Background(), filepath.Join(t.TempDir(), "drafts.db"))
	if err != nil {
		t.Fatalf("open drafts: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return newApproveRigOn(t, store, tweak)
}

func newApproveRigOn(t *testing.T, store app.DraftStore, tweak func(*app.DispatcherConfig)) *approveRig {
	t.Helper()
	adapter := memory.New(nil)
	adapter.Grant(domain.MustJID(testJIDStr), domain.ActionSend)
	sender := &scriptedSender{Adapter: adapter}
	cfg := app.DispatcherConfig{
		Sender: sender, Events: adapter, Contacts: adapter, Groups: adapter, Session: adapter,
		Allowlist: adapter, Audit: adapter, History: adapter, Pairer: adapter, Drafts: store,
		Profile: "default", SessionCreated: time.Now().Add(-30 * 24 * time.Hour),
	}
	if tweak != nil {
		tweak(&cfg)
	}
	d := app.NewDispatcher(cfg)
	t.Cleanup(func() { _ = d.Close() })
	return &approveRig{d: d, store: cfg.Drafts, sender: sender, adapter: adapter}
}

type approvedDraft struct {
	State, Outcome, MessageID, OutcomeDetail string
	AcceptedAt                               int64
}

func (r *approveRig) call(ctx context.Context, method, params string) (approvedDraft, error) {
	raw, err := r.d.Handle(ctx, method, json.RawMessage(params))
	var out struct{ Draft approvedDraft }
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	return out.Draft, err
}

func (r *approveRig) approve(id string) (approvedDraft, error) {
	return r.call(context.Background(), "draft.approve", `{"id":"`+id+`"}`)
}

// put files a pending text draft created at the given time.
func (r *approveRig) put(t *testing.T, id string, kind domain.DraftKind, payload string, created time.Time) {
	t.Helper()
	d, err := domain.NewDraft(id, "default", kind, payload, domain.MustJID(testJIDStr), created.Unix())
	if err != nil {
		t.Fatalf("NewDraft: %v", err)
	}
	if err := r.store.Put(context.Background(), d); err != nil {
		t.Fatalf("Put: %v", err)
	}
}

func (r *approveRig) putText(t *testing.T, id string) {
	t.Helper()
	r.put(t, id, domain.DraftKindSend, `{"to":"`+testJIDStr+`","body":"reviewed text"}`, time.Now())
}

func (r *approveRig) stored(t *testing.T, id string) domain.Draft {
	t.Helper()
	d, err := r.store.Get(context.Background(), "default", id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return d
}

// draft.create → draft.approve sends exactly the reviewed text once, returns
// the receipt, and stores the same receipt.
func TestDraftApprove_SendsOnceWithReceipt(t *testing.T) {
	r := newApproveRig(t, nil)
	raw, err := r.d.Handle(context.Background(), "draft.create", json.RawMessage(`{"to":"`+testJIDStr+`","body":"reviewed text","origin":"mcp"}`))
	if err != nil {
		t.Fatalf("draft.create: %v", err)
	}
	var made struct{ Draft struct{ ID string } }
	_ = json.Unmarshal(raw, &made)
	if n := len(r.sender.sent()); n != 0 {
		t.Fatalf("draft.create sent %d messages", n)
	}

	got, err := r.approve(made.Draft.ID)
	if err != nil {
		t.Fatalf("draft.approve: %v", err)
	}
	if got.State != "approved" || got.Outcome != "accepted" || got.MessageID != "WAID-1" || got.AcceptedAt == 0 {
		t.Errorf("result = %+v, want approved/accepted with id and time", got)
	}
	if again, err := r.call(context.Background(), "draft.get", `{"id":"`+made.Draft.ID+`"}`); err != nil || again != got {
		t.Errorf("draft.get = %+v %v, want the same receipt %+v", again, err, got)
	}
	sent := r.sender.sent()
	if len(sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(sent))
	}
	if m, ok := sent[0].(domain.TextMessage); !ok || m.Body != "reviewed text" || m.Recipient.String() != testJIDStr {
		t.Errorf("sent %#v", sent[0])
	}

	// A second approve is refused as a draft-state error and sends nothing.
	_, err = r.approve(made.Draft.ID)
	if !errors.Is(err, domain.ErrDraftState) {
		t.Errorf("second approve: %v, want ErrDraftState", err)
	}
	if code, _, _ := app.RPCWire(err); code != -32109 {
		t.Errorf("second approve code %d, want -32109", code)
	}
	if n := len(r.sender.sent()); n != 1 {
		t.Errorf("%d sends after the second approve, want 1", n)
	}
}

func TestDraftApprove_ConcurrentSendsOnce(t *testing.T) {
	r := newApproveRig(t, nil)
	r.putText(t, "race")
	var wg sync.WaitGroup
	var mu sync.Mutex
	accepted := 0
	for range 2 { // two: the per-second bucket holds two tokens, so both can pass the gate
		wg.Go(func() {
			if got, err := r.approve("race"); err == nil && got.Outcome == "accepted" {
				mu.Lock()
				accepted++
				mu.Unlock()
			} else if !errors.Is(err, domain.ErrDraftState) {
				t.Errorf("loser: %+v %v, want ErrDraftState", got, err)
			}
		})
	}
	wg.Wait()
	if n := len(r.sender.sent()); accepted != 1 || n != 1 {
		t.Fatalf("%d accepted, %d sent, want 1 and 1", accepted, n)
	}
}

// The loser of the race passed every gate before the winner claimed: the
// claim itself, not the early state check, has to stop it.
func TestDraftApprove_LostClaimSendsNothing(t *testing.T) {
	r := newApproveRig(t, func(c *app.DispatcherConfig) { c.Drafts = &rejectBeforeClaim{c.Drafts} })
	r.putText(t, "lost")
	if _, err := r.approve("lost"); !errors.Is(err, domain.ErrDraftState) {
		t.Errorf("err = %v, want ErrDraftState", err)
	}
	if n := len(r.sender.sent()); n != 0 {
		t.Errorf("sent %d messages for a rejected draft", n)
	}
	if got := r.stored(t, "lost"); got.State != domain.DraftRejected || got.Result.Outcome != "" {
		t.Errorf("stored %s %+v, want rejected untouched", got.State, got.Result)
	}
}

type rejectBeforeClaim struct{ app.DraftStore }

func (s *rejectBeforeClaim) Approve(ctx context.Context, profile, id string, at time.Time, by domain.DraftDecider) (domain.Draft, error) {
	if _, err := s.Reject(ctx, profile, id, at, by, "changed my mind"); err != nil {
		return domain.Draft{}, err
	}
	return s.DraftStore.Approve(ctx, profile, id, at, by)
}

type blockAll struct{ app.Blocker }

func (blockAll) ListBlocked(context.Context) ([]domain.JID, error) {
	return []domain.JID{domain.MustJID(testJIDStr)}, nil
}

// Every policy gate runs before the claim: the caller gets the error "send"
// gives, the refusal is audited, nothing is sent, the draft stays pending.
func TestDraftApprove_RefusalKeepsDraftPending(t *testing.T) {
	for name, tt := range map[string]struct {
		tweak    func(*app.DispatcherConfig)
		before   func(*testing.T, *approveRig)
		want     error
		decision string
	}{
		"allowlist": {func(c *app.DispatcherConfig) { c.Allowlist = memory.New(nil) }, nil, app.ErrNotAllowlisted, "denied:allowlist"},
		"rate": {nil, func(t *testing.T, r *approveRig) {
			for range 2 {
				if _, err := r.d.Handle(context.Background(), "send", json.RawMessage(`{"to":"`+testJIDStr+`","body":"x"}`)); err != nil {
					t.Fatalf("fill the bucket: %v", err)
				}
			}
		}, app.ErrRateLimited, "denied:rate"},
		"warmup": {func(c *app.DispatcherConfig) { c.SessionCreated = time.Now() }, func(_ *testing.T, r *approveRig) {
			for range 3 {
				_, _ = r.d.Handle(context.Background(), "send", json.RawMessage(`{"to":"`+testJIDStr+`","body":"x"}`))
			}
		}, app.ErrWarmupActive, "denied:warmup"},
		"blocked":         {func(c *app.DispatcherConfig) { c.Blocker = blockAll{} }, nil, domain.ErrBlocked, "denied:blocked"},
		"not on whatsapp": {func(c *app.DispatcherConfig) { c.OnWhatsApp = notOnWhatsApp{} }, nil, app.ErrNotOnWhatsApp, "denied:not-on-whatsapp"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newApproveRig(t, tt.tweak)
			r.putText(t, "refused")
			if tt.before != nil {
				tt.before(t, r)
			}
			sends := len(r.sender.sent())
			_, err := r.approve("refused")
			if !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
			if n := len(r.sender.sent()); n != sends {
				t.Errorf("a refused approve sent %d messages", n-sends)
			}
			if got := r.stored(t, "refused"); got.State != domain.DraftPendingReview || got.Result != (domain.DraftResult{}) {
				t.Errorf("stored %s %+v, want pending_review untouched", got.State, got.Result)
			}
			log := r.adapter.AuditEntries()
			if len(log) == 0 || log[len(log)-1].Decision != tt.decision {
				t.Errorf("audit = %+v, want last decision %s", log, tt.decision)
			}
		})
	}
}

// Expired (swept or not), rejected, and rows approved before outcomes existed
// never send.
func TestDraftApprove_UndecidableNeverSends(t *testing.T) {
	ctx := context.Background()
	old := time.Now().Add(-time.Duration(domain.DraftExpiryWindow+1) * time.Second)
	text := `{"to":"` + testJIDStr + `","body":"x"}`
	for name, setup := range map[string]func(*testing.T, *approveRig){
		"expired, not swept": func(t *testing.T, r *approveRig) { r.put(t, "d", domain.DraftKindSend, text, old) },
		"expired, swept": func(t *testing.T, r *approveRig) {
			r.put(t, "d", domain.DraftKindSend, text, old)
			if n, err := r.store.ExpireDue(ctx, "default", time.Now()); n != 1 || err != nil {
				t.Fatalf("sweep: %d %v", n, err)
			}
		},
		"rejected": func(t *testing.T, r *approveRig) {
			r.putText(t, "d")
			if _, err := r.call(ctx, "draft.reject", `{"id":"d"}`); err != nil {
				t.Fatalf("reject: %v", err)
			}
		},
		"approved before outcomes": func(t *testing.T, r *approveRig) {
			r.putText(t, "d")
			d := r.stored(t, "d")
			d.State, d.DecidedAt, d.DecidedBy = domain.DraftApproved, d.CreatedAt, domain.DraftDeciderCLI
			if err := r.store.Put(ctx, d); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newApproveRig(t, nil)
			setup(t, r)
			before := r.stored(t, "d")
			if _, err := r.approve("d"); !errors.Is(err, domain.ErrDraftState) {
				t.Errorf("err = %v, want ErrDraftState", err)
			}
			if n := len(r.sender.sent()); n != 0 {
				t.Errorf("sent %d messages", n)
			}
			if after := r.stored(t, "d"); after != before {
				t.Errorf("row changed: %+v → %+v", before, after)
			}
		})
	}
}

// A send error comes back typed, the outcome is stored even when the
// caller's context is gone, and a repeat never reaches the transport.
func TestDraftApprove_SendErrorsAreSettledNeverRetried(t *testing.T) {
	for name, tt := range map[string]struct {
		sendErr error
		cancel  bool
		outcome domain.DraftOutcome
		id      domain.MessageID
	}{
		"ack never came":         {domain.NewSendUncertain("WAID-U", errors.New("ack timeout")), false, domain.DraftOutcomeUncertain, "WAID-U"},
		"caller gone mid-send":   {context.Canceled, true, domain.DraftOutcomeUncertain, ""},
		"deadline mid-send":      {context.DeadlineExceeded, false, domain.DraftOutcomeUncertain, ""},
		"definite, before write": {domain.ErrDisconnected, false, domain.DraftOutcomeFailed, ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := newApproveRig(t, nil)
			r.putText(t, "e")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r.sender.send = func(context.Context) (domain.MessageID, error) {
				if tt.cancel {
					cancel()
				}
				return "", tt.sendErr
			}
			if _, err := r.call(ctx, "draft.approve", `{"id":"e"}`); !errors.Is(err, tt.sendErr) {
				t.Errorf("err = %v, want %v", err, tt.sendErr)
			}
			got := r.stored(t, "e")
			if got.State != domain.DraftApproved || got.Result.Outcome != tt.outcome || got.Result.MessageID != tt.id ||
				got.Result.Detail == "" || got.Result.Detail == domain.DraftUnsettledDetail || got.Result.AcceptedAt != 0 {
				t.Errorf("stored %s %+v, want approved/%s id %q with the cause", got.State, got.Result, tt.outcome, tt.id)
			}
			if _, err := r.approve("e"); !errors.Is(err, domain.ErrDraftState) {
				t.Errorf("repeat: %v, want ErrDraftState", err)
			}
			if n := len(r.sender.sent()); n != 1 {
				t.Errorf("%d transport calls, want 1", n)
			}
		})
	}
}

// settleLost is a daemon that dies (or a disk that fills) after the send and
// before the outcome is stored.
type settleLost struct{ app.DraftStore }

func (s settleLost) Put(ctx context.Context, d domain.Draft) error {
	if d.State == domain.DraftApproved {
		return errors.New("disk full")
	}
	return s.DraftStore.Put(ctx, d)
}

func TestDraftApprove_CrashBeforeSettleReadsUncertainAndNeverResends(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drafts.db")
	first, err := sqlitedrafts.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	r := newApproveRigOn(t, settleLost{first}, nil)
	r.putText(t, "c")
	// The live caller still learns what the transport said.
	if got, err := r.approve("c"); err != nil || got.Outcome != "accepted" || got.MessageID != "WAID-1" {
		t.Errorf("approve = %+v %v, want the observed receipt", got, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	second, err := sqlitedrafts.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })
	r2 := newApproveRigOn(t, second, nil)
	got, err := r2.call(context.Background(), "draft.get", `{"id":"c"}`)
	if err != nil || got.State != "approved" || got.Outcome != "uncertain" || got.OutcomeDetail != domain.DraftUnsettledDetail {
		t.Errorf("after restart: %+v %v, want approved/uncertain", got, err)
	}
	if n, err := app.NewDraftSweeper(second, "default").Sweep(context.Background()); n != 0 || err != nil {
		t.Errorf("sweep touched %d rows, %v", n, err)
	}
	if _, err := r2.approve("c"); !errors.Is(err, domain.ErrDraftState) {
		t.Errorf("approve after restart: %v, want ErrDraftState", err)
	}
	if n := len(r2.sender.sent()); n != 0 {
		t.Errorf("the restarted daemon sent %d messages", n)
	}
}

func TestDraftApprove_Media(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "pic.jpg")
	if err := os.WriteFile(inside, []byte("jpg"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newApproveRig(t, func(c *app.DispatcherConfig) { c.RemotePathRoot = root })
	raw, err := r.d.Handle(context.Background(), "draft.create", json.RawMessage(`{"to":"`+testJIDStr+`","path":"`+inside+`","caption":"look"}`))
	if err != nil {
		t.Fatalf("draft.create: %v", err)
	}
	var made struct{ Draft struct{ ID string } }
	_ = json.Unmarshal(raw, &made)
	if got, err := r.approve(made.Draft.ID); err != nil || got.Outcome != "accepted" {
		t.Fatalf("approve = %+v %v", got, err)
	}
	m, ok := r.sender.sent()[0].(domain.MediaMessage)
	if !ok || filepath.Base(m.Path) != "pic.jpg" || m.Caption != "look" || m.Recipient.String() != testJIDStr {
		t.Fatalf("sent %#v", r.sender.sent()[0])
	}

	// A draft naming a file outside the media root (filed on the daemon host,
	// or by a schedule) goes out for a local approver only, as with sendMedia.
	// The payload is the one a scheduled media send parks: body and caption.
	r.put(t, "local", domain.DraftKindSendMedia,
		`{"to":"`+testJIDStr+`","body":"cap","path":"/data/x.jpg","mime":"application/octet-stream","caption":"cap"}`, time.Now())
	if _, err := r.approve("local"); !errors.Is(err, app.ErrInvalidParams) {
		t.Errorf("remote approve of a host path: %v, want ErrInvalidParams", err)
	}
	if got := r.stored(t, "local"); got.State != domain.DraftPendingReview {
		t.Errorf("state %s after a refused path, want pending_review", got.State)
	}
	if got, err := r.call(app.WithLocalCaller(context.Background()), "draft.approve", `{"id":"local"}`); err != nil || got.Outcome != "accepted" {
		t.Errorf("local approve = %+v %v", got, err)
	}
	if n := len(r.sender.sent()); n != 2 {
		t.Errorf("sent %d, want 2", n)
	}
}

// A payload the send path cannot honour exactly is refused before the claim.
func TestDraftApprove_UnsendablePayloadIsRefused(t *testing.T) {
	for name, tt := range map[string]struct {
		kind    domain.DraftKind
		payload string
	}{
		"another recipient": {domain.DraftKindSend, `{"to":"5521888888888@s.whatsapp.net","body":"x"}`},
		"no recipient":      {domain.DraftKindSend, `{"body":"x"}`},
		"unknown field":     {domain.DraftKindSend, `{"to":"` + testJIDStr + `","body":"x","followCanonical":true}`},
		"empty body":        {domain.DraftKindSend, `{"to":"` + testJIDStr + `"}`},
		"no media path":     {domain.DraftKindSendMedia, `{"to":"` + testJIDStr + `","caption":"x"}`},
		"other kind":        {domain.DraftKindReact, `{"to":"` + testJIDStr + `","body":"x"}`},
	} {
		t.Run(name, func(t *testing.T) {
			r := newApproveRig(t, nil)
			r.put(t, "u", tt.kind, tt.payload, time.Now())
			if _, err := r.approve("u"); !errors.Is(err, app.ErrInvalidParams) {
				t.Errorf("err = %v, want ErrInvalidParams", err)
			}
			if n := len(r.sender.sent()); n != 0 {
				t.Errorf("sent %d messages", n)
			}
			if got := r.stored(t, "u"); got.State != domain.DraftPendingReview {
				t.Errorf("state = %s, want pending_review", got.State)
			}
		})
	}
}
