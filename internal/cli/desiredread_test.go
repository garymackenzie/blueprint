package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
)

// seedRevisions pushes the examples, then two edits of vm.swappiness
// (10 -> 20 -> 30), as otto: revisions 1, 2 and 3.
func seedRevisions(t *testing.T, run func(args ...string) (int, string, string)) string {
	t.Helper()
	dir := copyExamples(t)
	for i, step := range []struct{ old, new string }{{"", ""}, {"10", "20"}, {"20", "30"}} {
		if step.old != "" {
			edit(t, filepath.Join(dir, "global.yaml"), `vm.swappiness: {value: "`+step.old+`"}`, `vm.swappiness: {value: "`+step.new+`"}`)
		}
		if code, _, errOut := run("desired", "push", dir, "-m", []string{"first", "swappiness 20", "30"}[i]); code != 0 {
			t.Fatalf("seeding: %q", errOut)
		}
	}
	return dir
}

func TestDesiredReadCommands(t *testing.T) {
	t.Parallel()
	hub, _ := desiredHubFor(t)
	run := func(args ...string) (int, string, string) {
		t.Helper()
		code, out, errOut, _ := runWith(t, hub, map[string]string{"BP_API_TOKEN": "operator"}, "", args...)
		return code, out, errOut
	}
	dir := seedRevisions(t, run)
	code, out, errOut := run("desired", "diff", dir)
	if code != 0 || !strings.Contains(out, "no changes") {
		t.Errorf("diff DIR: %d %q %q", code, out, errOut)
	}

	code, out, _ = run("desired", "log", "--fleet", "retail")
	if code != 0 || !strings.Contains(out, "REVISION") || !strings.Contains(out, "otto") || !strings.Contains(out, "swappiness 20") || strings.Count(out, "\n") != 4 {
		t.Errorf("log: %d %q", code, out)
	}
	if code, out, _ = run("desired", "log", "--fleet", "retail", "-o", "json"); code != 0 || !strings.Contains(out, `"message": "30"`) {
		t.Errorf("log json: %d %q", code, out)
	}
	code, out, _ = run("desired", "show", "--fleet", "retail", "2")
	if code != 0 || !strings.Contains(out, "revision 2 of retail (parent 1)") || !strings.Contains(out, "author:  otto") || !strings.Contains(out, "sites/site-0042.yaml") {
		t.Errorf("show: %d %q", code, out)
	}
	if code, out, _ = run("desired", "show", "--fleet", "retail", "--file", "global.yaml"); code != 0 || !strings.Contains(out, `value: "30"`) {
		t.Errorf("show --file: %d %q", code, out)
	}
	if code, _, errOut = run("desired", "show", "--fleet", "retail", "--file", "nope.yaml"); code != 1 || !strings.Contains(errOut, "no file nope.yaml") {
		t.Errorf("show missing file: %d %q", code, errOut)
	}
	if code, out, _ = run("desired", "show", "--fleet", "retail", "-o", "json"); code != 0 || !strings.Contains(out, `"id": 3`) {
		t.Errorf("show json: %d %q", code, out)
	}
	if code, out, _ = run("desired", "diff", "--fleet", "retail"); code != 0 || !strings.Contains(out, `"20" -> "30"`) {
		t.Errorf("diff head: %d %q", code, out)
	}
	if code, out, _ = run("desired", "diff", "--fleet", "retail", "1", "2"); code != 0 || !strings.Contains(out, `"10" -> "20"`) {
		t.Errorf("diff 1 2: %d %q", code, out)
	}
	if code, out, _ = run("desired", "diff", "--fleet", "retail", "3"); code != 0 || !strings.Contains(out, "no changes") {
		t.Errorf("diff head to head: %d %q", code, out)
	}
	code, out, _ = run("desired", "revert", "--fleet", "retail", "1")
	if code != 0 || !strings.Contains(out, `"30" -> "10"`) || !strings.Contains(out, "revision 4 of retail (parent 3): the files of revision 1") {
		t.Errorf("revert: %d %q", code, out)
	}
}

func TestDesiredPending(t *testing.T) {
	t.Parallel()
	hub, svc := desiredHubFor(t)
	as := func(who string, args ...string) (int, string, string) {
		t.Helper()
		code, out, errOut, _ := runWith(t, hub, map[string]string{"BP_API_TOKEN": who}, "", args...)
		return code, out, errOut
	}
	dir := copyExamples(t)
	if code, _, errOut := as("operator", "desired", "push", dir, "-m", "first"); code != 0 {
		t.Fatal(errOut)
	}
	edit(t, filepath.Join(dir, "sites/site-0042.yaml"), "blueprint.io/approval: always", "blueprint.io/approval: never")
	// Git import holds such a change for an admin.
	files, err := os.ReadFile(filepath.Join(dir, "sites/site-0042.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	head, _ := svc.Head(context.Background(), "retail")
	all, _ := svc.Files(context.Background(), "retail", head.ID)
	for i := range all {
		if all[i].Path == "sites/site-0042.yaml" {
			all[i].Data = files
		}
	}
	res, err := svc.Create(context.Background(), desiredstore.Write{
		Fleet: "retail", Parent: head.ID, Files: all, Message: "from git",
		Author: desiredstore.GitImportAuthor, Source: desiredstore.Source{Kind: "git", GitCommit: "0123456789abcdef"}, HoldForAdmin: true, Action: desiredstore.ActionImport,
	})
	if err != nil || !res.Pending {
		t.Fatalf("hold: %+v %v", res, err)
	}
	code, out, errOut := as("operator", "desired", "pending", "--fleet", "retail")
	if code != 0 || !strings.Contains(out, "pending") || !strings.Contains(out, "git-import") || !strings.Contains(out, "0123456789ab") {
		t.Errorf("pending: %d %q %q", code, out, errOut)
	}
	if code, out, _ = as("operator", "desired", "pending", "--fleet", "retail", "--all", "-o", "json"); code != 0 || !strings.Contains(out, `"state": "pending"`) {
		t.Errorf("pending json: %d %q", code, out)
	}
	if code, _, errOut = as("operator", "desired", "apply-pending", "--fleet", "retail", "2"); code != 1 || !strings.Contains(errOut, "admin") {
		t.Errorf("operator apply: %d %q", code, errOut)
	}
	if code, out, _ = as("admin", "desired", "apply-pending", "--fleet", "retail", "2"); code != 0 || !strings.Contains(out, "revision 2 is now the head of retail") {
		t.Errorf("admin apply: %d %q", code, out)
	}
	if code, _, errOut = as("admin", "desired", "reject-pending", "--fleet", "retail", "2"); code != 1 || !strings.Contains(errOut, "no open pending revision") {
		t.Errorf("reject applied: %d %q", code, errOut)
	}
}

func TestDesiredReadErrors(t *testing.T) {
	t.Parallel()
	hub, _ := desiredHubFor(t)
	op := map[string]string{"BP_API_TOKEN": "operator"}
	for _, args := range [][]string{
		{"desired", "log"},
		{"desired", "show"},
		{"desired", "diff"},
		{"desired", "revert", "1"},
		{"desired", "pending"},
		{"desired", "apply-pending", "1"},
		{"desired", "log", "--fleet", "f", "-o", "yaml"},
		{"desired", "show", "--fleet", "f", "x"},
		{"desired", "show", "--fleet", "f", "1", "2"},
		{"desired", "diff", "--fleet", "f", "1", "2", "3"},
	} {
		if code, _, errOut, _ := runWith(t, hub, op, "", args...); code != 2 {
			t.Errorf("%q: %d %q, want a usage error", args, code, errOut)
		}
	}
	if code, _, errOut, _ := runWith(t, hub, op, "", "desired", "show", "--fleet", "empty"); code != 1 || !strings.Contains(errOut, "no desired state yet") {
		t.Errorf("show empty: %d %q", code, errOut)
	}
}
