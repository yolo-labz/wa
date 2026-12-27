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
