package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yolo-labz/wa/v2/internal/adapters/secondary/memory"
	"github.com/yolo-labz/wa/v2/internal/app"
	"github.com/yolo-labz/wa/v2/internal/domain"
)

// The callback has started, but unlike RescheduledAfterLoad it has not read the row yet.
func TestScheduleMovedBeforeLoadIsNotSentEarly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		due, later := now.Add(time.Hour), now.Add(49*time.Hour)
		store, sender := newFakeScheduledStore(), &sentSender{}
		row := buildPendingSchedule(t, "s1", domain.ScheduleKindSendText, "fixture", due, now)
		if err := store.Put(t.Context(), row); err != nil {
			t.Fatal(err)
		}
		safety := app.NewSafetyPipeline(allowAll{}, app.NewRateLimiter(now.Add(-30*24*time.Hour)))
		firer := app.NewScheduleFirer(app.ScheduleFirerConfig{Store: store, Sender: sender, Safety: safety})
		entered, resume := make(chan struct{}), make(chan struct{})
		runner := app.NewScheduleRunner(store, "default", func(ctx context.Context, profile, id string) {
			if time.Now().Before(later) {
				close(entered)
				<-resume
			}
			firer.Fire(ctx, profile, id)
		})
		defer runner.Stop()
		d := app.NewDispatcher(app.DispatcherConfig{
			Events: blockingEvents{}, Safety: safety, Audit: nopAudit{}, Profile: "default",
			Scheduled: store, ScheduleRunner: runner,
		})
		defer func() { _ = d.Close() }()
		runner.Schedule(row)
		<-entered
		params := json.RawMessage(fmt.Sprintf(`{"id":"s1","fireAt":%d}`, later.Unix()))
		_, err := d.Handle(t.Context(), "schedule.update", params)
		close(resume)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		got, err := store.Get(t.Context(), "default", "s1")
		if err != nil || !got.FireAt().Equal(later) {
			t.Fatalf("move not stored: %v, %v", got.FireAt(), err)
		}
		if n := sender.count(); n != 0 || got.State() != domain.SchedulePending {
			t.Errorf("%v before new deadline: sends=%d state=%s, want 0 pending", time.Until(later), n, got.State())
		}
		<-time.After(time.Until(later))
		synctest.Wait()
		if n := sender.count(); n != 1 {
			t.Errorf("at new deadline: sends=%d, want 1", n)
		}
	})
}

// Control for the MCP retry: the daemon can still replay the original receipt.
func TestKeyedScheduleReplayAfterDue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newFakeScheduledStore()
		d := app.NewDispatcher(app.DispatcherConfig{
			Events: blockingEvents{}, Allowlist: allowAll{}, Audit: nopAudit{}, Profile: "default",
			Scheduled: store, Idempotency: memory.NewIdempotencyStore(),
		})
		defer func() { _ = d.Close() }()
		p := json.RawMessage(fmt.Sprintf(`{"to":%q,"body":"fixture","fireAt":%d,"idempotencyKey":"meeting-1"}`,
			testJIDStr, time.Now().Add(time.Minute).Unix()))
		first, err := d.Handle(t.Context(), "schedule.send", p)
		if err != nil {
			t.Fatal(err)
		}
		<-time.After(2 * time.Minute)
		again, err := d.Handle(t.Context(), "schedule.send", p)
		if err != nil || !bytes.Equal(first, again) || len(store.rows) != 1 {
			t.Fatalf("replay: same receipt=%v rows=%d err=%v", bytes.Equal(first, again), len(store.rows), err)
		}
	})
}

// A wall clock that is set back while the timer runs delays the fire. It must
// not drop it, because Fire skips a row that is not due yet.
func TestScheduleFiresAfterTheClockIsSetBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fired atomic.Int32
		var back atomic.Int64
		runner := app.NewScheduleRunner(newFakeScheduledStore(), "default",
			func(context.Context, string, string) { fired.Add(1) })
		defer runner.Stop()
		runner.Now = func() time.Time { return time.Now().Add(-time.Duration(back.Load())) }
		now := time.Now()
		runner.Schedule(buildPendingSchedule(t, "s1", domain.ScheduleKindSendText, "fixture", now.Add(time.Hour), now))
		back.Store(int64(10 * time.Minute))
		<-time.After(time.Hour)
		synctest.Wait()
		if n := fired.Load(); n != 0 {
			t.Fatalf("fired %d times before the due time", n)
		}
		<-time.After(10 * time.Minute)
		synctest.Wait()
		if n := fired.Load(); n != 1 {
			t.Fatalf("fired %d times at the due time, want 1", n)
		}
	})
}

// Two moves of one schedule: the later time is stored and armed, then the
// earlier move arms last and stops that timer. The earlier timer finds a row
// that is not due. That row must get a timer back, not wait for the next start.
func TestScheduleNotDueGetsItsTimerBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		earlier, later := now.Add(time.Hour), now.Add(2*time.Hour)
		store, sender := newFakeScheduledStore(), &sentSender{}
		if err := store.Put(t.Context(), buildPendingSchedule(t, "s1", domain.ScheduleKindSendText, "fixture", later, now)); err != nil {
			t.Fatal(err)
		}
		safety := app.NewSafetyPipeline(allowAll{}, app.NewRateLimiter(now.Add(-30*24*time.Hour)))
		var runner *app.ScheduleRunner
		firer := app.NewScheduleFirer(app.ScheduleFirerConfig{
			Store: store, Sender: sender, Safety: safety,
			Rearm: func(ss domain.ScheduledSend) { runner.Schedule(ss) },
		})
		runner = app.NewScheduleRunner(store, "default", firer.Fire)
		defer runner.Stop()
		runner.Schedule(buildPendingSchedule(t, "s1", domain.ScheduleKindSendText, "fixture", earlier, now))
		<-time.After(time.Until(later) - time.Minute)
		synctest.Wait()
		if n := sender.count(); n != 0 {
			t.Fatalf("sent %d times before the due time", n)
		}
		<-time.After(2 * time.Minute)
		synctest.Wait()
		if n := sender.count(); n != 1 {
			t.Fatalf("sent %d times at the due time, want 1", n)
		}
	})
}

// The wall clock is set back between the check in the runner and the read in
// Fire. The row is not due at that read, and still has to fire at its time.
func TestScheduleFiresAfterTheClockIsSetBackInFire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var back atomic.Int64
		var stepped atomic.Bool
		clock := func() time.Time { return time.Now().Add(-time.Duration(back.Load())) }
		fireClock := func() time.Time {
			if stepped.CompareAndSwap(false, true) {
				back.Store(int64(10 * time.Minute))
			}
			return clock()
		}
		now := time.Now()
		due := now.Add(time.Hour)
		store, sender := newFakeScheduledStore(), &sentSender{}
		if err := store.Put(t.Context(), buildPendingSchedule(t, "s1", domain.ScheduleKindSendText, "fixture", due, now)); err != nil {
			t.Fatal(err)
		}
		safety := app.NewSafetyPipeline(allowAll{}, app.NewRateLimiter(now.Add(-30*24*time.Hour)))
		var runner *app.ScheduleRunner
		firer := app.NewScheduleFirer(app.ScheduleFirerConfig{
			Store: store, Sender: sender, Safety: safety, Now: fireClock,
			Rearm: func(ss domain.ScheduledSend) { runner.Schedule(ss) },
		})
		runner = app.NewScheduleRunner(store, "default", firer.Fire)
		defer runner.Stop()
		runner.Now = clock
		runner.Schedule(buildPendingSchedule(t, "s1", domain.ScheduleKindSendText, "fixture", due, now))
		<-time.After(time.Until(due) + 5*time.Minute)
		synctest.Wait()
		if n := sender.count(); n != 0 {
			t.Fatalf("sent %d times before the due time on the stepped-back clock", n)
		}
		<-time.After(15 * time.Minute)
		synctest.Wait()
		if n := sender.count(); n != 1 {
			t.Fatalf("sent %d times at the due time, want 1", n)
		}
	})
}

// Found by w56:pG in the GPT review of 920a2fbb (loop/reviews/PR-80-REARM-w56-pG.md).
// The old callback still holds the row as it was before a newer move, so its
// rearm must not replace the timer that the newer move installed.
func TestScheduleStaleRearmKeepsTheNewerTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		old, far, near := now.Add(time.Hour), now.Add(49*time.Hour), now.Add(2*time.Hour)
		store, sender := newFakeScheduledStore(), &sentSender{}
		row := buildPendingSchedule(t, "s1", domain.ScheduleKindSendText, "fixture", old, now)
		if err := store.Put(t.Context(), row); err != nil {
			t.Fatal(err)
		}
		safety := app.NewSafetyPipeline(allowAll{}, app.NewRateLimiter(now.Add(-30*24*time.Hour)))
		var d *app.Dispatcher
		move := func(at time.Time) {
			p := json.RawMessage(fmt.Sprintf(`{"id":"s1","fireAt":%d}`, at.Unix()))
			if _, err := d.Handle(t.Context(), "schedule.update", p); err != nil {
				t.Errorf("move to %v: %v", at, err)
			}
		}
		var runner *app.ScheduleRunner
		firer := app.NewScheduleFirer(app.ScheduleFirerConfig{
			Store: store, Sender: sender, Safety: safety,
			Rearm: func(snapshot domain.ScheduledSend) {
				// The second update completes after Get but before the old rearm.
				move(near)
				runner.Schedule(snapshot)
			},
		})
		runner = app.NewScheduleRunner(store, "default", func(ctx context.Context, profile, id string) {
			if time.Now().Equal(old) {
				move(far) // The original callback started but has not loaded the row.
			}
			firer.Fire(ctx, profile, id)
		})
		d = app.NewDispatcher(app.DispatcherConfig{
			Events: blockingEvents{}, Safety: safety, Audit: nopAudit{}, Profile: "default",
			Scheduled: store, ScheduleRunner: runner,
		})
		defer func() { _ = d.Close() }()
		defer runner.Stop()
		runner.Schedule(row)
		for _, at := range []time.Time{old, near, far} {
			<-time.After(time.Until(at))
			synctest.Wait()
			got, err := store.Get(t.Context(), "default", "s1")
			if err != nil || !got.FireAt().Equal(near) {
				t.Fatalf("latest move missing: %v, %v", got.FireAt(), err)
			}
			n := sender.count()
			if at.Equal(old) && n != 0 || !at.Equal(old) && n != 1 {
				t.Errorf("want exactly one send at T+2h, got %d by T+%v (state %s, timers %d)", n, at.Sub(now), got.State(), runner.Pending())
			}
		}
	})
}

// arm keeps a timer that is not later than the new time and replaces a later one.
func TestArmKeepsTheEarlierTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		row := func(at time.Time) domain.ScheduledSend {
			return buildPendingSchedule(t, "s1", domain.ScheduleKindSendText, "fixture", at, now)
		}
		early, late := row(now.Add(time.Hour)), row(now.Add(49*time.Hour))
		fired := 0
		runner := app.NewScheduleRunner(newFakeScheduledStore(), "default", func(context.Context, string, string) { fired++ })
		defer runner.Stop()
		runner.Schedule(early)
		runner.Schedule(early) // same time: nothing to replace
		runner.Schedule(late)  // later: the earlier timer stays
		if runner.Pending() != 1 {
			t.Fatalf("armed timers: %d, want 1", runner.Pending())
		}
		<-time.After(59 * time.Minute)
		synctest.Wait()
		if fired != 0 {
			t.Fatalf("sent before the due time: %d", fired)
		}
		<-time.After(2 * time.Minute)
		synctest.Wait()
		if fired != 1 || runner.Pending() != 0 {
			t.Fatalf("at T+1h: fired %d, armed %d; want 1 and 0", fired, runner.Pending())
		}
		runner.Schedule(late)
		runner.Schedule(row(now.Add(30 * time.Minute))) // earlier: it replaces the later timer
		<-time.After(time.Minute)
		synctest.Wait()
		if fired != 2 || runner.Pending() != 0 {
			t.Fatalf("after the earlier move: fired %d, armed %d; want 2 and 0", fired, runner.Pending())
		}
	})
}
