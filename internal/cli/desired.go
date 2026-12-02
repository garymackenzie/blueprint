package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// maxDesiredFile bounds one desired-state file.
const maxDesiredFile = 8 << 20

// labelFlags collects repeated --label k=v.
type labelFlags map[string]string

func (l labelFlags) String() string { return "" }

func (l labelFlags) Set(kv string) error {
	k, v, ok := strings.Cut(kv, "=")
	if !ok || k == "" {
		return fmt.Errorf("want key=value, got %q", kv)
	}
	l[k] = v
	return nil
}

// desiredCmd runs a `bp desired` subcommand.
func desiredCmd(e env, sub string, args []string) error {
	switch sub {
	case "validate":
		return desiredValidate(e, args)
	case "render":
		return desiredRender(e, args)
	case "push":
		return desiredPush(e, args)
	case "pull":
		return desiredPull(e, args)
	case "log":
		return desiredLog(e, args)
	case "show":
		return desiredShow(e, args)
	case "diff":
		return desiredDiff(e, args)
	case "revert":
		return desiredRevert(e, args)
	case "pending":
		return desiredPending(e, args)
	case "apply-pending":
		return desiredDecide(e, args, true)
	case "reject-pending":
		return desiredDecide(e, args, false)
	default:
		return fmt.Errorf("%w: unknown command %q", ErrUsage, strings.TrimSpace("desired "+sub))
	}
}

// desiredValidate is `bp desired validate PATH...`: parse and validate
// desired-state files locally, without a hub (ADR-0021).
func desiredValidate(e env, args []string) error {
	fs := flag.NewFlagSet("desired validate", flag.ContinueOnError)
	paths, err := parse(fs, args, -1)
	if err != nil {
		return err
	}
	set, err := loadSet(paths)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(e.out, "%d document(s) for fleet %s: valid\n", len(set.Docs), set.Fleet)
	return err
}

// desiredRender is `bp desired render --site S [--cluster C] [--label k=v]
// PATH...`: the merged desired state for one target, with where each value
// came from.
func desiredRender(e env, args []string) error {
	fs := flag.NewFlagSet("desired render", flag.ContinueOnError)
	site := fs.String("site", "", "")
	cluster := fs.String("cluster", "", "")
	labels := labelFlags{}
	fs.Var(labels, "label", "")
	paths, err := parse(fs, args, -1)
	if err != nil {
		return err
	}
	if *site == "" {
		return fmt.Errorf("%w: desired render needs --site", ErrUsage)
	}
	set, err := loadSet(paths)
	if err != nil {
		return err
	}
	eff, probs := set.Resolve(desired.Target{Site: *site, Cluster: *cluster, SiteLabels: labels})
	if probs.Err() != nil {
		return problemsError(probs)
	}
	enc := json.NewEncoder(e.out)
	enc.SetIndent("", "  ")
	return enc.Encode(eff)
}

// loadSet reads the YAML files at paths (directories are walked) into a
// validated set, with every invariant checked against the hub's built-in
// library (ADR-0025).
func loadSet(paths []string) (*desired.Set, error) {
	if len(paths) == 0 {
		return nil, fmt.Errorf("%w: give one or more files or directories", ErrUsage)
	}
	files, err := yamlFiles(paths)
	if err != nil {
		return nil, err
	}
	var docs []desired.Doc
	var probs desired.ValidationErrors
	for _, f := range files {
		data, err := readLimited(f)
		if err != nil {
			return nil, err
		}
		ds, ps := desired.Parse(f, data)
		docs, probs = append(docs, ds...), append(probs, ps...)
	}
	set, ps := desired.NewSet(docs)
	probs = append(probs, ps...)
	probs = append(probs, set.CheckInvariants(invariants.Builtin())...)
	if probs.Err() != nil {
		return nil, problemsError(probs)
	}
	if len(docs) == 0 {
		return nil, fmt.Errorf("no desired-state documents in %s", strings.Join(paths, ", "))
	}
	return set, nil
}

func problemsError(probs desired.ValidationErrors) error {
	return fmt.Errorf("%d problem(s) in the desired state:\n%w", len(probs), probs)
}

// yamlFiles expands paths to .yaml and .yml files, sorted, each once.
func yamlFiles(paths []string) ([]string, error) {
	seen := map[string]bool{}
	for _, p := range paths {
		err := filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && (path == p || strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml")) {
				seen[path] = true
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", p, err)
		}
	}
	out := make([]string, 0, len(seen))
	for f := range seen {
		out = append(out, f)
	}
	sort.Strings(out)
	return out, nil
}

func readLimited(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // the operator names the files
	if err != nil {
		return nil, fmt.Errorf("reading desired state: %w", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxDesiredFile+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	if len(data) > maxDesiredFile {
		return nil, fmt.Errorf("%s is larger than %d MiB", path, maxDesiredFile>>20)
	}
	return data, nil
}
