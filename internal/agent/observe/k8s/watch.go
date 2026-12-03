// Package k8s watches a Kubernetes cluster with client-go informers and
// feeds what it sees, reported and redacted by observe.Kind, into a Sink
// (observe.State). It only reads: list and watch, never write.
//
// To keep the agent small (CLAUDE.md invariant 9), each informer's cache
// holds the reported form of an object (a few hundred bytes of redacted
// JSON) instead of the full Kubernetes object; the sink shares the same
// value, so it is held once. Metadata-only kinds use metadata watches.
package k8s

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/tools/cache"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
)

// Sink receives reported objects (observe.State).
type Sink interface {
	Upsert(r *agentv1.Resource) bool
	Delete(key *agentv1.ResourceKey) bool
}

// Discovery tells which resources an API group/version serves. It returns a
// NotFound API error when the group/version is not installed.
type Discovery interface {
	ServerResourcesForGroupVersion(ctx context.Context, groupVersion string) (*metav1.APIResourceList, error)
}

// DefaultRediscover is how often APIs are looked for again: absent ones
// (Longhorn or OLM installed after the agent started) and removed ones.
const DefaultRediscover = 5 * time.Minute

// DefaultRetryAfterError is how soon discovery is retried after it failed
// (the API server restarting, say), rather than waiting for Rediscover.
const DefaultRetryAfterError = 10 * time.Second

// Watcher runs one informer per watched kind whose API the cluster serves.
type Watcher struct {
	Dynamic   dynamic.Interface
	Metadata  metadata.Interface
	Discovery Discovery
	Kinds     []observe.Kind
	// Excluded are the kinds the site's watch exclude list leaves out,
	// reported as such in the watch coverage (ADR-0026).
	Excluded []observe.Kind
	Sink     Sink
	Log      *slog.Logger
	// Rediscover is how often APIs are looked for again (DefaultRediscover
	// if zero); RetryAfterError how soon after a discovery error
	// (DefaultRetryAfterError if zero).
	Rediscover, RetryAfterError time.Duration

	mu      sync.Mutex
	running map[schema.GroupVersionResource]*kindWatch
	// discovered: a discovery pass has completed without errors.
	discovered bool
	// coverage is each kind's last known watch state, by group/kind.
	coverage map[string]string
}

// kindWatch is one running informer.
type kindWatch struct {
	kind observe.Kind
	inf  cache.SharedIndexInformer
	stop context.CancelFunc
	done chan struct{}
}

// Run watches until ctx is cancelled. It returns nil on cancellation.
func (w *Watcher) Run(ctx context.Context) error {
	if w.Sink == nil || w.Dynamic == nil || w.Metadata == nil || w.Discovery == nil {
		return errors.New("k8s watcher: Dynamic, Metadata, Discovery and Sink are required")
	}
	every, retry := w.Rediscover, w.RetryAfterError
	if every <= 0 {
		every = DefaultRediscover
	}
	if retry <= 0 {
		retry = DefaultRetryAfterError
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		wait := every
		if !w.reconcile(ctx, &wg) {
			wait = retry
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
}

// Running reports how many kinds are being watched.
func (w *Watcher) Running() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.running)
}

// Synced reports whether discovery has completed and every running informer
// has listed its kind: the state is complete enough for a first snapshot.
func (w *Watcher) Synced() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.discovered {
		return false
	}
	for _, r := range w.running {
		if !r.inf.HasSynced() {
			return false
		}
	}
	return true
}

func (w *Watcher) log() *slog.Logger {
	if w.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return w.Log
}

// reconcile starts an informer for each kind whose API is served and stops
// those whose API is gone. It returns false if any discovery failed.
func (w *Watcher) reconcile(ctx context.Context, wg *sync.WaitGroup) bool {
	type result struct {
		res map[string]bool
		ok  bool
	}
	discovered := map[string]result{} // per group/version, this pass
	allOK := true
	for _, k := range w.Kinds {
		gvr := schema.GroupVersionResource{Group: k.Group, Version: k.Version, Resource: k.Resource}
		d, seen := discovered[k.APIVersion()]
		if !seen {
			d.res, d.ok = w.discover(ctx, k.APIVersion())
			discovered[k.APIVersion()] = d
			allOK = allOK && d.ok
		}
		w.mu.Lock()
		running := w.running[gvr]
		w.mu.Unlock()
		switch {
		case !d.ok: // unknown: leave as is until discovery works
		case running != nil && !d.res[k.Resource]:
			w.stop(ctx, gvr, running)
		case running == nil && d.res[k.Resource]:
			w.start(ctx, wg, k, gvr)
		}
		w.cover(k, d.ok, d.res[k.Resource], gvr)
	}
	w.reportCoverage(ctx)
	if allOK {
		w.mu.Lock()
		w.discovered = true
		w.mu.Unlock()
	}
	return allOK
}

// cover records k's watch state after a discovery pass: what discovery
// found if it worked (served and watched, served but the watch couldn't
// start, or not served), else the last state known.
func (w *Watcher) cover(k observe.Kind, discovered, served bool, gvr schema.GroupVersionResource) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.coverage == nil {
		w.coverage = map[string]string{}
	}
	key := k.Group + "/" + k.Kind
	_, watching := w.running[gvr]
	switch {
	case discovered && watching:
		w.coverage[key] = observe.CoverageWatched
	case discovered && served:
		w.coverage[key] = observe.CoverageUnavailable
	case discovered:
		w.coverage[key] = observe.CoverageAbsent
	case w.coverage[key] == "":
		w.coverage[key] = observe.CoverageUnavailable
	}
}

// reportCoverage reports the ClusterAgentStatus summary: every watched
// kind's state, and the excluded kinds.
func (w *Watcher) reportCoverage(ctx context.Context) {
	w.mu.Lock()
	kinds := make([]observe.KindCoverage, 0, len(w.Kinds)+len(w.Excluded))
	for _, k := range w.Kinds {
		kinds = append(kinds, k.Coverage(w.coverage[k.Group+"/"+k.Kind]))
	}
	w.mu.Unlock()
	for _, k := range w.Excluded {
		kinds = append(kinds, k.Coverage(observe.CoverageExcluded))
	}
	r, err := observe.StatusResource(kinds)
	if err != nil {
		w.log().WarnContext(ctx, "reporting the watch coverage", "err", err)
		return
	}
	w.Sink.Upsert(r)
}

func (w *Watcher) start(ctx context.Context, wg *sync.WaitGroup, k observe.Kind, gvr schema.GroupVersionResource) {
	inf, err := w.informer(k, gvr)
	if err != nil {
		w.log().WarnContext(ctx, "not watching kind", "kind", k.Kind, "apiVersion", k.APIVersion(), "err", err)
		return
	}
	ictx, stop := context.WithCancel(ctx)
	r := &kindWatch{kind: k, inf: inf, stop: stop, done: make(chan struct{})}
	w.mu.Lock()
	if w.running == nil {
		w.running = map[schema.GroupVersionResource]*kindWatch{}
	}
	w.running[gvr] = r
	w.mu.Unlock()
	w.log().InfoContext(ctx, "watching kind", "kind", k.Kind, "apiVersion", k.APIVersion(), "metadataOnly", k.MetadataOnly())
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(r.done)
		inf.RunWithContext(ictx) // returns once its handlers have stopped
	}()
}

// stop ends the watch of a kind whose API was removed and withdraws what it
// reported: with the API gone, so are its objects.
func (w *Watcher) stop(ctx context.Context, gvr schema.GroupVersionResource, r *kindWatch) {
	r.stop()
	<-r.done // no handler runs after this, so nothing is re-added
	for _, obj := range r.inf.GetStore().List() {
		if e, ok := obj.(*entry); ok {
			w.Sink.Delete(r.kind.Key(e.Namespace, e.Name))
		}
	}
	w.mu.Lock()
	delete(w.running, gvr)
	w.mu.Unlock()
	w.log().InfoContext(ctx, "API removed; stopped watching kind", "kind", r.kind.Kind, "apiVersion", r.kind.APIVersion())
}

// discover returns the resources a group/version serves, and false if
// discovery failed (an API that isn't installed is not a failure: it serves
// nothing).
func (w *Watcher) discover(ctx context.Context, gv string) (map[string]bool, bool) {
	list, err := w.Discovery.ServerResourcesForGroupVersion(ctx, gv)
	if apierrors.IsNotFound(err) {
		return nil, true
	}
	if err != nil {
		if ctx.Err() == nil {
			w.log().WarnContext(ctx, "discovering API; retrying soon", "apiVersion", gv, "err", err)
		}
		return nil, false
	}
	out := make(map[string]bool, len(list.APIResources))
	for _, r := range list.APIResources {
		out[r.Name] = true
	}
	return out, true
}

// informer builds the informer for one kind directly from the dynamic or
// metadata client. (client-go's dynamicinformer and metadatainformer helpers
// would link every typed Kubernetes API into the agent: ~18 MB.)
func (w *Watcher) informer(k observe.Kind, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	var (
		lw      cache.ListerWatcher
		example runtime.Object
	)
	if k.MetadataOnly() {
		c := w.Metadata.Resource(gvr)
		lw = cache.ToListWatcherWithWatchListSemantics(&cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
				return c.List(ctx, o)
			},
			WatchFuncWithContext: func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
				return c.Watch(ctx, o)
			},
		}, w.Metadata)
		example = &metav1.PartialObjectMetadata{}
	} else {
		c := w.Dynamic.Resource(gvr)
		lw = cache.ToListWatcherWithWatchListSemantics(&cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
				return c.List(ctx, o)
			},
			WatchFuncWithContext: func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
				return c.Watch(ctx, o)
			},
		}, w.Dynamic)
		example = &unstructured.Unstructured{}
	}
	inf := cache.NewSharedIndexInformerWithOptions(lw, example, cache.SharedIndexInformerOptions{ObjectDescription: gvr.String()})
	if err := inf.SetTransform(transform(k, w.log())); err != nil {
		return nil, fmt.Errorf("setting transform: %w", err)
	}
	log := w.log()
	if err := inf.SetWatchErrorHandlerWithContext(func(ctx context.Context, _ *cache.Reflector, err error) {
		// The reflector retries with backoff; RBAC or a removed API shows here.
		log.WarnContext(ctx, "watch failed", "kind", k.Kind, "apiVersion", k.APIVersion(), "err", err)
	}); err != nil {
		return nil, fmt.Errorf("setting watch error handler: %w", err)
	}
	if _, err := inf.AddEventHandlerWithOptions(handler{kind: k, sink: w.Sink}, cache.HandlerOptions{}); err != nil {
		return nil, fmt.Errorf("adding handler: %w", err)
	}
	return inf, nil
}

// entry is what an informer caches for an object: its identity and its
// reported form (nil if it cannot be reported).
type entry struct {
	metav1.ObjectMeta // Name, Namespace and ResourceVersion only
	res               *agentv1.Resource
}

func (e *entry) GetObjectKind() schema.ObjectKind { return schema.EmptyObjectKind }

func (e *entry) DeepCopyObject() runtime.Object {
	c := *e // ObjectMeta holds only strings here; res is never mutated
	return &c
}

// transform replaces a listed or watched object with its entry.
func transform(k observe.Kind, log *slog.Logger) cache.TransformFunc {
	return func(obj any) (any, error) {
		var content map[string]any
		switch o := obj.(type) {
		case *entry:
			return o, nil // already transformed
		case *unstructured.Unstructured:
			content = o.Object
		case *metav1.PartialObjectMetadata:
			m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
			if err != nil {
				return nil, fmt.Errorf("converting %s metadata: %w", k.Kind, err)
			}
			content = m
		default:
			return obj, nil
		}
		u := unstructured.Unstructured{Object: content}
		e := &entry{ObjectMeta: metav1.ObjectMeta{Name: u.GetName(), Namespace: u.GetNamespace(), ResourceVersion: u.GetResourceVersion()}}
		res, err := k.Report(content)
		if err != nil {
			log.Warn("not reporting object", "kind", k.Kind, "namespace", e.Namespace, "name", e.Name, "err", err)
		}
		e.res = res
		return e, nil
	}
}

// handler passes informer events to the sink.
type handler struct {
	kind observe.Kind
	sink Sink
}

func (h handler) OnAdd(obj any, _ bool) { h.upsert(obj) }

func (h handler) OnUpdate(_, obj any) { h.upsert(obj) }

func (h handler) upsert(obj any) {
	e, ok := obj.(*entry)
	switch {
	case !ok:
	case e.res != nil:
		h.sink.Upsert(e.res)
	default: // no longer reportable: withdraw the earlier version, don't leave it stale
		h.sink.Delete(h.kind.Key(e.Namespace, e.Name))
	}
}

func (h handler) OnDelete(obj any) {
	if t, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		if e, ok := t.Obj.(*entry); ok {
			obj = e
		} else if ns, name, err := cache.SplitMetaNamespaceKey(t.Key); err == nil {
			h.sink.Delete(h.kind.Key(ns, name))
			return
		}
	}
	if e, ok := obj.(*entry); ok {
		h.sink.Delete(h.kind.Key(e.Namespace, e.Name))
	}
}
