package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yolo-labz/wa/v2/internal/app"
	"github.com/yolo-labz/wa/v2/internal/domain"
)

// Found by w56:pG in the GPT review of PR #82. The real schedule.update and
// schedule.cancel, runner.Start and firer.Fire; the store, sender and read
// failures are the existing app test doubles.
type ownedSchedule struct {
	start       time.Time
	step        time.Duration
	store       *flakyStore
	sender      *sentSender
	runner      *app.ScheduleRunner
	d           *app.Dispatcher
	beforeRearm func()
}

func newOwnedSchedule(t *testing.T) *ownedSchedule {
	t.Helper()
	p := &ownedSchedule{start: time.Now(), store: &flakyStore{fakeScheduledStore: newFakeScheduledStore()}, sender: &sentSender{}}
	row := buildPendingSchedule(t, "s1", domain.ScheduleKindSendText, "fixture", p.start.Add(time.Hour), p.start)
	if err := p.store.Put(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return time.Now().Add(p.step) }
	safety := app.NewSafetyPipeline(allowAll{}, app.NewRateLimiter(p.start.Add(-30*24*time.Hour)))
	firer := app.NewScheduleFirer(app.ScheduleFirerConfig{
		Store: p.store, Safety: safety, Sender: p.sender, Now: clock,
		Rearm: func(ctx context.Context, ss domain.ScheduledSend) {
			if p.beforeRearm != nil {
				p.beforeRearm()
			}
			p.runner.Rearm(ctx, ss)
		},
	})
	p.runner = app.NewScheduleRunner(p.store, "default", firer.Fire)
	p.runner.Now = clock
	if err := p.runner.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.d = app.NewDispatcher(app.DispatcherConfig{
		Events: blockingEvents{}, Safety: safety, Audit: nopAudit{}, Profile: "default",
		Scheduled: p.store, ScheduleRunner: p.runner,
	})
	t.Cleanup(func() { p.runner.Stop(); _ = p.d.Close() })
	return p
}

func (p *ownedSchedule) move(t *testing.T, at time.Duration) {
	t.Helper()
	params := json.RawMessage(fmt.Sprintf(`{"id":"s1","fireAt":%d}`, p.start.Add(at).Unix()))
	if _, err := p.d.Handle(t.Context(), "schedule.update", params); err != nil {
		t.Fatal(err)
	}
}

// moveBehindRunner moves the stored row without telling the runner, so that
// its old timer wakes before the time the row has.
func (p *ownedSchedule) moveBehindRunner(t *testing.T, at time.Duration) {
	t.Helper()
	row, err := p.store.Get(t.Context(), "default", "s1")
	if err != nil {
		t.Fatal(err)
	}
	later, err := row.Reschedule(p.start.Add(at), p.start)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.store.Put(t.Context(), later); err != nil {
		t.Fatal(err)
	}
}

func (p *ownedSchedule) reach(t *testing.T, elapsed time.Duration) {
	t.Helper()
	if d := time.Until(p.start.Add(elapsed)); d > 0 {
		<-time.After(d)
	}
	synctest.Wait()
}

func (p *ownedSchedule) sends(t *testing.T) int {
	t.Helper()
	row, err := p.store.fakeScheduledStore.Get(t.Context(), "default", "s1")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("wall=%v saved=%v state=%s sends=%d timers=%d", p.runner.Now().Sub(p.start), row.FireAt().Sub(p.start), row.State(), p.sender.count(), p.runner.Pending())
	return p.sender.count()
}

// A move to a later time installs its own timer. The old wake never happens,
// so failed reads at the old time cannot leave the new time without a timer.
func TestScheduleLaterMoveNeedsNoReadAtTheOldTime(t *testing.T) {
	for _, n := range []int{0, 2, 3} {
		t.Run(fmt.Sprintf("failures%d", n), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newOwnedSchedule(t)
				p.move(t, 2*time.Hour)
				p.reach(t, time.Hour-time.Second)
				p.store.getFails = n
				p.reach(t, time.Hour+4*time.Second)
				p.store.getFails = 0
				if p.sends(t) != 0 {
					t.Fatal("sent at the old time")
				}
				p.reach(t, 2*time.Hour+5*time.Second)
				if p.sends(t) != 1 {
					t.Error("want one send at the saved time")
				}
				p.reach(t, 3*time.Hour)
				if p.sends(t) != 1 || p.runner.Pending() != 0 {
					t.Error("want one send and no timer left")
				}
			})
		})
	}
}

// A timer counts elapsed time and a move names a wall time. After the wall
// clock steps forward, the move must wait the wall time, not the rest of the
// old timer.
func TestScheduleMoveAfterClockStepWaitsTheWallTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newOwnedSchedule(t)
		p.reach(t, 10*time.Minute)
		p.step = 30 * time.Minute // wall +40m; the old timer still has 50m left
		p.move(t, 65*time.Minute) // valid on both clocks, 25m away
		p.reach(t, 35*time.Minute-time.Second)
		if p.sends(t) != 0 {
			t.Fatal("sent before the moved time")
		}
		p.reach(t, 35*time.Minute+5*time.Second)
		if p.sends(t) != 1 {
			t.Error("missed the saved wall time by more than the 5s target")
		}
		p.reach(t, 3*time.Hour)
		if p.sends(t) != 1 || p.runner.Pending() != 0 {
			t.Error("want one send in total and no timer left")
		}
	})
}

func TestScheduleEarlierMoveBeatsStaleEarlyWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newOwnedSchedule(t)
		p.move(t, 3*time.Hour)
		p.move(t, 30*time.Minute)
		p.move(t, 30*time.Minute)
		p.reach(t, 30*time.Minute)
		if p.sends(t) != 1 {
			t.Error("missed the earlier move")
		}
		p.reach(t, 3*time.Hour)
		if p.sends(t) != 1 || p.runner.Pending() != 0 {
			t.Error("extra delivery or retained timer")
		}
	})
}

// A cancel or a stop that lands while the old wake is between its read and
// its rearm owns the row. The stale copy must not install a timer after it.
func TestScheduleCancelOrStopDuringRearm(t *testing.T) {
	for _, action := range []string{"cancel-before", "cancel-in-flight", "stop-in-flight"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newOwnedSchedule(t)
				p.moveBehindRunner(t, 2*time.Hour)
				resume := make(chan struct{})
				entered := false
				p.beforeRearm = func() { entered = true; <-resume }
				cancel := func() {
					if _, err := p.d.Handle(t.Context(), "schedule.cancel", json.RawMessage(`{"id":"s1"}`)); err != nil {
						t.Fatal(err)
					}
				}
				if action == "cancel-before" {
					cancel()
				}
				p.reach(t, time.Hour)
				if entered != (action != "cancel-before") {
					t.Fatalf("rearm entered=%v for %s", entered, action)
				}
				if action == "stop-in-flight" {
					done := make(chan struct{})
					go func() { p.runner.Stop(); close(done) }()
					synctest.Wait()
					select {
					case <-done:
						t.Error("Stop returned with Fire still running")
					default:
					}
					close(resume)
					<-done
				} else {
					if action == "cancel-in-flight" {
						cancel()
					}
					close(resume)
				}
				p.reach(t, time.Hour+time.Second)
				if p.runner.Pending() != 0 {
					t.Error("the stale callback installed a timer after the cancel or stop")
				}
				p.reach(t, 2*time.Hour+time.Minute)
				if p.sends(t) != 0 || p.runner.Pending() != 0 {
					t.Error("a cancelled or stopped entry survived")
				}
			})
		})
	}
}
