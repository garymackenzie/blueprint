package app

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/garymackenzie/blueprint/internal/agent/osinv"
)

func TestPrintInventory(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := PrintInventory(t.Context(), &buf, []string{"etc/hostname"}, ""); err != nil {
		t.Fatal(err)
	}
	var inv osinv.Inventory
	if err := json.Unmarshal(buf.Bytes(), &inv); err != nil {
		t.Fatalf("not an inventory: %v\n%s", err, buf.String())
	}
	if inv.Driver == "" || inv.Release.ID == "" || inv.Kernel.Release == "" {
		t.Errorf("inventory of this machine = %+v", inv)
	}
}

func TestServePrivileged(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := map[string]string{"STATE_DIRECTORY": dir, "BP_MANAGED_PATHS": " /etc/hostname, ,etc/hosts"}
	var buf bytes.Buffer
	if err := ServePrivileged(t.Context(), &buf, func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
	var p osinv.Privileged
	if err := json.Unmarshal(buf.Bytes(), &p); err != nil || p.Version != osinv.PrivilegedVersion {
		t.Fatalf("report %s: %v", buf.String(), err)
	}
	for _, f := range p.ManagedFiles {
		if f.Path != "/etc/hostname" && f.Path != "/etc/hosts" {
			t.Errorf("unexpected managed file %s", f.Path)
		}
	}
	if err := ServePrivileged(t.Context(), &buf, func(k string) string {
		if k == "STATE_DIRECTORY" {
			return "/does/not/exist"
		}
		return ""
	}); err == nil {
		t.Error("an unusable state directory was accepted")
	}
}
