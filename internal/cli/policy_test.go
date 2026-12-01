package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPolicyAPIPath(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"retail":              "/api/v1/tool-policies/retail/-/-/-",
		"retail/lyon":         "/api/v1/tool-policies/retail/lyon/-/-",
		"retail/lyon/edge":    "/api/v1/tool-policies/retail/lyon/edge/-",
		"retail/lyon/-/pi-1":  "/api/v1/tool-policies/retail/lyon/-/pi-1",
		"retail/lyon/k3s/pi1": "/api/v1/tool-policies/retail/lyon/k3s/pi1",
	} {
		if got, err := policyAPIPath(in); err != nil || got != want {
			t.Errorf("%q = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "-", "retail/-", "retail//x", "retail/lyon/-", "retail/lyon/-/-", "a/b/c/d/e"} {
		if _, err := policyAPIPath(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestToolPolicyCommands(t *testing.T) {
	t.Parallel()
	hub := &bodyHub{routes: map[string]string{
		"/api/v1/tool-policies": `{"policies":[
			{"scope":{"fleet":"retail","level":"fleet"},"disabled_tools":[],"allow_read_write":false,"updated_by":"ana","updated_at":"2026-12-01T10:00:00Z"},
			{"scope":{"fleet":"retail","site":"lyon","node":"pi-1","level":"agent"},"disabled_tools":["get_logs"],"allow_read_write":true,"updated_by":"bo"}]}`,
		"/api/v1/agents/retail/lyon/edge/-/tool-policy":  `{"policy":{"scope":{"fleet":"retail","site":"lyon","level":"site"},"disabled_tools":["get_logs"],"allow_read_write":true},"source":"site","version":12,"write_locked":true,"capabilities":["mcp","mcp.write-locked"]}`,
		"/api/v1/agents/retail/paris/edge/-/tool-policy": `{"policy":null,"source":"default","version":12,"write_locked":false,"capabilities":["mcp"]}`,
		"/api/v1/tool-policies/retail/lyon/-/-":          `{"policy":{"scope":{"fleet":"retail","site":"lyon","level":"site"},"disabled_tools":["get_events","get_logs"],"allow_read_write":false},"version":13}`,
		"/api/v1/tool-policies/retail/-/-/-":             `{"version":14}`,
		"/api/v1/tool-policies/retail/lyon/-/pi-1":       `{"policy":{"scope":{"fleet":"retail","site":"lyon","node":"pi-1","level":"agent"},"disabled_tools":["get_logs"],"allow_read_write":false},"version":15}`,
	}}

	code, out, errOut, _ := runWith(t, hub, nil, "", "tool-policy", "list", "--fleet", "retail")
	if code != 0 || !strings.Contains(out, "fleet  none") || !strings.Contains(out, "retail/lyon/-/pi-1") || !strings.Contains(out, "allowed") {
		t.Fatalf("list: %d %q %q", code, out, errOut)
	}
	if code, out, _, _ = runWith(t, hub, nil, "", "tool-policy", "list", "-o", "json"); code != 0 || !strings.Contains(out, `"level": "agent"`) {
		t.Fatalf("list json: %d %q", code, out)
	}

	code, out, _, _ = runWith(t, hub, nil, "", "tool-policy", "get", "retail/lyon/edge")
	if code != 0 || !strings.Contains(out, "the site policy for retail/lyon (version 12)") || !strings.Contains(out, "Tools off: get_logs") ||
		!strings.Contains(out, "allowed, but this site locks them off") {
		t.Fatalf("get locked: %d %q", code, out)
	}
	code, out, _, _ = runWith(t, hub, nil, "", "tool-policy", "get", "retail/paris/edge")
	if code != 0 || !strings.Contains(out, "the default (read-only tools on, read-write off)") || !strings.Contains(out, "Read-write tools: off\n") {
		t.Fatalf("get default: %d %q", code, out)
	}
	if code, out, _, _ = runWith(t, hub, nil, "", "tool-policy", "get", "retail/paris/edge", "-o", "json"); code != 0 || !strings.Contains(out, `"source": "default"`) {
		t.Fatalf("get json: %d %q", code, out)
	}

	code, out, _, _ = runWith(t, hub, nil, "", "tool-policy", "set", "retail/lyon", "--disable", "get_logs, get_events,")
	if code != 0 || !strings.Contains(out, "Set the site policy for retail/lyon (version 13): tools off: get_events,get_logs; read-write tools: off") {
		t.Fatalf("set: %d %q", code, out)
	}
	var req map[string]any
	if err := json.Unmarshal([]byte(hub.bodies[len(hub.bodies)-1]), &req); err != nil {
		t.Fatal(err)
	}
	if tools := req["disabled_tools"].([]any); len(tools) != 2 || tools[0] != "get_logs" || req["allow_read_write"] != false {
		t.Fatalf("set request = %v", req)
	}
	if code, _, _, _ = runWith(t, hub, nil, "", "tool-policy", "set", "retail/lyon", "--allow-write"); code != 0 {
		t.Fatal("set --allow-write failed")
	}
	if err := json.Unmarshal([]byte(hub.bodies[len(hub.bodies)-1]), &req); err != nil || req["allow_read_write"] != true || len(req["disabled_tools"].([]any)) != 0 {
		t.Fatalf("allow-write request = %v %v", req, err)
	}

	// A setting not given keeps its current value: pi-1 disables get_logs and
	// allows read-write; turning read-write off keeps get_logs off.
	if code, _, _, _ = runWith(t, hub, nil, "", "tool-policy", "set", "retail/lyon/-/pi-1", "--allow-write=false"); code != 0 {
		t.Fatal("set --allow-write=false failed")
	}
	if err := json.Unmarshal([]byte(hub.bodies[len(hub.bodies)-1]), &req); err != nil || req["allow_read_write"] != false {
		t.Fatalf("keep request = %v %v", req, err)
	}
	if tools := req["disabled_tools"].([]any); len(tools) != 1 || tools[0] != "get_logs" {
		t.Fatalf("disabled tools not kept: %v", req)
	}
	// --disable alone keeps read-write as it is (allowed at pi-1).
	if code, _, _, _ = runWith(t, hub, nil, "", "tool-policy", "set", "retail/lyon/-/pi-1", "--disable", ""); code != 0 {
		t.Fatal("set --disable '' failed")
	}
	if err := json.Unmarshal([]byte(hub.bodies[len(hub.bodies)-1]), &req); err != nil || req["allow_read_write"] != true || len(req["disabled_tools"].([]any)) != 0 {
		t.Fatalf("enable-all request = %v %v", req, err)
	}

	code, out, _, _ = runWith(t, hub, nil, "", "tool-policy", "clear", "retail")
	if code != 0 || !strings.Contains(out, "Cleared the policy for retail (version 14)") {
		t.Fatalf("clear: %d %q", code, out)
	}
	if !strings.HasPrefix(hub.paths[len(hub.paths)-1], "DELETE /api/v1/tool-policies/retail/-/-/-") {
		t.Fatalf("clear request = %s", hub.paths[len(hub.paths)-1])
	}

	for _, args := range [][]string{
		{"tool-policy", "set", "retail/lyon/-/-", "--allow-write"},
		{"tool-policy", "set", "retail/lyon"},
		{"tool-policy", "clear"},
		{"tool-policy", "get", "retail"},
		{"tool-policy", "list", "-o", "yaml"},
		{"tool-policy", "get", "retail/lyon/edge", "-o", "yaml"},
	} {
		if got, _, _, _ := runWith(t, hub, nil, "", args...); got != 2 {
			t.Errorf("%v: exit %d, want 2", args, got)
		}
	}
	if code, _, _, _ = runWith(t, hub, nil, "", "tool-policy", "clear", "retail/nowhere"); code != 1 {
		t.Fatalf("hub error: exit %d", code)
	}
}
