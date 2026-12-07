package cli

import (
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/garymackenzie/blueprint/internal/hub/drift"
)

// `bp drift list` (#36, ADR-0027): a fleet's targets, most drift first,
// with the API's shared filter.

// Paging: a page without --all, the page size with it, and how many rows
// --all fetches at most.
const (
	defaultDriftListLimit = 50
	driftListPage         = 1000
	driftListMost         = 20000
)

// listFlag is a flag that can be given more than once.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }

func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

// driftListQuery reads list's flags into the API query.
type driftListQuery struct {
	layer, state   string
	groups, labels listFlag
	stale, invalid bool
}

func (d driftListQuery) values() (url.Values, error) {
	q := url.Values{}
	if d.layer != "" {
		n, err := parseLayer(d.layer)
		if err != nil || layerLabel[n] == "" {
			return nil, fmt.Errorf("%w: --layer must be firmware, os, kubernetes, cni-csi, operators or workloads", ErrUsage)
		}
		q.Set("layer", layerLabel[n])
	}
	if d.state != "" {
		q.Set("state", d.state)
	}
	q["group"] = d.groups
	for _, l := range d.labels {
		if k, _, ok := strings.Cut(l, "="); !ok || k == "" {
			return nil, fmt.Errorf("%w: --label wants KEY=VALUE", ErrUsage)
		}
		q.Add("label", l)
	}
	if d.stale {
		q.Set("stale", "true")
	}
	if d.invalid {
		q.Set("status", string(drift.StatusDesiredInvalid))
	}
	return q, nil
}

// driftList is `bp drift list FLEET [--layer L] [--state S] [--group G]...
// [--label K=V]... [--stale] [--invalid] [--limit N] [--all] [-o json]`.
func driftList(e env, args []string) error {
	fs := flag.NewFlagSet("drift list", flag.ContinueOnError)
	var d driftListQuery
	fs.StringVar(&d.layer, "layer", "", "")
	fs.StringVar(&d.state, "state", "", "")
	fs.Var(&d.groups, "group", "")
	fs.Var(&d.labels, "label", "")
	fs.BoolVar(&d.stale, "stale", false, "")
	fs.BoolVar(&d.invalid, "invalid", false, "")
	limit := fs.Int("limit", defaultDriftListLimit, "")
	all := fs.Bool("all", false, "")
	o := outputFlag(fs)
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	if err = checkOutput(*o); err != nil {
		return err
	}
	if *limit < 1 || *limit > driftListPage {
		return fmt.Errorf("%w: --limit must be from 1 to %d", ErrUsage, driftListPage)
	}
	q, err := d.values()
	if err != nil {
		return err
	}
	page := *limit
	if *all {
		page = driftListPage
	}
	q.Set("limit", strconv.Itoa(page))
	targets, more, err := fetchDriftList(e, pos[0], q, *all)
	if err != nil {
		return err
	}
	if *o == "json" {
		return printJSON(e.out, targets)
	}
	if err = printDriftList(e, targets); err != nil {
		return err
	}
	switch {
	case more && *all:
		_, err = fmt.Fprintf(e.out, "stopped at %d targets: narrow the filter\n", len(targets))
	case more:
		_, err = fmt.Fprintln(e.out, "more: use --all or narrow the filter")
	}
	return err
}

// fetchDriftList gets the first page, or with all every page up to
// driftListMost targets; more says targets were left.
func fetchDriftList(e env, fleet string, q url.Values, all bool) ([]drift.Summary, bool, error) {
	if fleet == "" || strings.Contains(fleet, "/") {
		return nil, false, fmt.Errorf("%w: bp drift list FLEET", ErrUsage)
	}
	var out []drift.Summary
	for {
		var resp struct {
			Targets []drift.Summary `json:"targets"`
			Next    string          `json:"next"`
		}
		if err := e.hub.do(e.ctx, http.MethodGet, "/api/v1/drift/"+url.PathEscape(fleet)+"?"+q.Encode(), nil, &resp); err != nil {
			return nil, false, err
		}
		out = append(out, resp.Targets...)
		if resp.Next == "" {
			return out, false, nil
		}
		if !all || len(out) >= driftListMost {
			return out, true, nil
		}
		q.Set("after", resp.Next)
	}
}

func printDriftList(e env, targets []drift.Summary) error {
	rows := make([][]string, 0, len(targets))
	for _, s := range targets {
		target := s.Target.Site
		if s.Target.Cluster != "" {
			target += "/" + s.Target.Cluster
		}
		stale := ""
		if s.Stale {
			stale = "stale"
		}
		cells := []string{
			target, string(s.Status), strconv.Itoa(s.Drifted), strconv.Itoa(s.Unknown), strconv.Itoa(s.FailedInvariants),
			layerStrip(s.Layers), stale, e.ago(&s.ChangedAt),
		}
		for i, c := range cells {
			cells[i] = strings.ReplaceAll(terminalSafe(c), "\t", " ")
		}
		rows = append(rows, cells)
	}
	return table(e.out, "TARGET\tSTATUS\tDRIFTED\tUNKNOWN\tINVARIANTS FAILED\tF/O/K/C/P/W\tSTALE\tCHANGED", rows)
}

// layerStrip is the drift items of each layer, firmware to workloads: a
// count, "?" for unknown items only, or "-".
func layerStrip(layers []drift.LayerSummary) string {
	cells := []string{"-", "-", "-", "-", "-", "-"}
	for _, l := range layers {
		i := int(l.Layer) - 1
		if i < 0 || i >= len(cells) {
			continue
		}
		switch n := l.Drifted + l.Missing + l.Unexpected; {
		case n > 0:
			cells[i] = strconv.Itoa(n)
		case l.Unknown > 0:
			cells[i] = "?"
		}
	}
	return strings.Join(cells, "/")
}
