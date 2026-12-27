package server

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestRunPeriodicRespectsActivityGate(t *testing.T) {
	for _, tc := range []struct {
		name         string
		runImmediate bool
	}{
		{name: "immediate", runImmediate: true},
		{name: "deferred", runImmediate: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := activity.NewIdle(time.Minute)
			app := &App{gate: gate}

			var calls atomic.Int32
			ran := make(chan struct{}, 1)

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				app.runPeriodic(ctx, 10*time.Millisecond, tc.runImmediate, func() bool {
					if calls.Add(1) == 1 {
						select {
						case ran <- struct{}{}:
						default:
						}
					}
					return true
				})
			}()

			// While the activity gate is idle, step must never fire.
			select {
			case <-ran:
				cancel()
				<-done
				t.Fatalf("runPeriodic invoked step while activity gate was idle")
			case <-time.After(40 * time.Millisecond):
			}
			if got := calls.Load(); got != 0 {
				cancel()
				<-done
				t.Fatalf("calls while idle = %d, want 0", got)
			}

			// Waking the gate allows the periodic worker to run promptly.
			endReq := gate.Begin()
			defer endReq()

			select {
			case <-ran:
			case <-time.After(2 * time.Second):
				cancel()
				<-done
				t.Fatalf("timed out waiting for runPeriodic after waking activity gate")
			}

			cancel()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatalf("runPeriodic did not exit on context cancel")
			}
		})
	}
}

func TestRunPeriodicStopsWhenStepReturnsFalse(t *testing.T) {
	t.Run("immediate_stop", func(t *testing.T) {
		app := &App{gate: activity.NewAlwaysAwake()}
		var calls atomic.Int32
		done := make(chan struct{})
		go func() {
			defer close(done)
			app.runPeriodic(context.Background(), time.Hour, true, func() bool {
				calls.Add(1)
				return false
			})
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("runPeriodic did not exit when immediate step returned false")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
	})

	t.Run("tick_stop", func(t *testing.T) {
		app := &App{gate: activity.NewAlwaysAwake()}
		var calls atomic.Int32
		done := make(chan struct{})
		go func() {
			defer close(done)
			app.runPeriodic(context.Background(), 5*time.Millisecond, false, func() bool {
				return calls.Add(1) < 2
			})
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("runPeriodic did not exit when tick step returned false")
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("calls = %d, want 2", got)
		}
	})
}

func TestRunAutomationSchedulerTicksWhileIdleAndExitsOnCancel(t *testing.T) {
	prevInterval := automationScheduleTickInterval
	automationScheduleTickInterval = 15 * time.Millisecond
	defer func() { automationScheduleTickInterval = prevInterval }()

	ctx := context.Background()
	mem := memory.New()
	dueAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	if err := mem.Automations.SyncFolderSchedules(ctx, "acme", "/acme", []storage.AutomationSchedule{{
		Account:      "acme",
		Folder:       "/acme",
		AutomationID: "nightly",
		CronExpr:     "0 9 * * *",
		Timezone:     "UTC",
		NextFireAt:   dueAt,
	}}); err != nil {
		t.Fatalf("SyncFolderSchedules: %v", err)
	}

	nudged := make(chan struct{}, 4)
	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
	}, automations.Options{
		NudgeDispatcher: func() {
			select {
			case nudged <- struct{}{}:
			default:
			}
		},
	})

	app := &App{
		gate:             activity.NewIdle(time.Hour),
		automationEngine: engine,
	}

	loopCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		app.runAutomationScheduler(loopCtx)
	}()

	select {
	case <-nudged:
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for runAutomationScheduler to claim due schedule while idle")
	}

	events, err := mem.Events.ClaimEvents(ctx, 10, time.Minute)
	if err != nil || len(events) != 1 || events[0].Kind != storage.EventSchedule {
		cancel()
		<-done
		t.Fatalf("ClaimEvents = (%+v, %v), want 1 schedule event", events, err)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runAutomationScheduler did not stop on context cancel")
	}
}
