package cli

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/internal/hub/desiredstore/desiredtest"
	"github.com/garymackenzie/blueprint/internal/hub/rbac"
	"github.com/garymackenzie/blueprint/internal/hub/server"
)

// roleAuth signs in "admin" and "operator" bearer tokens.
type roleAuth struct{}

func (roleAuth) Authenticate(r *http.Request) (server.Principal, error) {
	switch r.Header.Get("Authorization") {
	case "Bearer admin":
		return server.Principal{Name: "ana", TokenID: "t-ana", Grant: rbac.Grant{Role: rbac.Admin}}, nil
	case "Bearer operator":
		return server.Principal{Name: "otto", TokenID: "t-otto", Grant: rbac.Grant{Role: rbac.Operator}}, nil
	}
	return server.Principal{}, server.ErrUnauthenticated
}

// desiredHubFor is a hub serving the real desired-state service on an
// in-memory repository.
func desiredHubFor(t *testing.T) (http.Handler, *desiredstore.Service) {
	t.Helper()
	svc := &desiredstore.Service{Repo: &desiredtest.Repo{}}
	return server.New(server.Options{Auth: roleAuth{}, Desired: svc}), svc
}

// copyExamples copies the example fleet into a new directory.
func copyExamples(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	err := filepath.WalkDir(examples, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(examples, p)
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		dst := filepath.Join(dir, rel)
		if err = os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func edit(t *testing.T, path, old, new string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), old) {
		t.Fatalf("%s has no %q", path, old)
	}
	if err = os.WriteFile(path, []byte(strings.Replace(string(data), old, new, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDesiredPushPullLog(t *testing.T) {
	t.Parallel()
	hub, _ := desiredHubFor(t)
	op := map[string]string{"BP_API_TOKEN": "operator"}
	run := func(args ...string) (int, string, string) {
		t.Helper()
		code, out, errOut, _ := runWith(t, hub, op, "", args...)
		return code, out, errOut
	}
	dir := copyExamples(t)

	if code, _, errOut := run("desired", "push", dir); code != 2 || !strings.Contains(errOut, "needs -m") {
		t.Fatalf("no message: %d %q", code, errOut)
	}
	code, out, errOut := run("desired", "push", dir, "-m", "first")
	if code != 0 || !strings.Contains(out, "+ Global  (global.yaml:") || !strings.Contains(out, "revision 1 of retail (parent 0)") {
		t.Fatalf("push: %d %q %q", code, out, errOut)
	}
	if f, rev, ok := readMarker(dir); !ok || f != "retail" || rev != 1 {
		t.Errorf("marker %q %d %v", f, rev, ok)
	}
	if code, _, errOut = run("desired", "push", dir, "-m", "again"); code != 1 || !strings.Contains(errOut, "nothing to push") {
		t.Errorf("same files: %d %q", code, errOut)
	}

	// A change: the dry run shows it and stores nothing.
	edit(t, filepath.Join(dir, "global.yaml"), `vm.swappiness: {value: "10"}`, `vm.swappiness: {value: "20"}`)
	code, out, errOut = run("desired", "push", "--dry-run", dir)
	if code != 0 || !strings.Contains(out, `~ Global: os.sysctls[vm.swappiness].value "10" -> "20"  (global.yaml:`) || !strings.Contains(out, "dry run") {
		t.Fatalf("diff DIR: %d %q %q", code, out, errOut)
	}
	if code, out, _ = run("desired", "push", dir, "-m", "swappiness 20"); code != 0 || !strings.Contains(out, "revision 2 of retail (parent 1)") {
		t.Fatalf("second push: %d %q", code, out)
	}

	// Someone else pulls, both edit, the slower push is told to pull.
	other := t.TempDir()
	if code, out, errOut = run("desired", "pull", "--fleet", "retail", other); code != 0 || !strings.Contains(out, "revision 2 of retail: 4 file(s)") {
		t.Fatalf("pull: %d %q %q", code, out, errOut)
	}
	pulled, _ := os.ReadFile(filepath.Join(other, "global.yaml"))
	mine, _ := os.ReadFile(filepath.Join(dir, "global.yaml"))
	if string(pulled) != string(mine) {
		t.Error("pulled files differ from what was pushed")
	}
	edit(t, filepath.Join(other, "global.yaml"), `vm.swappiness: {value: "20"}`, `vm.swappiness: {value: "30"}`)
	if code, _, errOut = run("desired", "push", other, "-m", "30"); code != 0 {
		t.Fatalf("other push: %d %q", code, errOut)
	}
	edit(t, filepath.Join(dir, "global.yaml"), `vm.swappiness: {value: "20"}`, `vm.swappiness: {value: "40"}`)
	if code, _, errOut = run("desired", "push", dir, "-m", "40"); code != 1 || !strings.Contains(errOut, "its head is now revision 3") || !strings.Contains(errOut, "bp desired pull") {
		t.Fatalf("conflict: %d %q", code, errOut)
	}

	// A local file the revision doesn't have is pointed out on pull.
	if err := os.WriteFile(filepath.Join(other, "extra.yaml"), []byte("# x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, _ = run("desired", "pull", "--fleet", "retail", "--revision", "1", other); code != 0 || !strings.Contains(out, "extra.yaml is not in revision 1") {
		t.Errorf("pull r1: %d %q", code, out)
	}
}

func TestDesiredPushNever(t *testing.T) {
	t.Parallel()
	hub, _ := desiredHubFor(t)
	dir := copyExamples(t)
	as := func(who string, args ...string) (int, string, string) {
		t.Helper()
		code, out, errOut, _ := runWith(t, hub, map[string]string{"BP_API_TOKEN": who}, "", args...)
		return code, out, errOut
	}
	if code, _, errOut := as("operator", "desired", "push", dir, "-m", "first"); code != 0 {
		t.Fatal(errOut)
	}
	edit(t, filepath.Join(dir, "sites/site-0042.yaml"), "blueprint.io/approval: always", "blueprint.io/approval: never")
	code, _, errOut := as("operator", "desired", "push", dir, "-m", "lab")
	if code != 1 || !strings.Contains(errOut, "never (in Site site-0042), which needs an admin") {
		t.Fatalf("operator never: %d %q", code, errOut)
	}

	// An admin may push never directly.
	if code, out, errOut := as("admin", "desired", "push", dir, "-m", "lab"); code != 0 || !strings.Contains(out, "revision 2") {
		t.Errorf("admin never: %d %q %q", code, out, errOut)
	}
}

func TestDesiredCLIErrors(t *testing.T) {
	t.Parallel()
	hub, _ := desiredHubFor(t)
	op := map[string]string{"BP_API_TOKEN": "operator"}
	for _, args := range [][]string{
		{"desired", "pull", "x"},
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
	for _, args := range [][]string{
		{"desired", "pull", "--fleet", "empty", t.TempDir()},
	} {
		if code, _, errOut, _ := runWith(t, hub, op, "", args...); code != 1 || !strings.Contains(errOut, "no desired state yet") {
			t.Errorf("%q: %d %q", args, code, errOut)
		}
	}
	dir := copyExamples(t)
	if code, _, errOut, _ := runWith(t, hub, op, "", "desired", "push", "--fleet", "lab", dir, "-m", "m"); code != 1 || !strings.Contains(errOut, `for fleet "retail", not "lab"`) {
		t.Errorf("wrong fleet: %d %q", code, errOut)
	}
	edit(t, filepath.Join(dir, "global.yaml"), "os:", "os: {nope: 1}\nx:")
	if code, _, errOut, _ := runWith(t, hub, op, "", "desired", "push", dir, "-m", "m"); code != 1 || !strings.Contains(errOut, "global.yaml:") {
		t.Errorf("local problems: %d %q", code, errOut)
	}
}

func TestExplain(t *testing.T) {
	t.Parallel()
	err := explain(&HubError{Code: "invalid", Problems: []problemJSON{
		{File: "sites/s1.yaml", Line: 4, Col: 6, Path: "os.sysctls[a.b]", Msg: "locked"}, {Msg: "too big\x1b[31m"},
	}}, "fleet")
	want := "2 problem(s) in the desired state:\n" + filepath.Join("fleet", "sites", "s1.yaml") + ":4:6: os.sysctls[a.b]: locked\ntoo big\\x1b[31m"
	if err == nil || err.Error() != want {
		t.Errorf("explain = %q\nwant      %q", err, want)
	}
	plain := errors.New("x")
	if !errors.Is(explain(plain, ""), plain) {
		t.Error("a non-hub error changed")
	}
	other := &HubError{Code: "unreadable", Message: "m"}
	if !errors.Is(explain(other, ""), ErrHub) {
		t.Error("an unknown code lost ErrHub")
	}
}

func TestMarker(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, _, ok := readMarker(dir); ok {
		t.Error("marker in an empty directory")
	}
	for _, bad := range []string{"retail", "retail x", "retail 0", "a b c"} {
		if err := os.WriteFile(filepath.Join(dir, revisionMarker), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, ok := readMarker(dir); ok {
			t.Errorf("marker %q accepted", bad)
		}
	}
}
