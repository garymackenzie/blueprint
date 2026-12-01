package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/agent/osinv"
)

func TestExecRunner(t *testing.T) {
	t.Parallel()
	r := newExecRunner()
	ctx := t.Context()
	out, err := r.Run(ctx, "sh", "-c", "printf 'hello %s' \"$LC_ALL\"")
	if err != nil || string(out) != "hello C" {
		t.Errorf("output %q, %v", out, err)
	}
	if _, err := r.Run(ctx, "sh", "-c", "echo 'No permissions.' >&2; exit 1"); err == nil || !strings.Contains(err.Error(), "No permissions.") {
		t.Errorf("failure: %v", err)
	}
	if _, err := r.Run(ctx, "sh", "-c", "exit 3"); err == nil {
		t.Error("exit 3 succeeded")
	}
	if _, err := r.Run(ctx, "/does/not/exist"); err == nil {
		t.Error("missing command succeeded")
	}
	small := execRunner{timeout: time.Minute, limit: 10}
	if _, err := small.Run(ctx, "sh", "-c", "head -c 100000 /dev/zero"); !errors.Is(err, errOutputTooLarge) {
		t.Errorf("large output: %v", err)
	}
	quick := execRunner{timeout: 50 * time.Millisecond, limit: 10}
	if _, err := quick.Run(ctx, "sleep", "5"); err == nil {
		t.Error("timeout not enforced")
	}
	start := time.Now()
	if _, err := quick.Run(ctx, "sh", "-c", "sleep 30 & sleep 30"); err == nil || time.Since(start) > 10*time.Second {
		t.Errorf("a child holding the pipe outlasted the timeout: %v after %v", err, time.Since(start))
	}
}

func TestPrintInventory(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := PrintInventory(t.Context(), &buf, []string{"etc/hostname"}); err != nil {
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
