package drift

import (
	"encoding/json"
	"testing"

	"github.com/garymackenzie/blueprint/internal/hub/render"
)

// FuzzField: hostile reported values (and checklists) never panic, and
// any reported value encodes within the bound (CLAUDE.md invariant 7).
func FuzzField(f *testing.F) {
	f.Add(`"500m"`, `0.5`, "spec.template.spec.containers[name=a].resources.limits.cpu", uint8(0), uint8(0))
	f.Add(`[{"port":1}]`, `[{"port":1,"protocol":"TCP"}]`, "spec.ports", uint8(0), uint8(0))
	f.Add(`">= 1.2"`, `["1.3-1.x86_64"]`, "versions", uint8(1), uint8(0))
	f.Add(`"v1.31"`, `"v1.31.4+k3s1"`, "version", uint8(1), uint8(1))
	f.Add(`["a"]`, `"a b"`, "cmdline", uint8(3), uint8(2))
	f.Add(`"1"`, `"r/x:1@sha256:0"`, "image", uint8(4), uint8(0))
	f.Add(`"1e999Ei"`, `"1e-999n"`, "resources.x", uint8(0), uint8(0))
	ops := []render.Op{render.OpEqual, render.OpVersion, render.OpOneOf, render.OpContainsAll, render.OpImageTag}
	orders := []render.Order{render.OrderRPM, render.OrderKubernetes, render.OrderSemver}
	f.Fuzz(func(t *testing.T, want, got, path string, op, order uint8) {
		e := render.Expect{Path: path, Op: ops[int(op)%len(ops)], Order: orders[int(order)%len(orders)], Value: json.RawMessage(want)}
		fld, _, ok := newField(deployment, e)
		v, okGot := decodeJSON([]byte(got))
		if !ok || !okGot {
			return
		}
		_ = fld.matches(v)
		if out, _ := encodeValue(v); len(out) > MaxValueBytes {
			t.Errorf("encoded %d bytes", len(out))
		}
	})
}
