package whatsmeow

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yolo-labz/wa/v2/internal/domain"
)

// HS1: local-only read returns newest-first, capped at limit.
func TestHistory_HS1_LocalOnly(t *testing.T) {
	fc := newFakeClient()
	a := newTestAdapter(t, fc)
	t.Cleanup(func() { _ = a.Close() })

	chat := domain.MustJID("15551234567@s.whatsapp.net")
	a.AppendHistory(chat, domain.TextMessage{Recipient: chat, Body: "one"})
	a.AppendHistory(chat, domain.TextMessage{Recipient: chat, Body: "two"})
	a.AppendHistory(chat, domain.TextMessage{Recipient: chat, Body: "three"})

	got, err := a.LoadMore(context.Background(), chat, "", 2)
	if err != nil {
		t.Fatalf("LoadMore: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 msgs; got %d", len(got))
	}
	// Newest first.
	if tm, ok := got[0].(domain.TextMessage); !ok || tm.Body != "three" {
		t.Errorf("want newest=three; got %v", got[0])
	}
}

// HS3: empty history returns empty slice and nil error (NOT a typed error).
func TestHistory_HS3_EmptyIsNotError(t *testing.T) {
	fc := newFakeClient()
	a := newTestAdapter(t, fc)
	t.Cleanup(func() { _ = a.Close() })

	chat := domain.MustJID("15551234567@s.whatsapp.net")
	got, err := a.LoadMore(context.Background(), chat, "", 10)
	if err != nil {
		t.Fatalf("want nil error for empty; got %v", err)
	}
	if len(got) != 0 {
		t.Errorf("want empty; got %d", len(got))
	}
}

// HS5: invalid limit returns a typed error.
func TestHistory_HS5_InvalidLimit(t *testing.T) {
	fc := newFakeClient()
	a := newTestAdapter(t, fc)
	t.Cleanup(func() { _ = a.Close() })

	chat := domain.MustJID("15551234567@s.whatsapp.net")
	if _, err := a.LoadMore(context.Background(), chat, "", 0); err == nil {
		t.Error("want error for limit=0; got nil")
	}
	if _, err := a.LoadMore(context.Background(), chat, "", -1); err == nil {
		t.Error("want error for limit=-1; got nil")
	}
}

// HS5: zero chat JID returns a typed error.
func TestHistory_HS5_ZeroChat(t *testing.T) {
	fc := newFakeClient()
	a := newTestAdapter(t, fc)
	t.Cleanup(func() { _ = a.Close() })

	_, err := a.LoadMore(context.Background(), domain.JID{}, "", 10)
	if !errors.Is(err, domain.ErrInvalidJID) {
		t.Errorf("want ErrInvalidJID; got %v", err)
	}
}

// HS4: context cancellation is honoured.
func TestHistory_HS4_CtxCancel(t *testing.T) {
	fc := newFakeClient()
	a := newTestAdapter(t, fc)
	t.Cleanup(func() { _ = a.Close() })

	chat := domain.MustJID("15551234567@s.whatsapp.net")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := a.LoadMore(ctx, chat, "", 10)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("want context.Canceled; got %v", err)
	}
}

func TestHistory_HS6_TimeoutReturnsLocalAndClearsRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fc := newFakeClient()
		fc.ConnectedFlag = true
		a := newTestAdapter(t, fc)
		t.Cleanup(func() { _ = a.Close() })
		chat := domain.MustJID("15551234567@s.whatsapp.net")
		a.AppendHistory(chat, domain.TextMessage{Recipient: chat, Body: "local"})

		start := time.Now()
		got, err := a.LoadMore(t.Context(), chat, "", 10)
		if err != nil || len(got) != 1 || got[0].Content().Text != "local" {
			t.Fatalf("after timeout: got %d messages, err=%v; want local message", len(got), err)
		}
		if elapsed := time.Since(start); elapsed != historyRequestTimeout {
			t.Fatalf("elapsed = %v, want %v", elapsed, historyRequestTimeout)
		}
		if a.resolveHistoryReq(nil) {
			t.Fatal("timed-out request accepted a late reply")
		}
	})
}

// Never-leak invariant: every terminal path deletes the historyReqs
// entry. Exercise by running LoadMore with the fake disconnected so
// the remote path short-circuits, then checking the sync.Map is empty.
func TestHistory_NeverLeak_NoRemotePath(t *testing.T) {
	fc := newFakeClient()
	fc.ConnectedFlag = false
	a := newTestAdapter(t, fc)
	t.Cleanup(func() { _ = a.Close() })

	chat := domain.MustJID("15551234567@s.whatsapp.net")
	_, _ = a.LoadMore(context.Background(), chat, "", 5)

	// No pending requests should have been registered because the
	// remote branch short-circuits on !IsConnected.
	count := 0
	a.historyReqs.Range(func(_, _ any) bool {
		count++
		return true
	})
	if count != 0 {
		t.Errorf("want 0 pending history reqs; got %d", count)
	}
}

// Basic sanity: LoadMore with a tight ctx deadline returns promptly.
func TestHistory_PromptReturnOnDeadline(t *testing.T) {
	fc := newFakeClient()
	a := newTestAdapter(t, fc)
	t.Cleanup(func() { _ = a.Close() })

	chat := domain.MustJID("15551234567@s.whatsapp.net")
	a.AppendHistory(chat, domain.TextMessage{Recipient: chat, Body: "x"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	got, err := a.LoadMore(ctx, chat, "", 10)
	if err != nil {
		t.Fatalf("LoadMore: %v", err)
	}
	if len(got) != 1 {
		t.Errorf("want 1 msg; got %d", len(got))
	}
}
