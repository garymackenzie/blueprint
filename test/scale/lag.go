package scale

import (
	"cmp"
	"encoding/json"
	"slices"
	"time"
)

// Duration is a time.Duration that reads well in JSON ("1.25s").
type Duration time.Duration

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

func (d Duration) String() string { return time.Duration(d).Round(time.Millisecond).String() }

// Stats summarises a set of durations (nearest-rank percentiles).
type Stats struct {
	Count int      `json:"count"`
	P50   Duration `json:"p50"`
	P95   Duration `json:"p95"`
	P99   Duration `json:"p99"`
	Max   Duration `json:"max"`
}

// Summarize computes Stats; it sorts ds.
func Summarize(ds []time.Duration) Stats {
	if len(ds) == 0 {
		return Stats{}
	}
	slices.Sort(ds)
	rank := func(p int) Duration { return Duration(ds[(len(ds)*p+99)/100-1]) }
	return Stats{Count: len(ds), P50: rank(50), P95: rank(95), P99: rank(99), Max: Duration(ds[len(ds)-1])}
}

// AgentGen identifies one generation of one agent's state.
type AgentGen struct {
	Agent      string
	Generation uint64
}

// SiteLag is one site's lag.
type SiteLag struct {
	Site  string `json:"site"`
	Stats Stats  `json:"stats"`
}

// LagResult is the lag of a set of sent deltas.
type LagResult struct {
	Overall Stats     `json:"overall"`
	Sites   []SiteLag `json:"-"` // every site measured, worst (highest max) first
	// Missing are deltas the hub never stored as such (it resynced instead,
	// or lost them).
	Missing []Sent `json:"-"`
}

// MatchLag pairs each sent delta with when the hub stored that generation.
// A stored time before the send (clock skew) counts as zero lag.
func MatchLag(sent []Sent, stored map[AgentGen]time.Time) LagResult {
	var res LagResult
	all := make([]time.Duration, 0, len(sent))
	bySite := map[string][]time.Duration{}
	for _, s := range sent {
		at, ok := stored[AgentGen{s.Agent, s.Generation}]
		if !ok {
			res.Missing = append(res.Missing, s)
			continue
		}
		d := max(at.Sub(s.At), 0)
		all = append(all, d)
		bySite[s.Site] = append(bySite[s.Site], d)
	}
	res.Overall = Summarize(all)
	for site, ds := range bySite {
		res.Sites = append(res.Sites, SiteLag{Site: site, Stats: Summarize(ds)})
	}
	slices.SortFunc(res.Sites, func(a, b SiteLag) int {
		return cmp.Or(cmp.Compare(b.Stats.Max, a.Stats.Max), cmp.Compare(a.Site, b.Site))
	})
	return res
}
