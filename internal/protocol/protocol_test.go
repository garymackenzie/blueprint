package protocol

import (
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

const (
	modeNode    = agentv1.AgentMode_AGENT_MODE_NODE
	modeCluster = agentv1.AgentMode_AGENT_MODE_CLUSTER
)

func TestSupportedIncludesID(t *testing.T) {
	t.Parallel()
	if got := Supported(); len(got) == 0 || got[0] != ID {
		t.Fatalf("Supported() = %v, want %q first", got, ID)
	}
}

func TestNegotiate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		agent   []string
		hub     []string
		want    string
		wantErr error
	}{
		{name: "single common", agent: []string{ID}, hub: []string{ID}, want: ID},
		{name: "hub preference wins", agent: []string{"b", "a"}, hub: []string{"a", "b"}, want: "a"},
		{name: "partial overlap", agent: []string{"old", ID}, hub: []string{ID}, want: ID},
		{name: "no overlap", agent: []string{"old"}, hub: []string{ID}, wantErr: ErrNoCommonProtocol},
		{name: "agent offers nothing", agent: nil, hub: []string{ID}, wantErr: ErrNoCommonProtocol},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := Negotiate(tt.agent, tt.hub)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestValidateIdentity(t *testing.T) {
	t.Parallel()
	id := func(fleet, site, cluster, node string) *agentv1.Identity {
		return &agentv1.Identity{Fleet: fleet, Site: site, Cluster: cluster, Node: node}
	}
	tests := []struct {
		name    string
		id      *agentv1.Identity
		mode    agentv1.AgentMode
		wantErr bool
	}{
		{name: "cluster agent ok", id: id("retail", "store-0042", "edge-1", ""), mode: modeCluster},
		{name: "node agent ok", id: id("retail", "store-0042", "edge-1", "node-a"), mode: modeNode},
		{name: "node agent before cluster join", id: id("retail", "store-0042", "", "node-a"), mode: modeNode},
		{name: "nil", id: nil, mode: modeNode, wantErr: true},
		{name: "missing fleet", id: id("", "s", "c", "n"), mode: modeNode, wantErr: true},
		{name: "missing site", id: id("f", "", "c", ""), mode: modeCluster, wantErr: true},
		{name: "cluster agent without cluster", id: id("f", "s", "", ""), mode: modeCluster, wantErr: true},
		{name: "cluster agent with node", id: id("f", "s", "c", "n"), mode: modeCluster, wantErr: true},
		{name: "node agent without node", id: id("f", "s", "c", ""), mode: modeNode, wantErr: true},
		{name: "uppercase rejected", id: id("Retail", "s", "c", ""), mode: modeCluster, wantErr: true},
		{name: "dot rejected (NATS subject token)", id: id("f", "s.1", "c", ""), mode: modeCluster, wantErr: true},
		{name: "leading hyphen rejected", id: id("f", "s", "-c", ""), mode: modeCluster, wantErr: true},
		{name: "too long rejected", id: id("f", strings.Repeat("a", 64), "c", ""), mode: modeCluster, wantErr: true},
		{name: "63 chars ok", id: id("f", strings.Repeat("a", 63), "c", ""), mode: modeCluster},
		{name: "bad optional cluster on node agent", id: id("f", "s", "C_1", "n"), mode: modeNode, wantErr: true},
		{name: "unspecified mode", id: id("f", "s", "c", ""), mode: agentv1.AgentMode_AGENT_MODE_UNSPECIFIED, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateIdentity(tt.id, tt.mode)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !errors.Is(err, ErrInvalidIdentity) {
				t.Fatalf("err = %v, want ErrInvalidIdentity", err)
			}
		})
	}
}

func validHello() *agentv1.Frame {
	return &agentv1.Frame{
		Seq:    1,
		Origin: &agentv1.Identity{Fleet: "retail", Site: "store-0042", Cluster: "edge-1", Node: "node-a"},
		Body: &agentv1.Frame_Hello{Hello: &agentv1.Hello{
			Mode:             modeNode,
			AgentVersion:     "v0.0.1",
			ProtocolVersions: Supported(),
			Capabilities:     []string{"mcp"},
		}},
	}
}

func TestValidateFrame(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		frame   func() *agentv1.Frame
		wantErr bool
	}{
		{name: "valid hello", frame: validHello},
		{name: "valid heartbeat", frame: func() *agentv1.Frame {
			return &agentv1.Frame{
				Seq:    7,
				Origin: &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c"},
				Body:   &agentv1.Frame_Heartbeat{Heartbeat: &agentv1.Heartbeat{Generation: 3, Uptime: durationpb.New(0)}},
			}
		}},
		{name: "nil", frame: func() *agentv1.Frame { return nil }, wantErr: true},
		{name: "seq zero", frame: func() *agentv1.Frame { f := validHello(); f.Seq = 0; return f }, wantErr: true},
		{name: "no origin", frame: func() *agentv1.Frame { f := validHello(); f.Origin = nil; return f }, wantErr: true},
		{name: "no body", frame: func() *agentv1.Frame { f := validHello(); f.Body = nil; return f }, wantErr: true},
		{name: "hello without protocols", frame: func() *agentv1.Frame {
			f := validHello()
			f.GetHello().ProtocolVersions = nil
			return f
		}, wantErr: true},
		{name: "hello with bad identity", frame: func() *agentv1.Frame {
			f := validHello()
			f.Origin.Node = ""
			return f
		}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateFrame(tt.frame())
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !errors.Is(err, ErrInvalidFrame) {
				t.Fatalf("err = %v, want ErrInvalidFrame", err)
			}
		})
	}
}

// TestFrameRoundTrip guards the wire format: a frame survives marshal/unmarshal
// unchanged, including a JSON resource body and MCP bytes.
func TestFrameRoundTrip(t *testing.T) {
	t.Parallel()
	frames := []*agentv1.Frame{
		validHello(),
		{
			Seq:    2,
			Origin: &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c"},
			Body: &agentv1.Frame_Delta{Delta: &agentv1.StateDelta{
				BaseGeneration: 4, Generation: 5,
				Changes: []*agentv1.Change{{
					Op: agentv1.Change_OP_UPSERT,
					Resource: &agentv1.Resource{
						Key:             &agentv1.ResourceKey{Layer: agentv1.Layer_LAYER_WORKLOADS, Kind: "Pod", ApiVersion: "v1", Namespace: "retail", Name: "web-0"},
						ResourceVersion: "123",
						Json:            []byte(`{"status":{"phase":"Running"}}`),
					},
				}},
			}},
		},
		{
			Seq:    3,
			Origin: &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c"},
			Body:   &agentv1.Frame_Mcp{Mcp: &agentv1.McpMessage{StreamId: "1", Jsonrpc: []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)}},
		},
	}
	for _, f := range frames {
		b, err := proto.Marshal(f)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		got := &agentv1.Frame{}
		if err := proto.Unmarshal(b, got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !proto.Equal(f, got) {
			t.Fatalf("round trip changed frame:\n got %v\nwant %v", got, f)
		}
		if err := ValidateFrame(got); err != nil {
			t.Fatalf("round-tripped frame invalid: %v", err)
		}
	}
}
