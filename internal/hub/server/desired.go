package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/internal/hub/rbac"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Desired-state revisions (#30, ADR-0023). Viewers read a fleet's
// revisions; operators create and revert them; a change that sets or
// widens approval: never needs an admin, as do decisions on pending
// revisions and the audit trail. Every route is limited to the caller's
// fleets.

// DesiredStore is the desired-state service (desiredstore.Service).
type DesiredStore interface {
	Create(ctx context.Context, w desiredstore.Write) (desiredstore.Result, error)
	Revert(ctx context.Context, w desiredstore.Write, target desiredstore.ID) (desiredstore.Result, error)
	Head(ctx context.Context, fleet string) (desiredstore.Revision, error)
	Get(ctx context.Context, fleet string, id desiredstore.ID) (desiredstore.Revision, error)
	Log(ctx context.Context, fleet string, before desiredstore.ID, limit int) ([]desiredstore.Meta, error)
	Files(ctx context.Context, fleet string, id desiredstore.ID) ([]desired.SourceFile, error)
	Diff(ctx context.Context, fleet string, from, to desiredstore.ID) ([]desired.Change, error)
	Pending(ctx context.Context, fleet string, all bool) ([]desiredstore.Pending, error)
	Decide(ctx context.Context, fleet string, id desiredstore.ID, d desiredstore.Decision) (desiredstore.Meta, error)
	Audit(ctx context.Context, fleet string, before int64, limit int) ([]desiredstore.AuditEntry, error)
}

func registerDesiredRoutes(o Options, route func(string, http.Handler)) {
	if o.Desired == nil {
		return
	}
	h := desiredHandlers{o: o}
	with := func(min rbac.Role, f http.HandlerFunc) http.Handler { return requireRole(o, min, h.fleet(f)) }
	route("GET /api/v1/desired/{fleet}", with(rbac.Viewer, h.head))
	route("GET /api/v1/desired/{fleet}/revisions", with(rbac.Viewer, h.log))
	route("POST /api/v1/desired/{fleet}/revisions", with(rbac.Operator, h.create))
	route("GET /api/v1/desired/{fleet}/revisions/{id}", with(rbac.Viewer, h.show))
	route("GET /api/v1/desired/{fleet}/revisions/{id}/files", with(rbac.Viewer, h.files))
	route("POST /api/v1/desired/{fleet}/revisions/{id}/revert", with(rbac.Operator, h.revert))
	route("GET /api/v1/desired/{fleet}/diff", with(rbac.Viewer, h.diff))
	route("GET /api/v1/desired/{fleet}/pending", with(rbac.Viewer, h.pending))
	route("POST /api/v1/desired/{fleet}/pending/{id}/apply", with(rbac.Admin, h.decide(desiredstore.ActionApplyPending)))
	route("POST /api/v1/desired/{fleet}/pending/{id}/reject", with(rbac.Admin, h.decide(desiredstore.ActionRejectPending)))
	route("GET /api/v1/desired/{fleet}/audit", with(rbac.Admin, h.audit))
	if o.DesiredGit != nil {
		route("GET /api/v1/desired/{fleet}/git", with(rbac.Viewer, h.gitStatus))
		route("POST /api/v1/desired/{fleet}/git/resolve", with(rbac.Admin, h.gitResolve))
		// The forge's push notification: no API token, a signature instead.
		route("POST /api/v1/desired/{fleet}/git/webhook", http.HandlerFunc(h.gitWebhook))
	}
}

// GitSyncView is a fleet's Git sync: where it syncs and how it stands
// (ADR-0023).
type GitSyncView struct {
	URL       string               `json:"url"`
	Branch    string               `json:"branch"`
	Path      string               `json:"path,omitempty"`
	Direction string               `json:"direction"`
	Interval  string               `json:"interval"`
	State     desiredstore.GitSync `json:"state"`
}

// DesiredGit is the fleets' Git sync (the gitsync runner, adapted).
type DesiredGit interface {
	// Status is ErrNotConfigured for a fleet without Git sync.
	Status(ctx context.Context, fleet string) (GitSyncView, error)
	// Resolve ends a conflict: winner is "blueprint" or "git".
	Resolve(ctx context.Context, fleet, winner string, by desiredstore.Author) (desiredstore.GitSync, error)
	// Webhook checks a forge's signed push notification and wakes the
	// fleet's sync: ErrNotConfigured, or ErrBadSignature.
	Webhook(fleet string, h http.Header, body []byte) error
}

// Errors a DesiredGit returns.
var (
	ErrBadSignature  = errors.New("webhook signature doesn't match")
	ErrNotConfigured = errors.New("this fleet has no Git sync configured")
	ErrNotConflict   = errors.New("this fleet's Git sync is not stopped on a conflict")
)

func (h desiredHandlers) gitStatus(w http.ResponseWriter, r *http.Request) {
	v, err := h.o.DesiredGit.Status(r.Context(), r.PathValue("fleet"))
	if errors.Is(err, ErrNotConfigured) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error(), "code": "not_configured"})
		return
	}
	if err != nil {
		h.fail(w, r, "reading Git sync", err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (h desiredHandlers) gitResolve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Winner string `json:"winner"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() || (req.Winner != "blueprint" && req.Winner != "git") {
		badRequest(w, `body must be JSON: {"winner": "blueprint"} or {"winner": "git"}`)
		return
	}
	p, _ := PrincipalFrom(r.Context())
	st, err := h.o.DesiredGit.Resolve(r.Context(), r.PathValue("fleet"), req.Winner, desiredstore.Author{Name: p.Name, TokenID: p.TokenID})
	switch {
	case errors.Is(err, ErrNotConfigured):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error(), "code": "not_configured"})
	case errors.Is(err, ErrNotConflict):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "not_conflict"})
	case err != nil:
		h.fail(w, r, "resolving a Git conflict", err)
	default:
		h.o.Logger.InfoContext(r.Context(), "desired-state Git conflict resolved", "fleet", st.Fleet, "winner", req.Winner, "by", p.Name)
		writeJSON(w, http.StatusOK, map[string]any{"state": st})
	}
}

type desiredHandlers struct{ o Options }

// fleet checks the {fleet} path value and that the caller may see it;
// another fleet looks like one that doesn't exist.
func (h desiredHandlers) fleet(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		fleet := r.PathValue("fleet")
		if !identityLabelRE.MatchString(fleet) {
			badRequest(w, "fleet must be a DNS label")
			return
		}
		if p, _ := PrincipalFrom(r.Context()); !p.Grant.SeesFleet(fleet) {
			notFound(w)
			return
		}
		next(w, r)
	}
}

func notFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found", "code": "not_found"})
}

// ProblemJSON is one validation problem, located in its file.
type ProblemJSON struct {
	File string `json:"file,omitempty"`
	Line int    `json:"line,omitempty"`
	Col  int    `json:"col,omitempty"`
	Path string `json:"path,omitempty"`
	Msg  string `json:"msg"`
}

// Problems converts validation problems for the API.
func Problems(ps desired.ValidationErrors) []ProblemJSON {
	out := make([]ProblemJSON, len(ps))
	for i, p := range ps {
		out[i] = ProblemJSON{File: p.File, Line: p.Line, Col: p.Col, Path: p.Path.String(), Msg: p.Msg}
	}
	return out
}

// fail answers a desired-state error with its status and a "code" the
// CLI can act on.
func (h desiredHandlers) fail(w http.ResponseWriter, r *http.Request, what string, err error) {
	var (
		pe *desiredstore.ProblemsError
		ce *desiredstore.ConflictError
		ne *desiredstore.NeedsAdminError
	)
	switch {
	case errors.As(err, &pe):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "invalid desired state", "code": "invalid", "problems": Problems(pe.Problems)})
	case errors.As(err, &ce):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "the fleet changed since your parent revision: pull and try again", "code": "conflict", "head": ce.Head})
	case errors.Is(err, desiredstore.ErrNoChange):
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "code": "no_change"})
	case errors.As(err, &ne):
		writeJSON(w, http.StatusForbidden, map[string]any{"error": desiredstore.ErrNeedsAdmin.Error(), "code": "needs_admin", "scopes": ne.Scopes})
	case errors.Is(err, desiredstore.ErrNotPending):
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "code": "not_pending"})
	case errors.Is(err, desiredstore.ErrNotFound):
		notFound(w)
	case errors.Is(err, desiredstore.ErrUnreadable):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error(), "code": "unreadable"})
	default:
		h.o.Logger.ErrorContext(r.Context(), what, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
	}
}

// pathID reads the revision ID {id} from the path.
func pathID(w http.ResponseWriter, r *http.Request) (desiredstore.ID, bool) {
	id, err := desiredstore.ParseID(r.PathValue("id"))
	if err != nil {
		badRequest(w, "revision IDs are positive integers")
		return 0, false
	}
	return id, true
}

// queryID reads an optional revision ID from the query (0 when absent).
func queryID(w http.ResponseWriter, r *http.Request, name string) (desiredstore.ID, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, true
	}
	id, err := desiredstore.ParseID(v)
	if err != nil {
		badRequest(w, name+" must be a revision ID")
		return 0, false
	}
	return id, true
}

func (h desiredHandlers) head(w http.ResponseWriter, r *http.Request) {
	rev, err := h.o.Desired.Head(r.Context(), r.PathValue("fleet"))
	if err != nil && !errors.Is(err, desiredstore.ErrUnreadable) {
		h.fail(w, r, "reading the head", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revision": rev.Meta})
}

func (h desiredHandlers) log(w http.ResponseWriter, r *http.Request) {
	before, ok := queryID(w, r, "before")
	if !ok {
		return
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit <= 0 || limit > 500 {
		limit = 50
	}
	revs, err := h.o.Desired.Log(r.Context(), r.PathValue("fleet"), before, limit)
	if err != nil {
		h.fail(w, r, "listing revisions", err)
		return
	}
	if revs == nil {
		revs = []desiredstore.Meta{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"revisions": revs})
}

type fileJSON struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

type createRequest struct {
	Parent  desiredstore.ID `json:"parent"`
	Message string          `json:"message"`
	Files   []fileJSON      `json:"files"`
	DryRun  bool            `json:"dry_run"`
}

// maxDesiredBody bounds a create request: the revision limit plus room
// for JSON escaping.
const maxDesiredBody = 2*(32<<20) + (1 << 20)

func (h desiredHandlers) create(w http.ResponseWriter, r *http.Request) {
	var req createRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxDesiredBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		badRequest(w, `body must be JSON: {"parent": N, "message": "...", "files": [{"path": "...", "content": "..."}], "dry_run": false}`)
		return
	}
	files := make([]desired.SourceFile, len(req.Files))
	for i, f := range req.Files {
		files[i] = desired.SourceFile{Path: f.Path, Data: []byte(f.Content)}
	}
	wr := h.write(r, req.Parent, req.Message)
	wr.Files, wr.DryRun = files, req.DryRun
	res, err := h.o.Desired.Create(r.Context(), wr)
	if err != nil {
		h.fail(w, r, "creating a revision", err)
		return
	}
	h.created(w, r, res)
}

// write starts a Write for the caller.
func (h desiredHandlers) write(r *http.Request, parent desiredstore.ID, message string) desiredstore.Write {
	p, _ := PrincipalFrom(r.Context())
	return desiredstore.Write{
		Fleet: r.PathValue("fleet"), Parent: parent, Message: message,
		Author: desiredstore.Author{Name: p.Name, TokenID: p.TokenID},
		Admin:  p.Grant.Allows(rbac.Admin),
	}
}

func (h desiredHandlers) created(w http.ResponseWriter, r *http.Request, res desiredstore.Result) {
	code := http.StatusCreated
	if res.DryRun {
		code = http.StatusOK
	} else {
		h.o.Logger.InfoContext(r.Context(), "desired state changed", "fleet", res.Revision.Fleet, "revision", res.Revision.ID,
			"parent", res.Revision.Parent, "by", res.Revision.Author.Name, "needed_admin", res.Revision.NeededAdmin)
	}
	writeJSON(w, code, res)
}

type revertRequest struct {
	Parent  desiredstore.ID `json:"parent"`
	Message string          `json:"message"`
	DryRun  bool            `json:"dry_run"`
}

func (h desiredHandlers) revert(w http.ResponseWriter, r *http.Request) {
	target, ok := pathID(w, r)
	if !ok {
		return
	}
	var req revertRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		badRequest(w, `body must be JSON: {"parent": N, "message": "...", "dry_run": false}`)
		return
	}
	wr := h.write(r, req.Parent, req.Message)
	wr.DryRun = req.DryRun
	res, err := h.o.Desired.Revert(r.Context(), wr, target)
	if err != nil {
		h.fail(w, r, "reverting", err)
		return
	}
	h.created(w, r, res)
}

type fileInfoJSON struct {
	Path string `json:"path"`
	Size int    `json:"size"`
}

func (h desiredHandlers) show(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	fleet := r.PathValue("fleet")
	rev, err := h.o.Desired.Get(r.Context(), fleet, id)
	if err != nil && !errors.Is(err, desiredstore.ErrUnreadable) {
		h.fail(w, r, "reading a revision", err)
		return
	}
	files, err := h.o.Desired.Files(r.Context(), fleet, id)
	if err != nil {
		h.fail(w, r, "reading a revision's files", err)
		return
	}
	infos := make([]fileInfoJSON, len(files))
	for i, f := range files {
		infos[i] = fileInfoJSON{Path: f.Path, Size: len(f.Data)}
	}
	writeJSON(w, http.StatusOK, map[string]any{"revision": rev.Meta, "files": infos})
}

func (h desiredHandlers) files(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	files, err := h.o.Desired.Files(r.Context(), r.PathValue("fleet"), id)
	if err != nil {
		h.fail(w, r, "reading a revision's files", err)
		return
	}
	out := make([]fileJSON, len(files))
	for i, f := range files {
		out[i] = fileJSON{Path: f.Path, Content: string(f.Data)}
	}
	writeJSON(w, http.StatusOK, map[string]any{"revision": id, "files": out})
}

func (h desiredHandlers) diff(w http.ResponseWriter, r *http.Request) {
	from, ok := queryID(w, r, "from")
	if !ok {
		return
	}
	to, ok := queryID(w, r, "to")
	if !ok {
		return
	}
	fleet := r.PathValue("fleet")
	if to == 0 {
		head, err := h.o.Desired.Head(r.Context(), fleet)
		if err != nil && !errors.Is(err, desiredstore.ErrUnreadable) {
			h.fail(w, r, "reading the head", err)
			return
		}
		to = head.ID
	}
	changes, err := h.o.Desired.Diff(r.Context(), fleet, from, to)
	if err != nil {
		h.fail(w, r, "diffing revisions", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"from": from, "to": to, "changes": changes})
}

func (h desiredHandlers) pending(w http.ResponseWriter, r *http.Request) {
	ps, err := h.o.Desired.Pending(r.Context(), r.PathValue("fleet"), r.URL.Query().Get("all") == "true")
	if err != nil {
		h.fail(w, r, "listing pending revisions", err)
		return
	}
	if ps == nil {
		ps = []desiredstore.Pending{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"pending": ps})
}

func (h desiredHandlers) decide(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		p, _ := PrincipalFrom(r.Context())
		m, err := h.o.Desired.Decide(r.Context(), r.PathValue("fleet"), id,
			desiredstore.Decision{Action: action, By: desiredstore.Author{Name: p.Name, TokenID: p.TokenID}})
		if err != nil {
			h.fail(w, r, "deciding a pending revision", err)
			return
		}
		h.o.Logger.InfoContext(r.Context(), "pending desired-state revision decided", "fleet", m.Fleet, "revision", m.ID, "action", action, "by", p.Name)
		writeJSON(w, http.StatusOK, map[string]any{"revision": m, "action": action})
	}
}

func (h desiredHandlers) audit(w http.ResponseWriter, r *http.Request) {
	before, err := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	if err != nil || before < 0 {
		before = 0
	}
	entries, err := h.o.Desired.Audit(r.Context(), r.PathValue("fleet"), before, 200)
	if err != nil {
		h.fail(w, r, "listing the desired-state audit", err)
		return
	}
	if entries == nil {
		entries = []desiredstore.AuditEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

// maxWebhookBody bounds a webhook body; forges send a few KiB.
const maxWebhookBody = 1 << 20

func (h desiredHandlers) gitWebhook(w http.ResponseWriter, r *http.Request) {
	fleet := r.PathValue("fleet")
	if !identityLabelRE.MatchString(fleet) {
		notFound(w)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBody))
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "body too large"})
		return
	}
	switch err = h.o.DesiredGit.Webhook(fleet, r.Header, body); {
	case errors.Is(err, ErrNotConfigured):
		notFound(w) // the same as an unknown fleet
	case errors.Is(err, ErrBadSignature):
		h.o.Logger.WarnContext(r.Context(), "desired-state Git webhook with a bad signature", "fleet", fleet, "remote", r.RemoteAddr)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "bad signature"})
	case err != nil:
		h.o.Logger.ErrorContext(r.Context(), "desired-state Git webhook", "fleet", fleet, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
	default:
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "sync scheduled"})
	}
}
