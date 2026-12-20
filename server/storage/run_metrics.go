package storage

import (
	"encoding/json"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type runMetricsJSON struct {
	SetupMs     int64  `json:"setup_ms,omitempty"`
	RunMs       int64  `json:"run_ms,omitempty"`
	ImageCached bool   `json:"image_cached,omitempty"`
	CacheHits   int32  `json:"cache_hits,omitempty"`
	CacheMisses int32  `json:"cache_misses,omitempty"`
	Runtime     string `json:"runtime,omitempty"`
}

// NormalizeRunMetrics returns a sanitized copy of m or nil when m carries no
// populated telemetry fields.
func NormalizeRunMetrics(m *corev1.RunMetrics) *corev1.RunMetrics {
	if m == nil {
		return nil
	}
	setupMs := m.GetSetupMs()
	if setupMs < 0 {
		setupMs = 0
	}
	runMs := m.GetRunMs()
	if runMs < 0 {
		runMs = 0
	}
	cacheHits := m.GetCacheHits()
	if cacheHits < 0 {
		cacheHits = 0
	}
	cacheMisses := m.GetCacheMisses()
	if cacheMisses < 0 {
		cacheMisses = 0
	}
	runtime := strings.TrimSpace(m.GetRuntime())
	if len(runtime) > 32 {
		runtime = runtime[:32]
	}
	if setupMs == 0 && runMs == 0 && !m.GetImageCached() && cacheHits == 0 && cacheMisses == 0 && runtime == "" {
		return nil
	}
	return &corev1.RunMetrics{
		SetupMs:     setupMs,
		RunMs:       runMs,
		ImageCached: m.GetImageCached(),
		CacheHits:   cacheHits,
		CacheMisses: cacheMisses,
		Runtime:     runtime,
	}
}

// MarshalRunMetrics serializes normalized RunMetrics to compact JSON, or nil
// when no metrics fields are present.
func MarshalRunMetrics(m *corev1.RunMetrics) ([]byte, error) {
	norm := NormalizeRunMetrics(m)
	if norm == nil {
		return nil, nil
	}
	return json.Marshal(runMetricsJSON{
		SetupMs:     norm.SetupMs,
		RunMs:       norm.RunMs,
		ImageCached: norm.ImageCached,
		CacheHits:   norm.CacheHits,
		CacheMisses: norm.CacheMisses,
		Runtime:     norm.Runtime,
	})
}

// UnmarshalRunMetrics parses stored JSON bytes back into a RunMetrics proto,
// returning nil on empty/null or unrecognized payloads.
func UnmarshalRunMetrics(raw []byte) *corev1.RunMetrics {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return nil
	}
	var parsed runMetricsJSON
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return nil
	}
	return NormalizeRunMetrics(&corev1.RunMetrics{
		SetupMs:     parsed.SetupMs,
		RunMs:       parsed.RunMs,
		ImageCached: parsed.ImageCached,
		CacheHits:   parsed.CacheHits,
		CacheMisses: parsed.CacheMisses,
		Runtime:     parsed.Runtime,
	})
}
