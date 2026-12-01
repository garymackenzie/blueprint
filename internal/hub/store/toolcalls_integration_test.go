//go:build integration

package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestToolCalls(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := &ToolCalls{Pool: migratedRegistrations(t).Pool}
	now := time.Now().UTC().Truncate(time.Millisecond)
	calls := []ToolCall{
		{
			At: now, Fleet: "retail", Site: "lyon", Cluster: "edge", Tool: "get_logs", Arguments: json.RawMessage(`{"pod":"web-1"}`),
			Caller: "ana", TokenID: "", Outcome: "ok", Duration: 120 * time.Millisecond, ResultBytes: 2048,
		},
		{At: now, Fleet: "retail", Site: "paris", Node: "pi-1", Tool: "get_node_inventory", Caller: "ana", Outcome: "offline", Duration: time.Millisecond},
		{At: now, Fleet: "lab", Site: "bench", Cluster: "k3s", Tool: "get_events", Caller: "bo", Outcome: "error", Error: "stream closed", Duration: time.Second},
	}
	for _, c := range calls {
		if err := s.Record(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	all, err := s.List(ctx, ToolCallQuery{})
	if err != nil || len(all) < 3 {
		t.Fatalf("List: %d %v", len(all), err)
	}
	newest := all[0]
	if newest.Tool != "get_events" || newest.Error != "stream closed" || newest.Duration != time.Second || newest.Cluster != "k3s" {
		t.Fatalf("newest = %+v", newest)
	}
	retail, err := s.List(ctx, ToolCallQuery{Fleets: []string{"retail"}})
	if err != nil || len(retail) != 2 || retail[1].ResultBytes != 2048 || string(retail[1].Arguments) != `{"pod": "web-1"}` {
		t.Fatalf("retail = %+v %v", retail, err)
	}
	if retail[0].Node != "pi-1" || string(retail[0].Arguments) != `{}` {
		t.Fatalf("empty arguments = %q", retail[0].Arguments)
	}
	lyon, err := s.List(ctx, ToolCallQuery{Fleet: "retail", Site: "lyon"})
	if err != nil || len(lyon) != 1 || lyon[0].Site != "lyon" {
		t.Fatalf("lyon = %+v %v", lyon, err)
	}
	page, err := s.List(ctx, ToolCallQuery{Fleets: []string{"retail"}, BeforeID: retail[0].ID, Limit: 1})
	if err != nil || len(page) != 1 || page[0].ID != retail[1].ID {
		t.Fatalf("page = %+v %v", page, err)
	}
	if err = s.Record(ctx, ToolCall{At: now, Fleet: "x", Site: "y", Tool: "t", Caller: "c", Outcome: "maybe"}); err == nil {
		t.Fatal("an unknown outcome was stored")
	}
}
