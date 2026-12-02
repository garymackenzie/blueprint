package cli

import (
	"strings"
	"testing"
)

func TestRelayTrustCommands(t *testing.T) {
	t.Parallel()
	hub := &bodyHub{routes: map[string]string{
		"/api/v1/relay-trust":        `{"fleets":[{"fleet":"retail","trust":"trusted","updated_by":"ana","updated_at":"2026-12-01T10:00:00Z"}],"default":"blind"}`,
		"/api/v1/relay-trust/retail": `{"fleet":"retail","trust":"trusted","history":[{"at":"2026-12-01T10:00:00Z","trust":"trusted","changed_by":"ana"},{"at":"2026-11-30T10:00:00Z","trust":"blind","changed_by":"bo"}]}`,
		"/api/v1/relay-trust/lab":    `{"fleet":"lab","trust":"blind"}`,
	}}
	code, out, errOut, _ := runWith(t, hub, nil, "", "relay-trust", "list")
	if code != 0 || !strings.Contains(out, "retail  trusted  ana") || !strings.Contains(out, "Fleets not listed are blind.") {
		t.Fatalf("list: %d %q %q", code, out, errOut)
	}
	if code, out, _, _ = runWith(t, hub, nil, "", "relay-trust", "list", "-o", "json"); code != 0 || !strings.Contains(out, `"trust": "trusted"`) {
		t.Fatalf("list json: %d %q", code, out)
	}
	code, out, _, _ = runWith(t, hub, nil, "", "relay-trust", "get", "retail")
	if code != 0 || !strings.Contains(out, "Fleet retail relays: trusted: cluster agent relays vouch") || !strings.Contains(out, "blind by bo") {
		t.Fatalf("get: %d %q", code, out)
	}
	if code, out, _, _ = runWith(t, hub, nil, "", "relay-trust", "get", "retail", "-o", "json"); code != 0 || !strings.Contains(out, `"changed_by": "ana"`) {
		t.Fatalf("get json: %d %q", code, out)
	}
	code, out, _, _ = runWith(t, hub, nil, "", "relay-trust", "set", "lab", "blind")
	if code != 0 || !strings.Contains(out, "Fleet lab relays are now blind") {
		t.Fatalf("set: %d %q", code, out)
	}
	if last := hub.paths[len(hub.paths)-1]; last != "PUT /api/v1/relay-trust/lab" || hub.bodies[len(hub.bodies)-1] != `{"trust":"blind"}` {
		t.Fatalf("set request %s %s", last, hub.bodies[len(hub.bodies)-1])
	}
	for _, args := range [][]string{
		{"relay-trust", "set", "lab", "sometimes"},
		{"relay-trust", "set", "lab"},
		{"relay-trust", "get"},
		{"relay-trust", "list", "-o", "yaml"},
		{"relay-trust", "remove", "lab"},
		{"relay-trust"},
	} {
		if code, _, _, _ = runWith(t, hub, nil, "", args...); code == 0 {
			t.Errorf("%v accepted", args)
		}
	}
}
