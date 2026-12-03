package drift

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// refDecode is what decodeJSON must match: the standard decoder.
func refDecode(data []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || len(bytes.TrimLeft(data[dec.InputOffset():], " \t\r\n")) > 0 {
		return nil, false // More misses a stray } or ]
	}
	return v, true
}

// lookupAgrees checks a field lookup against render.Field on the decoded
// body, for a body that is valid JSON without repeated keys (jsonb, where
// bodies are stored, keeps none).
func lookupAgrees(t *testing.T, body, path string) {
	t.Helper()
	p, err := desired.ParsePath(path)
	if err != nil {
		return
	}
	if _, err := jsontext.NewDecoder(strings.NewReader(body)).ReadValue(); err != nil {
		return // not JSON, or repeated keys
	}
	decoded, ok := refDecode([]byte(body))
	if !ok {
		return
	}
	want, wantOK := render.Field(decoded, path)
	var got any
	raw, gotOK := lookup([]byte(body), p)
	if gotOK {
		got, _ = decodeValid(raw, 0)
	}
	if wantOK != gotOK || !cmp.Equal(want, got) {
		t.Errorf("lookup(%s, %q) = %#v, %v; render.Field = %#v, %v", body, path, got, gotOK, want, wantOK)
	}
}

func TestLookupMatchesField(t *testing.T) {
	t.Parallel()
	body := ` { "spec" : { "replicas" : 2 , "template": {"spec": {"containers": [
		"odd", {"name": 7}, {"name": "a\u0070i", "image": "x:1", "ports": [{"containerPort": 80}]},
		{"name": "api", "image": "second"}, {"name": "log", "image": "y:2", "resources": {"limits": {"cpu": "500m"}}}
	]}}}, "dup": {"x": [1, "]}", true, null]}, "esc\"key": "v\\\"", "metadata": {"ownerReferences": []} } `
	for _, path := range []string{
		"spec.replicas", "spec.template.spec.containers[name=api].image", "spec.template.spec.containers[name=log].resources",
		"spec.template.spec.containers[name=api].ports", "spec.template.spec.containers[name=none].image",
		"spec.template.spec.containers[7]", "spec.replicas.x", "dup", "dup.x", `esc"key`, "metadata.ownerReferences", "nope",
		"spec.template.spec.containers[name=api]",
	} {
		lookupAgrees(t, body, path)
	}
	for _, list := range []string{`[]`, `[ ]`, `[1]`, `[ {"a": 1} ]`, `{}`, `7`} {
		want := list == `[1]` || list == `[ {"a": 1} ]`
		if nonEmptyList([]byte(list)) != want {
			t.Errorf("nonEmptyList(%s) = %v", list, !want)
		}
	}
	for _, s := range []string{
		`"a"`, `"\u00e9"`, `"é"`, "\"\xff\"", `7`, `-0.5e+3`, `"`, ` [ 1 , {"a" : [ ] } , "x" ] `, `{"a":1,"a":2}`, `{}`,
		`true`, `false`, `null`, `1 2`, ``, `{"k\n":"v\"x"}`,
	} {
		decodeAgrees(t, []byte(s))
	}
}

func decodeAgrees(t *testing.T, data []byte) {
	t.Helper()
	got, ok := decodeJSON(data)
	want, wantOK := refDecode(data)
	if ok != wantOK || !cmp.Equal(got, want) {
		t.Errorf("decodeJSON(%q) = %#v, %v; the decoder gives %#v, %v", data, got, ok, want, wantOK)
	}
}

func FuzzDecodeJSON(f *testing.F) {
	for _, s := range []string{`{"a":[1,"x",{"b":null}],"a":true}`, `"\u00e9\n"`, `-1.5e3`, "\"\xff\""} {
		f.Add([]byte(s))
	}
	f.Fuzz(decodeAgrees)
}

func FuzzLookup(f *testing.F) {
	f.Add(`{"spec":{"containers":[{"name":"a","image":"x"}]}}`, "spec.containers[name=a].image")
	f.Add(`{"a":1,"c":{"b":"A"}}`, "a.b")
	f.Add(`{"k\"":[{"name":"n\\"},{"name":"n"}]}`, `k".name=n`)
	f.Add(`{"x":-1.5e3,"y":[true,false,null]}`, "x")
	f.Fuzz(func(t *testing.T, body, path string) {
		if p, err := desired.ParsePath(path); err == nil {
			lookup([]byte(body), p) // any bytes: no panic, no hang
		}
		lookupAgrees(t, body, path)
	})
}
