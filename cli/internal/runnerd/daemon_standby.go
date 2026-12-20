package runnerd

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type DetachResult int

const (
	DetachDone DetachResult = iota
	DetachLater
	DetachUnsupported
)

func (d *Daemon) ChecksIdle() bool {
	if d.activeWorkCount.Load() > 0 || d.activeCheckHandlers.Load() > 0 || d.HasEventSubscribers() || (d.ExternalBusy != nil && d.ExternalBusy()) {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.checkRuns) == 0 && len(d.checkRunOutboxes) == 0
}

func (d *Daemon) runDetachWatch(ctx context.Context) {
	every := DetachCheckEvery
	if d.DetachAfter < every*2 {
		every = max(d.DetachAfter/2, time.Millisecond)
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	idleSince := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if !d.ChecksIdle() {
				idleSince = now
				continue
			}
			if now.Sub(idleSince) < d.DetachAfter {
				continue
			}
			switch d.TryDetach(ctx) {
			case DetachDone, DetachUnsupported:
				return
			default:
				idleSince = now
			}
		}
	}
}

func (d *Daemon) TryDetach(ctx context.Context) DetachResult {
	d.DoorbellOpen.Store(false)
	resp, err := d.standbyPollRPC(ctx)
	switch {
	case IsStandbyUnsupported(err):
		d.StandbyUnsupported.Store(true)
		d.say("the server does not take detached runners; staying connected")
		return DetachUnsupported
	case err != nil:
		return DetachLater
	case resp.GetPending():
		d.notifyCLIUpdate(resp.GetLatestCliVersion())
		return DetachLater
	}
	d.notifyCLIUpdate(resp.GetLatestCliVersion())
	d.mu.Lock()
	if !d.ChecksIdleLocked() {
		d.mu.Unlock()
		return DetachLater
	}
	d.Detaching.Store(true)
	d.mu.Unlock()
	if err := d.sendDaemonMessage(ctx, DetachDaemonMessage()); err != nil {
		d.Detaching.Store(false)
		return DetachLater
	}
	return DetachDone
}

// ChecksIdleLocked must be called with d.mu held.
func (d *Daemon) ChecksIdleLocked() bool {
	if d.activeWorkCount.Load() > 0 || d.activeCheckHandlers.Load() > 0 || d.HasEventSubscribers() || (d.ExternalBusy != nil && d.ExternalBusy()) {
		return false
	}
	return len(d.checkRuns) == 0 && len(d.checkRunOutboxes) == 0
}

// WakeStandby nudges a detached runner out of Standby immediately (for example
// when a local CLI watcher attaches to the runner events socket).
func (d *Daemon) WakeStandby() {
	if d == nil || d.wakeStandby == nil {
		return
	}
	select {
	case d.wakeStandby <- struct{}{}:
	default:
	}
}

func (d *Daemon) notifyStandbyChange() {
	if d != nil && d.OnStandbyChange != nil {
		d.OnStandbyChange()
	}
}

func (d *Daemon) Standby(ctx context.Context) error {
	d.say(fmt.Sprintf("idle for %s: detached from the server; polling for queued checks (it connects again when one is queued)", d.DetachAfter))
	d.notifyStandbyChange()
	failures := 0
	var bell *DoorbellListener
	defer func() { bell.Stop() }()
	for {
		sentDoorbellOpen := bell.IsConnected()
		d.DoorbellOpen.Store(sentDoorbellOpen)
		resp, err := d.standbyPollRPC(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		wait := StandbyPollDefault
		switch {
		case IsStandbyUnsupported(err):
			d.StandbyUnsupported.Store(true)
			d.say("the server does not take detached runners: connecting")
			return nil
		case err != nil:
			failures++
			d.ClosePollConnection()
			wait = StandbyRetryWait(failures)
			d.say(fmt.Sprintf("standby poll failed: %v; trying again in %s", err, wait.Round(time.Second)))
		case resp.GetPending():
			d.notifyCLIUpdate(resp.GetLatestCliVersion())
			d.say("a check is queued: connecting")
			d.notifyStandbyChange()
			return nil
		default:
			d.notifyCLIUpdate(resp.GetLatestCliVersion())
			failures = 0
			if resp.GetPollAfterMs() > 0 {
				wait = time.Duration(resp.GetPollAfterMs()) * time.Millisecond
			}
			wait = min(max(wait, StandbyPollMin), StandbyPollMax)
			if url, token := resp.GetDoorbellUrl(), resp.GetDoorbellToken(); url != "" && token != "" && !DoorbellDisabled() {
				requireTLS := d.Host.usesNonLoopbackTLS(d.Host.ServerAddr)
				if bell == nil {
					bell = ListenDoorbellWithTLS(ctx, url, token, requireTLS, d.Host.insecureFromContext, d.say)
					bell.WaitReady(ctx, DoorbellInitialReadyWait)
				} else {
					bell.UpdateWithTLS(url, token, requireTLS)
				}
				d.DoorbellOpen.Store(bell.IsConnected())
				if !sentDoorbellOpen && bell.IsConnected() {
					// The poll above reported DoorbellOpen=false, so the server
					// cleared standby_until and expects a short poll. Confirm
					// DoorbellOpen=true immediately so the server extends
					// standby_until (and catches any run queued while the
					// doorbell dialed) before sleeping for SafetyPollAfterMs.
					continue
				}
				if sentDoorbellOpen && bell.IsConnected() && resp.GetSafetyPollAfterMs() > 0 {
					wait = time.Duration(resp.GetSafetyPollAfterMs()) * time.Millisecond
				}
			}
			// Completely idle in standby (no active checks, no open stream):
			// safe point to check for and install a newer gs release.
			if d.tryAutoUpgrade(ctx) {
				return ErrUpgradeRestart
			}
		}
		if override, ok := StandbyPollOverride(); ok && !bell.IsConnected() {
			wait = override
			if failures > 1 {
				wait = min(override<<min(failures-1, 8), StandbyPollMax)
			}
		}
		wait += time.Duration(rand.Int63n(int64(wait/10) + 1))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-d.wakeStandby:
			d.say("local event watcher attached: connecting")
			return nil
		case <-time.After(wait):
		case <-bell.Woken():
			d.say("the doorbell rang: polling")
			d.notifyStandbyChange()
		case <-bell.Dropped():
		}
	}
}

func (d *Daemon) standbyPollRPC(ctx context.Context) (*corev1.StandbyPollResponse, error) {
	if d.StandbyPollFn != nil {
		return d.StandbyPollFn(ctx)
	}
	conn, err := d.pollConnection()
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(d.Host.authContext(ctx), StandbyCallTimeout)
	defer cancel()
	version := strings.TrimSpace(d.Host.Version)
	if version == "" {
		version = "dev"
	}
	runtimes := DetectContainerRuntimes()
	allowHostExec := !checkexec.RequireContainerChecks()
	runtimeName := strings.TrimSpace(d.Runtime)
	if runtimeName == "" {
		runtimeName = AutomationRuntimeName
	}
	req := &corev1.StandbyPollRequest{
		Name:              ResolvedRunnerName(d.Name),
		Runtime:           runtimeName,
		Version:           version,
		ContainerRuntimes: runtimes,
		AllowHostExec:     allowHostExec,
		InstanceId:        d.InstanceID,
		DoorbellOpen:      d.DoorbellOpen.Load(),
		Metadata:          CollectRunnerMetadata(d.Labels, runtimes, allowHostExec, cap(d.CheckSlots)),
	}
	resp, err := corev1.NewRunnerServiceClient(conn).StandbyPoll(callCtx, req)
	if status.Code(err) == codes.Unimplemented {
		return corev1.NewAgentServiceClient(conn).StandbyPoll(callCtx, req)
	}
	return resp, err
}

func (d *Daemon) pollConnection() (*grpc.ClientConn, error) {
	d.pollMu.Lock()
	defer d.pollMu.Unlock()
	if d.pollConn != nil {
		return d.pollConn, nil
	}
	conn, err := d.Host.dialLazy(d.Host.ServerAddr)
	if err != nil {
		return nil, err
	}
	d.pollConn = conn
	return conn, nil
}

func (d *Daemon) ClosePollConnection() {
	d.pollMu.Lock()
	defer d.pollMu.Unlock()
	if d.pollConn != nil {
		_ = d.pollConn.Close()
		d.pollConn = nil
	}
}

func (d *Daemon) say(line string) {
	if d.Quiet || d.Host.Stderr == nil {
		return
	}
	fmt.Fprintln(d.Host.Stderr, line)
}

func DetachAfterFor(detachSet bool, detachAfter time.Duration) (time.Duration, error) {
	if detachSet {
		if detachAfter < 0 {
			return 0, NewError("invalid_args", "--detach-after must not be negative", "Use 0 to stay connected.")
		}
		return detachAfter, nil
	}
	if value := strings.TrimSpace(os.Getenv("GITSLICE_RUNNER_DETACH_AFTER")); value != "" {
		parsed, err := time.ParseDuration(value)
		if err != nil || parsed < 0 {
			return 0, NewError("invalid_args", "GITSLICE_RUNNER_DETACH_AFTER is not a duration: "+value, "Use a value like 2m, or 0 to stay connected.")
		}
		return parsed, nil
	}
	return DefaultDetachAfter, nil
}
