package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/yolo-labz/wa/v2/internal/domain"
	"github.com/yolo-labz/wa/v2/internal/observability"
)

type fakeOnWA struct {
	on bool
	// canonical is the JID the server routes the queried number under.
	// Zero means "the server offered none", the pre-#354 shape.
	canonical domain.JID
	err       error
	calls     []string
}

func (f *fakeOnWA) IsOnWhatsApp(_ context.Context, phone string) (domain.JID, bool, error) {
	f.calls = append(f.calls, phone)
	return f.canonical, f.on, f.err
}

func TestEnsureOnWhatsAppWarnsWithoutPhone(t *testing.T) {
	t.Parallel()
	phone := domain.MustJID("5511999999999@s.whatsapp.net")
	var logs bytes.Buffer
	checker := &fakeOnWA{err: fmt.Errorf("usync for %s: %w", phone, context.DeadlineExceeded)}
	d := &Dispatcher{onWhatsApp: checker, log: slog.New(slog.NewJSONHandler(&logs, nil))}
	if err := d.ensureOnWhatsApp(t.Context(), phone); err != nil {
		t.Fatalf("lookup failure blocked send: %v", err)
	}
	if strings.Contains(logs.String(), phone.User()) {
		t.Fatal("lookup warning exposed the phone number")
	}
	var event map[string]any
	if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
		t.Fatalf("want one structured warning: %v", err)
	}
	if event["level"] != "WARN" || event["cause"] != "deadline_exceeded" || event["jid_hash"] != observability.HashJID(phone.String()) {
		t.Errorf("unexpected lookup warning: %v", event)
	}
	logs.Reset()
	checker.err = nil
	if err := d.ensureOnWhatsApp(t.Context(), phone); !errors.Is(err, ErrNotOnWhatsApp) || logs.Len() != 0 {
		t.Error("a confirmed non-account should be refused without a lookup warning")
	}
}

// TestEnsureOnWhatsApp pins the pre-send deliverability gate (ErrNotOnWhatsApp):
//   - phone-JID with no WhatsApp account → blocked (the frete-class fix);
//   - phone-JID with an account → allowed;
//   - @lid recipient → skipped (already reachable, never queried);
//   - check error → fail-open (a transient failure must not block a send);
//   - nil checker → skipped (pre-gate behaviour preserved).
func TestEnsureOnWhatsApp(t *testing.T) {
	t.Parallel()
	phone := domain.MustJID("5581915555394@s.whatsapp.net")
	lid := domain.MustJID("146505646268660@lid")

	cases := []struct {
		name     string
		checker  OnWhatsAppChecker
		jid      domain.JID
		want     error
		wantCall bool
	}{
		{"nil checker skips", nil, phone, nil, false},
		{"phone not on WhatsApp blocks", &fakeOnWA{on: false}, phone, ErrNotOnWhatsApp, true},
		{"phone on WhatsApp allowed", &fakeOnWA{on: true}, phone, nil, true},
		{"lid recipient skipped", &fakeOnWA{on: false}, lid, nil, false},
		{"check error fails open", &fakeOnWA{err: errors.New("rate limited")}, phone, nil, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			d := &Dispatcher{onWhatsApp: c.checker}
			got := d.ensureOnWhatsApp(context.Background(), c.jid)
			if !errors.Is(got, c.want) {
				t.Fatalf("ensureOnWhatsApp = %v, want %v", got, c.want)
			}
			if f, ok := c.checker.(*fakeOnWA); ok {
				if called := len(f.calls) > 0; called != c.wantCall {
					t.Errorf("checker called = %v, want %v", called, c.wantCall)
				}
				if c.wantCall && len(f.calls) == 1 && f.calls[0] != phone.User() {
					t.Errorf("queried %q, want %q (digits only, no @server)", f.calls[0], phone.User())
				}
			}
		})
	}
}
