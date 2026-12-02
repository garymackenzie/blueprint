package elect

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

var leases = schema.GroupVersionResource{Group: "coordination.k8s.io", Version: "v1", Resource: "leases"}

// microTime is the Lease's MicroTime format.
const microTime = "2006-01-02T15:04:05.000000Z07:00"

// DynamicLeases is a LeaseClient for one Lease, on the dynamic client.
type DynamicLeases struct {
	Client    dynamic.Interface
	Namespace string
	Name      string
}

func (d DynamicLeases) res() dynamic.ResourceInterface {
	return d.Client.Resource(leases).Namespace(d.Namespace)
}

// Get implements LeaseClient.
func (d DynamicLeases) Get(ctx context.Context) (Lease, error) {
	u, err := d.res().Get(ctx, d.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return Lease{}, ErrNotFound
	}
	if err != nil {
		return Lease{}, fmt.Errorf("reading lease %s/%s: %w", d.Namespace, d.Name, err)
	}
	return fromUnstructured(u), nil
}

// Create implements LeaseClient.
func (d DynamicLeases) Create(ctx context.Context, l Lease) (Lease, error) {
	u, err := d.res().Create(ctx, d.toUnstructured(l), metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return Lease{}, ErrConflict
	}
	if err != nil {
		return Lease{}, fmt.Errorf("creating lease %s/%s: %w", d.Namespace, d.Name, err)
	}
	return fromUnstructured(u), nil
}

// Update implements LeaseClient.
func (d DynamicLeases) Update(ctx context.Context, l Lease) (Lease, error) {
	u, err := d.res().Update(ctx, d.toUnstructured(l), metav1.UpdateOptions{})
	if apierrors.IsConflict(err) {
		return Lease{}, ErrConflict
	}
	if err != nil {
		return Lease{}, fmt.Errorf("updating lease %s/%s: %w", d.Namespace, d.Name, err)
	}
	return fromUnstructured(u), nil
}

func (d DynamicLeases) toUnstructured(l Lease) *unstructured.Unstructured {
	spec := map[string]any{
		"holderIdentity":       l.Holder,
		"leaseDurationSeconds": int64(l.Duration / time.Second),
		"leaseTransitions":     int64(l.Transitions),
	}
	if !l.AcquireTime.IsZero() {
		spec["acquireTime"] = l.AcquireTime.UTC().Format(microTime)
	}
	if !l.RenewTime.IsZero() {
		spec["renewTime"] = l.RenewTime.UTC().Format(microTime)
	}
	meta := map[string]any{"name": d.Name, "namespace": d.Namespace}
	if l.ResourceVersion != "" {
		meta["resourceVersion"] = l.ResourceVersion
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "coordination.k8s.io/v1", "kind": "Lease", "metadata": meta, "spec": spec,
	}}
}

func fromUnstructured(u *unstructured.Unstructured) Lease {
	holder, _, _ := unstructured.NestedString(u.Object, "spec", "holderIdentity")
	secs, _, _ := unstructured.NestedInt64(u.Object, "spec", "leaseDurationSeconds")
	trans, _, _ := unstructured.NestedInt64(u.Object, "spec", "leaseTransitions")
	at := func(field string) time.Time {
		s, _, _ := unstructured.NestedString(u.Object, "spec", field)
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return time.Time{}
		}
		return t
	}
	return Lease{
		Holder: holder, Duration: time.Duration(secs) * time.Second, Transitions: int32(trans), //nolint:gosec // a small count
		AcquireTime: at("acquireTime"), RenewTime: at("renewTime"), ResourceVersion: u.GetResourceVersion(),
	}
}
