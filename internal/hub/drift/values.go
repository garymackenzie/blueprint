package drift

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// newField prepares an expected field of an item with key k. ok is false
// when the path or expected value doesn't parse (a checklist the renderer
// didn't write).
func newField(k render.Key, e render.Expect) (field, desired.Path, bool) {
	p, err := desired.ParsePath(e.Path)
	if err != nil {
		return field{}, nil, false
	}
	want, ok := decodeJSON(e.Value)
	if !ok || !knownOp(e.Op, e.Order) {
		return field{}, nil, false
	}
	return field{Expect: e, want: want, quantity: quantityField(k, p)}, p, true
}

// canonical is v as JSON with sorted keys and no HTML escaping.
func canonical(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return []byte(`null`) // decoded JSON and plain structs always encode
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// encodeValue is v as canonical JSON, cut to MaxValueBytes (capValue).
func encodeValue(v any) (json.RawMessage, bool) {
	return capValue(canonical(v))
}

// capValue cuts raw JSON longer than MaxValueBytes to a JSON string of its
// first bytes, ending in "…", and reports whether it did.
func capValue(raw []byte) (json.RawMessage, bool) {
	if len(raw) <= MaxValueBytes {
		return raw, false
	}
	// Escaping at most doubles the text (raw JSON has no control
	// characters left), so half the limit always fits.
	cut := func(n int) []byte { return canonical(strings.ToValidUTF8(string(raw[:n]), "") + "…") }
	out := cut(MaxValueBytes - 16)
	if len(out) > MaxValueBytes {
		out = cut(MaxValueBytes/2 - 16)
	}
	return out, true
}

// knownOp reports whether the engine knows op (and, for versions, order):
// an unknown one is a malformed checklist, never drift.
func knownOp(op render.Op, order render.Order) bool {
	switch op {
	case render.OpEqual, render.OpOneOf, render.OpContainsAll, render.OpImageTag:
		return true
	case render.OpVersion:
		switch order {
		case render.OrderRPM, render.OrderKubernetes, render.OrderSemver:
			return true
		}
	}
	return false
}
