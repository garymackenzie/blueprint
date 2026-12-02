package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/garymackenzie/blueprint/internal/hub/rbac"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// RenderedReader serves a target's rendered desired state and the source
// chain of a value in it (#31, ADR-0024).
type RenderedReader interface {
	// Rendered returns the target's stored render, or render.ErrNotFound.
	Rendered(ctx context.Context, id render.TargetID) (render.Stored, error)
	// Explain traces path for the target from its fleet's head revision;
	// render.ErrNoRevision or render.ErrNotFound when there is none.
	Explain(ctx context.Context, id render.TargetID, path desired.Path) ([]desired.TraceStep, error)
}

// ExplainView is the answer to "why does this target want this value?".
type ExplainView struct {
	Target render.TargetID     `json:"target"`
	Path   string              `json:"path"`
	Steps  []desired.TraceStep `json:"steps"`
}

func registerRenderedRoutes(o Options, route func(string, http.Handler)) {
	if o.Rendered == nil {
		return
	}
	h := renderedHandlers{o: o}
	route("GET /api/v1/desired/{fleet}/sites/{site}/rendered", requireRole(o, rbac.Viewer, http.HandlerFunc(h.rendered)))
	route("GET /api/v1/desired/{fleet}/sites/{site}/explain", requireRole(o, rbac.Viewer, http.HandlerFunc(h.explain)))
}

type renderedHandlers struct{ o Options }

// target reads FLEET/SITE and ?cluster= (empty: the site's nodes that
// haven't joined a cluster), refusing fleets the caller can't see.
func (h renderedHandlers) target(w http.ResponseWriter, r *http.Request) (render.TargetID, bool) {
	id := render.TargetID{Fleet: r.PathValue("fleet"), Site: r.PathValue("site"), Cluster: r.URL.Query().Get("cluster")}
	valid := identityLabelRE.MatchString(id.Fleet) && identityLabelRE.MatchString(id.Site) &&
		(id.Cluster == "" || identityLabelRE.MatchString(id.Cluster))
	if !valid {
		badRequest(w, "want FLEET/SITE and an optional ?cluster=, in DNS labels")
		return id, false
	}
	if !scopeOf(r).Sees(id.Fleet) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return id, false
	}
	return id, true
}

func (h renderedHandlers) fail(w http.ResponseWriter, r *http.Request, what string, err error) {
	switch {
	case errors.Is(err, render.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not rendered"})
	case errors.Is(err, render.ErrNoRevision):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "the fleet has no desired state"})
	default:
		h.o.Logger.ErrorContext(r.Context(), what, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
	}
}

func (h renderedHandlers) rendered(w http.ResponseWriter, r *http.Request) {
	id, ok := h.target(w, r)
	if !ok {
		return
	}
	st, err := h.o.Rendered.Rendered(r.Context(), id)
	if err != nil {
		h.fail(w, r, "reading a render", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h renderedHandlers) explain(w http.ResponseWriter, r *http.Request) {
	id, ok := h.target(w, r)
	if !ok {
		return
	}
	text := r.URL.Query().Get("path")
	p, err := desired.ParsePath(text)
	if err != nil || len(p) == 0 {
		badRequest(w, "want ?path= a desired-state path, e.g. os.sysctls[vm.swappiness].value")
		return
	}
	steps, err := h.o.Rendered.Explain(r.Context(), id, p)
	if err != nil {
		h.fail(w, r, "explaining a value", err)
		return
	}
	if steps == nil {
		steps = []desired.TraceStep{}
	}
	writeJSON(w, http.StatusOK, ExplainView{Target: id, Path: p.String(), Steps: steps})
}
