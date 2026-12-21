package porttest

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yolo-labz/wa/v2/internal/app"
	"github.com/yolo-labz/wa/v2/internal/domain"
)

// DraftStoreFactory returns a fresh DraftStore for one sub-test.
type DraftStoreFactory func(t *testing.T) app.DraftStore

// RunDraftStoreContract runs every contract clause for DraftStore per
// FR-040..FR-045.
//
//	DS1 Put + Get round-trip preserves invariants.
//	DS2 Approve transitions pending_review → approved exactly once.
//	DS3 Reject transitions pending_review → rejected exactly once.
//	DS4 ExpireDue transitions all overdue drafts → expired in one call.
//	DS5 List filters by state and respects limit.
//	DS6 Double-approve returns ErrDraftState, store state unchanged.
//	DS7 Approve stores outcome uncertain; a Put with the real one round-trips.
//	DS8 Concurrent approves: exactly one succeeds.
//	DS9 Approve refuses a draft past expires_at that was not swept.
func RunDraftStoreContract(t *testing.T, factory DraftStoreFactory) {
	t.Helper()
	ctx := context.Background()
	jid, _ := domain.Parse("5511999999999@s.whatsapp.net")
	now := time.Unix(1_700_000_000, 0)

	mkDraft := func(id string, created time.Time) domain.Draft {
		d, err := domain.NewDraft(id, "default", domain.DraftKindSend, `{"body":"hi"}`, jid, created.Unix())
		if err != nil {
			t.Fatalf("NewDraft: %v", err)
		}
		return d
	}

	t.Run("DS1 Put/Get round-trip", func(t *testing.T) {
		s := factory(t)
		d := mkDraft("d_01", now)
		if err := s.Put(ctx, d); err != nil {
			t.Fatalf("Put: %v", err)
		}
		got, err := s.Get(ctx, "default", "d_01")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.ID != d.ID || got.State != d.State || got.ExpiresAt != d.ExpiresAt {
			reportf(t, "DraftStore", "Get", "DS1", "identical draft", "mutated draft")
		}
	})

	t.Run("DS2 Approve once", func(t *testing.T) {
		s := factory(t)
		d := mkDraft("d_02", now)
		if err := s.Put(ctx, d); err != nil {
			t.Fatalf("Put: %v", err)
		}
		out, err := s.Approve(ctx, "default", "d_02", now.Add(time.Minute), domain.DraftDeciderCLI)
		if err != nil {
			t.Fatalf("Approve: %v", err)
		}
		if out.State != domain.DraftApproved {
			reportf(t, "DraftStore", "Approve", "DS2", "state=approved", "state="+out.State.String())
		}
	})

	t.Run("DS3 Reject once", func(t *testing.T) {
		s := factory(t)
		d := mkDraft("d_03", now)
		if err := s.Put(ctx, d); err != nil {
			t.Fatalf("Put: %v", err)
		}
		out, err := s.Reject(ctx, "default", "d_03", now.Add(time.Minute), domain.DraftDeciderCLI, "no")
		if err != nil {
			t.Fatalf("Reject: %v", err)
		}
		if out.State != domain.DraftRejected || out.Reason != "no" {
			reportf(t, "DraftStore", "Reject", "DS3", "rejected with reason", "state="+out.State.String())
		}
	})

	t.Run("DS4 ExpireDue", func(t *testing.T) {
		s := factory(t)
		d1 := mkDraft("d_04a", now)
		d2 := mkDraft("d_04b", now)
		_ = s.Put(ctx, d1)
		_ = s.Put(ctx, d2)
		expiredAt := time.Unix(d1.ExpiresAt+1, 0)
		n, err := s.ExpireDue(ctx, "default", expiredAt)
		if err != nil {
			t.Fatalf("ExpireDue: %v", err)
		}
		if n != 2 {
			reportf(t, "DraftStore", "ExpireDue", "DS4", "2 expired", itoa(n)+" expired")
		}
	})

	t.Run("DS5 List filter by state", func(t *testing.T) {
		s := factory(t)
		for _, id := range []string{"d_05a", "d_05b", "d_05c"} {
			_ = s.Put(ctx, mkDraft(id, now))
		}
		_, _ = s.Approve(ctx, "default", "d_05a", now.Add(time.Minute), domain.DraftDeciderCLI)
		got, err := s.List(ctx, "default", domain.DraftPendingReview, 100)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(got) != 2 {
			reportf(t, "DraftStore", "List", "DS5", "2 pending", itoa(len(got))+" pending")
		}
	})

	t.Run("DS6 Double-approve rejected", func(t *testing.T) {
		s := factory(t)
		d := mkDraft("d_06", now)
		_ = s.Put(ctx, d)
		_, _ = s.Approve(ctx, "default", "d_06", now.Add(time.Minute), domain.DraftDeciderCLI)
		_, err := s.Approve(ctx, "default", "d_06", now.Add(2*time.Minute), domain.DraftDeciderCLI)
		if !errors.Is(err, domain.ErrDraftState) {
			reportf(t, "DraftStore", "Approve", "DS6", "ErrDraftState", errString(err))
		}
	})

	t.Run("DS7 Approve claims, Put settles", func(t *testing.T) {
		s := factory(t)
		_ = s.Put(ctx, mkDraft("d_07", now))
		claimed, err := s.Approve(ctx, "default", "d_07", now.Add(time.Minute), domain.DraftDeciderCLI)
		if err != nil {
			t.Fatalf("Approve: %v", err)
		}
		if got, _ := s.Get(ctx, "default", "d_07"); got.Result.Outcome != domain.DraftOutcomeUncertain || got.Result.Detail == "" {
			reportf(t, "DraftStore", "Approve", "DS7", "stored outcome uncertain", string(got.Result.Outcome))
		}
		claimed.Result = domain.DraftResult{Outcome: domain.DraftOutcomeAccepted, MessageID: "WAID-1", AcceptedAt: now.Unix() + 61, Detail: "x"}
		if err := s.Put(ctx, claimed); err != nil {
			t.Fatalf("Put: %v", err)
		}
		if got, _ := s.Get(ctx, "default", "d_07"); got != claimed {
			t.Errorf("DS7 after Put: %+v, want %+v", got, claimed)
		}
	})

	t.Run("DS8 Concurrent approve", func(t *testing.T) {
		s := factory(t)
		_ = s.Put(ctx, mkDraft("d_08", now))
		var won atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				_, err := s.Approve(ctx, "default", "d_08", now.Add(time.Minute), domain.DraftDeciderCLI)
				if err == nil {
					won.Add(1)
				} else if !errors.Is(err, domain.ErrDraftState) {
					t.Errorf("DS8 loser got %v, want ErrDraftState", err)
				}
			})
		}
		wg.Wait()
		if n := won.Load(); n != 1 {
			t.Errorf("DS8: %d approvals succeeded, want 1", n)
		}
	})

	t.Run("DS9 Expired but not swept", func(t *testing.T) {
		s := factory(t)
		d := mkDraft("d_09", now)
		_ = s.Put(ctx, d)
		_, err := s.Approve(ctx, "default", "d_09", time.Unix(d.ExpiresAt, 0), domain.DraftDeciderCLI)
		if !errors.Is(err, domain.ErrDraftState) {
			reportf(t, "DraftStore", "Approve", "DS9", "ErrDraftState", errString(err))
		}
	})
}
