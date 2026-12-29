package workflow

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// checkDaemonLookInterval is how often a submit that waits on a required
// check looks at whether the runner that should execute it is online.
var checkDaemonLookInterval = 30 * time.Second

// CheckDaemonWatch tells someone waiting on a required check, once, that
// the self-hosted runner it is queued on is offline, so the wait is not silent.
// It says so again only after the runner came back online and went offline once more.
type CheckDaemonWatch struct {
	out      io.Writer
	authCtx  func(context.Context, workspace.UserConfig) context.Context
	lastLook time.Time
	told     map[string]bool // runner id -> said it is offline
	now      func() time.Time
}

// NewCheckDaemonWatch creates a CheckDaemonWatch writing offline runner notices to out.
// authCtx may be nil, in which case default Bearer token metadata is attached.
func NewCheckDaemonWatch(out io.Writer, authCtx func(context.Context, workspace.UserConfig) context.Context) *CheckDaemonWatch {
	return &CheckDaemonWatch{out: out, authCtx: authCtx, told: map[string]bool{}, now: time.Now}
}

// Look checks queued workflow runs on changesetID, at most once per
// checkDaemonLookInterval unless force is set (a new check to wait for).
// Lookup failures are ignored: this only adds diagnostic information to a wait.
func (w *CheckDaemonWatch) Look(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID, check string, force bool) {
	if w == nil || w.out == nil || conn == nil || strings.TrimSpace(changesetID) == "" || strings.TrimSpace(check) == "" {
		return
	}
	now := w.now()
	if !force && now.Sub(w.lastLook) < checkDaemonLookInterval {
		return
	}
	w.lastLook = now
	callCtx := (Deps{AuthContext: w.authCtx}).authContext(ctx, cfg)
	runsRes, err := corev1.NewWorkflowServiceClient(conn).ListRuns(callCtx, &corev1.ListRunsRequest{
		ChangesetId: strings.TrimSpace(changesetID),
		Phase:       "queued",
		Limit:       50,
	})
	if err != nil || len(runsRes.GetRuns()) == 0 {
		return
	}

	// Collect accounts for queued runs that have an assigned self-hosted runner.
	accounts := map[string]bool{}
	for _, run := range runsRes.GetRuns() {
		if run == nil || strings.TrimSpace(run.GetAssignedRunnerId()) == "" {
			continue
		}
		if acct := strings.TrimSpace(run.GetAccount()); acct != "" {
			accounts[acct] = true
		}
	}
	if len(accounts) == 0 {
		return
	}
	runnerClient := corev1.NewRunnerServiceClient(conn)
	runnersByID := map[string]*corev1.Runner{}
	for acct := range accounts {
		res, rerr := runnerClient.ListRunners(callCtx, &corev1.ListRunnersRequest{ForAccount: acct})
		if rerr != nil {
			continue
		}
		for _, r := range res.GetRunners() {
			if r != nil && strings.TrimSpace(r.GetId()) != "" {
				runnersByID[strings.TrimSpace(r.GetId())] = r
			}
		}
	}
	w.Note(runsRes.GetRuns(), runnersByID, check, now)
}

// Note inspects queued runs for check and emits a one-time offline notice if
// their assigned runner is offline.
func (w *CheckDaemonWatch) Note(runs []*corev1.WorkflowRun, runners map[string]*corev1.Runner, check string, now time.Time) {
	for _, run := range runs {
		if run == nil || !strings.EqualFold(strings.TrimSpace(run.GetPhase()), "queued") {
			continue
		}
		if !workflowNameMatches(run.GetWorkflowId(), check) {
			continue
		}
		runnerID := strings.TrimSpace(run.GetAssignedRunnerId())
		if runnerID == "" {
			continue
		}
		runner := runners[runnerID]
		if runner == nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(runner.GetStatus()), "online") {
			w.told[runnerID] = false
			continue
		}
		lastSeen := strings.TrimSpace(runner.GetLastSeenAt())
		if lastSeen == "" {
			continue
		}
		if w.told[runnerID] {
			continue
		}
		w.told[runnerID] = true
		name := clibase.FirstNonEmpty(runner.GetDisplayName(), runner.GetName(), run.GetAssignedRunnerName(), runnerID)
		fmt.Fprintf(w.out, "CI runner %s is offline%s; %q starts when it reconnects (or when another runner serves this slice)\n", name, LastSeenPhrase(lastSeen, now), check)
	}
}

// LastSeenPhrase renders " (last seen 18:56 UTC, 23m ago)".
func LastSeenPhrase(lastSeen string, now time.Time) string {
	seen, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(lastSeen))
	if err != nil {
		return ""
	}
	seen = seen.UTC()
	when := seen.Format("15:04 UTC")
	if seen.Format("2006-01-02") != now.UTC().Format("2006-01-02") {
		when = seen.Format("2006-01-02 15:04 UTC")
	}
	ago := now.Sub(seen)
	switch {
	case ago < time.Minute:
		return fmt.Sprintf(" (last seen %s)", when)
	case ago < time.Hour:
		return fmt.Sprintf(" (last seen %s, %dm ago)", when, int(ago.Minutes()))
	case ago < 48*time.Hour:
		return fmt.Sprintf(" (last seen %s, %dh ago)", when, int(ago.Hours()))
	default:
		return fmt.Sprintf(" (last seen %s, %dd ago)", when, int(ago.Hours()/24))
	}
}
