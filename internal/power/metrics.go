package power

import (
	"github.com/prometheus/client_golang/prometheus"
)

// Metrics are the controller's Prometheus collectors. The alert rules for the
// feature itself (#96) are written against these names.
type Metrics struct {
	State                 *prometheus.GaugeVec
	LastWakeSeconds       prometheus.Gauge
	LastSleepSeconds      prometheus.Gauge
	SleepsAborted         prometheus.Counter
	SleepFailures         prometheus.Counter
	WakeTimeouts          prometheus.Counter
	ProxmoxErrors         *prometheus.CounterVec
	UnreachableWhileAwake prometheus.Gauge
	ObserveOnly           prometheus.Gauge
}

// NewMetrics creates the collectors and registers them with reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		State: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "gpu_power_state",
			Help: "1 for the GPU node's current power state, 0 for the others.",
		}, []string{"state"}),
		LastWakeSeconds: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gpu_power_last_wake_duration_seconds",
			Help: "Time from the start call to the node being uncordoned, for the last wake.",
		}),
		LastSleepSeconds: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gpu_power_last_sleep_duration_seconds",
			Help: "Time from the shutdown call to Proxmox reporting stopped, for the last sleep.",
		}),
		SleepsAborted: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gpu_power_sleeps_aborted_total",
			Help: "Sleeps abandoned before shutdown because work arrived or a pod would not drain.",
		}),
		SleepFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gpu_power_sleep_failures_total",
			Help: "Shutdowns the guest did not finish in time. The VM was left running.",
		}),
		WakeTimeouts: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gpu_power_wake_timeouts_total",
			Help: "Wakes that took longer than the wake timeout to become ready.",
		}),
		ProxmoxErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gpu_power_proxmox_api_errors_total",
			Help: "Failed Proxmox API calls, by operation.",
		}, []string{"op"}),
		UnreachableWhileAwake: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gpu_power_node_unreachable_while_running",
			Help: "1 when Proxmox says the VM is running but the Node has not been Ready for longer than the threshold.",
		}),
		ObserveOnly: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gpu_power_observe_only",
			Help: "1 when the controller only logs what it would do.",
		}),
	}
	reg.MustRegister(m.State, m.LastWakeSeconds, m.LastSleepSeconds, m.SleepsAborted,
		m.SleepFailures, m.WakeTimeouts, m.ProxmoxErrors, m.UnreachableWhileAwake, m.ObserveOnly)
	for _, op := range []string{"status", "start", "shutdown"} {
		m.ProxmoxErrors.WithLabelValues(op)
	}
	return m
}

func (m *Metrics) setState(s State) {
	for _, st := range allStates {
		v := 0.0
		if st == s {
			v = 1
		}
		m.State.WithLabelValues(string(st)).Set(v)
	}
}
