package scale

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Thresholds are the pass marks of the scale test (#28).
type Thresholds struct {
	// ConnectWithin: every agent connected and in sync after the start.
	ConnectWithin Duration `json:"connect_within"`
	// LagP95 and LagMax bound delta lag overall; LagMax also bounds each site.
	LagP95 Duration `json:"lag_p95"`
	LagMax Duration `json:"lag_max"`
	// MinLagSamples: fewer measured deltas than this proves nothing.
	MinLagSamples int `json:"min_lag_samples"`
	// ResyncWithin: every cut-off agent in sync again after the cut heals
	// (the agent's reconnect backoff is up to 5 minutes).
	ResyncWithin Duration `json:"resync_within"`
	// SettleWithin: everyone in sync after churn stops.
	SettleWithin Duration `json:"settle_within"`
}

// DefaultThresholds are the thresholds agreed for #28.
var DefaultThresholds = Thresholds{
	ConnectWithin: Duration(5 * time.Minute),
	LagP95:        Duration(2 * time.Second),
	LagMax:        Duration(10 * time.Second),
	MinLagSamples: 100,
	ResyncWithin:  Duration(8 * time.Minute),
	SettleWithin:  Duration(time.Minute),
}

// LagReport is the steady-state lag section.
type LagReport struct {
	Window        Duration  `json:"window"`
	Overall       Stats     `json:"overall"`
	SitesMeasured int       `json:"sites_measured"`
	SitesOverMax  int       `json:"sites_over_max"`
	WorstSites    []SiteLag `json:"worst_sites"`
	Missing       int       `json:"missing"`
	Dropped       uint64    `json:"dropped"` // deltas not sent: tunnel down
}

// Disconnect is one forced cut of part of the fleet.
type Disconnect struct {
	Mode          string   `json:"mode"`
	Sites         int      `json:"sites"`
	Agents        int      `json:"agents"`
	Outage        Duration `json:"outage"`
	ForcedChanges int      `json:"forced_changes"` // changes made on cut-off agents during the cut
	DeltasDropped uint64   `json:"deltas_dropped"`
	TunnelsDown   int      `json:"tunnels_down"` // fewest tunnels the hub saw during the cut, below the fleet
	Resync        Stats    `json:"resync"`       // from the heal to each cut-off agent being in sync
	NotResynced   int      `json:"not_resynced"`
	// OthersResynced counts agents that were not cut off but were resynced
	// anyway: the cut should not spread.
	OthersResynced int `json:"others_resynced"`
}

// Report is the result of a scale test run.
type Report struct {
	Sites      int        `json:"sites"`
	Agents     int        `json:"agents"`
	Seed       uint64     `json:"seed"`
	NATS       bool       `json:"nats"`
	Started    time.Time  `json:"started"`
	Thresholds Thresholds `json:"thresholds"`

	ConnectedAfter Duration `json:"connected_after"`
	SyncedAfter    Duration `json:"synced_after"`
	Synced         int      `json:"synced"`

	Lag           LagReport    `json:"lag"`
	SteadyResyncs int          `json:"steady_resyncs"`
	Disconnects   []Disconnect `json:"disconnects"`

	InSync       int      `json:"in_sync"` // at the end, after churn stopped
	SettledAfter Duration `json:"settled_after"`

	Failures []string `json:"failures"`
}

// Fail records a failure.
func (r *Report) Fail(format string, args ...any) {
	r.Failures = append(r.Failures, fmt.Sprintf(format, args...))
}

// Passed reports whether nothing failed.
func (r *Report) Passed() bool { return len(r.Failures) == 0 }

// SetLag fills the lag section from a LagResult and checks it.
func (r *Report) SetLag(window time.Duration, res LagResult, dropped uint64) {
	th := r.Thresholds
	r.Lag = LagReport{Window: Duration(window), Overall: res.Overall, SitesMeasured: len(res.Sites), Missing: len(res.Missing), Dropped: dropped}
	for _, s := range res.Sites {
		if s.Stats.Max > th.LagMax {
			r.Lag.SitesOverMax++
		}
	}
	r.Lag.WorstSites = res.Sites[:min(10, len(res.Sites))]
	o := res.Overall
	switch {
	case o.Count < th.MinLagSamples:
		r.Fail("lag: only %d deltas measured (need %d)", o.Count, th.MinLagSamples)
	case o.P95 > th.LagP95:
		r.Fail("lag: p95 %v over %v", o.P95, th.LagP95)
	}
	if o.Max > th.LagMax {
		r.Fail("lag: max %v over %v (%d sites over)", o.Max, th.LagMax, r.Lag.SitesOverMax)
	}
	if len(res.Missing) > 0 {
		r.Fail("lag: %d sent deltas never stored as such", len(res.Missing))
	}
}

// AddDisconnect records a disconnect round and checks it.
func (r *Report) AddDisconnect(d Disconnect) {
	r.Disconnects = append(r.Disconnects, d)
	if d.ForcedChanges < d.Agents {
		r.Fail("%s: only %d of %d cut-off agents changed during the cut", d.Mode, d.ForcedChanges, d.Agents)
	}
	if d.TunnelsDown < d.Agents {
		r.Fail("%s: the hub saw only %d of %d tunnels go down", d.Mode, d.TunnelsDown, d.Agents)
	}
	if d.NotResynced > 0 {
		r.Fail("%s: %d of %d cut-off agents not in sync within %v", d.Mode, d.NotResynced, d.Agents, r.Thresholds.ResyncWithin)
	}
	if d.Resync.Max > r.Thresholds.ResyncWithin {
		r.Fail("%s: resync took %v, over %v", d.Mode, d.Resync.Max, r.Thresholds.ResyncWithin)
	}
	if d.OthersResynced > 0 {
		r.Fail("%s: %d agents that were not cut off were resynced", d.Mode, d.OthersResynced)
	}
}

// WriteFiles writes scale-report.json and scale-report.md into dir.
func (r *Report) WriteFiles(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("report dir: %w", err)
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding report: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scale-report.json"), append(b, '\n'), 0o600); err != nil {
		return fmt.Errorf("writing report: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scale-report.md"), []byte(r.Markdown()), 0o600); err != nil {
		return fmt.Errorf("writing report: %w", err)
	}
	return nil
}

// Markdown renders the report for a CI step summary.
func (r *Report) Markdown() string {
	b := &strings.Builder{}
	verdict := "passed"
	if !r.Passed() {
		verdict = "FAILED"
	}
	th := r.Thresholds
	fmt.Fprintf(b, "### Scale test: %d sites, %d agents: %s\n\n", r.Sites, r.Agents, verdict)
	fmt.Fprintf(b, "Seed %d, NATS %v, started %s.\n\n", r.Seed, r.NATS, r.Started.UTC().Format(time.RFC3339))
	b.WriteString("| Check | Result | Threshold |\n|---|---|---|\n")
	fmt.Fprintf(b, "| Connected | %v | |\n", r.ConnectedAfter)
	fmt.Fprintf(b, "| In sync | %d of %d after %v | all within %v |\n", r.Synced, r.Agents, r.SyncedAfter, th.ConnectWithin)
	l := r.Lag
	fmt.Fprintf(b, "| Delta lag (%v, %d deltas, %d sites) | p50 %v, p95 %v, p99 %v, max %v | p95 ≤ %v, max ≤ %v |\n",
		l.Window, l.Overall.Count, l.SitesMeasured, l.Overall.P50, l.Overall.P95, l.Overall.P99, l.Overall.Max, th.LagP95, th.LagMax)
	fmt.Fprintf(b, "| Sites over max lag | %d | 0 |\n| Deltas not stored as such | %d | 0 |\n", l.SitesOverMax, l.Missing)
	fmt.Fprintf(b, "| Resyncs in steady state | %d | 0 |\n", r.SteadyResyncs)
	for _, d := range r.Disconnects {
		fmt.Fprintf(b, "| Cut (%s, %v): %d sites, %d agents, %d changes made while cut off | tunnels down %d; back in sync p50 %v, p95 %v, max %v; %d not in sync; %d others resynced | all within %v; 0 others |\n",
			d.Mode, d.Outage, d.Sites, d.Agents, d.ForcedChanges, d.TunnelsDown, d.Resync.P50, d.Resync.P95, d.Resync.Max, d.NotResynced, d.OthersResynced, th.ResyncWithin)
	}
	fmt.Fprintf(b, "| Final: in sync after churn stopped | %d of %d after %v | all within %v |\n", r.InSync, r.Agents, r.SettledAfter, th.SettleWithin)
	if len(l.WorstSites) > 0 {
		b.WriteString("\nWorst sites by lag: ")
		for i, s := range l.WorstSites {
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(b, "%s %v", s.Site, s.Stats.Max)
		}
		b.WriteString("\n")
	}
	if !r.Passed() {
		b.WriteString("\n**Failures**\n\n")
		for _, f := range r.Failures {
			fmt.Fprintf(b, "- %s\n", f)
		}
	}
	return b.String()
}
