package storage

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// ParseRunnerStatsWindow validates and normalizes a stats window selector
// ("24h", "7d", or "30d"), returning the canonical label, total duration,
// and time-series bucket width.
func ParseRunnerStatsWindow(raw string) (canonical string, window time.Duration, bucket time.Duration, err error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "24h", "1d":
		return "24h", 24 * time.Hour, time.Hour, nil
	case "7d":
		return "7d", 7 * 24 * time.Hour, 24 * time.Hour, nil
	case "30d":
		return "30d", 30 * 24 * time.Hour, 24 * time.Hour, nil
	default:
		return "", 0, 0, fmt.Errorf("%w: unsupported stats window %q (use 24h, 7d, or 30d)", ErrInvalid, raw)
	}
}

type runTiming struct {
	run        *corev1.WorkflowRun
	createdAt  time.Time
	startedAt  time.Time
	finishedAt time.Time
	queueMS    int64
	hasQueue   bool
	runMS      int64
	hasRun     bool
	totalMS    int64
	hasTotal   bool
}

func extractRunTiming(r *corev1.WorkflowRun) runTiming {
	t := runTiming{run: r}
	if r == nil {
		return t
	}
	t.createdAt = parseRFC3339(r.GetCreatedAt())
	t.startedAt = parseRFC3339(r.GetStartedAt())
	t.finishedAt = parseRFC3339(r.GetFinishedAt())

	if !t.createdAt.IsZero() && !t.startedAt.IsZero() {
		if q := t.startedAt.Sub(t.createdAt).Milliseconds(); q >= 0 {
			t.queueMS = q
			t.hasQueue = true
		}
	}
	if r.GetPhase() == "completed" {
		if !t.startedAt.IsZero() && !t.finishedAt.IsZero() {
			if d := t.finishedAt.Sub(t.startedAt).Milliseconds(); d >= 0 {
				t.runMS = d
				t.hasRun = true
			}
		}
		if !t.createdAt.IsZero() && !t.finishedAt.IsZero() {
			if tot := t.finishedAt.Sub(t.createdAt).Milliseconds(); tot >= 0 {
				t.totalMS = tot
				t.hasTotal = true
			}
		}
	}
	return t
}

func parseRFC3339(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts.UTC()
	}
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts.UTC()
	}
	return time.Time{}
}

func percentileMS(sorted []int64, p float64) int64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return sorted[0]
	}
	if p == 0.5 && n%2 == 0 {
		return (sorted[n/2-1] + sorted[n/2]) / 2
	}
	idx := int(float64(n) * p)
	if idx >= n {
		idx = n - 1
	}
	if idx < 0 {
		idx = 0
	}
	return sorted[idx]
}

func meanMS(vals []int64) int64 {
	if len(vals) == 0 {
		return 0
	}
	var sum int64
	for _, v := range vals {
		sum += v
	}
	return sum / int64(len(vals))
}

func classifyWorkflowRunOutcome(r *corev1.WorkflowRun) string {
	if r == nil {
		return ""
	}
	switch r.GetPhase() {
	case "queued":
		return "queued"
	case "running", "waiting":
		return "running"
	case "completed":
		switch r.GetConclusion() {
		case "success", "skipped":
			return "passed"
		case "failure", "timed_out":
			return "failed"
		case "canceled":
			return "canceled"
		default:
			return "errored"
		}
	default:
		return ""
	}
}

// AggregateRunnerStatsSummary computes overall throughput and latency
// percentiles across all WorkflowRuns executed by a runner.
func AggregateRunnerStatsSummary(runs []*corev1.WorkflowRun) *corev1.RunnerStatsSummary {
	summary := &corev1.RunnerStatsSummary{}
	if len(runs) == 0 {
		return summary
	}
	var queueVals, runVals, totalVals []int64
	for _, r := range runs {
		if r == nil {
			continue
		}
		summary.TotalRuns++
		switch classifyWorkflowRunOutcome(r) {
		case "passed":
			summary.PassedRuns++
		case "failed":
			summary.FailedRuns++
		case "errored":
			summary.ErroredRuns++
		case "canceled":
			summary.CanceledRuns++
		case "running":
			summary.RunningRuns++
		case "queued":
			summary.QueuedRuns++
		}
		rt := extractRunTiming(r)
		if rt.hasQueue {
			queueVals = append(queueVals, rt.queueMS)
		}
		if rt.hasRun {
			runVals = append(runVals, rt.runMS)
			summary.TotalExecMs += rt.runMS
		}
		if rt.hasTotal {
			totalVals = append(totalVals, rt.totalMS)
		}
	}
	slices.Sort(queueVals)
	slices.Sort(runVals)
	slices.Sort(totalVals)

	summary.QueueP50Ms = percentileMS(queueVals, 0.50)
	summary.QueueP95Ms = percentileMS(queueVals, 0.95)
	summary.QueueMeanMs = meanMS(queueVals)
	summary.RunP50Ms = percentileMS(runVals, 0.50)
	summary.RunP95Ms = percentileMS(runVals, 0.95)
	summary.RunMeanMs = meanMS(runVals)
	summary.TotalP50Ms = percentileMS(totalVals, 0.50)
	summary.TotalP95Ms = percentileMS(totalVals, 0.95)
	summary.TotalMeanMs = meanMS(totalVals)
	return summary
}

// AggregateRunnerStatsSummaryByRunner groups workflow runs by assigned_runner_id.
func AggregateRunnerStatsSummaryByRunner(runs []*corev1.WorkflowRun) map[string]*corev1.RunnerStatsSummary {
	byRunner := make(map[string][]*corev1.WorkflowRun)
	for _, r := range runs {
		if r == nil {
			continue
		}
		id := strings.TrimSpace(r.GetAssignedRunnerId())
		if id == "" {
			continue
		}
		byRunner[id] = append(byRunner[id], r)
	}
	out := make(map[string]*corev1.RunnerStatsSummary, len(byRunner))
	for id, group := range byRunner {
		out[id] = AggregateRunnerStatsSummary(group)
	}
	return out
}

// BuildRunnerStats constructs the full GetRunnerStatsResponse across ALL
// WorkflowRuns executed by runner over window ("24h", "7d", or "30d").
func BuildRunnerStats(runner *corev1.Runner, runs []*corev1.WorkflowRun, window string, now time.Time, recentLimit int) (*corev1.GetRunnerStatsResponse, error) {
	canonical, dur, bucketSize, err := ParseRunnerStatsWindow(window)
	if err != nil {
		return nil, err
	}
	now = now.UTC()
	since := now.Add(-dur)
	if recentLimit <= 0 {
		recentLimit = 25
	}

	timings := make([]runTiming, 0, len(runs))
	for _, r := range runs {
		if r == nil {
			continue
		}
		rt := extractRunTiming(r)
		if !rt.createdAt.IsZero() && rt.createdAt.Before(since) && r.GetPhase() != "running" && r.GetPhase() != "queued" {
			continue
		}
		timings = append(timings, rt)
	}

	filtered := make([]*corev1.WorkflowRun, len(timings))
	for i, rt := range timings {
		filtered[i] = rt.run
	}
	summary := AggregateRunnerStatsSummary(filtered)

	type wfAcc struct {
		stat      *corev1.RunnerWorkflowStat
		queueVals []int64
		runVals   []int64
	}
	byWorkflow := map[string]*wfAcc{}
	for _, rt := range timings {
		wfID := strings.TrimSpace(rt.run.GetWorkflowId())
		if wfID == "" {
			wfID = "(unnamed)"
		}
		acc := byWorkflow[wfID]
		if acc == nil {
			acc = &wfAcc{stat: &corev1.RunnerWorkflowStat{WorkflowId: wfID}}
			byWorkflow[wfID] = acc
		}
		acc.stat.TotalRuns++
		switch classifyWorkflowRunOutcome(rt.run) {
		case "passed":
			acc.stat.PassedRuns++
		case "failed":
			acc.stat.FailedRuns++
		case "errored":
			acc.stat.ErroredRuns++
		case "canceled":
			acc.stat.CanceledRuns++
		}
		if rt.hasQueue {
			acc.queueVals = append(acc.queueVals, rt.queueMS)
		}
		if rt.hasRun {
			acc.runVals = append(acc.runVals, rt.runMS)
			acc.stat.TotalExecMs += rt.runMS
		}
	}
	wfStats := make([]*corev1.RunnerWorkflowStat, 0, len(byWorkflow))
	for _, acc := range byWorkflow {
		slices.Sort(acc.queueVals)
		slices.Sort(acc.runVals)
		acc.stat.QueueP50Ms = percentileMS(acc.queueVals, 0.50)
		acc.stat.QueueP95Ms = percentileMS(acc.queueVals, 0.95)
		acc.stat.RunP50Ms = percentileMS(acc.runVals, 0.50)
		acc.stat.RunP95Ms = percentileMS(acc.runVals, 0.95)
		wfStats = append(wfStats, acc.stat)
	}
	sort.Slice(wfStats, func(i, j int) bool {
		if wfStats[i].TotalRuns != wfStats[j].TotalRuns {
			return wfStats[i].TotalRuns > wfStats[j].TotalRuns
		}
		return wfStats[i].WorkflowId < wfStats[j].WorkflowId
	})

	bucketCount := int(dur / bucketSize)
	firstBucket := now.Truncate(bucketSize).Add(-time.Duration(bucketCount-1) * bucketSize)
	type bucketAcc struct {
		start     time.Time
		bucket    *corev1.RunnerStatsBucket
		queueVals []int64
		runVals   []int64
	}
	bucketAccs := make([]*bucketAcc, bucketCount)
	for i := 0; i < bucketCount; i++ {
		bs := firstBucket.Add(time.Duration(i) * bucketSize)
		bucketAccs[i] = &bucketAcc{
			start:  bs,
			bucket: &corev1.RunnerStatsBucket{BucketStart: bs.Format(time.RFC3339)},
		}
	}
	for _, rt := range timings {
		if rt.createdAt.IsZero() {
			continue
		}
		idx := int(rt.createdAt.Truncate(bucketSize).Sub(firstBucket) / bucketSize)
		if idx < 0 || idx >= bucketCount {
			continue
		}
		b := bucketAccs[idx]
		b.bucket.TotalRuns++
		switch classifyWorkflowRunOutcome(rt.run) {
		case "passed":
			b.bucket.PassedRuns++
		case "failed":
			b.bucket.FailedRuns++
		case "errored":
			b.bucket.ErroredRuns++
		}
		if rt.hasQueue {
			b.queueVals = append(b.queueVals, rt.queueMS)
		}
		if rt.hasRun {
			b.runVals = append(b.runVals, rt.runMS)
		}
	}
	buckets := make([]*corev1.RunnerStatsBucket, bucketCount)
	for i, acc := range bucketAccs {
		slices.Sort(acc.queueVals)
		slices.Sort(acc.runVals)
		acc.bucket.QueueP50Ms = percentileMS(acc.queueVals, 0.50)
		acc.bucket.RunP50Ms = percentileMS(acc.runVals, 0.50)
		buckets[i] = acc.bucket
	}

	sort.SliceStable(timings, func(i, j int) bool {
		if !timings[i].createdAt.Equal(timings[j].createdAt) {
			return timings[i].createdAt.After(timings[j].createdAt)
		}
		return timings[i].run.GetId() > timings[j].run.GetId()
	})
	if len(timings) > recentLimit {
		timings = timings[:recentLimit]
	}
	recent := make([]*corev1.RunnerRecentRun, 0, len(timings))
	for _, rt := range timings {
		recent = append(recent, &corev1.RunnerRecentRun{
			Id:          rt.run.GetId(),
			WorkflowId:  rt.run.GetWorkflowId(),
			ChangesetId: rt.run.GetChangesetId(),
			PatchsetId:  rt.run.GetPatchsetId(),
			Phase:       rt.run.GetPhase(),
			Conclusion:  rt.run.GetConclusion(),
			QueueMs:     rt.queueMS,
			DurationMs:  rt.runMS,
			CreatedAt:   rt.run.GetCreatedAt(),
			StartedAt:   rt.run.GetStartedAt(),
			FinishedAt:  rt.run.GetFinishedAt(),
		})
	}

	return &corev1.GetRunnerStatsResponse{
		Runner:     runner,
		Window:     canonical,
		Since:      since.Format(time.RFC3339),
		Until:      now.Format(time.RFC3339),
		Summary:    summary,
		Workflows:  wfStats,
		Buckets:    buckets,
		RecentRuns: recent,
	}, nil
}
