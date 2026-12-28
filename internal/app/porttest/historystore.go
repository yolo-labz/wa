package porttest

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/yolo-labz/wa/v2/internal/app"
	"github.com/yolo-labz/wa/v2/internal/domain"
)

// HistoryStoreHarness couples the HistoryStore port with the two
// test-only hooks the contract clauses need: history seeding and the
// backfill-capability probe that gates HS2/HS3.
type HistoryStoreHarness interface {
	app.HistoryStore
	// AppendHistory seeds one message into the per-chat history, in
	// insertion (ascending-timestamp) order across calls.
	AppendHistory(chat domain.JID, msg domain.Message)
	// SupportsRemoteBackfill reports whether the adapter can issue a
	// remote history backfill (HS2 is whatsmeow-only; HS3 local-only).
	SupportsRemoteBackfill() bool
}

// RevokingHistoryHarness is the optional hook HS7 needs: seed msg into
// chat's history, then revoke it through the adapter's own revoke path
// in scope (delete-for-me stamps a negative revoked_at).
type RevokingHistoryHarness interface {
	AppendRevoked(chat domain.JID, msg domain.Message, scope domain.RevokeScope)
}

// revokedText is the body every revoked-row clause seeds and then
// searches for in what the port returns.
const revokedText = "revoked-text-must-not-be-read"

// HistoryStoreFactory returns a fresh harness for one sub-test.
type HistoryStoreFactory func(t *testing.T) HistoryStoreHarness

// runHistoryStoreContract adapts the suite-wide Factory to the
// standalone runner; the clauses live in RunHistoryStoreContract.
func runHistoryStoreContract(t *testing.T, factory Factory) {
	t.Helper()
	// The full suites use in-memory fakes. With no reply, both queries
	// below the requested limit wait for the real 30 s backfill timer.
	runBackfill := func(name string, f func(*testing.T)) bool {
		return t.Run(name, func(t *testing.T) { synctest.Test(t, f) })
	}
	runHistoryClauses(t, func(t *testing.T) HistoryStoreHarness { return factory(t) }, runBackfill)
}

// RunHistoryStoreContract exercises the HS1–HS6 clauses from
// specs/003-whatsmeow-adapter/contracts/historystore.md against any
// HistoryStore implementation. Standalone runner per the registry.go
// convention (018 audit TEST-03): adapters that implement only this
// port — e.g. sqlitehistory — certify here without the full
// RunContractSuite Adapter surface.
//
// Adapters that do NOT support remote backfill (e.g. the in-memory
// adapter) return false from SupportsRemoteBackfill() and HS2 is
// skipped. HS3 remains the observable "local returns empty, no error"
// guarantee for those adapters.
func RunHistoryStoreContract(t *testing.T, factory HistoryStoreFactory) {
	t.Helper()
	// Standalone stores use real SQLite I/O, outside synctest.
	runHistoryClauses(t, factory, t.Run)
}

func runHistoryClauses(t *testing.T, factory HistoryStoreFactory, runBackfill func(string, func(*testing.T)) bool) {
	t.Helper()
	chat := domain.MustJID("5511999999999")

	runBackfill("HS1_local_happy", func(t *testing.T) {
		a := factory(t)
		// Seed 5 messages in insertion (ascending-timestamp) order.
		for i := range 5 {
			a.AppendHistory(chat, domain.TextMessage{Recipient: chat, Body: body(i)})
		}
		msgs, err := a.LoadMore(context.Background(), chat, domain.MessageID(""), 10)
		if err != nil {
			reportf(t, "HistoryStore", "LoadMore", "HS1", "nil error", err.Error())
		}
		if len(msgs) != 5 {
			reportf(t, "HistoryStore", "LoadMore", "HS1", "5 messages", itoa(len(msgs)))
		}
		// Descending order: the last-appended message must come first.
		if len(msgs) == 5 {
			first, _ := msgs[0].(domain.TextMessage)
			if first.Body != body(4) {
				reportf(t, "HistoryStore", "LoadMore", "HS1", "newest-first (body="+body(4)+")", "body="+first.Body)
			}
		}
	})

	runBackfill("HS2_remote_backfill", func(t *testing.T) {
		a := factory(t)
		if !a.SupportsRemoteBackfill() {
			t.Skip("adapter does not support remote backfill; HS2 is whatsmeow-only")
		}
		// Adapters that DO support remote backfill provide their own
		// coverage inside their package (the suite cannot drive a real
		// remote round-trip without an adapter-specific fake). The
		// skeletal assertion here is that the call does not panic and
		// returns a well-formed empty-or-populated slice with no
		// ErrDisconnected classification.
		msgs, err := a.LoadMore(context.Background(), chat, domain.MessageID(""), 10)
		if err != nil && errors.Is(err, domain.ErrDisconnected) {
			reportf(t, "HistoryStore", "LoadMore", "HS2", "non-ErrDisconnected", err.Error())
		}
		_ = msgs
	})

	t.Run("HS3_local_empty_no_error", func(t *testing.T) {
		a := factory(t)
		if a.SupportsRemoteBackfill() {
			t.Skip("adapter supports remote backfill; HS3 is local-only")
		}
		msgs, err := a.LoadMore(context.Background(), chat, domain.MessageID(""), 10)
		if err != nil {
			reportf(t, "HistoryStore", "LoadMore", "HS3", "nil error", err.Error())
		}
		if len(msgs) != 0 {
			reportf(t, "HistoryStore", "LoadMore", "HS3", "empty slice", itoa(len(msgs)))
		}
	})

	t.Run("HS4_zero_jid", func(t *testing.T) {
		a := factory(t)
		msgs, err := a.LoadMore(context.Background(), domain.JID{}, domain.MessageID(""), 10)
		if !errors.Is(err, domain.ErrInvalidJID) {
			reportf(t, "HistoryStore", "LoadMore", "HS4", "err wrapping ErrInvalidJID", errString(err))
		}
		if msgs != nil {
			reportf(t, "HistoryStore", "LoadMore", "HS4", "nil slice", "non-nil")
		}
	})

	t.Run("HS5_invalid_limit", func(t *testing.T) {
		a := factory(t)
		for _, lim := range []int{0, -1} {
			msgs, err := a.LoadMore(context.Background(), chat, domain.MessageID(""), lim)
			if err == nil {
				reportf(t, "HistoryStore", "LoadMore", "HS5", "non-nil error", "nil")
			}
			if msgs != nil {
				reportf(t, "HistoryStore", "LoadMore", "HS5", "nil slice", "non-nil")
			}
		}
	})

	t.Run("HS7_revoked_text_hidden", func(t *testing.T) {
		a := factory(t)
		r, ok := a.(RevokingHistoryHarness)
		if !ok {
			t.Skip("harness cannot revoke a seeded message")
		}
		a.AppendHistory(chat, domain.TextMessage{Recipient: chat, Body: body(0)})
		r.AppendRevoked(chat, domain.TextMessage{Recipient: chat, Body: revokedText}, domain.RevokeEveryone)
		r.AppendRevoked(chat, domain.MediaMessage{Recipient: chat, Mime: "image/jpeg", Caption: revokedText}, domain.RevokeEveryone)
		r.AppendRevoked(chat, domain.TextMessage{Recipient: chat, Body: revokedText}, domain.RevokeSelf)
		msgs, err := a.LoadMore(context.Background(), chat, domain.MessageID(""), 10)
		if err != nil {
			reportf(t, "HistoryStore", "LoadMore", "HS7", "nil error", err.Error())
		}
		live := 0
		for _, m := range msgs {
			switch m.Content().Text {
			case revokedText:
				reportf(t, "HistoryStore", "LoadMore", "HS7", "no revoked text", "revoked text returned")
			case body(0):
				live++
			}
		}
		if live != 1 {
			reportf(t, "HistoryStore", "LoadMore", "HS7", "the live message intact", itoa(live)+" live")
		}
	})

	t.Run("HS6_ctx_cancelled", func(t *testing.T) {
		a := factory(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		msgs, err := a.LoadMore(ctx, chat, domain.MessageID(""), 10)
		if !errors.Is(err, context.Canceled) {
			reportf(t, "HistoryStore", "LoadMore", "HS6", "context.Canceled", errString(err))
		}
		if msgs != nil {
			reportf(t, "HistoryStore", "LoadMore", "HS6", "nil slice", "non-nil")
		}
	})
}

func body(i int) string {
	return "msg-" + itoa(i)
}

func itoa(i int) string {
	// small helper to avoid pulling strconv into this file when the
	// numbers are tiny and bounded by the contract test shape.
	if i == 0 {
		return "0"
	}
	neg := false
	if i < 0 {
		neg = true
		i = -i
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}
