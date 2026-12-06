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
	run        *corev1.CheckRun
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

func extractRunTiming(r *corev1.CheckRun) runTiming {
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
	status := r.GetStatus()
	completed := status == "passed" || status == "failed"
	if completed {
		if !t.startedAt.IsZero() && !t.finishedAt.IsZero() {
			if d := t.finishedAt.Sub(t.startedAt).Milliseconds(); d >= 0 {
				t.runMS = d
				t.hasRun = true
			}
		} else if r.GetDurationMs() > 0 {
			t.runMS = r.GetDurationMs()
			t.hasRun = true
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

// AggregateRunnerStatsSummary computes overall throughput and latency
// percentiles for a slice of check runs.
func AggregateRunnerStatsSummary(runs []*corev1.CheckRun) *corev1.RunnerStatsSummary {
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
		switch r.GetStatus() {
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

// AggregateRunnerStatsSummaryByDaemon groups check runs by daemon_id and
// computes a RunnerStatsSummary for each daemon.
func AggregateRunnerStatsSummaryByDaemon(runs []*corev1.CheckRun) map[string]*corev1.RunnerStatsSummary {
	byDaemon := make(map[string][]*corev1.CheckRun)
	for _, r := range runs {
		if r == nil {
			continue
		}
		id := strings.TrimSpace(r.GetDaemonId())
		if id == "" {
			continue
		}
		byDaemon[id] = append(byDaemon[id], r)
	}
	out := make(map[string]*corev1.RunnerStatsSummary, len(byDaemon))
	for id, group := range byDaemon {
		out[id] = AggregateRunnerStatsSummary(group)
	}
	return out
}

// BuildDaemonStats constructs the full GetDaemonStatsResponse for one runner
// over window ("24h", "7d", or "30d"), including per-check rollups, contiguous
// time-series buckets, and recent/active runs.
func BuildDaemonStats(daemon *corev1.AgentDaemon, runs []*corev1.CheckRun, window string, now time.Time, recentLimit int) (*corev1.GetDaemonStatsResponse, error) {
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
		if !rt.createdAt.IsZero() && rt.createdAt.Before(since) && r.GetStatus() != "running" && r.GetStatus() != "queued" {
			continue
		}
		timings = append(timings, rt)
	}

	filtered := make([]*corev1.CheckRun, len(timings))
	for i, rt := range timings {
		filtered[i] = rt.run
	}
	summary := AggregateRunnerStatsSummary(filtered)

	// Per-check rollup.
	type checkAcc struct {
		stat      *corev1.RunnerCheckStat
		queueVals []int64
		runVals   []int64
	}
	byCheck := map[string]*checkAcc{}
	for _, rt := range timings {
		name := strings.TrimSpace(rt.run.GetCheckName())
		if name == "" {
			name = "(unnamed)"
		}
		acc := byCheck[name]
		if acc == nil {
			acc = &checkAcc{stat: &corev1.RunnerCheckStat{CheckName: name}}
			byCheck[name] = acc
		}
		acc.stat.TotalRuns++
		switch rt.run.GetStatus() {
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
	checks := make([]*corev1.RunnerCheckStat, 0, len(byCheck))
	for _, acc := range byCheck {
		slices.Sort(acc.queueVals)
		slices.Sort(acc.runVals)
		acc.stat.QueueP50Ms = percentileMS(acc.queueVals, 0.50)
		acc.stat.QueueP95Ms = percentileMS(acc.queueVals, 0.95)
		acc.stat.RunP50Ms = percentileMS(acc.runVals, 0.50)
		acc.stat.RunP95Ms = percentileMS(acc.runVals, 0.95)
		checks = append(checks, acc.stat)
	}
	sort.Slice(checks, func(i, j int) bool {
		if checks[i].TotalExecMs != checks[j].TotalExecMs {
			return checks[i].TotalExecMs > checks[j].TotalExecMs
		}
		if checks[i].TotalRuns != checks[j].TotalRuns {
			return checks[i].TotalRuns > checks[j].TotalRuns
		}
		return checks[i].CheckName < checks[j].CheckName
	})

	// Contiguous time-series buckets covering [firstBucket, lastBucket].
	lastBucket := now.Truncate(bucketSize)
	numBuckets := int(dur / bucketSize)
	firstBucket := lastBucket.Add(-time.Duration(numBuckets-1) * bucketSize)
	type bucketAcc struct {
		bucket    *corev1.RunnerStatsBucket
		queueVals []int64
		runVals   []int64
	}
	bucketAccs := make([]*bucketAcc, numBuckets)
	for i := 0; i < numBuckets; i++ {
		ts := firstBucket.Add(time.Duration(i) * bucketSize)
		bucketAccs[i] = &bucketAcc{
			bucket: &corev1.RunnerStatsBucket{
				BucketStart: ts.Format(time.RFC3339),
			},
		}
	}
	for _, rt := range timings {
		if rt.createdAt.IsZero() {
			continue
		}
		idx := int(rt.createdAt.Truncate(bucketSize).Sub(firstBucket) / bucketSize)
		if idx < 0 || idx >= numBuckets {
			continue
		}
		acc := bucketAccs[idx]
		acc.bucket.TotalRuns++
		switch rt.run.GetStatus() {
		case "passed":
			acc.bucket.PassedRuns++
		case "failed":
			acc.bucket.FailedRuns++
		case "errored":
			acc.bucket.ErroredRuns++
		}
		if rt.hasQueue {
			acc.queueVals = append(acc.queueVals, rt.queueMS)
		}
		if rt.hasRun {
			acc.runVals = append(acc.runVals, rt.runMS)
		}
	}
	buckets := make([]*corev1.RunnerStatsBucket, numBuckets)
	for i, acc := range bucketAccs {
		slices.Sort(acc.queueVals)
		slices.Sort(acc.runVals)
		acc.bucket.QueueP50Ms = percentileMS(acc.queueVals, 0.50)
		acc.bucket.RunP50Ms = percentileMS(acc.runVals, 0.50)
		buckets[i] = acc.bucket
	}

	// Recent runs: active (running/queued) first, then newest created_at DESC.
	sortedTimings := append([]runTiming(nil), timings...)
	sort.SliceStable(sortedTimings, func(i, j int) bool {
		ai := isActiveRunStatus(sortedTimings[i].run.GetStatus())
		aj := isActiveRunStatus(sortedTimings[j].run.GetStatus())
		if ai != aj {
			return ai
		}
		if !sortedTimings[i].createdAt.Equal(sortedTimings[j].createdAt) {
			return sortedTimings[i].createdAt.After(sortedTimings[j].createdAt)
		}
		return sortedTimings[i].run.GetId() > sortedTimings[j].run.GetId()
	})
	if len(sortedTimings) > recentLimit {
		sortedTimings = sortedTimings[:recentLimit]
	}
	recent := make([]*corev1.RunnerRecentRun, 0, len(sortedTimings))
	for _, rt := range sortedTimings {
		durMS := rt.run.GetDurationMs()
		if rt.hasRun {
			durMS = rt.runMS
		} else if rt.run.GetStatus() == "running" && !rt.startedAt.IsZero() && now.After(rt.startedAt) {
			durMS = now.Sub(rt.startedAt).Milliseconds()
		}
		queueMS := rt.queueMS
		if !rt.hasQueue && rt.run.GetStatus() == "queued" && !rt.createdAt.IsZero() && now.After(rt.createdAt) {
			queueMS = now.Sub(rt.createdAt).Milliseconds()
		}
		recent = append(recent, &corev1.RunnerRecentRun{
			Id:          rt.run.GetId(),
			ChangesetId: rt.run.GetChangesetId(),
			PatchsetId:  rt.run.GetPatchsetId(),
			CheckName:   rt.run.GetCheckName(),
			Status:      rt.run.GetStatus(),
			QueueMs:     queueMS,
			DurationMs:  durMS,
			CreatedAt:   rt.run.GetCreatedAt(),
			StartedAt:   rt.run.GetStartedAt(),
			FinishedAt:  rt.run.GetFinishedAt(),
		})
	}

	return &corev1.GetDaemonStatsResponse{
		Daemon:     daemon,
		Window:     canonical,
		Since:      since.Format(time.RFC3339),
		Until:      now.Format(time.RFC3339),
		Summary:    summary,
		Checks:     checks,
		Buckets:    buckets,
		RecentRuns: recent,
	}, nil
}

func isActiveRunStatus(status string) bool {
	return status == "running" || status == "queued"
}
