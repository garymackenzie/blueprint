package desired

import (
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

func TestPath(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		text string
		path Path
	}{
		{"kubernetes.version", Path{"kubernetes", "version"}},
		{"os.sysctls[net.ipv4.ip_forward]", Path{"os", "sysctls", "net.ipv4.ip_forward"}},
		{"firmware[HPE/ProLiant DL360 Gen11].bios.secureBoot", Path{"firmware", "HPE/ProLiant DL360 Gen11", "bios", "secureBoot"}},
		{"labels[blueprint.io/approval]", Path{"labels", "blueprint.io/approval"}},
		{"[a b].c", Path{"a b", "c"}},
	} {
		got, err := ParsePath(tt.text)
		if err != nil || !cmp.Equal(got, tt.path) {
			t.Errorf("ParsePath(%q) = %q, %v; want %q", tt.text, got, err, tt.path)
		}
		if s := tt.path.String(); s != tt.text {
			t.Errorf("String() = %q, want %q", s, tt.text)
		}
	}
	if got, err := ParsePath("[a b][c]"); err != nil || !cmp.Equal(got, Path{"a b", "c"}) {
		t.Errorf("ParsePath([a b][c]) = %q, %v", got, err)
	}
	for _, bad := range []string{"", ".a", "a.", "a..b", "a.[b]", "a[]", "a[b", "a[b]c", "a.b c", "a.b.ip.v4/x"} {
		if p, err := ParsePath(bad); !errors.Is(err, ErrPath) {
			t.Errorf("ParsePath(%q) = %q, %v; want ErrPath", bad, p, err)
		}
	}
	p := Path{"os", "sysctls"}
	c := p.Child("a")
	if !c.HasPrefix(p) || !c.HasPrefix(c) || p.HasPrefix(c) || c.HasPrefix(Path{"os", "units"}) {
		t.Error("HasPrefix wrong")
	}
	if _ = p.Child("b"); c[2] != "a" {
		t.Error("Child shares its backing array")
	}
}

func TestProblemFormat(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		p    ValidationError
		want string
	}{
		{ValidationError{File: "a.yaml", Pos: Pos{3, 5}, Path: Path{"os"}, Msg: "m"}, "a.yaml:3:5: os: m"},
		{ValidationError{File: "a.yaml", Msg: "m"}, "a.yaml: m"},
		{ValidationError{Path: Path{"os"}, Msg: "m"}, "os: m"},
		{problemAt(nil, Path{"x"}, "n=%d", 1), "x: n=1"},
	} {
		if got := tt.p.Error(); got != tt.want {
			t.Errorf("got %q, want %q", got, tt.want)
		}
	}
	if (ValidationErrors{}).Err() != nil {
		t.Error("empty ValidationErrors is an error")
	}
	if got := (ValidationErrors{{Msg: "a"}, {Msg: "b"}}).Error(); got != "a\nb" {
		t.Errorf("got %q", got)
	}
}

// The layer numbers must stay equal to the agent protocol's (ADR-0020).
func TestLayersMatchProtocol(t *testing.T) {
	t.Parallel()
	for section, want := range map[string]agentv1.Layer{
		"firmware": agentv1.Layer_LAYER_FIRMWARE, "os": agentv1.Layer_LAYER_OS, "kubernetes": agentv1.Layer_LAYER_KUBERNETES,
		"cni": agentv1.Layer_LAYER_CNI_CSI, "csi": agentv1.Layer_LAYER_CNI_CSI, "operators": agentv1.Layer_LAYER_OPERATORS,
		"workloads": agentv1.Layer_LAYER_WORKLOADS, "invariants": agentv1.Layer_LAYER_UNSPECIFIED,
	} {
		if got := SectionLayer(section); int32(got) != int32(want) {
			t.Errorf("SectionLayer(%q) = %d, want %d", section, got, want)
		}
	}
}
