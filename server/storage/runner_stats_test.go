package storage

import (
	"errors"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestParseRunnerStatsWindow(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    string
		wantDur time.Duration
		wantBkt time.Duration
		wantErr bool
	}{
		{"", "24h", 24 * time.Hour, time.Hour, false},
		{"24h", "24h", 24 * time.Hour, time.Hour, false},
		{"7d", "7d", 7 * 24 * time.Hour, 24 * time.Hour, false},
		{"30d", "30d", 30 * 24 * time.Hour, 24 * time.Hour, false},
		{"99d", "", 0, 0, true},
	} {
		got, dur, bkt, err := ParseRunnerStatsWindow(tc.in)
		if tc.wantErr {
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("ParseRunnerStatsWindow(%q) err = %v, want ErrInvalid", tc.in, err)
			}
			continue
		}
		if err != nil || got != tc.want || dur != tc.wantDur || bkt != tc.wantBkt {
			t.Fatalf("ParseRunnerStatsWindow(%q) = (%q, %v, %v, %v)", tc.in, got, dur, bkt, err)
		}
	}
}

func TestBuildDaemonStatsAggregatesSummaryChecksBucketsAndRecent(t *testing.T) {
	now := time.Date(2026, 12, 6, 16, 30, 0, 0, time.UTC)
	mk := func(id, check, status string, ago time.Duration, q, d time.Duration) *corev1.CheckRun {
		c := now.Add(-ago)
		r := &corev1.CheckRun{
			Id:          id,
			ChangesetId: "cs_1",
			PatchsetId:  "ps_1",
			CheckName:   check,
			DaemonId:    "agent_1",
			Status:      status,
			CreatedAt:   c.Format(time.RFC3339Nano),
		}
		if status != "queued" {
			s := c.Add(q)
			r.StartedAt = s.Format(time.RFC3339Nano)
			if status != "running" {
				r.FinishedAt = s.Add(d).Format(time.RFC3339Nano)
				r.DurationMs = d.Milliseconds()
			}
		}
		return r
	}

	runs := []*corev1.CheckRun{
		mk("run_1", "test", "passed", 2*time.Hour, 500*time.Millisecond, 10*time.Second),
		mk("run_2", "test", "passed", 1*time.Hour, 1000*time.Millisecond, 30*time.Second),
		mk("run_3", "e2e-cli", "failed", 30*time.Minute, 2000*time.Millisecond, 120*time.Second),
		mk("run_4", "gofmt", "errored", 20*time.Minute, 300*time.Millisecond, 2*time.Second),
		mk("run_5", "vet", "canceled", 10*time.Minute, 400*time.Millisecond, 1*time.Second),
		mk("run_6", "build", "running", 2*time.Minute, 250*time.Millisecond, 0),
		mk("run_7", "proto", "queued", 1*time.Minute, 0, 0),
	}

	resp, err := BuildDaemonStats(&corev1.AgentDaemon{Id: "agent_1", Name: "mac"}, runs, "24h", now, 10)
	if err != nil {
		t.Fatalf("BuildDaemonStats: %v", err)
	}
	s := resp.GetSummary()
	if s.TotalRuns != 7 || s.PassedRuns != 2 || s.FailedRuns != 1 || s.ErroredRuns != 1 || s.CanceledRuns != 1 || s.RunningRuns != 1 || s.QueuedRuns != 1 {
		t.Fatalf("summary counts = %+v", s)
	}
	if s.TotalExecMs != (10+30+120)*1000 {
		t.Fatalf("TotalExecMs = %d, want 160000", s.TotalExecMs)
	}
	if s.RunP50Ms != 30000 {
		t.Fatalf("RunP50Ms = %d, want 30000", s.RunP50Ms)
	}
	if len(resp.GetBuckets()) != 24 {
		t.Fatalf("buckets = %d, want 24", len(resp.GetBuckets()))
	}
	if len(resp.GetChecks()) == 0 || resp.GetChecks()[0].GetCheckName() != "e2e-cli" {
		t.Fatalf("expected e2e-cli first (highest total exec time), got %+v", resp.GetChecks())
	}
	// Active runs (running/queued) must sort before completed runs in RecentRuns.
	if len(resp.GetRecentRuns()) != 7 {
		t.Fatalf("recent = %d, want 7", len(resp.GetRecentRuns()))
	}
	if resp.GetRecentRuns()[0].GetId() != "run_7" || resp.GetRecentRuns()[1].GetId() != "run_6" {
		t.Fatalf("expected active runs first, got %s, %s", resp.GetRecentRuns()[0].GetId(), resp.GetRecentRuns()[1].GetId())
	}
	if resp.GetRecentRuns()[0].GetQueueMs() < 59000 || resp.GetRecentRuns()[1].GetDurationMs() < 119000 {
		t.Fatalf("expected live elapsed durations on active runs: %+v %+v", resp.GetRecentRuns()[0], resp.GetRecentRuns()[1])
	}
}
