package scenario

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Report is the part of a drift report (the hub API's JSON, ADR-0026)
// the matcher reads.
type Report struct {
	Target struct {
		Fleet   string `json:"fleet"`
		Site    string `json:"site"`
		Cluster string `json:"cluster,omitempty"`
	} `json:"target"`
	// Stale: an agent compared hasn't been heard from recently, so part
	// of the report is on its last report and will change when it is.
	Stale      bool              `json:"stale,omitempty"`
	Entries    []ReportEntry     `json:"entries"`
	Truncated  int               `json:"truncated,omitempty"`
	Invariants []ReportInvariant `json:"invariants"`
}

// ReportEntry is one report entry.
type ReportEntry struct {
	Layer    desired.Layer `json:"layer"`
	State    string        `json:"state"`
	Resource struct {
		Agent     string `json:"agent"`
		Group     string `json:"group,omitempty"`
		Kind      string `json:"kind,omitempty"`
		Namespace string `json:"namespace,omitempty"`
		Name      string `json:"name,omitempty"`
	} `json:"resource"`
	Path     string          `json:"path,omitempty"`
	Expected json.RawMessage `json:"expected,omitempty"`
	Actual   json.RawMessage `json:"actual,omitempty"`
	Reason   string          `json:"reason,omitempty"`
	From     string          `json:"from,omitempty"`
}

// ReportInvariant is one invariant result.
type ReportInvariant struct {
	Rule   string `json:"rule"`
	Status string `json:"status"`
}

// Expected is everything a site's report must show: the clean unknowns
// for its labels, plus want (nil: a clean site).
func (c *Clean) Expected(t Target, want *Expect) (entries []Entry, failing, unknown []string) {
	for _, r := range c.Unknowns {
		if !t.matches(r.Sites) {
			continue
		}
		for _, e := range r.Entries {
			if e.Agent != "each-node" {
				entries = append(entries, e)
				continue
			}
			for _, n := range t.Nodes {
				e.Agent = n
				entries = append(entries, e)
			}
		}
		unknown = append(unknown, r.Invariants...)
	}
	if want != nil {
		entries = append(entries, want.Entries...)
		failing = append(failing, want.Invariants...)
	}
	return entries, failing, unknown
}

// Check compares t's report with what it must show (Clean.Expected): the
// same entries, one for one, and the same failing and unknown invariants.
// It returns what differs; nothing when the report matches exactly. A
// stale report doesn't match: it isn't settled yet.
func Check(rep *Report, t Target, clean *Clean, want *Expect) []string {
	entries, failing, unknown := clean.Expected(t, want)
	var problems []string
	if rep.Stale {
		problems = append(problems, "stale: an agent hasn't been heard from recently")
	}
	if rep.Truncated > 0 {
		problems = append(problems, fmt.Sprintf("%d entries truncated", rep.Truncated))
	}
	used := make([]bool, len(entries))
	for _, got := range rep.Entries {
		i := -1 // the first unused expected entry it matches
		for j, e := range entries {
			if !used[j] && matches(e, got, t) {
				i = j
				break
			}
		}
		if i < 0 {
			problems = append(problems, "unexpected entry: "+describe(got))
			continue
		}
		used[i] = true
	}
	for j, e := range entries {
		if !used[j] {
			problems = append(problems, "missing entry: "+describeWant(e, t))
		}
	}
	var gotFailing, gotUnknown []string
	for _, inv := range rep.Invariants {
		switch inv.Status {
		case "fail":
			gotFailing = append(gotFailing, inv.Rule)
		case "unknown":
			gotUnknown = append(gotUnknown, inv.Rule)
		}
	}
	for _, d := range []struct {
		what      string
		want, got []string
	}{{"failing", failing, gotFailing}, {"unknown", unknown, gotUnknown}} {
		w, g := sorted(d.want), sorted(d.got)
		if !slices.Equal(w, g) {
			problems = append(problems, fmt.Sprintf("%s invariants %v, want %v", d.what, g, w))
		}
	}
	return problems
}

func sorted(s []string) []string {
	out := slices.Clone(s)
	slices.Sort(out)
	return slices.Compact(out)
}

// matches reports whether report entry got is expected entry e on t.
func matches(e Entry, got ReportEntry, t Target) bool {
	layer, _ := e.Layer.Number()
	r := got.Resource
	switch {
	case got.Layer != layer, got.State != e.State, r.Agent != t.AgentID(e.Agent),
		r.Kind != e.Kind, r.Namespace != e.Namespace, r.Name != e.Name, got.Path != e.Path:
		return false
	case e.From != "" && got.From != e.From, e.Reason != "" && got.Reason != e.Reason:
		return false
	}
	return sameJSON(e.Expected, got.Expected) && sameJSON(e.Actual, got.Actual)
}

// sameJSON compares want, when set, with got as JSON values.
func sameJSON(want, got json.RawMessage) bool {
	if len(want) == 0 {
		return true
	}
	var w, g any
	if json.Unmarshal(want, &w) != nil || json.Unmarshal(got, &g) != nil {
		return bytes.Equal(want, got)
	}
	return reflect.DeepEqual(w, g)
}

func describe(e ReportEntry) string {
	r := e.Resource
	return fmt.Sprintf("%s %s %s %s %s/%s %s expected=%s actual=%s from=%q reason=%q",
		layerName(e.Layer), e.State, r.Agent, r.Kind, r.Namespace, r.Name, e.Path, e.Expected, e.Actual, e.From, e.Reason)
}

func describeWant(e Entry, t Target) string {
	return fmt.Sprintf("%s %s %s %s %s/%s %s expected=%s actual=%s from=%q reason=%q",
		e.Layer, e.State, t.AgentID(e.Agent), e.Kind, e.Namespace, e.Name, e.Path, e.Expected, e.Actual, e.From, e.Reason)
}

func layerName(n desired.Layer) string {
	for name, l := range layers {
		if l == n {
			return string(name)
		}
	}
	return fmt.Sprint(int(n))
}

// Signature is a report's drift with each agent made relative to its site
// ("cluster", "node-N"), sorted: what two sites with the same drift share.
// It is the input #34's fingerprint hashes; until then the suite compares
// signatures of same-profile sites.
func Signature(rep *Report, t Target) []string {
	cluster, prefix := t.AgentID("cluster"), t.String()+"/"
	var out []string
	for _, e := range rep.Entries {
		if e.State == "unknown" {
			continue
		}
		switch a := e.Resource.Agent; {
		case a == cluster:
			e.Resource.Agent = "cluster"
		case strings.HasPrefix(a, prefix):
			e.Resource.Agent = strings.TrimPrefix(a, prefix)
		}
		out = append(out, describe(e))
	}
	for _, inv := range rep.Invariants {
		if inv.Status == "fail" {
			out = append(out, "invariant "+inv.Rule)
		}
	}
	slices.Sort(out)
	return out
}
