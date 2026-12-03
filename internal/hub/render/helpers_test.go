package render

import (
	"fmt"
	"strings"
	"testing"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// resolve parses YAML documents (each without its apiVersion line,
// separated by "---") and resolves t.
func resolve(t *testing.T, yaml string, tg desired.Target) *desired.Effective {
	t.Helper()
	eff, probs := newSet(t, yaml).Resolve(tg)
	if probs.Err() != nil {
		t.Fatalf("Resolve: %v", probs)
	}
	return eff
}

// newSet parses YAML documents as resolve does into a set.
func newSet(t *testing.T, yaml string) *desired.Set {
	t.Helper()
	var docs []desired.Doc
	for i, body := range strings.Split(yaml, "---\n") {
		ds, probs := desired.Parse(fmt.Sprintf("doc%d.yaml", i), []byte("apiVersion: "+desired.APIVersion+"\n"+body))
		if probs.Err() != nil {
			t.Fatalf("parse: %v", probs)
		}
		docs = append(docs, ds...)
	}
	s, probs := desired.NewSet(docs)
	if probs.Err() != nil {
		t.Fatalf("NewSet: %v", probs)
	}
	return s
}

// summary is an item in one line: key, where it's checked, layer, ensure,
// then each expectation and unchecked field.
func summary(it Item) string {
	k := it.Key
	out := fmt.Sprintf("%s/%s/%s/%s", k.Group, k.Kind, k.Namespace, k.Name)
	if it.Nodes != OnCluster {
		out += " nodes=" + string(it.Nodes)
	}
	if it.Hardware != nil {
		out += " hw=" + it.Hardware.Vendor + "/" + it.Hardware.Model
	}
	if it.Match != nil {
		out += " match=" + it.Match.Class + ":" + it.Match.Name
	}
	out += fmt.Sprintf(" layer=%d %s", it.Layer, it.Ensure)
	for _, e := range it.Expect {
		out += fmt.Sprintf(" | %s %s", e.Path, e.Op)
		if e.Order != "" {
			out += "(" + string(e.Order) + ")"
		}
		out += " " + string(e.Value)
	}
	for _, i := range it.Ignore {
		out += " | ignore " + i
	}
	for _, u := range it.Unchecked {
		out += " | unchecked " + u.From
		if u.Path != "" {
			out += " @ " + u.Path
		}
	}
	if it.NotReported != "" {
		out += " | not reported"
	}
	return out
}

func summaries(items []Item) []string {
	var out []string
	for _, it := range items {
		out = append(out, summary(it))
	}
	return out
}

// items is Items for a desired state where everything gives an item.
func items(t *testing.T, eff *desired.Effective) []Item {
	t.Helper()
	its, skipped := Items(eff)
	if len(skipped) > 0 {
		t.Fatalf("unchecked entries: %+v", skipped)
	}
	return its
}
