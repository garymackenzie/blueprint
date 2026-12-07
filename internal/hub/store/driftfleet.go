package store

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/garymackenzie/blueprint/internal/hub/drift"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Fleet-wide drift queries (#36, ADR-0027).

// groupScope is the prefix of a desired-state group's scope name in a
// rendered body ("Group asia").
const groupScope = "Group "

// driftFilter returns f's conditions on drift_reports r as SQL to append
// to a WHERE clause, adding their values to args. The SQL is built only
// from constants and placeholders.
//
//   - Layer and State: the target has items in that state (any problem,
//     with a layer but no state) in that layer (any, with no layer).
//   - Groups: the target's current render includes any of the groups.
//     Group membership comes from rendered_targets, not the report's render
//     digest (ADR-0027 §2), so targets with invalid desired state match no
//     group.
//   - Labels: the target's site has all of the labels.
//   - Status and Stale: the report's columns.
func driftFilter(f drift.Filter, args *[]any) (string, error) {
	var b strings.Builder
	arg := func(v any) string {
		*args = append(*args, v)
		return "$" + strconv.Itoa(len(*args))
	}
	if f.Fingerprint != "" {
		return "", drift.ErrFingerprints
	}
	if f.Layer != desired.LayerUnspecified || f.State != "" {
		var columns []string
		switch col, ok := layerColumn[f.State]; {
		case f.State == "":
			columns = []string{"drifted", "missing", "unexpected", "unknown"}
		case ok:
			columns = []string{col}
		default:
			return "", fmt.Errorf("%w: unknown state %q", ErrBadDrift, f.State)
		}
		layer := ""
		if f.Layer != desired.LayerUnspecified {
			layer = "(l->>'layer')::int = " + arg(int32(f.Layer)) + " AND "
		}
		fmt.Fprintf(&b, `
  AND EXISTS (SELECT 1 FROM jsonb_array_elements(r.layers) l, unnest(%s::text[]) c
              WHERE %sCOALESCE((l->>c)::int, 0) > 0)`, arg(columns), layer)
	}
	if len(f.Groups) > 0 {
		scopes := make([]string, len(f.Groups))
		for i, g := range f.Groups {
			scopes[i] = groupScope + g
		}
		fmt.Fprintf(&b, `
  AND EXISTS (SELECT 1 FROM rendered_targets t JOIN rendered_bodies b ON b.digest = t.digest
              WHERE t.fleet_id = r.fleet_id AND t.site_id = r.site_id AND t.cluster_id = r.cluster_id
                AND t.status = 'ok' AND b.scopes && %s::text[])`, arg(scopes))
	}
	if len(f.Labels) > 0 {
		labels, err := json.Marshal(f.Labels)
		if err != nil {
			return "", fmt.Errorf("encoding labels: %w", err)
		}
		fmt.Fprintf(&b, `
  AND EXISTS (SELECT 1 FROM sites s WHERE s.fleet_id = r.fleet_id AND s.id = r.site_id AND s.labels @> %s::jsonb)`, arg(string(labels)))
	}
	switch f.Status {
	case "":
	case drift.StatusOK, drift.StatusDesiredInvalid:
		b.WriteString("\n  AND r.status = " + arg(string(f.Status)))
	default:
		return "", fmt.Errorf("%w: unknown status %q", ErrBadDrift, f.Status)
	}
	if f.Stale != nil {
		b.WriteString("\n  AND r.stale = " + arg(*f.Stale))
	}
	return b.String(), nil
}
