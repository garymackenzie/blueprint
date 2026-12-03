package drift

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// match compares a wanted and a reported value, both JSON, as the field
// at path of an object of key k.
func match(t *testing.T, k render.Key, path string, op render.Op, order render.Order, want, got string) bool {
	t.Helper()
	f, _, ok := newField(k, render.Expect{Path: path, Op: op, Order: order, Value: json.RawMessage(want)})
	if !ok {
		t.Fatalf("field %s %s %s doesn't parse", path, op, want)
	}
	v, ok := decodeJSON([]byte(got))
	if !ok {
		t.Fatalf("reported %s isn't JSON", got)
	}
	return f.matches(v)
}

var deployment = render.Key{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: "web"}

func TestOperators(t *testing.T) {
	t.Parallel()
	const (
		rpm, k8s, semver = render.OrderRPM, render.OrderKubernetes, render.OrderSemver
	)
	tests := []struct {
		name      string
		path      string
		op        render.Op
		order     render.Order
		want, got string
		match     bool
	}{
		{"equal string", "spec.replicas", render.OpEqual, "", `"a"`, `"a"`, true},
		{"equal number by value", "spec.replicas", render.OpEqual, "", `3`, `3.0`, true},
		{"equal number differs", "spec.replicas", render.OpEqual, "", `3`, `4`, false},
		{"equal bool", "x", render.OpEqual, "", `true`, `true`, true},
		{"equal null", "x", render.OpEqual, "", `null`, `null`, true},
		{"wrong type is drift", "spec.replicas", render.OpEqual, "", `3`, `"3"`, false},
		{"string is not a bool", "x", render.OpEqual, "", `"true"`, `true`, false},
		{"map wanted in found", "x", render.OpEqual, "", `{"a":1}`, `{"a":1,"b":2}`, true},
		{"map key missing", "x", render.OpEqual, "", `{"a":1,"c":3}`, `{"a":1,"b":2}`, false},
		{"map against a list", "x", render.OpEqual, "", `{"a":1}`, `[1]`, false},
		// Unnamed lists: item by item, each wanted map a subset of the found
		// one, so the API server's protocol: TCP default is not drift.
		{
			"ports with a server default", "spec.template.spec.containers[name=web].ports", render.OpEqual, "",
			`[{"containerPort":8080}]`, `[{"containerPort":8080,"protocol":"TCP"}]`, true,
		},
		{
			"tolerations reordered", "spec.template.spec.tolerations", render.OpEqual, "",
			`[{"key":"a"},{"key":"b"}]`, `[{"key":"b"},{"key":"a"}]`, false,
		},
		{"list shorter", "spec.template.spec.tolerations", render.OpEqual, "", `[{"key":"a"},{"key":"b"}]`, `[{"key":"a"}]`, false},
		{"list longer", "spec.template.spec.tolerations", render.OpEqual, "", `[{"key":"a"}]`, `[{"key":"a"},{"key":"b"}]`, false},
		{"list against a string", "x", render.OpEqual, "", `["a"]`, `"a"`, false},

		// Quantities, under resources only.
		{"cpu 0.5 is 500m", "spec.template.spec.containers[name=web].resources.limits.cpu", render.OpEqual, "", `0.5`, `"500m"`, true},
		{"cpu 500m is 0.5", "spec.template.spec.containers[name=web].resources.limits.cpu", render.OpEqual, "", `"500m"`, `"0.5"`, true},
		{"memory 1Gi in bytes", "spec.template.spec.containers[name=web].resources.requests.memory", render.OpEqual, "", `"1Gi"`, `"1073741824"`, true},
		{"memory 1G is not 1Gi", "spec.template.spec.containers[name=web].resources.requests.memory", render.OpEqual, "", `"1G"`, `"1Gi"`, false},
		{"exponent", "spec.template.spec.containers[name=web].resources.requests.memory", render.OpEqual, "", `"1e3"`, `"1k"`, true},
		{"negative exponent", "spec.template.spec.containers[name=web].resources.limits.cpu", render.OpEqual, "", `"5e-1"`, `"500m"`, true},
		{"not a quantity is drift", "spec.template.spec.containers[name=web].resources.limits.cpu", render.OpEqual, "", `"500m"`, `"lots"`, false},
		{"quantities only under resources", "metadata.labels.size", render.OpEqual, "", `"0.5"`, `"500m"`, false},

		{"version rpm exact any release", "versions", render.OpVersion, rpm, `"9.6p1"`, `["9.6p1-150600.1.x86_64"]`, true},
		{"version rpm exact release", "versions", render.OpVersion, rpm, `"9.6p1-150600.1"`, `["9.6p1-150600.1.x86_64"]`, true},
		{"version rpm exact other", "versions", render.OpVersion, rpm, `"9.6p1"`, `["9.6p10-1.x86_64"]`, false},
		{"version rpm epoch ignored when not wanted", "versions", render.OpVersion, rpm, `"2.0"`, `["1:2.0-1.noarch"]`, true},
		{"version rpm minimum", "versions", render.OpVersion, rpm, `">= 9.6"`, `["9.7p1-1.x86_64"]`, true},
		{"version rpm below minimum", "versions", render.OpVersion, rpm, `">= 9.6"`, `["9.3p2-1.x86_64"]`, false},
		{"version any installed entry", "versions", render.OpVersion, rpm, `">= 6.4"`, `["6.1.0-1", "6.4.0-150600.23"]`, true},
		{"version none installed", "versions", render.OpVersion, rpm, `">= 6.4"`, `[]`, false},
		{"version list of non-strings", "versions", render.OpVersion, rpm, `">= 6.4"`, `[7]`, false},
		{"version single string", "version", render.OpVersion, k8s, `"v1.31.4"`, `"v1.31.4+k3s1"`, true},
		{"version k8s exact build", "version", render.OpVersion, k8s, `"v1.31.4+k3s2"`, `"v1.31.4+k3s1"`, false},
		{"version k8s minimum", "version", render.OpVersion, k8s, `">=v1.31.0"`, `"v1.31.4+rke2r1"`, true},
		{"version k8s not a version", "version", render.OpVersion, k8s, `">= v1.31"`, `"latest"`, false},
		{"version semver", "version", render.OpVersion, semver, `"1.2.3"`, `"v1.2.3"`, true},
		{"version wanted not a string", "version", render.OpVersion, semver, `1`, `"1"`, false},
		{"version reported not a string", "version", render.OpVersion, semver, `"1"`, `1`, false},

		{"oneOf", "state", render.OpOneOf, "", `["disabled","masked"]`, `"masked"`, true},
		{"oneOf none", "state", render.OpOneOf, "", `["disabled","masked"]`, `"enabled"`, false},
		{"oneOf wanted not a list", "state", render.OpOneOf, "", `"disabled"`, `"disabled"`, false},

		{"containsAll string", "cmdline", render.OpContainsAll, "", `["quiet","splash"]`, `"BOOT=x quiet  splash"`, true},
		{"containsAll string missing", "cmdline", render.OpContainsAll, "", `["quiet","splash"]`, `"quiet"`, false},
		{"containsAll list", "config.disable", render.OpContainsAll, "", `["traefik"]`, `["servicelb","traefik"]`, true},
		{"containsAll list missing", "config.disable", render.OpContainsAll, "", `["traefik"]`, `["servicelb"]`, false},
		{"containsAll wrong type", "cmdline", render.OpContainsAll, "", `["quiet"]`, `7`, false},
		{"containsAll wanted not a list", "cmdline", render.OpContainsAll, "", `"quiet"`, `"quiet"`, false},

		{"imageTag", "image", render.OpImageTag, "", `"v1.18.2"`, `"quay.io/cilium/cilium:v1.18.2@sha256:abc"`, true},
		{"imageTag registry port", "image", render.OpImageTag, "", `"1.4"`, `"registry:5000/shop/web:1.4"`, true},
		{"imageTag without the v", "image", render.OpImageTag, "", `"1.18.2"`, `"quay.io/cilium/cilium:v1.18.2"`, true},
		{"imageTag v wanted, plain tag", "image", render.OpImageTag, "", `"v1.4"`, `"shop/web:1.4"`, true},
		{"imageTag v alone", "image", render.OpImageTag, "", `"v"`, `"shop/web:1.4"`, false},
		{"imageTag differs", "image", render.OpImageTag, "", `"1.4"`, `"shop/web:1.3"`, false},
		{"imageTag none", "image", render.OpImageTag, "", `"1.4"`, `"registry:5000/shop/web"`, false},
		{"imageTag not a string", "image", render.OpImageTag, "", `"1.4"`, `{"tag":"1.4"}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := match(t, deployment, tt.path, tt.op, tt.order, tt.want, tt.got); got != tt.match {
				t.Errorf("%s %s %s against %s = %v; want %v", tt.path, tt.op, tt.want, tt.got, got, tt.match)
			}
		})
	}
}

func TestLonghornVolumeSizeIsAQuantity(t *testing.T) {
	t.Parallel()
	vol := render.Key{Group: "longhorn.io", Kind: "Volume", Namespace: "longhorn-system", Name: "pvc-1"}
	if !match(t, vol, "spec.size", render.OpEqual, "", `"10Gi"`, `"10737418240"`) {
		t.Error("a Longhorn volume's 10Gi isn't its size in bytes")
	}
	if match(t, deployment, "spec.size", render.OpEqual, "", `"10Gi"`, `"10737418240"`) {
		t.Error("spec.size compared as a quantity on a Deployment")
	}
}

func TestParseQuantity(t *testing.T) {
	t.Parallel()
	for _, bad := range []any{"", "m", "Ki", "1/2", "0x10", "1.2.3", "1e", "1e+-3", "1e1000", "1ee3", "+-1", strings.Repeat("9", 65), 1.5, nil, "1 Gi"} {
		if _, ok := parseQuantity(bad); ok {
			t.Errorf("parseQuantity(%#v) parsed", bad)
		}
	}
	for in, want := range map[string]string{"100m": "1/10", "1Ki": "1024", "1.5Gi": "1610612736", "2E": "2000000000000000000", "-1": "-1", "+.5": "1/2", "7n": "7/1000000000", "3u": "3/1000000", "1e999": ""} {
		r, ok := parseQuantity(in)
		if !ok {
			t.Errorf("parseQuantity(%q) didn't parse", in)
			continue
		}
		if want != "" && r.RatString() != want {
			t.Errorf("parseQuantity(%q) = %s; want %s", in, r.RatString(), want)
		}
	}
}

func TestBuiltinIgnore(t *testing.T) {
	t.Parallel()
	for _, r := range builtinIgnore {
		if r.reason == "" {
			t.Errorf("%s has no reason", r.path)
		}
		if !ignored(append(r.path, "x"), nil) || !ignored(r.path, nil) {
			t.Errorf("%s isn't ignored", r.path)
		}
	}
	for _, path := range []string{
		"metadata.annotations[deployment.kubernetes.io/revision]",
		"metadata.annotations[kubectl.kubernetes.io/last-applied-configuration]",
		"spec.template.metadata.annotations[kubectl.kubernetes.io/restartedAt]",
	} {
		f, p, ok := newField(deployment, render.Expect{Path: path, Op: render.OpEqual, Value: json.RawMessage(`"1"`)})
		if !ok || !ignored(p, nil) {
			t.Errorf("%s (%v) isn't ignored", path, f)
		}
	}
	team := []string{"metadata", "annotations", "team"}
	if ignored(team, nil) {
		t.Error("an ordinary annotation is ignored")
	}
	if !ignored(team, []desired.Path{{"metadata", "annotations"}}) {
		t.Error("an item's own ignore path isn't applied")
	}
}

func TestNewFieldRejectsMalformedChecklists(t *testing.T) {
	t.Parallel()
	for _, e := range []render.Expect{
		{Path: "spec..x", Op: render.OpEqual, Value: json.RawMessage(`1`)},
		{Path: "spec.x", Op: render.OpEqual, Value: json.RawMessage(`{`)},
		{Path: "spec.x", Op: render.OpEqual, Value: json.RawMessage(`1 2`)},
		{Path: "spec.x", Op: "regex", Value: json.RawMessage(`"a"`)},
		{Path: "version", Op: render.OpVersion, Value: json.RawMessage(`"1"`)},
	} {
		if _, _, ok := newField(deployment, e); ok {
			t.Errorf("newField(%+v) accepted", e)
		}
	}
}

func TestEncodeValue(t *testing.T) {
	t.Parallel()
	small, cut := encodeValue(map[string]any{"b": "<&>", "a": json.Number("1.50")})
	if string(small) != `{"a":1.50,"b":"<&>"}` || cut {
		t.Errorf("encodeValue = %s, %v", small, cut)
	}
	for _, big := range []any{strings.Repeat("é", 2000), strings.Repeat(`"\`, 2000), []any{strings.Repeat("x", 2000)}} {
		out, cut := encodeValue(big)
		var s string
		if !cut || len(out) > MaxValueBytes || json.Unmarshal(out, &s) != nil || !strings.HasSuffix(s, "…") {
			t.Errorf("encodeValue(%d bytes) = %d bytes %q..., cut %v; want a JSON string within %d bytes", len(canonical(big)), len(out), out[:20], cut, MaxValueBytes)
		}
	}
}
