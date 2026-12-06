package metrics

var (
	qosInflight = NewGauge(
		"gitslice_qos_inflight",
		"Current in-flight requests admitted by QoS, by priority class.",
		"priority",
	)
	qosShedTotal = NewCounter(
		"gitslice_qos_shed_total",
		"Requests shed by QoS concurrency watermarks, by priority class and reason.",
		"priority",
		"reason",
	)
	qosRejectedTotal = NewCounter(
		"gitslice_qos_rejected_total",
		"Requests rejected by QoS admission control (shedding and per-tenant limits), by priority class and reason.",
		"priority",
		"reason",
	)
)

// SetQoSInflight updates the in-flight gauge for priority.
func SetQoSInflight(priority string, count int) {
	qosInflight.Set(float64(count), Labels{"priority": priority})
}

// IncQoSShed increments the load-shedding counter for priority and reason.
func IncQoSShed(priority, reason string) {
	qosShedTotal.Inc(Labels{"priority": priority, "reason": reason})
}

// IncQoSRejected increments the total QoS rejection counter for priority and reason.
func IncQoSRejected(priority, reason string) {
	qosRejectedTotal.Inc(Labels{"priority": priority, "reason": reason})
}
