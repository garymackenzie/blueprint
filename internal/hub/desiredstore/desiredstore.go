// Package desiredstore keeps each fleet's desired state as immutable
// revisions with a head pointer (issue #30, ADR-0023).
//
// A revision is the YAML files of a whole fleet, as written, plus who made
// it, why and when. Every write, from the API, the CLI or Git import, goes
// through Service.Create: the files are parsed and validated, every
// current site and cluster must render, a change to approval: never needs
// an admin, and the head moves only by compare-and-set on the parent.
//
// Consumers such as the renderer (#31) and the drift engine (#33) declare
// the small interface they need, for example:
//
//	type RevisionReader interface {
//		Head(ctx context.Context, fleet string) (desiredstore.Revision, error)
//		Get(ctx context.Context, fleet string, id desiredstore.ID) (desiredstore.Revision, error)
//	}
//
// and react to HeadChanged events. The package is deterministic and never
// calls a model (CLAUDE.md invariants 1 and 2).
package desiredstore

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// ID identifies a revision across the hub. IDs grow with time, and a
// fleet's head chain is in ID order.
type ID int64

func (id ID) String() string { return strconv.FormatInt(int64(id), 10) }

// ParseID parses a revision ID.
func ParseID(s string) (ID, error) {
	n, err := strconv.ParseInt(strings.TrimPrefix(s, "r"), 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%w: %q", ErrBadID, s)
	}
	return ID(n), nil
}

// Author is who made a revision: a person or tool with an API token, or a
// hub service identity such as git-import.
type Author struct {
	Name    string `json:"name"`
	TokenID string `json:"token_id,omitempty"`
	Service bool   `json:"service,omitempty"`
}

// GitImportAuthor is the service identity Git import writes as, with
// operator rights (ADR-0023).
var GitImportAuthor = Author{Name: "git-import", Service: true}

// Source says where a revision came from.
type Source struct {
	Kind      string `json:"kind"` // "api" or "git"
	GitCommit string `json:"git_commit,omitempty"`
}

// Meta describes a stored revision.
type Meta struct {
	ID      ID        `json:"id"`
	Fleet   string    `json:"fleet"`
	Parent  ID        `json:"parent,omitempty"` // 0 for a fleet's first revision
	Author  Author    `json:"author"`
	Message string    `json:"message"`
	Created time.Time `json:"created"`
	// Digest is the SHA-256 of the set's canonical form: equal for a
	// comment-only change. Key caches on it.
	Digest string `json:"digest"`
	// TreeDigest is the SHA-256 of the files: paths and contents.
	TreeDigest  string `json:"tree_digest"`
	Files       int    `json:"files"`
	Bytes       int64  `json:"bytes"`
	Source      Source `json:"source"`
	NeededAdmin bool   `json:"needed_admin,omitempty"`
}

// Revision is a stored revision and its parsed documents. Set is shared:
// treat it as read-only.
type Revision struct {
	Meta
	Set *desired.Set `json:"-"`
}

// Pending states.
const (
	PendingOpen       = "pending"
	PendingApplied    = "applied"
	PendingRejected   = "rejected"
	PendingSuperseded = "superseded"
)

// Pending is a revision held for an admin instead of becoming head.
type Pending struct {
	Meta
	Reason    string     `json:"reason"`
	State     string     `json:"state"`
	DecidedBy string     `json:"decided_by,omitempty"`
	DecidedAt *time.Time `json:"decided_at,omitempty"`
}

// HeadChanged is announced after a fleet's head moves.
type HeadChanged struct {
	Fleet    string `json:"fleet"`
	Revision ID     `json:"revision"`
	Parent   ID     `json:"parent,omitempty"`
	Digest   string `json:"digest"`
}

// Actions recorded in the audit trail.
const (
	ActionPush          = "push"
	ActionRevert        = "revert"
	ActionImport        = "import"
	ActionHoldPending   = "hold-pending"
	ActionApplyPending  = "apply-pending"
	ActionRejectPending = "reject-pending"
	ActionSupersede     = "supersede-pending"
	ActionResolveGit    = "resolve-git"
)

// Errors.
var (
	ErrNotFound   = errors.New("revision not found")
	ErrBadID      = errors.New("malformed revision ID")
	ErrConflict   = errors.New("the fleet's head is not the given parent")
	ErrNoChange   = errors.New("the files are the same as the parent's")
	ErrNeedsAdmin = errors.New("this change sets or widens blueprint.io/approval: never, which needs an admin")
	ErrInvalid    = errors.New("invalid desired state")
	ErrNotPending = errors.New("no open pending revision with that ID")
	ErrUnreadable = errors.New("the stored revision no longer parses with this hub's format")
)

// ConflictError is ErrConflict with the fleet's current head.
type ConflictError struct{ Head ID }

func (e *ConflictError) Error() string {
	return fmt.Sprintf("%v (the head is %d)", ErrConflict, e.Head)
}

// Is makes errors.Is(err, ErrConflict) true.
func (e *ConflictError) Is(target error) bool { return target == ErrConflict }

// NeedsAdminError is ErrNeedsAdmin with the scopes that changed.
type NeedsAdminError struct{ Scopes []string }

func (e *NeedsAdminError) Error() string {
	return fmt.Sprintf("%v (changed: %s)", ErrNeedsAdmin, strings.Join(e.Scopes, ", "))
}

// Is makes errors.Is(err, ErrNeedsAdmin) true.
func (e *NeedsAdminError) Is(target error) bool { return target == ErrNeedsAdmin }

// ProblemsError is ErrInvalid with every problem, located in its file.
type ProblemsError struct{ Problems desired.ValidationErrors }

func (e *ProblemsError) Error() string {
	return fmt.Sprintf("%d problem(s) in the desired state:\n%v", len(e.Problems), e.Problems)
}

// Is makes errors.Is(err, ErrInvalid) true.
func (e *ProblemsError) Is(target error) bool { return target == ErrInvalid }

// Record is a revision to store.
type Record struct {
	Meta  // ID and Created are set by the repository
	Files []desired.SourceFile
	// Pending holds the revision for an admin, with this reason, instead
	// of moving the head.
	Pending       bool
	PendingReason string
	// Action is what the audit trail records (ActionPush, ...).
	Action string
}

// Decision is an admin's (or Git sync's) decision on a pending revision.
type Decision struct {
	Action string // ActionApplyPending, ActionRejectPending or ActionSupersede
	By     Author
}

// AuditEntry is one row of the audit trail: a head move or a decision on
// a pending revision.
type AuditEntry struct {
	ID          int64     `json:"id"`
	At          time.Time `json:"at"`
	Fleet       string    `json:"fleet"`
	Action      string    `json:"action"`
	From        ID        `json:"from,omitempty"`
	To          ID        `json:"to"`
	NeededAdmin bool      `json:"needed_admin,omitempty"`
	ChangedBy   string    `json:"changed_by"`
	TokenID     string    `json:"token_id,omitempty"`
}

// Repo stores revisions (Postgres in production, internal/hub/store).
type Repo interface {
	// Create stores r and, unless it is pending, moves the fleet's head
	// from r.Parent (0: no head yet) to it, in one transaction. A head
	// that isn't r.Parent is a *ConflictError and nothing is stored.
	Create(ctx context.Context, r Record) (Meta, error)
	// Head is the fleet's head revision, or ErrNotFound.
	Head(ctx context.Context, fleet string) (Meta, error)
	// Meta is one revision of the fleet (head chain or pending), or
	// ErrNotFound.
	Meta(ctx context.Context, fleet string, id ID) (Meta, error)
	// Files are a revision's files, sorted by path.
	Files(ctx context.Context, fleet string, id ID) ([]desired.SourceFile, error)
	// Log is the fleet's head chain, newest first, before a revision ID
	// (0: from the head), at most limit.
	Log(ctx context.Context, fleet string, before ID, limit int) ([]Meta, error)
	// Pending lists the fleet's pending revisions, newest first; open
	// only, or all.
	Pending(ctx context.Context, fleet string, all bool) ([]Pending, error)
	// Decide records a decision on an open pending revision; applying it
	// moves the head from its parent by compare-and-set (*ConflictError).
	// It returns ErrNotPending when there is no such open revision.
	Decide(ctx context.Context, fleet string, id ID, d Decision) (Meta, error)
	// Audit is the fleet's audit trail, newest first, before an entry ID
	// (0: from the newest), at most limit.
	Audit(ctx context.Context, fleet string, before int64, limit int) ([]AuditEntry, error)
	// Note adds an audit entry for a decision that moves no head (an admin
	// resolving a Git conflict in Blueprint's favour).
	Note(ctx context.Context, e AuditEntry) error
}

// Targets lists what must render for a fleet: every site (Cluster empty,
// for nodes outside a cluster) and every cluster, with the site's labels.
type Targets interface {
	Targets(ctx context.Context, fleet string) ([]desired.Target, error)
}

// Publisher announces head changes (NATS, or in-process listeners).
// Delivery is best-effort: consumers also read the head periodically.
type Publisher interface {
	HeadChanged(ctx context.Context, e HeadChanged)
}
