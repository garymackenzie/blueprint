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

// DefaultRediscover is how often APIs that were absent are looked for again
// (Longhorn or OLM installed after the agent started).
const DefaultRediscover = 5 * time.Minute

// Watcher runs one informer per watched kind whose API the cluster serves.
type Watcher struct {
	Dynamic   dynamic.Interface
	Metadata  metadata.Interface
	Discovery Discovery
	Kinds     []observe.Kind
	Sink      Sink
	Log       *slog.Logger
	// Rediscover is how often absent APIs are looked for again
	// (DefaultRediscover if zero).
	Rediscover time.Duration

	mu      sync.Mutex
	running map[schema.GroupVersionResource]cache.SharedIndexInformer
}

// Run watches until ctx is cancelled. It returns nil on cancellation.
func (w *Watcher) Run(ctx context.Context) error {
	if w.Sink == nil || w.Dynamic == nil || w.Metadata == nil || w.Discovery == nil {
		return errors.New("k8s watcher: Dynamic, Metadata, Discovery and Sink are required")
	}
	every := w.Rediscover
	if every <= 0 {
		every = DefaultRediscover
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		w.startAvailable(ctx, &wg)
		select {
		case <-ctx.Done():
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

// HasSynced reports whether every running informer has listed its kind.
func (w *Watcher) HasSynced() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, inf := range w.running {
		if !inf.HasSynced() {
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

// startAvailable starts an informer for each kind not yet running whose API
// the cluster serves.
func (w *Watcher) startAvailable(ctx context.Context, wg *sync.WaitGroup) {
	served := map[string]map[string]bool{} // group/version -> resources, per pass
	for _, k := range w.Kinds {
		gvr := schema.GroupVersionResource{Group: k.Group, Version: k.Version, Resource: k.Resource}
		w.mu.Lock()
		_, ok := w.running[gvr]
		w.mu.Unlock()
		if ok {
			continue
		}
		res, seen := served[k.APIVersion()]
		if !seen {
			res = w.discover(ctx, k.APIVersion())
			served[k.APIVersion()] = res
		}
		if !res[k.Resource] {
			continue
		}
		inf, err := w.informer(k, gvr)
		if err != nil {
			w.log().WarnContext(ctx, "not watching kind", "kind", k.Kind, "apiVersion", k.APIVersion(), "err", err)
			continue
		}
		w.mu.Lock()
		if w.running == nil {
			w.running = map[schema.GroupVersionResource]cache.SharedIndexInformer{}
		}
		w.running[gvr] = inf
		w.mu.Unlock()
		w.log().InfoContext(ctx, "watching kind", "kind", k.Kind, "apiVersion", k.APIVersion(), "metadataOnly", k.MetadataOnly())
		wg.Add(1)
		go func() {
			defer wg.Done()
			inf.RunWithContext(ctx)
		}()
	}
}

// discover returns the resources a group/version serves; none if it is not
// installed or discovery fails (it is retried on the next pass).
func (w *Watcher) discover(ctx context.Context, gv string) map[string]bool {
	list, err := w.Discovery.ServerResourcesForGroupVersion(ctx, gv)
	if err != nil {
		if !apierrors.IsNotFound(err) && ctx.Err() == nil {
			w.log().WarnContext(ctx, "discovering API", "apiVersion", gv, "err", err)
		}
		return nil
	}
	out := make(map[string]bool, len(list.APIResources))
	for _, r := range list.APIResources {
		out[r.Name] = true
	}
	return out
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
	if e, ok := obj.(*entry); ok && e.res != nil {
		h.sink.Upsert(e.res)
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
