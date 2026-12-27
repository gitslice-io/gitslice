package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/eventbus"
	"gitslice.io/gitslice/server/storage"
)

const (
	inlineWait       = 2 * time.Second
	inlineDrains     = 4
	eventLease       = time.Minute
	batchSize        = 50
	maxBatches       = 10
	historyKeep      = 30 * 24 * time.Hour
	drainWindow      = 30 * time.Second
	emitTimeout      = 5 * time.Second
	maxEventAttempts = 10
)

// pollInterval and pruneInterval are vars for deterministic wakeup tests.
var (
	pollInterval  = 30 * time.Second
	pruneInterval = time.Hour
)

// projectRefTimeout bounds opportunistic inline FileProjector execution during
// DrainOnce so a slow projection can never exhaust drainWindow or starve
// Mirrors / Automations fan-out. Overridable in tests.
var projectRefTimeout = 5 * time.Second

// Stores are what the dispatcher reads to fan out and describe events.
type Stores struct {
	Events       storage.EventStore
	DomainEvents storage.DomainEventStore
	Slices       storage.SliceStore
	Changesets   storage.ChangesetStore
	Checks       storage.CheckStore
	Issues       storage.IssueStore
	Auth         storage.AuthStore
}

// Options configure a Dispatcher.
type Options struct {
	// WebBaseURL is the web app's origin, for links in trigger payloads.
	WebBaseURL string
	// Triggers, when set, turns events into trigger runs too.
	Automations Automations
	// Mirrors, when set, queues and pushes slice Git mirrors.
	Mirrors Mirrors
	// ProjectRef runs registered commit-watermark FileProjectors for a landed ref.
	ProjectRef func(ctx context.Context, ref string) error
	// Gate pauses timer-driven polls while the server is idle.
	// Defaults to activity.Default when nil.
	Gate *activity.Gate
	// Coordinator serializes periodic event pruning across replicas when non-nil.
	Coordinator storage.LeaseCoordinator
	// Owner identifies this replica when acquiring singleton leases.
	Owner string
}

// Mirrors queues Git mirror pushes for recorded events and runs due ones.
type Mirrors interface {
	FanOut(ctx context.Context, event storage.Event) error
	Drain(ctx context.Context)
}

// Triggers turns recorded events into trigger runs and runs them.
type Automations interface {
	// MayHaveAutomations says whether events are worth resolving at once.
	MayHaveAutomations(ctx context.Context) bool
	// FanOut creates the event's trigger runs using pre-loaded entities and the
	// marshaled event envelope. It must be safe to repeat, and returns a non-nil
	// error only on transient storage failures that should retry via event lease.
	FanOut(ctx context.Context, event storage.Event, entities storage.EventEntities, envelope []byte) error
	// Drain sends and starts due runs and settles expired ones.
	Drain(ctx context.Context)
}

// Dispatcher fans recorded events out to triggers and Git mirrors.
type Dispatcher struct {
	stores       Stores
	opts         Options
	nudge        chan struct{}
	inline       chan struct{}
	inlineWG     sync.WaitGroup
	pendingRetry atomic.Bool
}

// NewDispatcher returns a dispatcher; call Run to fan out in the background.
func NewDispatcher(stores Stores, opts Options) *Dispatcher {
	opts.WebBaseURL = strings.TrimRight(opts.WebBaseURL, "/")
	return &Dispatcher{
		stores: stores,
		opts:   opts,
		nudge:  make(chan struct{}, 1),
		inline: make(chan struct{}, inlineDrains),
	}
}

// SetConsumers attaches the automation engine and Git mirror runner to the
// dispatcher during server wiring, before Run starts. This lets callers build
// event-wrapped stores (such as CheckStore) before constructing consumers that
// write through those wrapped stores, without circular proxy shims.
func (d *Dispatcher) SetConsumers(automations Automations, mirrors Mirrors) {
	d.opts.Automations = automations
	d.opts.Mirrors = mirrors
}

// SetProjectRef attaches the commit-watermark FileProjector runner callback to
// run immediately when commits land (backed by durable checkpoints + bgloop).
func (d *Dispatcher) SetProjectRef(fn func(ctx context.Context, ref string) error) {
	d.opts.ProjectRef = fn
}

// Emit records an event and fans it out (see Flush).
func (d *Dispatcher) Emit(ctx context.Context, event storage.Event) {
	emitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), emitTimeout)
	_, err := d.stores.Events.AppendEvent(emitCtx, event)
	cancel()
	if err != nil {
		slog.WarnContext(ctx, "event not recorded", "event", event.Kind, "changeset", event.ChangesetID, "error", err)
		return
	}
	d.Flush(ctx)
}

// Flush fans out recorded events now, waiting up to two seconds so
// request-driven hosts make progress before their CPU is throttled, when a
// trigger is likely to run. Otherwise it only nudges the background loop, so a
// request that records an event doesn't wait for mirrors.
func (d *Dispatcher) Flush(ctx context.Context) {
	if d.opts.Automations == nil && d.opts.Mirrors == nil && d.opts.ProjectRef == nil {
		return
	}
	if d.opts.Automations == nil || !d.opts.Automations.MayHaveAutomations(ctx) {
		d.Nudge()
		return
	}
	select {
	case d.inline <- struct{}{}:
	default:
		d.Nudge()
		return
	}
	done := make(chan struct{})
	d.inlineWG.Add(1)
	go func() {
		defer d.inlineWG.Done()
		defer func() {
			<-d.inline
			close(done)
		}()
		drainCtx, cancel := context.WithTimeout(authctx.WithoutAuth(context.WithoutCancel(ctx)), drainWindow)
		defer cancel()
		d.drainLogged(drainCtx)
	}()
	timer := time.NewTimer(inlineWait)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
}

// Close waits for any in-flight inline Flush goroutines to finish before
// shutdown closes the database pool.
func (d *Dispatcher) Close(ctx context.Context) error {
	if d == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		d.inlineWG.Wait()
		close(done)
	}()
	if ctx == nil {
		<-done
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Nudge asks the background loop to drain now.
func (d *Dispatcher) Nudge() {
	select {
	case d.nudge <- struct{}{}:
	default:
	}
}

type waitOutcome int

const (
	waitCanceled waitOutcome = iota
	waitActive
	waitNudged
)

// Run drains until ctx ends: on a nudge, every 30 seconds for trigger and
// mirror retries, and prunes completed events every hour. Every idle wait is
// interruptible by Nudge() so scheduled events or inbound webhooks wake an
// idle deployment immediately rather than starving behind gate().Wait(ctx).
func (d *Dispatcher) Run(ctx context.Context) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	prune := time.NewTicker(pruneInterval)
	defer prune.Stop()
	if d.waitActiveOrNudge(ctx) == waitCanceled {
		return
	}
	d.drainLogged(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-prune.C:
			outcome := d.waitActiveOrNudge(ctx)
			if outcome == waitCanceled {
				return
			}
			if outcome == waitNudged {
				break
			}
			storage.WithLease(ctx, d.opts.Coordinator, "event_prune", d.opts.Owner, 2*time.Minute, func(leaseCtx context.Context) {
				if err := d.stores.Events.PruneEvents(leaseCtx, time.Now().Add(-historyKeep)); err != nil && leaseCtx.Err() == nil {
					slog.Warn("prune events", "error", err)
				}
				if d.stores.DomainEvents != nil {
					if err := d.stores.DomainEvents.PruneDomainEvents(leaseCtx, time.Now().UTC().Add(-eventbus.DefaultRetention)); err != nil && leaseCtx.Err() == nil {
						slog.Warn("prune domain events", "error", err)
					}
				}
			})
			continue
		case <-ticker.C:
			// Retries wait for the server to be in use (internal/activity) when
			// no failed events are awaiting lease expiry so an idle server leaves
			// the database alone, while transient retryable events and nudges
			// (such as scheduled ticks) are never starved by idle sleep.
			if !d.pendingRetry.Load() {
				if d.waitActiveOrNudge(ctx) == waitCanceled {
					return
				}
			}
		case <-d.nudge:
		}
		d.drainLogged(ctx)
	}
}

func (d *Dispatcher) gate() *activity.Gate {
	if d.opts.Gate != nil {
		return d.opts.Gate
	}
	return activity.Default
}

func (d *Dispatcher) waitActiveOrNudge(ctx context.Context) waitOutcome {
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	active := make(chan error, 1)
	go func() {
		active <- d.gate().Wait(waitCtx)
	}()
	select {
	case <-ctx.Done():
		cancel()
		<-active
		return waitCanceled
	case <-d.nudge:
		cancel()
		<-active
		return waitNudged
	case err := <-active:
		if err != nil {
			return waitCanceled
		}
		return waitActive
	}
}

func (d *Dispatcher) drainLogged(ctx context.Context) {
	if err := d.DrainOnce(ctx); err != nil && ctx.Err() == nil {
		slog.Warn("event drain", "error", err)
	}
}

// DrainOnce fans out recorded events and drains their consumers.
func (d *Dispatcher) DrainOnce(ctx context.Context) error {
	hadTransientErr := false
	claimedAny := false
	for range maxBatches {
		events, err := d.stores.Events.ClaimEvents(ctx, batchSize, eventLease)
		if err != nil {
			return fmt.Errorf("claim events: %w", err)
		}
		if len(events) == 0 {
			break
		}
		claimedAny = true
		for _, event := range events {
			var transientErr error
			if d.opts.ProjectRef != nil && (event.Kind == storage.EventChangesetSubmitted || event.Kind == storage.EventPush) {
				targetRef := strings.TrimSpace(event.TargetRef)
				if targetRef == "" {
					targetRef = storage.DefaultTargetRef
				}
				projCtx, projCancel := context.WithTimeout(ctx, projectRefTimeout)
				err := d.opts.ProjectRef(projCtx, targetRef)
				projCancel()
				if err != nil {
					// ProjectRef is an opportunistic low-latency trigger backed by
					// durable commit-watermark checkpoints and its own background
					// runner; log and continue so slow/failing projections never
					// cancel or stall Mirrors / Automations fan-out.
					slog.Warn("file projector fan-out", "event", event.ID, "kind", event.Kind, "ref", targetRef, "error", err)
				}
			}
			if d.opts.Mirrors != nil {
				if err := d.opts.Mirrors.FanOut(ctx, event); err != nil {
					slog.Warn("mirror fan-out", "event", event.ID, "kind", event.Kind, "error", err)
					if !errors.Is(err, storage.ErrNotFound) {
						transientErr = err
					}
				}
			}
			if d.opts.Automations != nil {
				ec, err := d.loadContext(ctx, event)
				if err != nil {
					slog.Warn("event context", "event", event.ID, "kind", event.Kind, "error", err)
					if !errors.Is(err, storage.ErrNotFound) && transientErr == nil {
						transientErr = err
					}
				} else if envelope, err := json.Marshal(d.payload(event, ec)); err != nil {
					slog.Warn("marshal event payload", "event", event.ID, "error", err)
				} else if err := d.opts.Automations.FanOut(ctx, event, ec.entities(), envelope); err != nil {
					slog.Warn("automation fan-out", "event", event.ID, "kind", event.Kind, "error", err)
					if !errors.Is(err, storage.ErrNotFound) && transientErr == nil {
						transientErr = err
					}
				}
			}
			if transientErr != nil {
				hadTransientErr = true
				// Record the failure attempt; dead-letters after maxEventAttempts
				// so poisoned events never starve batch capacity forever.
				if ferr := d.stores.Events.FailEvent(ctx, event.ID, transientErr.Error(), maxEventAttempts); ferr != nil {
					slog.Warn("fail event", "event", event.ID, "error", ferr)
				}
				continue
			}
			if err := d.stores.Events.CompleteEvent(ctx, event.ID); err != nil {
				slog.Warn("complete event", "event", event.ID, "error", err)
			}
		}
		if len(events) < batchSize {
			break
		}
	}
	if hadTransientErr {
		d.pendingRetry.Store(true)
	} else if claimedAny {
		d.pendingRetry.Store(false)
	}
	if d.opts.Automations != nil {
		d.opts.Automations.Drain(ctx)
	}
	if d.opts.Mirrors != nil {
		d.opts.Mirrors.Drain(ctx)
	}
	return nil
}
