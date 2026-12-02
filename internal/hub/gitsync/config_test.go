package gitsync

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "git.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadConfig(t *testing.T) {
	t.Parallel()
	c, err := LoadConfig(writeConfig(t, `
fleets:
  - fleet: retail
    url: https://git.example.com/ops/desired.git
    path: /fleets/retail/
    direction: export
    tokenFile: /etc/blueprint/git/token
  - fleet: lab
    url: http://gitea.lab:3000/lab/desired.git
    branch: release/v1
    direction: export
    interval: 30s
    committer: {name: Hub, email: hub@lab}
`))
	if err != nil {
		t.Fatal(err)
	}
	r, l := c.Fleets[0], c.Fleets[1]
	if r.Branch != "main" || r.Path != "fleets/retail" || r.Username != "git" || r.Interval != time.Minute || r.Committer.Name != "Blueprint" || !r.Exports() || r.Imports() {
		t.Errorf("defaults: %+v", r)
	}
	if l.Branch != "release/v1" || l.Interval != 30*time.Second || l.Committer.Email != "hub@lab" || !l.Exports() || l.Imports() {
		t.Errorf("lab: %+v", l)
	}
	if _, err = LoadConfig(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("a missing file was accepted")
	}
}

func TestConfigRefuses(t *testing.T) {
	t.Parallel()
	ok := "  - fleet: retail\n    url: https://git.example.com/r.git\n    direction: export\n"
	tests := map[string]string{
		"must be a DNS label":              "  - fleet: Retail\n    url: https://g/r.git\n    direction: export\n",
		"must not contain credentials":     "  - fleet: retail\n    url: https://user:tok@g/r.git\n    direction: export\n",
		"https:// (or http://":             "  - fleet: retail\n    url: ssh://g/r.git\n    direction: export\n",
		"url must be an https":             "  - fleet: retail\n    url: /srv/git/r.git\n    direction: export\n",
		"query or fragment":                "  - fleet: retail\n    url: https://g/r.git?x=1\n    direction: export\n",
		"not a valid branch":               "  - fleet: retail\n    url: https://g/r.git\n    branch: a..b\n    direction: export\n",
		"plain, non-hidden":                "  - fleet: retail\n    url: https://g/r.git\n    path: a/../b\n    direction: export\n",
		"direction must be":                "  - fleet: retail\n    url: https://g/r.git\n    direction: sideways\n",
		"import from Git is not available": "  - fleet: retail\n    url: https://g/r.git\n    direction: both\n",
		"interval must be at least":        "  - fleet: retail\n    url: https://g/r.git\n    direction: export\n    interval: 1s\n",
		"configured twice":                 ok + ok,
		"field nope not found":             ok + "    nope: 1\n",
	}
	for want, body := range tests {
		_, err := LoadConfig(writeConfig(t, "fleets:\n"+body))
		if !errors.Is(err, ErrConfig) || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", want, err)
		}
	}
}

func TestReadSecret(t *testing.T) {
	t.Parallel()
	if s, err := readSecret(""); s != "" || err != nil {
		t.Errorf("no file: %q %v", s, err)
	}
	p := writeConfig(t, "  tok\n")
	if s, err := readSecret(p); s != "tok" || err != nil {
		t.Errorf("secret: %q %v", s, err)
	}
}
