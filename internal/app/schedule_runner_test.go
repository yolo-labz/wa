package app_test

import (
	"context"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yolo-labz/wa/v2/internal/app"
	"github.com/yolo-labz/wa/v2/internal/domain"
)

// fakeScheduledStore satisfies app.ScheduledStore in-memory. Used only by
// runner tests — the real sqlite adapter has its own suite.
type fakeScheduledStore struct {
	mu   sync.Mutex
	rows map[string]domain.ScheduledSend
}

func newFakeScheduledStore() *fakeScheduledStore {
	return &fakeScheduledStore{rows: make(map[string]domain.ScheduledSend)}
}

func fakeKey(profile, id string) string { return profile + "|" + id }

func (s *fakeScheduledStore) Put(_ context.Context, ss domain.ScheduledSend) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[fakeKey(ss.Profile(), ss.ID())] = ss
	return nil
}

func (s *fakeScheduledStore) Update(_ context.Context, ss domain.ScheduledSend) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rows[fakeKey(ss.Profile(), ss.ID())]; !ok {
		return fmt.Errorf("fake: %w", fs.ErrNotExist)
	}
	s.rows[fakeKey(ss.Profile(), ss.ID())] = ss
	return nil
}

func (s *fakeScheduledStore) Claim(_ context.Context, ss domain.ScheduledSend) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.rows[fakeKey(ss.Profile(), ss.ID())]
	if !ok || cur.State() != domain.SchedulePending || !cur.FireAt().Equal(ss.FireAt()) {
		return false, nil
	}
	s.rows[fakeKey(ss.Profile(), ss.ID())] = ss
	return true, nil
}

func (s *fakeScheduledStore) UpdateFrom(ctx context.Context, want domain.ScheduledState, ss domain.ScheduledSend) (bool, error) {
	if err := ctx.Err(); err != nil { // like the sqlite store: a dead context cannot write
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.rows[fakeKey(ss.Profile(), ss.ID())]
	if !ok || cur.State() != want {
		return false, nil
	}
	s.rows[fakeKey(ss.Profile(), ss.ID())] = ss
	return true, nil
}

func (s *fakeScheduledStore) Get(_ context.Context, profile, id string) (domain.ScheduledSend, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.rows[fakeKey(profile, id)]
	if !ok {
		return domain.ScheduledSend{}, fmt.Errorf("fake: %w", fs.ErrNotExist)
	}
	return ss, nil
}

func (s *fakeScheduledStore) ListPending(_ context.Context, profile string) ([]domain.ScheduledSend, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]domain.ScheduledSend, 0)
	for _, ss := range s.rows {
		if ss.Profile() == profile && ss.State() == domain.SchedulePending {
			out = append(out, ss)
		}
	}
	return out, nil
}

func (s *fakeScheduledStore) List(_ context.Context, profile string, state domain.ScheduledState, limit int) ([]domain.ScheduledSend, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]domain.ScheduledSend, 0)
	for _, ss := range s.rows {
		if ss.Profile() != profile {
			continue
		}
		if state != 0 && ss.State() != state {
			continue
		}
		out = append(out, ss)
	}
	slices.SortFunc(out, func(a, b domain.ScheduledSend) int { return strings.Compare(a.ID(), b.ID()) })
	if state == domain.SchedulePending { // like the real store: soonest first
		slices.SortStableFunc(out, func(a, b domain.ScheduledSend) int { return a.FireAt().Compare(b.FireAt()) })
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit] // honour the port's limit like the real store
	}
	return out, nil
}

func (s *fakeScheduledStore) Delete(_ context.Context, profile, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, fakeKey(profile, id))
	return nil
}

func mustPendingFor(t *testing.T, id string, fireAt, now time.Time) domain.ScheduledSend {
	t.Helper()
	jid, err := domain.Parse("5511999999999")
	if err != nil {
		t.Fatalf("parse jid: %v", err)
	}
	ss, err := domain.NewScheduledSend(domain.ScheduledSendSpec{
		ID: id, Profile: "default", Kind: domain.ScheduleKindSendText, To: jid,
		Body: "hi", FireAt: fireAt, Now: now,
	})
	if err != nil {
		t.Fatalf("NewScheduledSend: %v", err)
	}
	return ss
}

// TestScheduleFiresWithin5s is the SC-08 accuracy check: a schedule armed
// for fireAt = now+5s must fire at or before now+5s (±5 s window). Uses
// testing/synctest for deterministic virtual time.
func TestScheduleFiresWithin5s(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		store := newFakeScheduledStore()
		var fired atomic.Int32
		done := make(chan struct{}, 1)
		runner := app.NewScheduleRunner(store, "default",
			func(_ context.Context, _, _ string) {
				fired.Add(1)
				select {
				case done <- struct{}{}:
				default:
				}
			})

		start := time.Now()
		fire := start.Add(5 * time.Second)
		if err := store.Put(ctx, mustPendingFor(t, "sch-1", fire, start)); err != nil {
			t.Fatalf("Put: %v", err)
		}
		if err := runner.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}

		// Advance past fireAt.
		<-time.After(5100 * time.Millisecond)
		synctest.Wait()

		if fired.Load() != 1 {
			t.Fatalf("fire callback invoked %d times, want 1", fired.Load())
		}
		// Verify timer dropped from the armed set.
		if n := runner.Pending(); n != 0 {
			t.Fatalf("Pending()=%d want 0 after fire", n)
		}
	})
}

// TestSchedulePastDueFiresImmediately covers the resume-after-restart
// branch: rows whose fireAt is already in the past arm with delay=0 and
// fire on the next scheduler tick.
func TestSchedulePastDueFiresImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		store := newFakeScheduledStore()
		var fired atomic.Int32
		runner := app.NewScheduleRunner(store, "default",
			func(_ context.Context, _, _ string) { fired.Add(1) })

		now := time.Now()
		ss := mustPendingFor(t, "late", now.Add(time.Hour), now)
		// Mutate the stored row's fireAt into the past via Reschedule-style
		// workaround: use HydrateScheduledSend directly.
		past := domain.HydrateScheduledSend(domain.ScheduledSendRecord{
			ID: ss.ID(), Profile: ss.Profile(), Kind: ss.Kind(), To: ss.Recipient(),
			Body: ss.Body(), MediaPath: ss.MediaPath(), FireAt: now.Add(-10 * time.Minute),
			CreatedAt: now.Add(-2 * time.Hour), State: domain.SchedulePending,
			UpdatedAt: now.Add(-2 * time.Hour),
		})
		if err := store.Put(ctx, past); err != nil {
			t.Fatalf("Put: %v", err)
		}

		if err := runner.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		synctest.Wait()

		if fired.Load() != 1 {
			t.Fatalf("fire count=%d want 1", fired.Load())
		}
	})
}

// TestScheduleCancelStopsTimer ensures schedule.cancel wiring drops the
// pending timer before it would fire.
func TestScheduleCancelStopsTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		store := newFakeScheduledStore()
		var fired atomic.Int32
		runner := app.NewScheduleRunner(store, "default",
			func(_ context.Context, _, _ string) { fired.Add(1) })

		start := time.Now()
		fire := start.Add(10 * time.Second)
		ss := mustPendingFor(t, "sch-cancel", fire, start)
		if err := store.Put(ctx, ss); err != nil {
			t.Fatalf("Put: %v", err)
		}
		if err := runner.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}

		// Cancel before fireAt.
		<-time.After(3 * time.Second)
		runner.Cancel("default", "sch-cancel")

		// Advance past original fireAt.
		<-time.After(10 * time.Second)
		synctest.Wait()

		if fired.Load() != 0 {
			t.Fatalf("fire invoked %d times after cancel, want 0", fired.Load())
		}
		if n := runner.Pending(); n != 0 {
			t.Fatalf("Pending()=%d want 0", n)
		}
	})
}

// A move to a later time keeps the earlier timer. It wakes at the old time,
// and like ScheduleFirer.Fire it must send nothing until the stored time.
func TestScheduleMoveToLaterSendsNothingAtTheOldTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		store := newFakeScheduledStore()
		var fired atomic.Int32
		var runner *app.ScheduleRunner
		runner = app.NewScheduleRunner(store, "default", func(_ context.Context, _, id string) {
			got, err := store.Get(ctx, "default", id)
			if err == nil && got.FireAt().After(time.Now()) {
				runner.Schedule(got) // not due: wait again
				return
			}
			fired.Add(1)
		})
		if err := runner.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}

		start := time.Now()
		orig := mustPendingFor(t, "sch-r", start.Add(5*time.Second), start)
		if err := store.Put(ctx, orig); err != nil {
			t.Fatalf("Put: %v", err)
		}
		runner.Schedule(orig)

		later, err := orig.Reschedule(start.Add(20*time.Second), start)
		if err != nil {
			t.Fatalf("Reschedule: %v", err)
		}
		if err := store.Put(ctx, later); err != nil {
			t.Fatalf("Put: %v", err)
		}
		runner.Schedule(later)

		<-time.After(7 * time.Second)
		synctest.Wait()
		if fired.Load() != 0 {
			t.Fatalf("fired early: %d", fired.Load())
		}

		<-time.After(15 * time.Second)
		synctest.Wait()
		if fired.Load() != 1 {
			t.Fatalf("fire count=%d want 1 (no double-fire)", fired.Load())
		}
	})
}

// TestStopWaitsForInflightFire pins the CON-05 fix: a timer that fired
// just before Stop must complete its Fire callback BEFORE Stop returns,
// so shutdown can close the schedule store without racing an in-flight
// fire.
func TestStopWaitsForInflightFire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		store := newFakeScheduledStore()
		fireEntered := make(chan struct{})
		releaseFire := make(chan struct{})
		var fireDone, stopDone atomic.Bool
		runner := app.NewScheduleRunner(store, "default",
			func(_ context.Context, _, _ string) {
				close(fireEntered)
				<-releaseFire
				fireDone.Store(true)
			})
		if err := runner.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}

		start := time.Now()
		runner.Schedule(mustPendingFor(t, "sch-stop", start.Add(time.Second), start))

		<-time.After(1100 * time.Millisecond)
		<-fireEntered // Fire is now in flight, blocked on releaseFire.

		go func() {
			runner.Stop()
			stopDone.Store(true)
		}()
		synctest.Wait()
		if stopDone.Load() {
			t.Fatal("Stop returned while Fire still in flight")
		}

		close(releaseFire)
		synctest.Wait()
		if !fireDone.Load() {
			t.Fatal("Fire never completed after release")
		}
		if !stopDone.Load() {
			t.Fatal("Stop did not return after in-flight Fire completed")
		}
	})
}

// TestStopCancelsFireCtx pins the runner-owned ctx half of CON-05: Stop
// cancels the ctx handed to Fire callbacks even when the caller's Start
// ctx is never cancelled (the startup-error teardown path).
func TestStopCancelsFireCtx(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newFakeScheduledStore()
		gotCtx := make(chan context.Context, 1)
		release := make(chan struct{})
		runner := app.NewScheduleRunner(store, "default",
			func(fireCtx context.Context, _, _ string) {
				gotCtx <- fireCtx
				<-release
			})
		// Parent ctx deliberately never cancelled.
		if err := runner.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}

		start := time.Now()
		runner.Schedule(mustPendingFor(t, "sch-ctx", start.Add(time.Second), start))
		<-time.After(1100 * time.Millisecond)
		fireCtx := <-gotCtx

		stopDone := make(chan struct{})
		go func() {
			runner.Stop()
			close(stopDone)
		}()
		// Stop cancels the runner ctx before joining the in-flight
		// fire — the callback observes cancellation while blocked.
		select {
		case <-fireCtx.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("fire ctx not cancelled by Stop")
		}
		close(release)
		<-stopDone
	})
}

// TestScheduleAfterStopIsNoop: arming after Stop must not register a
// timer (shutdown already passed the runner; a late fire would hit a
// closed store).
func TestScheduleAfterStopIsNoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newFakeScheduledStore()
		var fired atomic.Int32
		runner := app.NewScheduleRunner(store, "default",
			func(_ context.Context, _, _ string) { fired.Add(1) })
		if err := runner.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		runner.Stop()

		start := time.Now()
		runner.Schedule(mustPendingFor(t, "sch-late", start.Add(time.Second), start))
		if n := runner.Pending(); n != 0 {
			t.Fatalf("Pending()=%d want 0 after Stop", n)
		}
		<-time.After(2 * time.Second)
		synctest.Wait()
		if fired.Load() != 0 {
			t.Fatalf("fired %d times after Stop, want 0", fired.Load())
		}
	})
}
