package k8s

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	metafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/tools/cache"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
)

// recorder is a Sink that keeps the latest reported version per key.
type recorder struct {
	mu   sync.Mutex
	objs map[string]*agentv1.Resource
}

func name(k *agentv1.ResourceKey) string {
	return k.GetKind() + "/" + k.GetNamespace() + "/" + k.GetName()
}

func (r *recorder) Upsert(res *agentv1.Resource) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.objs == nil {
		r.objs = map[string]*agentv1.Resource{}
	}
	r.objs[name(res.GetKey())] = res
	return true
}

func (r *recorder) Delete(k *agentv1.ResourceKey) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.objs[name(k)]
	delete(r.objs, name(k))
	return ok
}

func (r *recorder) get(key string) *agentv1.Resource {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.objs[key]
}

func (r *recorder) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.objs)
}

// discovery is a fake Discovery with a mutable set of served resources.
type discovery struct {
	mu     sync.Mutex
	served map[string][]string
	err    map[string]error
}

func (d *discovery) serve(gv string, resources ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.served[gv] = resources
}

func (d *discovery) ServerResourcesForGroupVersion(_ context.Context, gv string) (*metav1.APIResourceList, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.err[gv]; err != nil {
		return nil, err
	}
	rs, ok := d.served[gv]
	if !ok {
		return nil, apierrors.NewNotFound(schema.GroupResource{}, gv)
	}
	l := &metav1.APIResourceList{GroupVersion: gv}
	for _, r := range rs {
		l.APIResources = append(l.APIResources, metav1.APIResource{Name: r})
	}
	return l, nil
}

func kindNamed(t *testing.T, kind string) observe.Kind {
	t.Helper()
	for _, k := range observe.DefaultKinds() {
		if k.Kind == kind {
			return k
		}
	}
	t.Fatalf("no default kind %s", kind)
	return observe.Kind{}
}

var (
	podGVR    = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	volumeGVR = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "volumes"}
)

func pod(ns, n, image string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": n, "namespace": ns, "resourceVersion": "1"},
		"spec":     map[string]any{"containers": []any{map[string]any{"name": "c", "image": image}}},
	}}
}

func volume(n string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "longhorn.io/v1beta2", "kind": "Volume",
		"metadata": map[string]any{"name": n, "namespace": "longhorn-system"},
		"spec":     map[string]any{"numberOfReplicas": int64(3)},
	}}
}

func namespace(n string) *metav1.PartialObjectMetadata {
	return &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: n, Labels: map[string]string{"team": "a"}, Annotations: map[string]string{"x": "y"}},
	}
}

func newClients(t *testing.T) (*dynfake.FakeDynamicClient, *metafake.FakeMetadataClient) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := metav1.AddMetaToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{podGVR: "PodList", volumeGVR: "VolumeList"},
		pod("default", "web", "nginx:1"))
	md := metafake.NewSimpleMetadataClient(scheme, namespace("default"))
	return dyn, md
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func start(t *testing.T, w *Watcher) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
}

func TestWatcherReportsAddsUpdatesAndDeletes(t *testing.T) {
	t.Parallel()
	dyn, md := newClients(t)
	disc := &discovery{served: map[string][]string{"v1": {"pods", "namespaces"}}}
	sink := &recorder{}
	w := &Watcher{
		Dynamic: dyn, Metadata: md, Discovery: disc, Sink: sink,
		Kinds: []observe.Kind{kindNamed(t, "Pod"), kindNamed(t, "Namespace"), kindNamed(t, "Volume")},
	}
	start(t, w)
	eventually(t, "initial list and coverage", func() bool { return sink.len() == 3 && w.Synced() })
	if got := w.Running(); got != 2 {
		t.Errorf("Running() = %d, want 2 (Longhorn is not installed)", got)
	}
	ns := sink.get("Namespace//default")
	if ns == nil || string(ns.GetJson()) != `{"metadata":{"labels":{"team":"a"},"name":"default"}}` {
		t.Errorf("namespace reported as %s; want metadata only, without annotations", ns.GetJson())
	}
	first := sink.get("Pod/default/web").GetResourceVersion()

	ctx := t.Context()
	pods := dyn.Resource(podGVR).Namespace("default")
	if _, err := pods.Update(ctx, pod("default", "web", "nginx:2"), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "update", func() bool { return sink.get("Pod/default/web").GetResourceVersion() != first })

	if _, err := pods.Create(ctx, pod("default", "db", "postgres:16"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "add", func() bool { return sink.get("Pod/default/db") != nil })

	if err := pods.Delete(ctx, "web", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "delete", func() bool { return sink.get("Pod/default/web") == nil })
}

func TestWatcherStartsKindsWhoseAPIAppearsLater(t *testing.T) {
	t.Parallel()
	dyn, md := newClients(t)
	disc := &discovery{served: map[string][]string{"v1": {"pods"}}, err: map[string]error{"apps/v1": errors.New("discovery down")}}
	sink := &recorder{}
	w := &Watcher{
		Dynamic: dyn, Metadata: md, Discovery: disc, Sink: sink, Rediscover: time.Hour, RetryAfterError: 10 * time.Millisecond,
		Kinds: []observe.Kind{kindNamed(t, "Pod"), kindNamed(t, "Volume"), kindNamed(t, "Deployment")},
	}
	start(t, w)
	eventually(t, "pods", func() bool { return sink.get("Pod/default/web") != nil })
	if _, err := dyn.Resource(volumeGVR).Namespace("longhorn-system").Create(t.Context(), volume("pvc-1"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	disc.serve("longhorn.io/v1beta2", "volumes", "replicas")
	eventually(t, "Longhorn volume after install", func() bool { return sink.get("Volume/longhorn-system/pvc-1") != nil })
	if got := w.Running(); got != 2 {
		t.Errorf("Running() = %d, want 2", got)
	}
}

func TestWatcherWithdrawsKindsWhoseAPIIsRemoved(t *testing.T) {
	t.Parallel()
	dyn, md := newClients(t)
	if _, err := dyn.Resource(volumeGVR).Namespace("longhorn-system").Create(t.Context(), volume("pvc-1"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	disc := &discovery{served: map[string][]string{"v1": {"pods"}, "longhorn.io/v1beta2": {"volumes"}}}
	sink := &recorder{}
	w := &Watcher{
		Dynamic: dyn, Metadata: md, Discovery: disc, Sink: sink, Rediscover: 10 * time.Millisecond,
		Kinds: []observe.Kind{kindNamed(t, "Pod"), kindNamed(t, "Volume")},
	}
	start(t, w)
	eventually(t, "volume", func() bool { return sink.get("Volume/longhorn-system/pvc-1") != nil })
	disc.mu.Lock()
	delete(disc.served, "longhorn.io/v1beta2") // Longhorn uninstalled
	disc.mu.Unlock()
	eventually(t, "volume withdrawn", func() bool { return sink.get("Volume/longhorn-system/pvc-1") == nil && w.Running() == 1 })
	if sink.get("Pod/default/web") == nil {
		t.Error("pods withdrawn too")
	}
}

func TestWatcherRetriesFailedDiscoverySoon(t *testing.T) {
	t.Parallel()
	dyn, md := newClients(t)
	disc := &discovery{served: map[string][]string{"v1": {"pods"}}, err: map[string]error{"v1": errors.New("connection refused")}}
	sink := &recorder{}
	w := &Watcher{
		Dynamic: dyn, Metadata: md, Discovery: disc, Sink: sink,
		Rediscover: time.Hour, RetryAfterError: 10 * time.Millisecond,
		Kinds: []observe.Kind{kindNamed(t, "Pod")},
	}
	start(t, w)
	time.Sleep(30 * time.Millisecond)
	if w.Synced() || w.Running() != 0 {
		t.Fatal("synced or watching while discovery fails")
	}
	disc.mu.Lock()
	delete(disc.err, "v1") // the API server is back
	disc.mu.Unlock()
	eventually(t, "pods after discovery recovers", func() bool { return sink.get("Pod/default/web") != nil && w.Synced() })
}

// The watch coverage tells the hub which kinds it can see (ADR-0026):
// watched, excluded, absent (not installed) or unavailable (discovery
// failed), and follows discovery.
func TestWatcherReportsWatchCoverage(t *testing.T) {
	t.Parallel()
	dyn, md := newClients(t)
	disc := &discovery{served: map[string][]string{"v1": {"pods"}}, err: map[string]error{"apps/v1": errors.New("discovery down")}}
	sink := &recorder{}
	w := &Watcher{
		Dynamic: dyn, Metadata: md, Discovery: disc, Sink: sink, Rediscover: time.Hour, RetryAfterError: 10 * time.Millisecond,
		Kinds:    []observe.Kind{kindNamed(t, "Pod"), kindNamed(t, "Volume"), kindNamed(t, "Deployment")},
		Excluded: []observe.Kind{kindNamed(t, "ConfigMap")},
	}
	coverage := func() string {
		r := sink.get(observe.StatusKind + "//" + observe.StatusName)
		if r == nil {
			return ""
		}
		return string(r.GetJson())
	}
	start(t, w)
	const prefix = `{"kinds":[{"version":"v1","kind":"ConfigMap","state":"excluded"},{"version":"v1","kind":"Pod","state":"watched"},`
	want := prefix + `{"group":"apps","version":"v1","kind":"Deployment","state":"unavailable"},` +
		`{"group":"longhorn.io","version":"v1beta2","kind":"Volume","state":"absent"}],"metadata":{"name":"cluster"}}`
	eventually(t, "coverage while apps/v1 discovery fails", func() bool { return coverage() == want })

	disc.mu.Lock()
	delete(disc.err, "apps/v1") // back, and serving no Deployments
	disc.mu.Unlock()
	want = prefix + `{"group":"apps","version":"v1","kind":"Deployment","state":"absent"},` +
		`{"group":"longhorn.io","version":"v1beta2","kind":"Volume","state":"absent"}],"metadata":{"name":"cluster"}}`
	eventually(t, "coverage once discovery works", func() bool { return coverage() == want })
}

func TestWatcherRequiresClients(t *testing.T) {
	t.Parallel()
	if err := (&Watcher{}).Run(t.Context()); err == nil {
		t.Error("Run with no clients succeeded")
	}
}

func TestTransform(t *testing.T) {
	t.Parallel()
	pk := kindNamed(t, "Pod")
	tr := transform(pk, (&Watcher{}).log())

	got, err := tr(pod("ns", "p", "img"))
	if err != nil {
		t.Fatal(err)
	}
	e, ok := got.(*entry)
	if !ok || e.Name != "p" || e.Namespace != "ns" || e.ResourceVersion != "1" || e.res == nil {
		t.Fatalf("transform(pod) = %#v", got)
	}
	if again, _ := tr(e); again != e {
		t.Error("transform is not idempotent on an entry")
	}
	if c, ok := e.DeepCopyObject().(*entry); !ok || c == e || c.res != e.res || c.Name != "p" {
		t.Errorf("DeepCopyObject = %#v", c)
	}
	if e.GetObjectKind() != schema.EmptyObjectKind {
		t.Error("GetObjectKind not empty")
	}

	nameless, err := tr(&unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{}}})
	if err != nil {
		t.Fatal(err)
	}
	if ne, _ := nameless.(*entry); ne == nil || ne.res != nil {
		t.Errorf("nameless object = %#v; want an entry with nothing reported", nameless)
	}
	other := "not an object"
	if same, _ := tr(other); same != other {
		t.Errorf("unknown type changed to %#v", same)
	}

	nk := kindNamed(t, "Namespace")
	got, err = transform(nk, (&Watcher{}).log())(namespace("kube-system"))
	if err != nil {
		t.Fatal(err)
	}
	if e, _ := got.(*entry); e == nil || e.res.GetKey().GetName() != "kube-system" {
		t.Errorf("transform(namespace) = %#v", got)
	}
}

func TestHandler(t *testing.T) {
	t.Parallel()
	pk := kindNamed(t, "Pod")
	sink := &recorder{}
	h := handler{kind: pk, sink: sink}
	obj, err := transform(pk, (&Watcher{}).log())(pod("ns", "p", "img"))
	if err != nil {
		t.Fatal(err)
	}
	h.OnAdd(obj, true)
	h.OnAdd("junk", false)
	if sink.len() != 1 {
		t.Fatalf("after add: %d objects", sink.len())
	}
	h.OnUpdate(obj, &entry{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"}}) // no longer reportable
	if sink.len() != 0 {
		t.Fatal("an update that can't be reported left the old version")
	}
	h.OnAdd(obj, true)
	h.OnDelete(cache.DeletedFinalStateUnknown{Key: "ns/p", Obj: obj})
	if sink.len() != 0 {
		t.Fatal("tombstone with entry not deleted")
	}
	h.OnAdd(obj, false)
	h.OnDelete(cache.DeletedFinalStateUnknown{Key: "ns/p", Obj: "unknown"})
	if sink.len() != 0 {
		t.Fatal("tombstone with key only not deleted")
	}
	h.OnAdd(obj, false)
	h.OnDelete(obj)
	h.OnDelete("junk")
	if sink.len() != 0 {
		t.Fatal("delete not applied")
	}
}
