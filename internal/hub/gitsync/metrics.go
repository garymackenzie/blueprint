package gitsync

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
)

// Metrics counts Git sync activity per fleet, so a stopped or failing
// sync can alert.
type Metrics struct {
	state    *prometheus.GaugeVec
	exports  *prometheus.CounterVec
	imports  *prometheus.CounterVec
	failures *prometheus.CounterVec
	errors   *prometheus.CounterVec
}

var syncStates = []string{desiredstore.SyncOK, desiredstore.SyncConflict, desiredstore.SyncAwaitingAdmin, desiredstore.SyncInvalid, desiredstore.SyncError}

// NewMetrics registers the metrics on reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		state: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "bp_desired_git_sync_state",
			Help: "1 for each fleet's current desired-state Git sync state (ok, conflict, awaiting-admin, invalid, error).",
		}, []string{"fleet", "state"}),
		exports: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bp_desired_git_export_commits_total", Help: "Desired-state revisions exported to Git as commits.",
		}, []string{"fleet"}),
		imports: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bp_desired_git_imports_total", Help: "Git commits imported as desired-state revisions (held ones included).",
		}, []string{"fleet"}),
		failures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bp_desired_git_import_failures_total", Help: "Git commits refused on import: invalid desired state or unsafe content.",
		}, []string{"fleet"}),
		errors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bp_desired_git_sync_errors_total", Help: "Failed Git sync attempts: the repository or the store couldn't be reached.",
		}, []string{"fleet"}),
	}
	reg.MustRegister(m.state, m.exports, m.imports, m.failures, m.errors)
	return m
}

func (m *Metrics) observe(st desiredstore.GitSync) {
	if m == nil {
		return
	}
	for _, s := range syncStates {
		v := 0.0
		if s == st.State {
			v = 1
		}
		m.state.WithLabelValues(st.Fleet, s).Set(v)
	}
}

func (m *Metrics) exported(fleet string) {
	if m != nil {
		m.exports.WithLabelValues(fleet).Inc()
	}
}

func (m *Metrics) failed(fleet string) {
	if m != nil {
		m.errors.WithLabelValues(fleet).Inc()
	}
}

func (m *Metrics) imported(fleet string) {
	if m != nil {
		m.imports.WithLabelValues(fleet).Inc()
	}
}

func (m *Metrics) importFailed(fleet string) {
	if m != nil {
		m.failures.WithLabelValues(fleet).Inc()
	}
}
