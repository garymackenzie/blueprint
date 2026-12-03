package drift

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Metrics instruments the drift service (ADR-0026). A nil *Metrics
// records nothing.
type Metrics struct {
	detection *prometheus.HistogramVec
	compute   prometheus.Histogram
	runs      *prometheus.CounterVec
	// Pending is how many targets wait to be checked; the queue sets it.
	Pending prometheus.Gauge
}

// NewMetrics registers the metrics on reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		detection: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "bp_hub_drift_detection_seconds",
			Help: "From the hub storing a change (observed state or render) to a drift report reflecting it.",
			// The target is under 60 s at p99 (#33).
			Buckets: []float64{0.5, 1, 2, 5, 10, 15, 20, 30, 45, 60, 90, 120, 300},
		}, []string{"cause"}),
		compute: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "bp_hub_drift_compute_seconds",
			Help:    "Time to compare one target, its checklist with what its agents report.",
			Buckets: prometheus.ExponentialBuckets(0.0005, 2, 14), // 0.5 ms to 4 s
		}),
		runs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bp_hub_drift_runs_total",
			Help: "Drift checks by result: changed, unchanged, invalid, skipped, deferred or error.",
		}, []string{"result"}),
		Pending: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "bp_hub_drift_pending", Help: "Targets waiting to be checked for drift on this replica.",
		}),
	}
	reg.MustRegister(m.detection, m.compute, m.runs, m.Pending)
	return m
}

func (m *Metrics) ran(r Result) {
	if m != nil {
		m.runs.WithLabelValues(string(r)).Inc()
	}
}

func (m *Metrics) computed(d time.Duration) {
	if m != nil {
		m.compute.Observe(d.Seconds())
	}
}

func (m *Metrics) detected(cause string, d time.Duration) {
	if m != nil {
		m.detection.WithLabelValues(cause).Observe(max(d, 0).Seconds())
	}
}

func (m *Metrics) pending(n int) {
	if m != nil {
		m.Pending.Set(float64(n))
	}
}
