package cli

import (
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/garymackenzie/blueprint/internal/hub/drift"
	"github.com/garymackenzie/blueprint/internal/hub/invariants"
)

// Drift reports (#33, ADR-0026). Everything in a report comes from agents
// or the desired state, so all of it goes through terminalSafe.

// driftCmd runs a `bp drift` subcommand.
func driftCmd(e env, sub string, args []string) error {
	switch sub {
	case "list":
		return driftList(e, args)
	case "show":
		return driftShow(e, args)
	case "history":
		return driftHistory(e, args)
	}
	return fmt.Errorf("%w: bp drift list FLEET, or bp drift show|history FLEET/SITE[/CLUSTER]", ErrUsage)
}

// driftTarget parses FLEET/SITE[/CLUSTER] into the API path and query.
func driftTarget(arg string) (string, url.Values, error) {
	parts := strings.Split(arg, "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || parts[1] == "" || (len(parts) == 3 && parts[2] == "") {
		return "", nil, fmt.Errorf("%w: expected FLEET/SITE or FLEET/SITE/CLUSTER", ErrUsage)
	}
	q := url.Values{}
	if len(parts) == 3 {
		q.Set("cluster", parts[2])
	}
	return "/api/v1/drift/" + url.PathEscape(parts[0]) + "/sites/" + url.PathEscape(parts[1]), q, nil
}

// driftShow is `bp drift show FLEET/SITE[/CLUSTER] [--layer L] [--state S]
// [-o json]`: the target's current report.
func driftShow(e env, args []string) error {
	fs := flag.NewFlagSet("drift show", flag.ContinueOnError)
	layer := fs.String("layer", "", "")
	state := fs.String("state", "", "")
	o := outputFlag(fs)
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	if err = checkOutput(*o); err != nil {
		return err
	}
	path, q, err := driftTarget(pos[0])
	if err != nil {
		return err
	}
	if *layer != "" {
		n, lerr := parseLayer(*layer)
		if lerr != nil || layerLabel[n] == "" {
			return fmt.Errorf("%w: --layer must be firmware, os, kubernetes, cni-csi, operators or workloads", ErrUsage)
		}
		q.Set("layer", layerLabel[n])
	}
	if *state != "" {
		q.Set("state", *state)
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var st drift.Stored
	if err = e.hub.do(e.ctx, http.MethodGet, path, nil, &st); err != nil {
		return err
	}
	if *o == "json" {
		return printJSON(e.out, st)
	}
	return printReport(e, pos[0], st)
}

func printReport(e env, target string, st drift.Stored) error {
	r := st.Report
	if r == nil {
		return fmt.Errorf("the hub sent no report for %s", target)
	}
	head := []string{fmt.Sprintf("%s  revision %d  checked %s  changed %s", target, r.Revision, e.ago(&st.ComputedAt), e.ago(&st.ChangedAt))}
	if st.Status == drift.StatusDesiredInvalid {
		head = append(head, "the desired state doesn't render for this target: nothing to compare (bp desired explain)")
	}
	if r.Stale {
		head = append(head, "stale: an agent hasn't been heard from recently; its part is from its last report")
	}
	for _, line := range append(head, "") {
		if _, err := fmt.Fprintln(e.out, terminalSafe(line)); err != nil {
			return err
		}
	}
	if len(r.Layers) > 0 {
		rows := make([][]string, 0, len(r.Layers))
		for _, l := range r.Layers {
			n := []int{l.InSync, l.Drifted, l.Missing, l.Unexpected, l.Unknown, l.Unchecked, l.InvariantsFailed}
			row := []string{layerName(int(l.Layer))}
			for _, v := range n {
				row = append(row, strconv.Itoa(v))
			}
			rows = append(rows, row)
		}
		if err := table(e.out, "LAYER\tIN SYNC\tDRIFTED\tMISSING\tUNEXPECTED\tUNKNOWN\tUNCHECKED\tINVARIANTS FAILED", rows); err != nil {
			return err
		}
	}
	if len(r.Entries) > 0 {
		rows := make([][]string, 0, len(r.Entries))
		for _, en := range r.Entries {
			rows = append(rows, entryRow(en))
		}
		if _, err := fmt.Fprintln(e.out); err != nil {
			return err
		}
		if err := table(e.out, "LAYER\tSTATE\tAGENT\tRESOURCE\tPATH\tEXPECTED\tACTUAL\tSET BY", rows); err != nil {
			return err
		}
	}
	if r.Truncated > 0 {
		if _, err := fmt.Fprintf(e.out, "... and %d more entries not kept in the report\n", r.Truncated); err != nil {
			return err
		}
	}
	return printInvariants(e, r.Invariants)
}

func layerName(n int) string {
	if l, ok := layerLabel[n]; ok {
		return l
	}
	return "-"
}

func entryRow(en drift.Entry) []string {
	res := en.Resource.Kind
	if en.Resource.Namespace != "" {
		res += "/" + en.Resource.Namespace
	}
	if en.Resource.Name != "" {
		res += "/" + en.Resource.Name
	}
	path := en.Path
	if en.Reason != "" {
		path = strings.TrimSpace(path + " (" + en.Reason + ")")
	}
	setBy := en.SetBy.Scope
	if en.SetBy.File != "" {
		setBy += " " + en.SetBy.File
		if en.SetBy.Line > 0 {
			setBy += ":" + strconv.Itoa(en.SetBy.Line)
		}
	}
	cells := []string{
		layerName(int(en.Layer)), string(en.State), en.Resource.Agent, res, path,
		clip(string(en.Expected), 40), clip(string(en.Actual), 40), setBy,
	}
	for i, c := range cells {
		// Cluster data: no control characters, and no tabs to break the table.
		cells[i] = strings.ReplaceAll(terminalSafe(c), "\t", " ")
		if cells[i] == "" {
			cells[i] = "-"
		}
	}
	return cells
}

// printInvariants lists the rules that failed or couldn't be checked.
func printInvariants(e env, results []invariants.Result) error {
	var rows [][]string
	for _, res := range results {
		if res.Status == invariants.StatusPass {
			continue
		}
		reason := res.Reason
		if res.Stale {
			reason = strings.TrimSpace(reason + " (stale)")
		}
		rows = append(rows, []string{
			string(res.Status), string(res.Severity), layerName(int(res.Layer)),
			strings.ReplaceAll(terminalSafe(res.Rule), "\t", " "), strings.ReplaceAll(terminalSafe(clip(reason, 80)), "\t", " "),
		})
	}
	if len(rows) == 0 {
		return nil
	}
	if _, err := fmt.Fprintln(e.out, "\nInvariants not passing:"); err != nil {
		return err
	}
	return table(e.out, "STATUS\tSEVERITY\tLAYER\tRULE\tREASON", rows)
}

// driftHistory is `bp drift history FLEET/SITE[/CLUSTER] [--limit N]
// [-o json]`: past reports, newest first.
func driftHistory(e env, args []string) error {
	fs := flag.NewFlagSet("drift history", flag.ContinueOnError)
	limit := fs.Int("limit", 20, "")
	o := outputFlag(fs)
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	if err = checkOutput(*o); err != nil {
		return err
	}
	if *limit < 1 {
		return fmt.Errorf("%w: --limit must be at least 1", ErrUsage)
	}
	path, q, err := driftTarget(pos[0])
	if err != nil {
		return err
	}
	q.Set("limit", strconv.Itoa(*limit))
	var resp struct {
		Entries []drift.HistoryEntry `json:"entries"`
	}
	if err = e.hub.do(e.ctx, http.MethodGet, path+"/history?"+q.Encode(), nil, &resp); err != nil {
		return err
	}
	if *o == "json" {
		return printJSON(e.out, resp.Entries)
	}
	rows := make([][]string, 0, len(resp.Entries))
	for _, h := range resp.Entries {
		var drifted, unknown, failed int
		for _, l := range h.Layers {
			drifted += l.Drifted + l.Missing + l.Unexpected
			unknown += l.Unknown
			failed += l.InvariantsFailed
		}
		rows = append(rows, []string{
			h.RecordedAt.UTC().Format("2006-01-02 15:04:05"), terminalSafe(string(h.Status)), strconv.FormatInt(h.Revision, 10),
			strconv.Itoa(drifted), strconv.Itoa(unknown), strconv.Itoa(failed), terminalSafe(shortCommit(h.Digest)),
		})
	}
	return table(e.out, "RECORDED\tSTATUS\tREVISION\tDRIFTED\tUNKNOWN\tINVARIANTS FAILED\tDIGEST", rows)
}
