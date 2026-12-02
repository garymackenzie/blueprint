package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/internal/hub/rbac"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// fakeDesired records what the API asked for and answers with err, or
// with canned values.
type fakeDesired struct {
	mu       sync.Mutex
	writes   []desiredstore.Write
	reverted []desiredstore.ID
	decided  []desiredstore.Decision
	err      error
}

func (f *fakeDesired) record(w desiredstore.Write) (desiredstore.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, w)
	if f.err != nil {
		return desiredstore.Result{}, f.err
	}
	return desiredstore.Result{Revision: desiredstore.Meta{ID: 9, Fleet: w.Fleet, Parent: w.Parent, Author: w.Author}, DryRun: w.DryRun, Changes: []desired.Change{}}, nil
}

func (f *fakeDesired) Create(_ context.Context, w desiredstore.Write) (desiredstore.Result, error) {
	return f.record(w)
}

func (f *fakeDesired) Revert(_ context.Context, w desiredstore.Write, target desiredstore.ID) (desiredstore.Result, error) {
	f.mu.Lock()
	f.reverted = append(f.reverted, target)
	f.mu.Unlock()
	return f.record(w)
}

func (f *fakeDesired) Head(_ context.Context, fleet string) (desiredstore.Revision, error) {
	return desiredstore.Revision{Meta: desiredstore.Meta{ID: 8, Fleet: fleet}}, f.err
}

func (f *fakeDesired) Get(_ context.Context, fleet string, id desiredstore.ID) (desiredstore.Revision, error) {
	return desiredstore.Revision{Meta: desiredstore.Meta{ID: id, Fleet: fleet}}, f.err
}

func (f *fakeDesired) Log(_ context.Context, fleet string, before desiredstore.ID, limit int) ([]desiredstore.Meta, error) {
	return []desiredstore.Meta{{ID: before - 1, Fleet: fleet, Files: limit}}, f.err
}

func (f *fakeDesired) Files(context.Context, string, desiredstore.ID) ([]desired.SourceFile, error) {
	return []desired.SourceFile{{Path: "global.yaml", Data: []byte("kind: Global\n")}}, f.err
}

func (f *fakeDesired) Diff(_ context.Context, _ string, from, to desiredstore.ID) ([]desired.Change, error) {
	return []desired.Change{{Scope: "Global", Op: desired.OpChange, Path: desired.Path{"os"}, Line: int(from + to)}}, f.err
}

func (f *fakeDesired) Pending(context.Context, string, bool) ([]desiredstore.Pending, error) {
	return nil, f.err
}

func (f *fakeDesired) Decide(_ context.Context, fleet string, id desiredstore.ID, d desiredstore.Decision) (desiredstore.Meta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.decided = append(f.decided, d)
	return desiredstore.Meta{ID: id, Fleet: fleet}, f.err
}

func (f *fakeDesired) Audit(context.Context, string, int64, int) ([]desiredstore.AuditEntry, error) {
	return []desiredstore.AuditEntry{{ID: 1, Action: "push"}}, f.err
}

func desiredHub(t *testing.T) (http.Handler, *fakeDesired, map[string]string) {
	t.Helper()
	m := newMemTokens()
	toks := map[string]string{
		"viewer":   m.issue(t, "vi", rbac.Grant{Role: rbac.Viewer}, nil),
		"operator": m.issue(t, "op", rbac.Grant{Role: rbac.Operator}, nil),
		"approver": m.issue(t, "ap", rbac.Grant{Role: rbac.Approver}, nil),
		"admin":    m.issue(t, "ana", rbac.Grant{Role: rbac.Admin}, nil),
		"labop":    m.issue(t, "lo", rbac.Grant{Role: rbac.Operator, Fleets: []string{"lab"}}, nil),
		"labadmin": m.issue(t, "la", rbac.Grant{Role: rbac.Admin, Fleets: []string{"lab"}}, nil),
	}
	fd := &fakeDesired{}
	return New(Options{Auth: TokenAuth{Store: m}, Desired: fd}), fd, toks
}

const pushBody = `{"parent": 3, "message": "bump", "files": [{"path": "global.yaml", "content": "kind: Global\n"}]}`

func TestDesiredRBAC(t *testing.T) {
	t.Parallel()
	h, _, tok := desiredHub(t)
	type req struct{ method, path, body string }
	reads := []req{
		{"GET", "/api/v1/desired/retail", ""},
		{"GET", "/api/v1/desired/retail/revisions", ""},
		{"GET", "/api/v1/desired/retail/revisions/3", ""},
		{"GET", "/api/v1/desired/retail/revisions/3/files", ""},
		{"GET", "/api/v1/desired/retail/diff?from=2&to=3", ""},
		{"GET", "/api/v1/desired/retail/pending", ""},
	}
	writes := []req{
		{"POST", "/api/v1/desired/retail/revisions", pushBody},
		{"POST", "/api/v1/desired/retail/revisions/2/revert", `{"parent": 3, "message": "undo"}`},
	}
	admins := []req{
		{"POST", "/api/v1/desired/retail/pending/4/apply", ""},
		{"POST", "/api/v1/desired/retail/pending/4/reject", ""},
		{"GET", "/api/v1/desired/retail/audit", ""},
	}
	want := map[string]map[string]int{ // token -> kind -> status
		"":         {"read": 401, "write": 401, "admin": 401},
		"viewer":   {"read": 200, "write": 403, "admin": 403},
		"operator": {"read": 200, "write": 201, "admin": 403},
		"approver": {"read": 200, "write": 201, "admin": 403},
		"admin":    {"read": 200, "write": 201, "admin": 200},
		"labop":    {"read": 404, "write": 404, "admin": 403},
		"labadmin": {"read": 404, "write": 404, "admin": 404},
	}
	for who, kinds := range want {
		for kind, reqs := range map[string][]req{"read": reads, "write": writes, "admin": admins} {
			for _, rq := range reqs {
				hdr := map[string]string{}
				if who != "" {
					hdr = bearer(tok[who])
				}
				if rec := doBody(t, h, rq.method, rq.path, rq.body, hdr); rec.Code != kinds[kind] {
					t.Errorf("%s %s %s: %d, want %d (%s)", who, rq.method, rq.path, rec.Code, kinds[kind], rec.Body.String())
				}
			}
		}
	}
}

func TestDesiredCreate(t *testing.T) {
	t.Parallel()
	h, fd, tok := desiredHub(t)
	rec := doBody(t, h, "POST", "/api/v1/desired/retail/revisions", pushBody, bearer(tok["operator"]))
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"id":9`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	w := fd.writes[0]
	if w.Fleet != "retail" || w.Parent != 3 || w.Message != "bump" || w.Author.Name != "op" || w.Author.TokenID == "" || w.Admin ||
		len(w.Files) != 1 || w.Files[0].Path != "global.yaml" || string(w.Files[0].Data) != "kind: Global\n" {
		t.Errorf("write = %+v", w)
	}
	// An admin's write may need an admin; a dry run answers 200.
	rec = doBody(t, h, "POST", "/api/v1/desired/retail/revisions", strings.Replace(pushBody, `"parent"`, `"dry_run": true, "parent"`, 1), bearer(tok["admin"]))
	if rec.Code != http.StatusOK || !fd.writes[1].Admin || !fd.writes[1].DryRun {
		t.Errorf("admin dry run: %d %+v", rec.Code, fd.writes[1])
	}
	rec = doBody(t, h, "POST", "/api/v1/desired/retail/revisions/2/revert", `{"parent": 3, "message": "undo"}`, bearer(tok["operator"]))
	if rec.Code != http.StatusCreated || fd.reverted[0] != 2 || fd.writes[2].Message != "undo" {
		t.Errorf("revert: %d %v", rec.Code, fd.reverted)
	}
	rec = doBody(t, h, "POST", "/api/v1/desired/retail/pending/4/apply", "", bearer(tok["admin"]))
	if rec.Code != http.StatusOK || fd.decided[0].Action != desiredstore.ActionApplyPending || fd.decided[0].By.Name != "ana" {
		t.Errorf("apply: %d %+v", rec.Code, fd.decided)
	}
}

func TestDesiredBadRequests(t *testing.T) {
	t.Parallel()
	h, _, tok := desiredHub(t)
	for _, rq := range []struct{ method, path, body string }{
		{"POST", "/api/v1/desired/retail/revisions", `{"files": [], "extra": 1}`},
		{"POST", "/api/v1/desired/retail/revisions", `not json`},
		{"POST", "/api/v1/desired/retail/revisions", pushBody + pushBody},
		{"POST", "/api/v1/desired/retail/revisions/2/revert", `{"parent": "x"}`},
		{"POST", "/api/v1/desired/retail/revisions/x/revert", `{}`},
		{"GET", "/api/v1/desired/Retail_", ""},
		{"GET", "/api/v1/desired/retail/revisions/0", ""},
		{"GET", "/api/v1/desired/retail/revisions?before=nope", ""},
		{"GET", "/api/v1/desired/retail/diff?from=-1", ""},
		{"GET", "/api/v1/desired/retail/diff?to=x", ""},
		{"POST", "/api/v1/desired/retail/pending/x/apply", ""},
		{"GET", "/api/v1/desired/retail/revisions/x/files", ""},
	} {
		if rec := doBody(t, h, rq.method, rq.path, rq.body, bearer(tok["admin"])); rec.Code != http.StatusBadRequest {
			t.Errorf("%s %s: %d %s", rq.method, rq.path, rec.Code, rec.Body.String())
		}
	}
}

func TestDesiredErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		err  error
		code int
		want string
	}{
		{
			&desiredstore.ProblemsError{Problems: desired.ValidationErrors{{File: "sites/s1.yaml", Pos: desired.Pos{Line: 4, Col: 5}, Path: desired.Path{"os", "nope"}, Msg: "unknown field"}}}, 422,
			`"problems":[{"file":"sites/s1.yaml","line":4,"col":5,"path":"os.nope","msg":"unknown field"}]`,
		},
		{&desiredstore.ConflictError{Head: 12}, 409, `"code":"conflict","error":"the fleet changed since your parent revision: pull and try again","head":12`},
		{desiredstore.ErrNoChange, 409, `"code":"no_change"`},
		{&desiredstore.NeedsAdminError{Scopes: []string{"Group lab"}}, 403, `"code":"needs_admin"`},
		{desiredstore.ErrNotPending, 409, `"code":"not_pending"`},
		{desiredstore.ErrNotFound, 404, `"code":"not_found"`},
		{desiredstore.ErrUnreadable, 422, `"code":"unreadable"`},
		{errors.New("db down"), 500, `"error":"internal error"`},
	}
	for _, tt := range tests {
		h, fd, tok := desiredHub(t)
		fd.err = tt.err
		rec := doBody(t, h, "POST", "/api/v1/desired/retail/revisions", pushBody, bearer(tok["operator"]))
		if rec.Code != tt.code || !strings.Contains(rec.Body.String(), tt.want) {
			t.Errorf("%v: %d %s", tt.err, rec.Code, rec.Body.String())
		}
	}
}

func TestDesiredReads(t *testing.T) {
	t.Parallel()
	h, fd, tok := desiredHub(t)
	get := func(path string) map[string]any {
		t.Helper()
		rec := doBody(t, h, "GET", path, "", bearer(tok["admin"]))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := get("/api/v1/desired/retail")["revision"].(map[string]any)["id"]; got != 8.0 {
		t.Errorf("head id = %v", got)
	}
	if got := get("/api/v1/desired/retail/revisions?before=5&limit=7")["revisions"].([]any)[0].(map[string]any); got["id"] != 4.0 || got["files"] != 7.0 {
		t.Errorf("log = %v", got)
	}
	show := get("/api/v1/desired/retail/revisions/3")
	if diff := cmp.Diff([]any{map[string]any{"path": "global.yaml", "size": 13.0}}, show["files"]); diff != "" {
		t.Errorf("show files (-want +got):\n%s", diff)
	}
	if got := get("/api/v1/desired/retail/revisions/3/files")["files"].([]any)[0].(map[string]any)["content"]; got != "kind: Global\n" {
		t.Errorf("files content = %v", got)
	}
	// Without "to", the diff is to the head.
	if d := get("/api/v1/desired/retail/diff?from=2"); d["to"] != 8.0 || d["changes"].([]any)[0].(map[string]any)["line"] != 10.0 {
		t.Errorf("diff = %v", d)
	}
	if p := get("/api/v1/desired/retail/pending?all=true"); len(p["pending"].([]any)) != 0 {
		t.Errorf("pending = %v", p)
	}
	if a := get("/api/v1/desired/retail/audit?before=x"); len(a["entries"].([]any)) != 1 {
		t.Errorf("audit = %v", a)
	}
	// Read errors keep their meaning.
	fd.err = desiredstore.ErrNotFound
	for _, path := range []string{
		"/api/v1/desired/retail", "/api/v1/desired/retail/revisions", "/api/v1/desired/retail/revisions/3",
		"/api/v1/desired/retail/revisions/3/files", "/api/v1/desired/retail/diff", "/api/v1/desired/retail/pending", "/api/v1/desired/retail/audit",
	} {
		if rec := doBody(t, h, "GET", path, "", bearer(tok["admin"])); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
	for _, path := range []string{"/api/v1/desired/retail/revisions/2/revert", "/api/v1/desired/retail/pending/2/reject"} {
		if rec := doBody(t, h, "POST", path, `{"parent": 1, "message": "m"}`, bearer(tok["admin"])); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
	// A revision that no longer parses still shows its metadata.
	fd.err = desiredstore.ErrUnreadable
	if rec := doBody(t, h, "GET", "/api/v1/desired/retail", "", bearer(tok["admin"])); rec.Code != http.StatusOK {
		t.Errorf("unreadable head: %d", rec.Code)
	}
}
