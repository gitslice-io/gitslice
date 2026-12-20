package service

import (
	"context"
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
