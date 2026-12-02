package config

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestRelaySettings(t *testing.T) {
	t.Parallel()
	base := map[string]string{"BP_FLEET": "retail", "BP_SITE": "store-1", "BP_NODE": "n1"}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	c, err := Load(node, nil, env(base), host("n1"))
	if err != nil {
		t.Fatal(err)
	}
	if want := (Relay{Eligible: true, Listen: ":8444", MaxStreams: 64, ProbeInterval: time.Minute}); c.Relay.Direct || !c.Relay.Eligible ||
		c.Relay.Listen != want.Listen || c.Relay.MaxStreams != want.MaxStreams || c.Relay.ProbeInterval != want.ProbeInterval || c.Relay.Addr != nil || !c.Relay.MDNS {
		t.Fatalf("defaults = %+v", c.Relay)
	}

	c, err = Load(node, []string{"--relay-addr", "10.0.0.5:8444,relay.lan:8444", "--relay-eligible=false"},
		env(with("BP_RELAY_TRUST", "never", "BP_RELAY_MODE", "direct", "BP_RELAY_ADVERTISE", "192.168.1.9:8444", "BP_RELAY_MAX_STREAMS", "20", "BP_RELAY_PROBE_INTERVAL", "30s")), host("n1"))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Relay.Direct || c.Relay.Eligible || !slices.Equal(c.Relay.Addr, []string{"10.0.0.5:8444", "relay.lan:8444"}) ||
		!slices.Equal(c.Relay.Advertise, []string{"192.168.1.9:8444"}) || c.Relay.MaxStreams != 20 || c.Relay.ProbeInterval != 30*time.Second || !c.Relay.TrustNever {
		t.Fatalf("settings = %+v", c.Relay)
	}

	for name, m := range map[string]map[string]string{
		"bad mode":             with("BP_RELAY_MODE", "sometimes"),
		"bad eligible":         with("BP_RELAY_ELIGIBLE", "maybe"),
		"zero streams":         with("BP_RELAY_MAX_STREAMS", "0"),
		"too many streams":     with("BP_RELAY_MAX_STREAMS", "5000"),
		"short probe":          with("BP_RELAY_PROBE_INTERVAL", "1s"),
		"address without port": with("BP_RELAY_ADDR", "10.0.0.5"),
		"bad listen":           with("BP_RELAY_LISTEN", "8444"),
		"bad mdns":             with("BP_RELAY_MDNS", "loud"),
		"bad trust":            with("BP_RELAY_TRUST", "sometimes"),
	} {
		if _, err := Load(node, nil, env(m), host("n1")); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
}

func TestLeaderElectionSettings(t *testing.T) {
	t.Parallel()
	base := map[string]string{"BP_FLEET": "f", "BP_SITE": "s", "BP_CLUSTER": "c"}
	c, err := Load(cluster, nil, env(base), host("x"))
	if err != nil || c.LeaderElection || c.LeaseName != "bp-agent-relay" {
		t.Fatalf("defaults %+v %v", c, err)
	}
	base["BP_LEADER_ELECTION"], base["BP_POD_NAME"], base["BP_POD_NAMESPACE"] = "true", "agent-1", "blueprint-system"
	c, err = Load(cluster, []string{"--lease-name", "relay-lease"}, env(base), host("x"))
	if err != nil || !c.LeaderElection || c.LeaseName != "relay-lease" || c.PodName != "agent-1" || c.PodNamespace != "blueprint-system" {
		t.Fatalf("settings %+v %v", c, err)
	}
	base["BP_LEADER_ELECTION"] = "sometimes"
	if _, err = Load(cluster, nil, env(base), host("x")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad value: %v", err)
	}
}
