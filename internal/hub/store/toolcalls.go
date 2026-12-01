package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ToolCall is one audited MCP tool call (ADR-0016).
type ToolCall struct {
	ID                         int64
	At                         time.Time
	Fleet, Site, Cluster, Node string
	Tool                       string
	Arguments                  json.RawMessage
	Caller, TokenID            string
	Outcome, Error             string
	Duration                   time.Duration
	ResultBytes                int
}

// ToolCallQuery selects audit rows, newest first.
type ToolCallQuery struct {
	// Fleets limits rows to these fleets (nil: all).
	Fleets []string
	// Fleet, Site narrow further; empty means any.
	Fleet, Site string
	// BeforeID continues a listing (0: from the newest).
	BeforeID int64
	Limit    int
}

// ToolCalls stores the tool-call audit.
type ToolCalls struct {
	Pool *pgxpool.Pool
}

// Record stores a call.
func (s *ToolCalls) Record(ctx context.Context, c ToolCall) error {
	args := c.Arguments
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	_, err := s.Pool.Exec(ctx, `INSERT INTO tool_calls
		(at, fleet, site, cluster, node, tool, arguments, caller, token_id, outcome, error, duration_ms, result_bytes)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		c.At, c.Fleet, c.Site, c.Cluster, c.Node, c.Tool, args, c.Caller, nullIfEmpty(c.TokenID),
		c.Outcome, c.Error, c.Duration.Milliseconds(), c.ResultBytes)
	if err != nil {
		return fmt.Errorf("recording tool call: %w", err)
	}
	return nil
}

// List returns calls matching q, newest first.
func (s *ToolCalls) List(ctx context.Context, q ToolCallQuery) ([]ToolCall, error) {
	if q.Limit <= 0 || q.Limit > 500 {
		q.Limit = 100
	}
	var fleets any
	if q.Fleets != nil {
		fleets = q.Fleets
	}
	var before any
	if q.BeforeID > 0 {
		before = q.BeforeID
	}
	rows, err := s.Pool.Query(ctx, `
SELECT id, at, fleet, site, cluster, node, tool, arguments, caller, coalesce(token_id, ''), outcome, error, duration_ms, result_bytes
  FROM tool_calls
 WHERE ($1::text[] IS NULL OR fleet = ANY($1))
   AND ($2 = '' OR fleet = $2) AND ($3 = '' OR site = $3)
   AND ($4::bigint IS NULL OR id < $4)
 ORDER BY id DESC
 LIMIT $5`, fleets, q.Fleet, q.Site, before, q.Limit)
	if err != nil {
		return nil, fmt.Errorf("listing tool calls: %w", err)
	}
	defer rows.Close()
	var out []ToolCall
	for rows.Next() {
		var c ToolCall
		var ms int64
		if err = rows.Scan(&c.ID, &c.At, &c.Fleet, &c.Site, &c.Cluster, &c.Node, &c.Tool, &c.Arguments, &c.Caller,
			&c.TokenID, &c.Outcome, &c.Error, &ms, &c.ResultBytes); err != nil {
			return nil, fmt.Errorf("reading tool call: %w", err)
		}
		c.Duration = time.Duration(ms) * time.Millisecond
		out = append(out, c)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("listing tool calls: %w", err)
	}
	return out, nil
}
