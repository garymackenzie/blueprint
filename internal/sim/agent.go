package sim

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"sort"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
	"github.com/garymackenzie/blueprint/internal/version"
)

// Agent is one simulated agent and its observed state.
type Agent struct {
	// mu guards the state: the runner changes it while tunnels read it.
	mu       sync.Mutex
	identity *agentv1.Identity
	mode     agentv1.AgentMode
	// siteLabels are the labels of the agent's site (for the hub's inventory).
	siteLabels map[string]string
	resources  map[string]*agentv1.Resource // keyed by keyString
	gen        uint64
	seq        uint64
	rng        *rand.Rand
	// incarnation and snapshots make snapshot IDs unique per attempt, also
	// across simulator restarts (the protocol requires it).
	incarnation uint64
	snapshots   uint64
}

// Identity returns the agent's identity.
func (a *Agent) Identity() *agentv1.Identity { return a.identity }

// Mode returns whether this is a node or cluster agent.
func (a *Agent) Mode() agentv1.AgentMode { return a.mode }

// Generation is the current state generation.
func (a *Agent) Generation() uint64 { a.mu.Lock(); defer a.mu.Unlock(); return a.gen }

// Len is the number of resources the agent currently observes.
func (a *Agent) Len() int { a.mu.Lock(); defer a.mu.Unlock(); return len(a.resources) }

func keyString(k *agentv1.ResourceKey) string {
	return fmt.Sprintf("%d/%s/%s/%s/%s", k.GetLayer(), k.GetApiVersion(), k.GetKind(), k.GetNamespace(), k.GetName())
}

func newAgent(s *Site, mode agentv1.AgentMode, node string, seed uint64) *Agent {
	a := &Agent{
		identity:    &agentv1.Identity{Fleet: s.Fleet, Site: s.Name, Cluster: s.Cluster, Node: node},
		mode:        mode,
		siteLabels:  s.Labels(),
		resources:   map[string]*agentv1.Resource{},
		rng:         rand.New(rand.NewPCG(seed, 0x6270)), //nolint:gosec // deterministic test data
		incarnation: uint64(time.Now().UnixNano()),
	}
	if mode == agentv1.AgentMode_AGENT_MODE_NODE {
		a.seedNode(s)
	} else {
		a.seedCluster(s)
	}
	a.gen = 1
	return a
}

func (a *Agent) put(layer agentv1.Layer, apiVersion, kind, ns, name string, body any) {
	b, err := json.Marshal(body)
	if err != nil {
		// Bodies are built from plain maps and strings in this package; a failure is a programmer error.
		b = []byte(`{"error":"unmarshalable"}`)
	}
	k := &agentv1.ResourceKey{Layer: layer, ApiVersion: apiVersion, Kind: kind, Namespace: ns, Name: name}
	sum := sha256.Sum256(b)
	a.resources[keyString(k)] = &agentv1.Resource{Key: k, ResourceVersion: fmt.Sprintf("%x", sum[:6]), Json: b}
}

func (a *Agent) seedNode(s *Site) {
	p := s.Profile
	a.put(agentv1.Layer_LAYER_OS, "", "OSRelease", "", "os", map[string]string{"id": p.OS, "version": p.OSVersion, "kernel": p.Kernel})
	a.put(agentv1.Layer_LAYER_OS, "", "PackageSet", "", "installed", map[string]any{"packages": map[string]string{
		"kernel-default": p.Kernel, "systemd": "256.8", "openssh": "9.6p1", "containerd": "1.7.27", "chrony": "4.6.1",
		"transactional-update": "5.0.3", "snapper": "0.12.1", "zypper": "1.14.94",
	}})
	a.put(agentv1.Layer_LAYER_OS, "", "Sysctl", "", "kernel", map[string]string{
		"net.ipv4.ip_forward": "1", "vm.swappiness": "10", "fs.inotify.max_user_watches": "524288",
	})
	for _, u := range []string{"sshd", "chronyd", p.K8s + "-agent"} {
		a.put(agentv1.Layer_LAYER_OS, "", "SystemdUnit", "", u+".service", map[string]string{"active": "active", "enabled": "enabled"})
	}
	a.put(agentv1.Layer_LAYER_KUBERNETES, "", "KubernetesInstall", "", p.K8s, map[string]string{"distribution": p.K8s, "version": p.K8sVersion})
	if p.Hardware.BMC == "" {
		return
	}
	for _, c := range p.Hardware.Firmware {
		a.put(agentv1.Layer_LAYER_FIRMWARE, "", "FirmwareComponent", "", c.ID, map[string]any{
			"@odata.id": "/redfish/v1/UpdateService/FirmwareInventory/" + c.ID,
			"Id":        c.ID, "Name": c.Name, "Version": c.Version, "Manufacturer": p.Hardware.Vendor,
			"Updatable": true, "Status": map[string]string{"State": "Enabled", "Health": "OK"},
		})
	}
	a.put(agentv1.Layer_LAYER_FIRMWARE, "", "BIOSAttributes", "", "bios", map[string]string{
		"SecureBoot": "Enabled", "VirtualizationTechnology": "Enabled", "WorkloadProfile": "GeneralPowerEfficientCompute",
	})
}

func (a *Agent) seedCluster(s *Site) {
	p := s.Profile
	for _, n := range s.NodeNames {
		a.put(agentv1.Layer_LAYER_KUBERNETES, "v1", "Node", "", n, map[string]any{
			"status": map[string]any{
				"nodeInfo":   map[string]string{"kubeletVersion": p.K8sVersion, "osImage": p.OS + " " + p.OSVersion, "kernelVersion": p.Kernel},
				"conditions": []map[string]string{{"type": "Ready", "status": "True"}},
			},
		})
	}
	a.put(agentv1.Layer_LAYER_CNI_CSI, "apps/v1", "DaemonSet", "kube-system", "cilium", map[string]any{"image": "quay.io/cilium/cilium:v1.18.2", "ready": len(s.NodeNames)})
	a.put(agentv1.Layer_LAYER_CNI_CSI, "storage.k8s.io/v1", "StorageClass", "", "longhorn", map[string]any{"provisioner": "driver.longhorn.io", "parameters": map[string]string{"numberOfReplicas": strconv.Itoa(min(3, len(s.NodeNames)))}})
	a.put(agentv1.Layer_LAYER_OPERATORS, "helm.cattle.io/v1", "HelmChart", "kube-system", "longhorn", map[string]string{"chart": "longhorn", "version": "1.12.0"})
	for _, app := range []string{"pos", "inventory", "telemetry"} {
		a.put(agentv1.Layer_LAYER_WORKLOADS, "apps/v1", "Deployment", "retail", app, map[string]any{
			"image": "registry.example.com/retail/" + app + "@sha256:" + fmt.Sprintf("%064x", a.rng.Uint64()), "replicas": 2,
		})
		for i := range 2 {
			a.put(agentv1.Layer_LAYER_WORKLOADS, "v1", "Pod", "retail", fmt.Sprintf("%s-%d", app, i), map[string]any{
				"spec":   map[string]any{"containers": []map[string]string{{"name": app, "image": "registry.example.com/retail/" + app}}},
				"status": map[string]any{"phase": "Running", "restartCount": 0},
			})
		}
	}
}

func (a *Agent) frame(body func(*agentv1.Frame)) *agentv1.Frame {
	a.seq++
	f := &agentv1.Frame{Seq: a.seq, Origin: a.identity}
	body(f)
	return f
}

// Hello is the first frame the agent sends.
func (a *Agent) Hello() *agentv1.Frame {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.frame(func(f *agentv1.Frame) {
		f.Body = &agentv1.Frame_Hello{Hello: &agentv1.Hello{
			Mode: a.mode, AgentVersion: "sim-" + version.Get().Version,
			ProtocolVersions: protocol.Supported(), Capabilities: []string{"sim"},
		}}
	})
}

// sortedKeys returns resource keys in a stable order.
func (a *Agent) sortedKeys() []string {
	keys := make([]string, 0, len(a.resources))
	for k := range a.resources {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// StateHash is the canonical hash of the full observed state (protocol.StateHash),
// as sent in heartbeats and on the last snapshot chunk.
func (a *Agent) StateHash() []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stateHash()
}

// Version returns the generation and state hash together (tunnel.StateSource).
func (a *Agent) Version() (uint64, []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.gen, a.stateHash()
}

// SnapshotChunks returns the full state at one generation in chunks of at
// most chunkSize resources, with its hash.
func (a *Agent) SnapshotChunks(chunkSize int) (uint64, []byte, [][]*agentv1.Resource) {
	a.mu.Lock()
	defer a.mu.Unlock()
	chunkSize = max(chunkSize, 1)
	keys := a.sortedKeys()
	var chunks [][]*agentv1.Resource
	for i := 0; i < len(keys); i += chunkSize {
		var c []*agentv1.Resource
		for _, k := range keys[i:min(len(keys), i+chunkSize)] {
			c = append(c, a.resources[k])
		}
		chunks = append(chunks, c)
	}
	return a.gen, a.stateHash(), chunks
}

func (a *Agent) stateHash() []byte {
	var h protocol.StateHash
	for _, r := range a.resources {
		h.Add(r.GetKey(), r.GetResourceVersion())
	}
	return h.Bytes()
}

// Snapshot returns the full state as StateSnapshot frames of at most chunkSize resources.
func (a *Agent) Snapshot(chunkSize int) []*agentv1.Frame {
	a.mu.Lock()
	defer a.mu.Unlock()
	if chunkSize < 1 {
		chunkSize = 1
	}
	keys := a.sortedKeys()
	n := (len(keys) + chunkSize - 1) / chunkSize
	a.snapshots++
	id := fmt.Sprintf("%x-%d-g%d", a.incarnation, a.snapshots, a.gen)
	frames := make([]*agentv1.Frame, 0, n)
	for i := range n {
		end := min(len(keys), (i+1)*chunkSize)
		snap := &agentv1.StateSnapshot{SnapshotId: id, Generation: a.gen, ChunkIndex: uint32(i), ChunkCount: uint32(n)} //nolint:gosec // chunk counts are tiny
		for _, k := range keys[i*chunkSize : end] {
			snap.Resources = append(snap.Resources, a.resources[k])
		}
		if i == n-1 {
			snap.StateHash = a.stateHash()
		}
		frames = append(frames, a.frame(func(f *agentv1.Frame) { f.Body = &agentv1.Frame_Snapshot{Snapshot: snap} }))
	}
	return frames
}

// Heartbeat reports liveness and the current state hash.
func (a *Agent) Heartbeat(uptime time.Duration) *agentv1.Frame {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.frame(func(f *agentv1.Frame) {
		f.Body = &agentv1.Frame_Heartbeat{Heartbeat: &agentv1.Heartbeat{
			StateHash: a.stateHash(), Generation: a.gen, Uptime: durationpb.New(uptime),
		}}
	})
}

// Tick simulates normal churn: a pod restarts or a node condition flaps.
// It returns a StateDelta frame, or nil if this agent has nothing to change.
func (a *Agent) Tick() *agentv1.Frame {
	a.mu.Lock()
	defer a.mu.Unlock()
	var pods []string
	for k, r := range a.resources {
		if r.GetKey().GetKind() == "Pod" {
			pods = append(pods, k)
		}
	}
	if len(pods) == 0 {
		return nil
	}
	sort.Strings(pods)
	r := a.resources[pods[a.rng.IntN(len(pods))]]
	body := map[string]any{}
	if err := json.Unmarshal(r.GetJson(), &body); err != nil || body == nil {
		return nil // not a JSON object (can't happen for generated pods); skip rather than corrupt it
	}
	status, _ := body["status"].(map[string]any)
	if status == nil {
		status = map[string]any{}
		body["status"] = status
	}
	restarts, _ := status["restartCount"].(float64)
	status["restartCount"] = restarts + 1
	k := r.GetKey()
	a.put(k.GetLayer(), k.GetApiVersion(), k.GetKind(), k.GetNamespace(), k.GetName(), body)
	return a.delta(agentv1.Change_OP_UPSERT, a.resources[keyString(k)])
}

// Drift applies an arbitrary change to one resource (for drift scenarios, #37)
// and returns the resulting StateDelta frame. mutate receives the decoded JSON body.
func (a *Agent) Drift(layer agentv1.Layer, kind, namespace, name string, mutate func(map[string]any)) (*agentv1.Frame, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, r := range a.resources {
		k := r.GetKey()
		if k.GetLayer() != layer || k.GetKind() != kind || k.GetNamespace() != namespace || k.GetName() != name {
			continue
		}
		var body map[string]any
		if err := json.Unmarshal(r.GetJson(), &body); err != nil {
			return nil, fmt.Errorf("decoding %s: %w", name, err)
		}
		mutate(body)
		a.put(k.GetLayer(), k.GetApiVersion(), k.GetKind(), k.GetNamespace(), k.GetName(), body)
		return a.delta(agentv1.Change_OP_UPSERT, a.resources[keyString(k)]), nil
	}
	return nil, fmt.Errorf("resource %v/%s %s/%s not found", layer, kind, namespace, name)
}

func (a *Agent) delta(op agentv1.Change_Op, r *agentv1.Resource) *agentv1.Frame {
	base := a.gen
	a.gen++
	return a.frame(func(f *agentv1.Frame) {
		f.Body = &agentv1.Frame_Delta{Delta: &agentv1.StateDelta{
			BaseGeneration: base, Generation: a.gen,
			Changes: []*agentv1.Change{{Op: op, Resource: r}},
		}}
	})
}

// SiteLabels are the labels of the agent's site.
func (a *Agent) SiteLabels() map[string]string { return a.siteLabels }
