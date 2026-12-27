package service

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/doorbell"
	"gitslice.io/gitslice/server/internal/pubsub"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RunnerService manages remote automation/CI daemons (Connect, StandbyPoll,
// ListDaemons, RenameDaemon, ExposeDaemon, UnexposeDaemon).
type RunnerService struct {
	Auth          storage.AuthStore
	Slices        storage.SliceStore
	Agents        storage.AgentStore
	Changesets    storage.ChangesetStore
	Repository    storage.RepositoryStore
	Checks        storage.CheckStore
	Automations   storage.AutomationStore
	Notifications storage.NotificationStore
	Releases      storage.ReleaseStore
	ObjectStore   ObjectStore

	hub           *runnerhub.Hub
	checkLogs     *pubsub.Hub[*corev1.CheckRunLog]
	watch         *notification.WatchHub
	dispatcher    *checkDispatcher
	changesets    *ChangesetService
	automationSvc *AutomationService
	serverAddr    string
	// doorbell wakes daemons waiting on standby (design/32 layer 1).
	doorbell          *doorbell.Client
	gate              *activity.Gate
	bus               clusterbus.Bus
	leases            storage.LeaseCoordinator
	nodeID            string
	onCommitPublished func(targetRef string)

	cliUpdateMu        sync.RWMutex
	latestCLIVersion   string
	latestCLICheckedAt time.Time

	eventsConnsMu sync.Mutex
	eventsConns   map[*runnerhub.DaemonConn]struct{}

	standbyMu      sync.Mutex
	standbyDaemons map[string]standbyDaemonState

	runnerNotifyMu    sync.Mutex
	runnerNotifyState map[string]runnerNotifyRecord

	ringWG sync.WaitGroup
}

type runnerNotifyRecord struct {
	fingerprint string
	lastEmitAt  time.Time
}

const runnerHeartbeatNotifyThrottle = 30 * time.Second

func runnerStateFingerprint(d *corev1.AgentDaemon) string {
	if d == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(strings.TrimSpace(d.GetStatus()))
	b.WriteByte('|')
	b.WriteString(strings.TrimSpace(d.GetVersion()))
	b.WriteByte('|')
	b.WriteString(strings.TrimSpace(d.GetDisplayName()))
	b.WriteByte('|')
	b.WriteString(strings.Join(d.GetLabels(), ","))
	if m := d.GetMetadata(); m != nil {
		fmt.Fprintf(&b, "|%s|%s|%s|%d|%d|%d|%t|%d|%s|%s|%s",
			m.GetOs(), m.GetArch(), m.GetOsVersion(),
			m.GetCpuCores(), m.GetMemoryBytes(),
			m.GetDiskFreeBytes()/(64<<20), // 64 MiB buckets avoid noisy per-poll churn
			m.GetAllowHostExec(), m.GetCheckConcurrency(),
			strings.Join(m.GetContainerRuntimes(), ","),
			strings.Join(m.GetLabels(), ","),
			strings.Join(m.GetAgentHarnesses(), ","),
		)
		fmt.Fprintf(&b, "|%s|%d|%d|%d|%d",
			m.GetAgentSandbox(),
			m.GetCheckCacheMaxBytes(), m.GetCheckCacheUsedBytes(),
			m.GetBuilderCacheMaxBytes(), m.GetBuilderCacheUsedBytes(),
		)
	}
	return b.String()
}

// notifyRunnerUpdated fans out a "runner.updated" WatchHub signal to the
// runner's owning account and any account whose CI pool includes daemonID.
func (s *RunnerService) notifyRunnerUpdated(ctx context.Context, account, daemonID string) {
	if s == nil || s.watch == nil {
		return
	}
	daemonID = strings.TrimSpace(daemonID)
	if daemonID == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	seen := make(map[string]struct{}, 2)
	emit := func(acct string) {
		acct = strings.ToLower(strings.TrimSpace(acct))
		if acct == "" {
			return
		}
		if _, dup := seen[acct]; dup {
			return
		}
		seen[acct] = struct{}{}
		s.watch.NotifyRunner(nctx, acct, daemonID, "runner.updated")
	}
	if strings.TrimSpace(account) != "" {
		emit(account)
	} else if s.Agents != nil {
		if d, err := s.Agents.GetDaemon(nctx, daemonID); err == nil && d != nil {
			emit(d.GetAccount())
		}
	}
	if s.Slices != nil {
		if acctsByDaemon, err := s.Slices.ListAccountsByCIDaemon(nctx, []string{daemonID}); err == nil {
			for _, acct := range acctsByDaemon[daemonID] {
				emit(acct)
			}
		}
	}
}

// sendToAccountRunners delivers msg ONLY to locally connected daemons in s.hub
// that belong to, are enrolled/exposed for, or are owned by an admin of account.
// It never broadcasts across tenant boundaries.
func (s *RunnerService) sendToAccountRunners(ctx context.Context, account string, msg *corev1.ServerMessage) {
	if s == nil || s.hub == nil || msg == nil {
		return
	}
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" {
		return
	}
	onlineIDs := s.hub.OnlineDaemonIDs()
	if len(onlineIDs) == 0 {
		return
	}
	if s.Agents == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	daemonsByID, err := s.Agents.GetDaemonsByIDs(checkCtx, onlineIDs)
	if err != nil {
		return
	}
	owners, _ := s.Agents.DaemonSubjects(checkCtx, onlineIDs)
	for _, daemonID := range onlineIDs {
		daemon := daemonsByID[daemonID]
		if daemon == nil {
			continue
		}
		enrolled, exposed := daemonAuthorizedForAccount(checkCtx, daemon, account, s.Agents, s.Slices)
		authorized := enrolled || exposed
		if !authorized && s.Slices != nil {
			if ciSlices, serr := s.Slices.ListByCIDaemon(checkCtx, []string{daemonID}); serr == nil {
				for _, sl := range ciSlices {
					if sl != nil && strings.EqualFold(strings.TrimSpace(sl.GetRef().GetAccount()), account) {
						authorized = true
						break
					}
				}
			}
		}
		if !authorized && s.Auth != nil {
			if ownerID := strings.TrimSpace(owners[daemonID]); ownerID != "" {
				if isAdmin, aerr := canAuthorizeAccount(checkCtx, s.Auth, ownerID, account, authz.ActionAdmin); aerr == nil && isAdmin {
					authorized = true
				}
			}
		}
		if !authorized {
			continue
		}
		for _, conn := range s.hub.Conns(daemonID) {
			conn.TrySend(msg)
		}
	}
}

func (s *RunnerService) deliverRunnerJobReadyLocal(ctx context.Context, account, runID, action string) {
	if s == nil || strings.TrimSpace(account) == "" || strings.TrimSpace(runID) == "" {
		return
	}
	s.sendToAccountRunners(ctx, account, &corev1.ServerMessage{
		Payload: &corev1.ServerMessage_RunnerJobReady{
			RunnerJobReady: &corev1.RunnerJobReady{
				Account: account,
				RunId:   runID,
				Action:  action,
			},
		},
	})
}

func (s *RunnerService) deliverCancelAutomationRunLocal(ctx context.Context, account, runID, reason string) {
	if s == nil || strings.TrimSpace(account) == "" || strings.TrimSpace(runID) == "" {
		return
	}
	s.sendToAccountRunners(ctx, account, &corev1.ServerMessage{
		Payload: &corev1.ServerMessage_CancelAutomationRun{
			CancelAutomationRun: &corev1.CancelAutomationRun{
				RunId:  runID,
				Reason: reason,
			},
		},
	})
}

// NotifyRunnerJobReady pushes a RunnerJobReady notice only to daemons
// authorized for queued.Account on this replica and peer replicas via clusterbus,
// and rings detached standby runners for queued.
func (s *RunnerService) NotifyRunnerJobReady(ctx context.Context, queued storage.AutomationRun) {
	if s == nil {
		return
	}
	account := strings.ToLower(strings.TrimSpace(queued.Account))
	if account == "" || strings.TrimSpace(queued.ID) == "" {
		return
	}
	s.deliverRunnerJobReadyLocal(ctx, account, queued.ID, queued.Action)
	s.wakeAutomationRunners(ctx, queued)
	publishClusterSignal(ctx, s.bus, clusterbus.Signal{
		Kind:   clusterbus.KindRunnerJobReady,
		Target: account,
		Ref:    queued.ID + "|" + queued.Action,
	})
}

// NotifyCancelAutomationRun pushes a CancelAutomationRun notice only to daemons
// authorized for canceled.Account on this replica and peer replicas via clusterbus.
func (s *RunnerService) NotifyCancelAutomationRun(ctx context.Context, canceled storage.AutomationRun, reason string) {
	if s == nil {
		return
	}
	account := strings.ToLower(strings.TrimSpace(canceled.Account))
	if account == "" || strings.TrimSpace(canceled.ID) == "" {
		return
	}
	s.deliverCancelAutomationRunLocal(ctx, account, canceled.ID, reason)
	publishClusterSignal(ctx, s.bus, clusterbus.Signal{
		Kind:   clusterbus.KindCancelAutomationRun,
		Target: account,
		Ref:    canceled.ID + "|" + reason,
	})
}

// WaitDoorbellRings waits for any in-flight background doorbell ring goroutines
// to exit (or until ctx is canceled).
func (s *RunnerService) WaitDoorbellRings(ctx context.Context) {
	if s == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		s.ringWG.Wait()
		close(done)
	}()
	if ctx == nil {
		<-done
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// notifyRunnerIfChanged emits "runner.updated" immediately when status, CLI
// version, labels, or host/cache/slot metadata changed since the last emission
// for daemon, or at most once per runnerHeartbeatNotifyThrottle otherwise.
func (s *RunnerService) notifyRunnerIfChanged(ctx context.Context, daemon *corev1.AgentDaemon) {
	if s == nil || s.watch == nil || daemon == nil || strings.TrimSpace(daemon.GetId()) == "" {
		return
	}
	fp := runnerStateFingerprint(daemon)
	now := time.Now()
	s.runnerNotifyMu.Lock()
	if s.runnerNotifyState == nil {
		s.runnerNotifyState = make(map[string]runnerNotifyRecord)
	}
	prev, seen := s.runnerNotifyState[daemon.GetId()]
	shouldEmit := !seen || prev.fingerprint != fp || now.Sub(prev.lastEmitAt) >= runnerHeartbeatNotifyThrottle
	if shouldEmit {
		s.runnerNotifyState[daemon.GetId()] = runnerNotifyRecord{fingerprint: fp, lastEmitAt: now}
	}
	s.runnerNotifyMu.Unlock()
	if shouldEmit {
		s.notifyRunnerUpdated(ctx, daemon.GetAccount(), daemon.GetId())
	}
}

func (s *RunnerService) activityGate() *activity.Gate {
	if s != nil && s.gate != nil {
		return s.gate
	}
	return activity.Default
}

// automationDaemonRuntime is the canonical runtime for a CI & automation runner
// daemon (gs runner start). ciDaemonRuntime ("ci") is accepted as a wire alias
// from older daemons. eventsDaemonRuntime ("events") is an event-listener-only
// daemon (gs runner start --events-only) that multiplexes push events without
// executing CI checks.
const (
	automationDaemonRuntime = "automation"
	ciDaemonRuntime         = "ci"
	eventsDaemonRuntime     = "events"
)

func isAutomationDaemonRuntime(runtime string) bool {
	return runtime == automationDaemonRuntime || runtime == ciDaemonRuntime
}

func isEventsOnlyDaemonRuntime(runtime string) bool {
	return runtime == eventsDaemonRuntime
}

// daemonAccountForSubject attributes a connecting daemon to the caller's
// personal account when they have one, or to the single account they
// administer when they do not. Non-admin organization members cannot claim an
// organization's daemon namespace.
func (s *RunnerService) daemonAccountForSubject(ctx context.Context, subjectID string) (string, error) {
	if s.Auth == nil {
		return "", nil
	}
	if personal := newSubjectDirectory(s.Auth).bestEffortUsername(ctx, subjectID); personal != "" {
		return personal, nil
	}
	accounts, err := s.Auth.ListSubjectAccountSlugs(ctx, subjectID)
	if err != nil {
		return "", grpcError(err)
	}
	var adminAccounts []string
	for _, raw := range accounts {
		acct := strings.TrimSpace(raw)
		if acct == "" {
			continue
		}
		ok, err := canAuthorizeAccount(ctx, s.Auth, subjectID, acct, authz.ActionAdmin)
		if err != nil {
			return "", err
		}
		if !ok {
			continue
		}
		if kind, err := s.Auth.AccountKind(ctx, acct); err == nil && kind == "personal" {
			return acct, nil
		}
		adminAccounts = append(adminAccounts, acct)
	}
	if len(adminAccounts) == 1 {
		return adminAccounts[0], nil
	}
	return "", status.Error(codes.PermissionDenied, "daemon registration requires a personal account or an unambiguous administered account")
}
