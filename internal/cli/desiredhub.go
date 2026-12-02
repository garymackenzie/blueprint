package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Desired-state revisions on the hub (#30, ADR-0023): push, pull, log,
// show, diff and revert, and admin decisions on pending revisions.

// revisionMarker is the file `bp desired pull` and `push` leave in a
// directory: the fleet and the revision its files came from, the parent
// of the next push.
const revisionMarker = ".blueprint-revision"

func readMarker(dir string) (fleet string, rev int64, ok bool) {
	data, err := os.ReadFile(filepath.Join(dir, revisionMarker)) //nolint:gosec // the operator names the directory
	if err != nil {
		return "", 0, false
	}
	f := strings.Fields(string(data))
	if len(f) != 2 {
		return "", 0, false
	}
	n, err := strconv.ParseInt(f[1], 10, 64)
	return f[0], n, err == nil && n > 0
}

func writeMarker(dir, fleet string, rev int64) error {
	if err := os.WriteFile(filepath.Join(dir, revisionMarker), fmt.Appendf(nil, "%s %d\n", fleet, rev), 0o600); err != nil {
		return fmt.Errorf("recording the revision: %w", err)
	}
	return nil
}

type revisionView struct {
	ID     int64  `json:"id"`
	Fleet  string `json:"fleet"`
	Parent int64  `json:"parent"`
	Author struct {
		Name    string `json:"name"`
		Service bool   `json:"service"`
	} `json:"author"`
	Message string    `json:"message"`
	Created time.Time `json:"created"`
	Digest  string    `json:"digest"`
	Files   int       `json:"files"`
	Bytes   int64     `json:"bytes"`
	Source  struct {
		Kind      string `json:"kind"`
		GitCommit string `json:"git_commit"`
	} `json:"source"`
	NeededAdmin bool `json:"needed_admin"`
}

type changeView struct {
	Scope string   `json:"scope"`
	Op    string   `json:"op"`
	Path  string   `json:"path"`
	Old   jsonText `json:"old"`
	New   jsonText `json:"new"`
	File  string   `json:"file"`
	Line  int      `json:"line"`
}

// jsonText keeps a JSON value as its text.
type jsonText string

func (j *jsonText) UnmarshalJSON(b []byte) error { *j = jsonText(b); return nil }

type createResult struct {
	Revision    revisionView `json:"revision"`
	Changes     []changeView `json:"changes"`
	NeverScopes []string     `json:"never_scopes"`
	Pending     bool         `json:"pending"`
	DryRun      bool         `json:"dry_run"`
}

type fileBody struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func desiredPath(fleet string, parts ...string) string {
	p := "/api/v1/desired/" + url.PathEscape(fleet)
	for _, s := range parts {
		p += "/" + url.PathEscape(s)
	}
	return p
}

// printChanges prints one line per change: + added, - removed, ~ changed.
func printChanges(out io.Writer, cs []changeView) error {
	if len(cs) == 0 {
		_, err := fmt.Fprintln(out, "no changes to the desired state")
		return err
	}
	for _, c := range cs {
		mark := map[string]string{"add": "+", "remove": "-", "change": "~"}[c.Op]
		what := c.Scope
		if c.Path != "" {
			what += ": " + c.Path
		}
		var val string
		switch {
		case c.Path == "":
			val = "" // a whole document
		case c.Op == "change":
			val = " " + clip(string(c.Old), 60) + " -> " + clip(string(c.New), 60)
		case c.Op == "add":
			val = " " + clip(string(c.New), 80)
		default:
			val = " (was " + clip(string(c.Old), 80) + ")"
		}
		where := ""
		if c.File != "" {
			where = fmt.Sprintf("  (%s:%d)", c.File, c.Line)
		}
		if _, err := fmt.Fprintln(out, terminalSafe(mark+" "+what+val+where)); err != nil {
			return err
		}
	}
	return nil
}

// errNothingToPush means the files are the parent revision's.
var errNothingToPush = errors.New("nothing to push: the files are the same as the parent revision's")

// explain turns the hub's desired-state refusals into advice. dir, when
// set, prefixes problem file names so they open in an editor.
func explain(err error, dir string) error {
	var he *HubError
	if !errors.As(err, &he) {
		return err
	}
	switch he.Code {
	case "invalid":
		lines := make([]string, len(he.Problems))
		for i, p := range he.Problems {
			ve := desired.ValidationError{File: p.File, Pos: desired.Pos{Line: p.Line, Col: p.Col}, Msg: p.Msg}
			if p.File != "" && dir != "" {
				ve.File = filepath.Join(dir, filepath.FromSlash(p.File))
			}
			if p.Path != "" {
				ve.Path, _ = desired.ParsePath(p.Path)
			}
			lines[i] = terminalSafe(ve.Error())
		}
		return fmt.Errorf("%d problem(s) in the desired state:\n%s", len(lines), strings.Join(lines, "\n"))
	case "conflict":
		return fmt.Errorf("the fleet changed: its head is now revision %d. Run `bp desired pull`, redo your edits on top, and push again", he.Head)
	case "needs_admin":
		return fmt.Errorf("this sets or widens blueprint.io/approval: never (in %s), which needs an admin", terminalSafe(strings.Join(he.Scopes, ", ")))
	case "no_change":
		return errNothingToPush
	}
	return err
}

// desiredFiles reads the YAML files under dir with paths relative to it.
func desiredFiles(dir string) ([]fileBody, error) {
	paths, err := yamlFiles([]string{dir})
	if err != nil {
		return nil, err
	}
	out := make([]fileBody, 0, len(paths))
	for _, p := range paths {
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", p, err)
		}
		data, err := readLimited(p)
		if err != nil {
			return nil, err
		}
		out = append(out, fileBody{Path: filepath.ToSlash(rel), Content: string(data)})
	}
	return out, nil
}

// desiredPush is `bp desired push DIR -m MSG [--fleet F] [--parent N]
// [--dry-run]`: validate locally, show what changes, then create a
// revision on the hub.
func desiredPush(e env, args []string) error {
	fs := flag.NewFlagSet("desired push", flag.ContinueOnError)
	msg := fs.String("m", "", "")
	fs.StringVar(msg, "message", "", "")
	fleetFlag := fs.String("fleet", "", "")
	parent := fs.Int64("parent", 0, "")
	dry := fs.Bool("dry-run", false, "")
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	dir := pos[0]
	if strings.TrimSpace(*msg) == "" && !*dry {
		return fmt.Errorf("%w: desired push needs -m MESSAGE: why this change", ErrUsage)
	}
	set, err := loadSet([]string{dir})
	if err != nil {
		return err
	}
	fleet := set.Fleet
	if *fleetFlag != "" && *fleetFlag != fleet {
		return fmt.Errorf("the files are for fleet %q, not %q", fleet, *fleetFlag)
	}
	files, err := desiredFiles(dir)
	if err != nil {
		return err
	}
	if *parent == 0 {
		if mf, rev, ok := readMarker(dir); ok && mf == fleet {
			*parent = rev
		} else if *parent, err = headID(e, fleet); err != nil {
			return err
		}
	}
	body := map[string]any{"parent": *parent, "message": *msg, "files": files, "dry_run": true}
	if strings.TrimSpace(*msg) == "" {
		body["message"] = "dry run"
	}
	var res createResult
	if err = e.hub.do(e.ctx, "POST", desiredPath(fleet, "revisions"), body, &res); err != nil {
		return explain(err, dir)
	}
	if err = printChanges(e.out, res.Changes); err != nil {
		return err
	}
	if *dry {
		_, err = fmt.Fprintf(e.out, "dry run: would create a revision of %s on revision %d%s\n", fleet, *parent, heldNote(res))
		return err
	}
	body["dry_run"], body["message"] = false, *msg
	if err = e.hub.do(e.ctx, "POST", desiredPath(fleet, "revisions"), body, &res); err != nil {
		return explain(err, dir)
	}
	if !res.Pending {
		if err = writeMarker(dir, fleet, res.Revision.ID); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(e.out, "revision %d of %s (parent %d)%s\n", res.Revision.ID, fleet, res.Revision.Parent, heldNote(res))
	return err
}

func heldNote(res createResult) string {
	if res.Pending {
		return ": held for an admin (bp desired apply-pending)"
	}
	return ""
}

// headID is the fleet's head revision, or 0 when it has none.
func headID(e env, fleet string) (int64, error) {
	var head struct{ Revision revisionView }
	err := e.hub.do(e.ctx, "GET", desiredPath(fleet), nil, &head)
	var he *HubError
	if errors.As(err, &he) && he.Code == "not_found" {
		return 0, nil
	}
	return head.Revision.ID, err
}

// fleetFlag adds the required --fleet flag.
func fleetFlag(fs *flag.FlagSet) *string { return fs.String("fleet", "", "") }

func needFleet(cmd, fleet string) error {
	if fleet == "" {
		return fmt.Errorf("%w: %s needs --fleet", ErrUsage, cmd)
	}
	return nil
}

// desiredPull is `bp desired pull --fleet F [--revision N] DIR`: write a
// revision's files into DIR and record it as the parent of the next push.
func desiredPull(e env, args []string) error {
	fs := flag.NewFlagSet("desired pull", flag.ContinueOnError)
	fleet := fleetFlag(fs)
	rev := fs.Int64("revision", 0, "")
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	if err = needFleet("desired pull", *fleet); err != nil {
		return err
	}
	if *rev == 0 {
		if *rev, err = headID(e, *fleet); err != nil {
			return err
		}
		if *rev == 0 {
			return fmt.Errorf("fleet %s has no desired state yet", *fleet)
		}
	}
	var resp struct{ Files []fileBody }
	if err = e.hub.do(e.ctx, "GET", desiredPath(*fleet, "revisions", strconv.FormatInt(*rev, 10), "files"), nil, &resp); err != nil {
		return err
	}
	dir := pos[0]
	keep := map[string]bool{}
	for _, f := range resp.Files {
		// The hub checked the paths; check again before writing.
		if msg := desiredstore.CheckPath(f.Path); msg != "" {
			return fmt.Errorf("refusing to write %q: %s", terminalSafe(f.Path), msg)
		}
		p := filepath.Join(dir, filepath.FromSlash(f.Path))
		if err = os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			return fmt.Errorf("writing %s: %w", p, err)
		}
		if err = os.WriteFile(p, []byte(f.Content), 0o600); err != nil {
			return fmt.Errorf("writing %s: %w", p, err)
		}
		keep[filepath.Clean(p)] = true
	}
	if err = writeMarker(dir, *fleet, *rev); err != nil {
		return err
	}
	local, err := yamlFiles([]string{dir})
	if err != nil {
		return err
	}
	for _, p := range local {
		if !keep[filepath.Clean(p)] {
			if _, err = fmt.Fprintf(e.out, "note: %s is not in revision %d; a push would include it\n", p, *rev); err != nil {
				return err
			}
		}
	}
	_, err = fmt.Fprintf(e.out, "revision %d of %s: %d file(s) in %s\n", *rev, *fleet, len(resp.Files), dir)
	return err
}
