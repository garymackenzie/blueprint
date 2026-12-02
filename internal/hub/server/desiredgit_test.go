package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/internal/hub/rbac"
)

type fakeGit struct {
	resolved []string
	hooks    []string
	err      error
}

func (f *fakeGit) Webhook(fleet string, h http.Header, body []byte) error {
	f.hooks = append(f.hooks, fleet+" "+h.Get("X-Gitlab-Token")+" "+string(body))
	return f.err
}

func (f *fakeGit) Status(_ context.Context, fleet string) (GitSyncView, error) {
	return GitSyncView{
		URL: "https://git.example/r.git", Branch: "main", Direction: "both", Interval: "1m0s",
		State: desiredstore.GitSync{Fleet: fleet, State: desiredstore.SyncConflict},
	}, f.err
}

func (f *fakeGit) Resolve(_ context.Context, fleet, winner string, by desiredstore.Author) (desiredstore.GitSync, error) {
	f.resolved = append(f.resolved, fleet+" "+winner+" "+by.Name)
	return desiredstore.GitSync{Fleet: fleet, State: desiredstore.SyncOK}, f.err
}

func gitHub(t *testing.T) (http.Handler, *fakeGit, map[string]string) {
	t.Helper()
	m := newMemTokens()
	toks := map[string]string{
		"viewer":   m.issue(t, "vi", rbac.Grant{Role: rbac.Viewer}, nil),
		"operator": m.issue(t, "op", rbac.Grant{Role: rbac.Operator}, nil),
		"admin":    m.issue(t, "ana", rbac.Grant{Role: rbac.Admin}, nil),
		"labadmin": m.issue(t, "la", rbac.Grant{Role: rbac.Admin, Fleets: []string{"lab"}}, nil),
	}
	fg := &fakeGit{}
	return New(Options{Auth: TokenAuth{Store: m}, Desired: &fakeDesired{}, DesiredGit: fg}), fg, toks
}

func TestDesiredGitStatusAndResolve(t *testing.T) {
	t.Parallel()
	h, fg, tok := gitHub(t)
	rec := doBody(t, h, "GET", "/api/v1/desired/retail/git", "", bearer(tok["viewer"]))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"direction":"both"`) || !strings.Contains(rec.Body.String(), `"state":"conflict"`) {
		t.Fatalf("status: %d %s", rec.Code, rec.Body.String())
	}
	for who, want := range map[string]int{"viewer": 403, "operator": 403, "labadmin": 404, "admin": 200} {
		if rec = doBody(t, h, "POST", "/api/v1/desired/retail/git/resolve", `{"winner": "git"}`, bearer(tok[who])); rec.Code != want {
			t.Errorf("%s resolve: %d, want %d", who, rec.Code, want)
		}
	}
	if len(fg.resolved) != 1 || fg.resolved[0] != "retail git ana" {
		t.Errorf("resolved %q", fg.resolved)
	}
	for _, body := range []string{`{"winner": "both"}`, `{}`, `{"winner": "git", "x": 1}`, `nope`} {
		if rec = doBody(t, h, "POST", "/api/v1/desired/retail/git/resolve", body, bearer(tok["admin"])); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", body, rec.Code)
		}
	}
	for _, tc := range []struct {
		err  error
		code int
		want string
	}{
		{ErrNotConfigured, 404, "not_configured"},
		{ErrNotConflict, 409, "not_conflict"},
		{&desiredstore.ProblemsError{}, 422, "invalid"},
		{errors.New("down"), 500, "internal error"},
	} {
		fg.err = tc.err
		rec = doBody(t, h, "POST", "/api/v1/desired/retail/git/resolve", `{"winner": "blueprint"}`, bearer(tok["admin"]))
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("%v: %d %s", tc.err, rec.Code, rec.Body.String())
		}
	}
	fg.err = ErrNotConfigured
	if rec = doBody(t, h, "GET", "/api/v1/desired/retail/git", "", bearer(tok["viewer"])); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "not_configured") {
		t.Errorf("not configured: %d %s", rec.Code, rec.Body.String())
	}
	fg.err = errors.New("down")
	if rec = doBody(t, h, "GET", "/api/v1/desired/retail/git", "", bearer(tok["viewer"])); rec.Code != http.StatusInternalServerError {
		t.Errorf("down: %d", rec.Code)
	}
}

func TestDesiredGitWebhook(t *testing.T) {
	t.Parallel()
	h, fg, _ := gitHub(t)
	// No API token: the signature is the credential.
	rec := doBody(t, h, "POST", "/api/v1/desired/retail/git/webhook", `{"ref":"x"}`, map[string]string{"X-Gitlab-Token": "s"})
	if rec.Code != http.StatusAccepted || len(fg.hooks) != 1 || fg.hooks[0] != `retail s {"ref":"x"}` {
		t.Fatalf("webhook: %d %s %q", rec.Code, rec.Body.String(), fg.hooks)
	}
	for _, tc := range []struct {
		err  error
		code int
	}{{ErrBadSignature, 401}, {ErrNotConfigured, 404}, {errors.New("down"), 500}} {
		fg.err = tc.err
		if rec = doBody(t, h, "POST", "/api/v1/desired/retail/git/webhook", `{}`, nil); rec.Code != tc.code {
			t.Errorf("%v: %d", tc.err, rec.Code)
		}
	}
	if rec = doBody(t, h, "POST", "/api/v1/desired/Bad_Fleet/git/webhook", `{}`, nil); rec.Code != http.StatusNotFound {
		t.Errorf("bad fleet: %d", rec.Code)
	}
	fg.err = nil
	if rec = doBody(t, h, "POST", "/api/v1/desired/retail/git/webhook", strings.Repeat("x", maxWebhookBody+1), nil); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("large body: %d", rec.Code)
	}
}
