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

func TestBuildRunnerStatsAggregatesSummaryWorkflowsBucketsAndRecent(t *testing.T) {
	now := time.Date(2026, 12, 6, 16, 30, 0, 0, time.UTC)
	mk := func(id, wf, phase, conclusion string, ago time.Duration, q, d time.Duration) *corev1.WorkflowRun {
		c := now.Add(-ago)
		r := &corev1.WorkflowRun{
			Id:               id,
			ChangesetId:      "cs_1",
			PatchsetId:       "ps_1",
			WorkflowId:       wf,
			AssignedRunnerId: "runner_1",
			Phase:            phase,
			Conclusion:       conclusion,
			CreatedAt:        c.Format(time.RFC3339Nano),
		}
		if phase != "queued" {
			s := c.Add(q)
			r.StartedAt = s.Format(time.RFC3339Nano)
			if phase == "completed" {
				r.FinishedAt = s.Add(d).Format(time.RFC3339Nano)
			}
		}
		return r
	}

	runs := []*corev1.WorkflowRun{
		mk("run_1", "ci/test", "completed", "success", 2*time.Hour, 500*time.Millisecond, 10*time.Second),
		mk("run_2", "ci/test", "completed", "success", 1*time.Hour, 1000*time.Millisecond, 30*time.Second),
		mk("run_3", "ci/e2e", "completed", "failure", 30*time.Minute, 2000*time.Millisecond, 120*time.Second),
		mk("run_4", "ci/gofmt", "completed", "infra_error", 20*time.Minute, 300*time.Millisecond, 2*time.Second),
		mk("run_5", "ci/vet", "completed", "canceled", 10*time.Minute, 400*time.Millisecond, 1*time.Second),
		mk("run_6", "ci/build", "running", "", 2*time.Minute, 250*time.Millisecond, 0),
		mk("run_7", "ci/proto", "queued", "", 1*time.Minute, 0, 0),
	}

	resp, err := BuildRunnerStats(&corev1.Runner{Id: "runner_1", Name: "mac"}, runs, "24h", now, 10)
	if err != nil {
		t.Fatalf("BuildRunnerStats: %v", err)
	}
	s := resp.GetSummary()
	if s.TotalRuns != 7 || s.PassedRuns != 2 || s.FailedRuns != 1 || s.ErroredRuns != 1 || s.CanceledRuns != 1 || s.RunningRuns != 1 || s.QueuedRuns != 1 {
		t.Fatalf("summary counts = %+v", s)
	}
	if s.TotalExecMs != (10+30+120+2+1)*1000 {
		t.Fatalf("TotalExecMs = %d, want 163000", s.TotalExecMs)
	}
	if len(resp.GetBuckets()) != 24 {
		t.Fatalf("buckets = %d, want 24", len(resp.GetBuckets()))
	}
	if len(resp.GetWorkflows()) == 0 || resp.GetWorkflows()[0].GetWorkflowId() != "ci/test" {
		t.Fatalf("expected ci/test first (highest total runs), got %+v", resp.GetWorkflows())
	}
	if len(resp.GetRecentRuns()) != 7 {
		t.Fatalf("recent = %d, want 7", len(resp.GetRecentRuns()))
	}
	if resp.GetRecentRuns()[0].GetId() != "run_7" || resp.GetRecentRuns()[1].GetId() != "run_6" {
		t.Fatalf("expected newest runs first, got %s, %s", resp.GetRecentRuns()[0].GetId(), resp.GetRecentRuns()[1].GetId())
	}
}
