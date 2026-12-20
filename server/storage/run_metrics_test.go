package storage_test

import (
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestRunMetricsRoundTripAndNormalization(t *testing.T) {
	if got := storage.NormalizeRunMetrics(nil); got != nil {
		t.Fatalf("NormalizeRunMetrics(nil) = %+v, want nil", got)
	}
	if got := storage.NormalizeRunMetrics(&corev1.RunMetrics{SetupMs: -5, RunMs: -1, CacheHits: -2}); got != nil {
		t.Fatalf("NormalizeRunMetrics(negative/empty) = %+v, want nil", got)
	}
	raw, err := storage.MarshalRunMetrics(&corev1.RunMetrics{
		SetupMs:     1200,
		RunMs:       19600,
		ImageCached: true,
		CacheHits:   2,
		CacheMisses: 1,
		Runtime:     "container",
	})
	if err != nil {
		t.Fatalf("MarshalRunMetrics: %v", err)
	}
	got := storage.UnmarshalRunMetrics(raw)
	if got == nil {
		t.Fatal("UnmarshalRunMetrics returned nil")
	}
	if got.SetupMs != 1200 || got.RunMs != 19600 || !got.ImageCached || got.CacheHits != 2 || got.CacheMisses != 1 || got.Runtime != "container" {
		t.Fatalf("round-tripped metrics = %+v", got)
	}
	if got := storage.UnmarshalRunMetrics([]byte("null")); got != nil {
		t.Fatalf("UnmarshalRunMetrics(null) = %+v, want nil", got)
	}
}
