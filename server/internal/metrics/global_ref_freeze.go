package metrics

var (
	globalRefFreezeEnabled = NewGauge(
		"gitslice_global_ref_freeze_enabled",
		"Whether writes to refs/global/main are frozen read-only (1=enabled, 0=disabled).",
	)
	globalRefFreezeRejectionsTotal = NewCounter(
		"gitslice_global_ref_freeze_rejections_total",
		"Total mutating operations rejected because refs/global/main is frozen read-only, by operation.",
		"op",
	)
)

// SetGlobalRefFreezeEnabled records whether the global ref write freeze is active.
func SetGlobalRefFreezeEnabled(enabled bool) {
	if enabled {
		globalRefFreezeEnabled.Set(1, nil)
		return
	}
	globalRefFreezeEnabled.Set(0, nil)
}

// IncGlobalRefFreezeRejection increments the freeze rejection counter for op.
func IncGlobalRefFreezeRejection(op string) {
	if op == "" {
		op = "unknown"
	}
	globalRefFreezeRejectionsTotal.Inc(Labels{"op": op})
}
