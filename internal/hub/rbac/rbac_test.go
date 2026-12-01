package rbac

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestRoles(t *testing.T) {
	t.Parallel()
	for _, n := range []string{"viewer", "Operator", " approver ", "ADMIN"} {
		r, err := ParseRole(n)
		if err != nil || r.String() != strings.ToLower(strings.TrimSpace(n)) {
			t.Errorf("ParseRole(%q) = %v, %v", n, r, err)
		}
	}
	if _, err := ParseRole("root"); !errors.Is(err, ErrUnknownRole) {
		t.Errorf("unknown role: %v", err)
	}
	if Role(0).String() != "none" {
		t.Error("zero role has a name")
	}
	if !(Grant{Role: Admin}).Allows(Viewer) || (Grant{Role: Viewer}).Allows(Operator) || !(Grant{Role: Approver}).Allows(Operator) {
		t.Error("role ordering")
	}
}

func TestGrantScopes(t *testing.T) {
	t.Parallel()
	all := Grant{Role: Admin}
	edge := Grant{Role: Admin, Fleets: []string{"edge", "retail"}}
	if !all.SeesFleet("x") || !edge.SeesFleet("edge") || edge.SeesFleet("x") {
		t.Error("SeesFleet")
	}
	tests := []struct {
		name  string
		by    Grant
		other Grant
		want  bool
	}{
		{"all covers anything", all, Grant{Role: Admin}, true},
		{"scoped covers subset", edge, Grant{Role: Viewer, Fleets: []string{"edge"}}, true},
		{"scoped can't grant all fleets", edge, Grant{Role: Viewer}, false},
		{"scoped can't grant other fleet", edge, Grant{Role: Viewer, Fleets: []string{"lab"}}, false},
		{"no higher role", Grant{Role: Operator}, Grant{Role: Admin}, false},
	}
	for _, tt := range tests {
		if got := tt.by.Covers(tt.other); got != tt.want {
			t.Errorf("%s: Covers = %v", tt.name, got)
		}
	}
}

func TestTokens(t *testing.T) {
	t.Parallel()
	raw, id, hash, err := NewToken()
	if err != nil || !strings.HasPrefix(raw, TokenPrefix+id+".") {
		t.Fatalf("NewToken = %q %q %v", raw, id, err)
	}
	pid, phash, err := ParseToken(" " + raw + "\n")
	if err != nil || pid != id || string(phash) != string(hash) {
		t.Fatalf("ParseToken = %q %v", pid, err)
	}
	for _, bad := range []string{
		"", "bpr_0123456789abcdef." + strings.Repeat("a", 43), TokenPrefix + "xyz." + strings.Repeat("a", 43),
		TokenPrefix + "0123456789abcdef", TokenPrefix + "0123456789abcdef.short", TokenPrefix + "0123456789abcdef." + strings.Repeat("!", 43),
	} {
		if _, _, err := ParseToken(bad); !errors.Is(err, ErrMalformedToken) {
			t.Errorf("ParseToken(%q) = %v", bad, err)
		}
	}
	now := time.Now()
	if !(Token{}).Usable(now) || (Token{RevokedAt: now}).Usable(now) || (Token{ExpiresAt: now.Add(-time.Second)}).Usable(now) || !(Token{ExpiresAt: now.Add(time.Hour)}).Usable(now) {
		t.Error("Usable")
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()
	ok := Token{Name: "ci viewer", Grant: Grant{Role: Viewer, Fleets: []string{"edge"}}}
	if err := ok.Validate(); err != nil {
		t.Errorf("valid token: %v", err)
	}
	for _, bad := range []Token{
		{Name: "", Grant: Grant{Role: Viewer}},
		{Name: "<script>", Grant: Grant{Role: Viewer}},
		{Name: "x", Grant: Grant{}},
		{Name: "x", Grant: Grant{Role: Viewer, Fleets: []string{"Not_A_Label"}}},
	} {
		if err := bad.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("Validate(%+v) = %v", bad, err)
		}
	}
}
