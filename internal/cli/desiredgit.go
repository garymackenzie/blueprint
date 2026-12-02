package cli

import (
	"errors"
	"flag"
	"fmt"
	"strings"
)

// Desired-state Git sync (ADR-0023): status and conflict resolution.

type gitSyncView struct {
	URL       string `json:"url"`
	Branch    string `json:"branch"`
	Path      string `json:"path"`
	Direction string `json:"direction"`
	Interval  string `json:"interval"`
	State     struct {
		State        string `json:"state"`
		LastCommit   string `json:"last_commit"`
		LastRevision int64  `json:"last_revision"`
		Updated      string `json:"updated"`
		Detail       struct {
			GitTip       string        `json:"git_tip"`
			Head         int64         `json:"head"`
			Error        string        `json:"error"`
			FailedCommit string        `json:"failed_commit"`
			Problems     []problemJSON `json:"problems"`
			Pending      int64         `json:"pending"`
			Message      string        `json:"message"`
			Resolved     *struct {
				Winner string `json:"winner"`
				By     string `json:"by"`
				At     string `json:"at"`
			} `json:"resolved"`
		} `json:"detail"`
	} `json:"state"`
}

// desiredGitStatus is `bp desired git-status --fleet F [-o json]`.
func desiredGitStatus(e env, args []string) error {
	fs := flag.NewFlagSet("desired git-status", flag.ContinueOnError)
	fleet := fleetFlag(fs)
	o := outputFlag(fs)
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	if err := errors.Join(needFleet("desired git-status", *fleet), checkOutput(*o)); err != nil {
		return err
	}
	var v gitSyncView
	if err := e.hub.do(e.ctx, "GET", desiredPath(*fleet, "git"), nil, &v); err != nil {
		return err
	}
	if *o == "json" {
		return printJSON(e.out, v)
	}
	st, d := v.State, v.State.Detail
	where := v.URL + " " + v.Branch
	if v.Path != "" {
		where += ":" + v.Path
	}
	lines := []string{
		fmt.Sprintf("%s: %s, every %s (%s)", *fleet, v.Direction, v.Interval, where),
		"state:   " + strings.ToUpper(st.State),
		fmt.Sprintf("in sync: revision %d = commit %s", st.LastRevision, shortOr(st.LastCommit)),
		fmt.Sprintf("now:     revision %d, commit %s", d.Head, shortOr(d.GitTip)),
	}
	if d.Pending != 0 {
		lines = append(lines, fmt.Sprintf("held:    revision %d, for an admin", d.Pending))
	}
	if d.FailedCommit != "" {
		lines = append(lines, "refused: commit "+shortOr(d.FailedCommit))
	}
	for _, p := range d.Problems {
		loc := p.File
		if p.Line > 0 {
			loc += fmt.Sprintf(":%d:%d", p.Line, p.Col)
		}
		if p.Path != "" {
			loc += ": " + p.Path
		}
		lines = append(lines, "  "+strings.TrimPrefix(loc+": "+p.Msg, ": "))
	}
	if d.Error != "" {
		lines = append(lines, "error:   "+d.Error)
	}
	if d.Message != "" {
		lines = append(lines, "", d.Message)
	}
	if r := d.Resolved; r != nil {
		lines = append(lines, fmt.Sprintf("last resolved: %s won (%s, %s)", r.Winner, r.By, r.At))
	}
	_, err := fmt.Fprintln(e.out, terminalSafe(strings.Join(lines, "\n")))
	return err
}

func shortOr(sha string) string {
	if sha == "" {
		return "(none)"
	}
	return shortCommit(sha)
}

// desiredGitResolve is `bp desired git-resolve --fleet F --winner
// blueprint|git` (admin).
func desiredGitResolve(e env, args []string) error {
	fs := flag.NewFlagSet("desired git-resolve", flag.ContinueOnError)
	fleet := fleetFlag(fs)
	winner := fs.String("winner", "", "")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	if err := needFleet("desired git-resolve", *fleet); err != nil {
		return err
	}
	if *winner != "blueprint" && *winner != "git" {
		return fmt.Errorf("%w: --winner must be blueprint (Git gets Blueprint's files) or git (Git's files become a revision)", ErrUsage)
	}
	var resp struct {
		State struct {
			LastCommit   string `json:"last_commit"`
			LastRevision int64  `json:"last_revision"`
		} `json:"state"`
	}
	if err := e.hub.do(e.ctx, "POST", desiredPath(*fleet, "git", "resolve"), map[string]string{"winner": *winner}, &resp); err != nil {
		return explain(err, "")
	}
	_, err := fmt.Fprintf(e.out, "%s: %s won; revision %d and commit %s match, and sync carries on\n",
		*fleet, *winner, resp.State.LastRevision, shortOr(resp.State.LastCommit))
	return err
}
