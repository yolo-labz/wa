package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yolo-labz/wa/v2/internal/app"
	"github.com/yolo-labz/wa/v2/internal/domain"
)

// Found by w56:pG in the GPT review of PR #82. The real schedule.update and
// schedule.cancel, runner.Start and firer.Fire; the store, sender and read
// failures are the existing app test doubles.
//
// A timer callback runs on its own goroutine. What it shares with the test
// goroutine is an atomic, a mutex or a channel, so the race detector sees
// the order the assertions rely on.
type ownedSchedule struct {
	start  time.Time
	step   atomic.Int64 // what the clock adds to time.Now()
	store  *flakyStore
	sender *sentSender
	d      *app.Dispatcher

	mu          sync.Mutex
	runner      *app.ScheduleRunner
	beforeRearm func() // inside Fire, between its read and its rearm
}

func newOwnedSchedule(t *testing.T) *ownedSchedule {
	t.Helper()
	p := &ownedSchedule{start: time.Now(), store: &flakyStore{fakeScheduledStore: newFakeScheduledStore()}, sender: &sentSender{}}
	row := buildPendingSchedule(t, "s1", domain.ScheduleKindSendText, "fixture", p.start.Add(time.Hour), p.start)
	if err := p.store.Put(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return time.Now().Add(time.Duration(p.step.Load())) }
	safety := app.NewSafetyPipeline(allowAll{}, app.NewRateLimiter(p.start.Add(-30*24*time.Hour)))
	firer := app.NewScheduleFirer(app.ScheduleFirerConfig{
		Store: p.store, Safety: safety, Sender: p.sender, Now: clock,
		Rearm: p.rearm,
	})
	p.setRunner(app.NewScheduleRunner(p.store, "default", firer.Fire))
	r := p.currentRunner()
	r.Now = clock
	if err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.d = app.NewDispatcher(app.DispatcherConfig{
		Events: blockingEvents{}, Safety: safety, Audit: nopAudit{}, Profile: "default",
		Scheduled: p.store, ScheduleRunner: r,
	})
	t.Cleanup(func() { r.Stop(); _ = p.d.Close() })
	return p
}

func (p *ownedSchedule) setStep(d time.Duration) { p.step.Store(int64(d)) }

func (p *ownedSchedule) setRunner(r *app.ScheduleRunner) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.runner = r
}

func (p *ownedSchedule) currentRunner() *app.ScheduleRunner {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.runner
}

// setBeforeRearm installs a hook that runs inside Fire. The hook signals
// on a channel of its own that it ran.
func (p *ownedSchedule) setBeforeRearm(hook func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.beforeRearm = hook
}

func (p *ownedSchedule) rearm(ctx context.Context, ss domain.ScheduledSend) {
	p.mu.Lock()
	hook, r := p.beforeRearm, p.runner
	p.mu.Unlock()
	if hook != nil {
		hook()
	}
	r.Rearm(ctx, ss)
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
	t.Logf("wall=%v saved=%v state=%s sends=%d timers=%d", p.currentRunner().Now().Sub(p.start), row.FireAt().Sub(p.start), row.State(), p.sender.count(), p.currentRunner().Pending())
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
				if p.sends(t) != 1 || p.currentRunner().Pending() != 0 {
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
		p.setStep(30 * time.Minute) // wall T+40m; the old timer still has 50m left
		p.move(t, 65*time.Minute)   // valid on both clocks, 25m away
		p.reach(t, 35*time.Minute-time.Second)
		if p.sends(t) != 0 {
			t.Fatal("sent before the moved time")
		}
		p.reach(t, 35*time.Minute+5*time.Second)
		if p.sends(t) != 1 {
			t.Error("missed the saved wall time by more than the 5s target")
		}
		p.reach(t, 3*time.Hour)
		if p.sends(t) != 1 || p.currentRunner().Pending() != 0 {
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
		if p.sends(t) != 1 || p.currentRunner().Pending() != 0 {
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
				resume, entered := make(chan struct{}), make(chan struct{}, 1)
				p.setBeforeRearm(func() { entered <- struct{}{}; <-resume })
				cancel := func() {
					if _, err := p.d.Handle(t.Context(), "schedule.cancel", json.RawMessage(`{"id":"s1"}`)); err != nil {
						t.Fatal(err)
					}
				}
				if action == "cancel-before" {
					cancel()
				}
				p.reach(t, time.Hour)
				select {
				case <-entered:
					if action == "cancel-before" {
						t.Fatal("the rearm ran after a cancel")
					}
				default:
					if action != "cancel-before" {
						t.Fatal("the rearm was not reached")
					}
				}
				if action == "stop-in-flight" {
					done := make(chan struct{})
					go func() { p.currentRunner().Stop(); close(done) }()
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
				if p.currentRunner().Pending() != 0 {
					t.Error("the stale callback installed a timer after the cancel or stop")
				}
				p.reach(t, 2*time.Hour+time.Minute)
				if p.sends(t) != 0 || p.currentRunner().Pending() != 0 {
					t.Error("a cancelled or stopped entry survived")
				}
			})
		})
	}
}

// Neither an armed timer nor elapsed time can protect a row whose
// replacement already fired. Only the change count rejects the old callback.
func TestScheduleHeldCallbackCannotReviveItsRow(t *testing.T) {
	for _, action := range []string{"replacement-fired", "unrelated-change"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newOwnedSchedule(t)
				p.moveBehindRunner(t, 49*time.Hour)
				resume, entered := make(chan struct{}), make(chan struct{}, 1)
				p.setBeforeRearm(func() { entered <- struct{}{}; <-resume })
				p.reach(t, time.Hour)
				select {
				case <-entered:
				default:
					close(resume)
					t.Fatal("old callback not paused between its read and its rearm")
				}
				if p.currentRunner().Pending() != 0 {
					close(resume)
					t.Fatal("a timer is armed while the old callback is held")
				}
				if action == "replacement-fired" {
					p.move(t, 2*time.Hour)
					p.reach(t, 2*time.Hour)
					if p.sends(t) != 1 || p.currentRunner().Pending() != 0 {
						t.Error("replacement did not fire and drain")
					}
				} else {
					other := buildPendingSchedule(t, "other", domain.ScheduleKindSendText, "fixture", p.start.Add(5*time.Hour), p.start)
					p.currentRunner().Schedule(other)
					p.currentRunner().Cancel("default", "other")
				}
				close(resume)
				synctest.Wait()
				if action == "replacement-fired" {
					if p.sends(t) != 1 || p.currentRunner().Pending() != 0 {
						t.Error("old callback installed a timer after the newer delivery")
					}
				} else if p.sends(t) != 0 || p.currentRunner().Pending() != 1 {
					t.Error("an unrelated mutation invalidated this row")
				}
				p.reach(t, 49*time.Hour)
				if p.sends(t) != 1 || p.currentRunner().Pending() != 0 {
					t.Error("want exactly one delivery and no timer left")
				}
			})
		})
	}
}

// snapshotStore pauses Start after it copied the pending rows, with no store
// lock held: the gap between ListPending and arming the rows. The daemon
// already serves REST in that gap (cmd/wad/main.go starts it before the
// runner).
type snapshotStore struct {
	*fakeScheduledStore
	copied chan struct{}
	resume chan struct{}
}

func (s *snapshotStore) ListPending(ctx context.Context, profile string) ([]domain.ScheduledSend, error) {
	rows, err := s.fakeScheduledStore.ListPending(ctx, profile)
	close(s.copied)
	<-s.resume
	return rows, err
}

// A move or a cancel that lands while Start is loading owns the row. Startup
// must not replace the new timer with the old snapshot, nor revive a
// cancelled row.
func TestScheduleStartupKeepsAMoveMadeDuringLoad(t *testing.T) {
	for _, action := range []string{"after-start", "during-start", "cancel-during-start"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				ctx := app.WithRemoteCaller(t.Context(), app.TransportREST)
				store := &snapshotStore{newFakeScheduledStore(), make(chan struct{}), make(chan struct{})}
				row := buildPendingSchedule(t, "s1", domain.ScheduleKindSendText, "fixture", now.Add(49*time.Hour), now)
				if err := store.Put(t.Context(), row); err != nil {
					t.Fatal(err)
				}
				sender := &sentSender{}
				safety := app.NewSafetyPipeline(allowAll{}, app.NewRateLimiter(now.Add(-30*24*time.Hour)))
				// Every wake in this test is due or cancelled. No rearm is involved.
				firer := app.NewScheduleFirer(app.ScheduleFirerConfig{Store: store, Sender: sender, Safety: safety})
				runner := app.NewScheduleRunner(store, "default", firer.Fire)
				d := app.NewDispatcher(app.DispatcherConfig{
					Events: blockingEvents{}, Safety: safety, Audit: nopAudit{}, Profile: "default",
					Scheduled: store, ScheduleRunner: runner,
				})
				defer func() { runner.Stop(); _ = d.Close() }()
				started := make(chan error, 1)
				go func() { started <- runner.Start(t.Context()) }()
				<-store.copied
				finish := func() {
					close(store.resume)
					if err := <-started; err != nil {
						t.Fatal(err)
					}
				}
				if action == "after-start" {
					finish()
				}
				method, params, want := "schedule.update", fmt.Sprintf(`{"id":"s1","fireAt":%d}`, now.Add(2*time.Hour).Unix()), 1
				if action == "cancel-during-start" {
					method, params, want = "schedule.cancel", `{"id":"s1"}`, 0
				}
				_, err := d.Handle(ctx, method, json.RawMessage(params))
				if action != "after-start" {
					finish()
				}
				if err != nil {
					t.Fatal(err)
				}
				if runner.Pending() != want {
					t.Errorf("after Start: timers=%d want=%d", runner.Pending(), want)
				}
				for _, at := range []time.Duration{2*time.Hour - time.Second, 2*time.Hour + 5*time.Second, 49*time.Hour - time.Second, 49 * time.Hour} {
					<-time.After(time.Until(now.Add(at)))
					synctest.Wait()
					got, err := store.Get(t.Context(), "default", "s1")
					if err != nil || (want == 1 && !got.FireAt().Equal(now.Add(2*time.Hour))) || (want == 0 && got.State() != domain.ScheduleCancelled) {
						t.Fatalf("unexpected stored row: %v %v %v", err, got.FireAt(), got.State())
					}
					t.Logf("T+%v saved=+%v state=%s sends=%d timers=%d", at, got.FireAt().Sub(now), got.State(), sender.count(), runner.Pending())
					if at < 2*time.Hour && sender.count() != 0 {
						t.Error("early send")
					}
					if at >= 2*time.Hour && sender.count() != want {
						t.Errorf("at +%v: sends=%d want=%d", at, sender.count(), want)
					}
				}
			})
		})
	}
}
