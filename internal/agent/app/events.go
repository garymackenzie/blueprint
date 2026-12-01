package app

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// eventsGVR is core/v1 events, which every cluster serves (events.k8s.io
// mirrors them).
var eventsGVR = schema.GroupVersionResource{Version: "v1", Resource: "events"}

// eventPage is how many events are fetched per request: small pages keep
// the agent's memory flat however many events a cluster has.
const eventPage = 250

// clusterEvents lists events with the agent's read-only dynamic client
// (tools.EventLister).
type clusterEvents struct {
	dyn dynamic.Interface
}

// ListEvents implements tools.EventLister.
func (c clusterEvents) ListEvents(ctx context.Context, namespace, fieldSelector string, maxEvents int, visit func(map[string]any)) (bool, error) {
	seen, cont := 0, ""
	for {
		list, err := c.dyn.Resource(eventsGVR).Namespace(namespace).List(ctx, metav1.ListOptions{
			FieldSelector: fieldSelector, Limit: eventPage, Continue: cont,
		})
		if err != nil {
			return false, fmt.Errorf("listing events: %w", err)
		}
		for _, it := range list.Items {
			if seen == maxEvents {
				return false, nil
			}
			visit(it.Object)
			seen++
		}
		if cont = list.GetContinue(); cont == "" {
			return true, nil
		}
	}
}
