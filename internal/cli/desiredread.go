package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
)

// Reading a fleet's revisions, reverting, and admin decisions on pending
// revisions (#30, ADR-0023).

// shortCommit is a Git commit SHA's first 12 characters.
func shortCommit(sha string) string { return sha[:min(12, len(sha))] }

// desiredLog is `bp desired log --fleet F [--limit N] [-o json]`.
func desiredLog(e env, args []string) error {
	fs := flag.NewFlagSet("desired log", flag.ContinueOnError)
	fleet := fleetFlag(fs)
	limit := fs.Int("limit", 20, "")
	o := outputFlag(fs)
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	if err := errors.Join(needFleet("desired log", *fleet), checkOutput(*o)); err != nil {
		return err
	}
	var resp struct{ Revisions []revisionView }
	if err := e.hub.do(e.ctx, "GET", desiredPath(*fleet, "revisions")+"?limit="+strconv.Itoa(*limit), nil, &resp); err != nil {
		return err
	}
	if *o == "json" {
		return printJSON(e.out, resp.Revisions)
	}
	rows := make([][]string, len(resp.Revisions))
	for i, r := range resp.Revisions {
		first, _, _ := strings.Cut(r.Message, "\n")
		src := r.Source.Kind
		if r.Source.GitCommit != "" {
			src += " " + shortCommit(r.Source.GitCommit)
		}
		rows[i] = []string{
			strconv.FormatInt(r.ID, 10), strconv.FormatInt(r.Parent, 10), terminalSafe(r.Author.Name),
			e.ago(&r.Created), terminalSafe(src), terminalSafe(clip(first, 60)),
		}
	}
	return table(e.out, "REVISION\tPARENT\tAUTHOR\tWHEN\tSOURCE\tMESSAGE", rows)
}

// desiredShow is `bp desired show --fleet F [REV] [--file PATH] [-o json]`.
func desiredShow(e env, args []string) error {
	fs := flag.NewFlagSet("desired show", flag.ContinueOnError)
	fleet := fleetFlag(fs)
	file := fs.String("file", "", "")
	o := outputFlag(fs)
	pos, err := parse(fs, args, -1)
	if err != nil {
		return err
	}
	if err = errors.Join(needFleet("desired show", *fleet), checkOutput(*o)); err != nil {
		return err
	}
	rev, err := revArg(e, *fleet, pos)
	if err != nil {
		return err
	}
	if *file != "" {
		var resp struct{ Files []fileBody }
		if err = e.hub.do(e.ctx, "GET", desiredPath(*fleet, "revisions", rev, "files"), nil, &resp); err != nil {
			return err
		}
		for _, f := range resp.Files {
			if f.Path == *file {
				_, err = io.WriteString(e.out, f.Content)
				return err
			}
		}
		return fmt.Errorf("revision %s has no file %s", rev, *file)
	}
	var resp struct {
		Revision revisionView `json:"revision"`
		Files    []struct {
			Path string `json:"path"`
			Size int    `json:"size"`
		} `json:"files"`
	}
	if err = e.hub.do(e.ctx, "GET", desiredPath(*fleet, "revisions", rev), nil, &resp); err != nil {
		return err
	}
	if *o == "json" {
		return printJSON(e.out, resp)
	}
	r := resp.Revision
	author := r.Author.Name
	if r.Author.Service {
		author += " (service)"
	}
	lines := []string{
		fmt.Sprintf("revision %d of %s (parent %d)", r.ID, r.Fleet, r.Parent),
		"author:  " + author,
		"created: " + r.Created.Format(time.RFC3339),
		"digest:  " + r.Digest,
		"source:  " + strings.TrimSpace(r.Source.Kind+" "+r.Source.GitCommit),
	}
	if r.NeededAdmin {
		lines = append(lines, "needed an admin: yes")
	}
	lines = append(lines, "", r.Message, "")
	for _, f := range resp.Files {
		lines = append(lines, fmt.Sprintf("  %8d  %s", f.Size, f.Path))
	}
	_, err = fmt.Fprintln(e.out, terminalSafe(strings.Join(lines, "\n")))
	return err
}

// revArg is the revision named in pos, or the head.
func revArg(e env, fleet string, pos []string) (string, error) {
	switch len(pos) {
	case 0:
		id, err := headID(e, fleet)
		if err != nil {
			return "", err
		}
		if id == 0 {
			return "", fmt.Errorf("fleet %s has no desired state yet", fleet)
		}
		return strconv.FormatInt(id, 10), nil
	case 1:
		if _, err := desiredstore.ParseID(pos[0]); err != nil {
			return "", fmt.Errorf("%w: %w", ErrUsage, err)
		}
		return strings.TrimPrefix(pos[0], "r"), nil
	}
	return "", fmt.Errorf("%w: give at most one revision", ErrUsage)
}

// desiredDiff is `bp desired diff --fleet F [FROM [TO]]` between two
// revisions (TO defaults to the head, FROM to TO's parent), or
// `bp desired diff DIR`: local files against the head.
func desiredDiff(e env, args []string) error {
	fs := flag.NewFlagSet("desired diff", flag.ContinueOnError)
	fleet := fleetFlag(fs)
	pos, err := parse(fs, args, -1)
	if err != nil {
		return err
	}
	if len(pos) == 1 {
		if fi, statErr := os.Stat(pos[0]); statErr == nil && fi.IsDir() {
			err = desiredPush(e, []string{"--dry-run", "--fleet", *fleet, pos[0]})
			if errors.Is(err, errNothingToPush) {
				return printChanges(e.out, nil)
			}
			return err
		}
	}
	if err = needFleet("desired diff", *fleet); err != nil {
		return err
	}
	q := url.Values{}
	switch len(pos) {
	case 0:
	case 1:
		q.Set("from", pos[0])
	case 2:
		q.Set("from", pos[0])
		q.Set("to", pos[1])
	default:
		return fmt.Errorf("%w: desired diff takes at most two revisions", ErrUsage)
	}
	if len(pos) == 0 {
		head, headErr := headID(e, *fleet)
		if headErr != nil {
			return headErr
		}
		var resp struct{ Revision revisionView }
		if err = e.hub.do(e.ctx, "GET", desiredPath(*fleet, "revisions", strconv.FormatInt(head, 10)), nil, &resp); err != nil {
			return err
		}
		if resp.Revision.Parent != 0 {
			q.Set("from", strconv.FormatInt(resp.Revision.Parent, 10))
		}
	}
	var resp struct{ Changes []changeView }
	if err = e.hub.do(e.ctx, "GET", desiredPath(*fleet, "diff")+"?"+q.Encode(), nil, &resp); err != nil {
		return err
	}
	return printChanges(e.out, resp.Changes)
}

// desiredRevert is `bp desired revert --fleet F REV -m MSG [--parent N]`:
// a new revision with REV's files on top of the head.
func desiredRevert(e env, args []string) error {
	fs := flag.NewFlagSet("desired revert", flag.ContinueOnError)
	fleet := fleetFlag(fs)
	msg := fs.String("m", "", "")
	fs.StringVar(msg, "message", "", "")
	parent := fs.Int64("parent", 0, "")
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	if err = needFleet("desired revert", *fleet); err != nil {
		return err
	}
	if strings.TrimSpace(*msg) == "" {
		*msg = "Revert to revision " + pos[0]
	}
	rev, err := revArg(e, *fleet, pos)
	if err != nil {
		return err
	}
	if *parent == 0 {
		if *parent, err = headID(e, *fleet); err != nil {
			return err
		}
	}
	var res createResult
	if err = e.hub.do(e.ctx, "POST", desiredPath(*fleet, "revisions", rev, "revert"), map[string]any{"parent": *parent, "message": *msg}, &res); err != nil {
		return explain(err, "")
	}
	if err = printChanges(e.out, res.Changes); err != nil {
		return err
	}
	_, err = fmt.Fprintf(e.out, "revision %d of %s (parent %d): the files of revision %s\n", res.Revision.ID, *fleet, res.Revision.Parent, rev)
	return err
}

// desiredPending is `bp desired pending --fleet F [--all] [-o json]`.
func desiredPending(e env, args []string) error {
	fs := flag.NewFlagSet("desired pending", flag.ContinueOnError)
	fleet := fleetFlag(fs)
	all := fs.Bool("all", false, "")
	o := outputFlag(fs)
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	if err := errors.Join(needFleet("desired pending", *fleet), checkOutput(*o)); err != nil {
		return err
	}
	path := desiredPath(*fleet, "pending")
	if *all {
		path += "?all=true"
	}
	var resp struct {
		Pending []struct {
			revisionView
			Reason string `json:"reason"`
			State  string `json:"state"`
		} `json:"pending"`
	}
	if err := e.hub.do(e.ctx, "GET", path, nil, &resp); err != nil {
		return err
	}
	if *o == "json" {
		return printJSON(e.out, resp.Pending)
	}
	rows := make([][]string, len(resp.Pending))
	for i, p := range resp.Pending {
		rows[i] = []string{
			strconv.FormatInt(p.ID, 10), strconv.FormatInt(p.Parent, 10), p.State, terminalSafe(p.Author.Name),
			terminalSafe(shortCommit(p.Source.GitCommit)), terminalSafe(clip(p.Reason, 70)),
		}
	}
	return table(e.out, "REVISION\tPARENT\tSTATE\tAUTHOR\tCOMMIT\tREASON", rows)
}

// desiredDecide is `bp desired apply-pending|reject-pending --fleet F ID`
// (admin).
func desiredDecide(e env, args []string, apply bool) error {
	name, verb := "desired reject-pending", "reject"
	if apply {
		name, verb = "desired apply-pending", "apply"
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fleet := fleetFlag(fs)
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	if err = needFleet(name, *fleet); err != nil {
		return err
	}
	rev, err := revArg(e, *fleet, pos)
	if err != nil {
		return err
	}
	if err = e.hub.do(e.ctx, "POST", desiredPath(*fleet, "pending", rev, verb), nil, nil); err != nil {
		var he *HubError
		if errors.As(err, &he) && he.Code == "conflict" {
			return fmt.Errorf("the fleet's head moved to revision %d since this revision was held; it can't be applied", he.Head)
		}
		return explain(err, "")
	}
	if apply {
		_, err = fmt.Fprintf(e.out, "revision %s is now the head of %s\n", rev, *fleet)
	} else {
		_, err = fmt.Fprintf(e.out, "revision %s rejected\n", rev)
	}
	return err
}
