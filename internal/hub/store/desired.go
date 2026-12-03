package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// DesiredRevisions stores desired-state revisions (#30, ADR-0023). It is
// a desiredstore.Repo.
type DesiredRevisions struct {
	Pool *pgxpool.Pool
}

// revisionCols are a revision's columns; queries alias desired_revisions
// as r.
const revisionCols = `r.id, r.fleet, COALESCE(r.parent_id, 0), r.author, COALESCE(r.author_token, ''), r.author_service,
	r.message, r.created_at, r.digest, r.tree_digest, r.file_count, r.total_bytes, r.source, COALESCE(r.git_commit, ''), r.needed_admin`

func scanRevision(row pgx.Row) (desiredstore.Meta, error) {
	var m desiredstore.Meta
	var id, parent int64
	err := row.Scan(&id, &m.Fleet, &parent, &m.Author.Name, &m.Author.TokenID, &m.Author.Service,
		&m.Message, &m.Created, &m.Digest, &m.TreeDigest, &m.Files, &m.Bytes, &m.Source.Kind, &m.Source.GitCommit, &m.NeededAdmin)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, desiredstore.ErrNotFound
	}
	if err != nil {
		return m, fmt.Errorf("reading revision: %w", err)
	}
	m.ID, m.Parent = desiredstore.ID(id), desiredstore.ID(parent)
	return m, nil
}

func nullID(id desiredstore.ID) any {
	if id == 0 {
		return nil
	}
	return int64(id)
}

// headForUpdate locks and returns the fleet's head (0: none).
func headForUpdate(ctx context.Context, tx pgx.Tx, fleet string) (desiredstore.ID, error) {
	var head int64
	err := tx.QueryRow(ctx, `SELECT revision_id FROM desired_heads WHERE fleet = $1 FOR UPDATE`, fleet).Scan(&head)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return desiredstore.ID(head), err
}

// moveHead moves the fleet's head from `from` (0: none) to `to`; the
// caller holds the head's lock or there is no head row.
func moveHead(ctx context.Context, tx pgx.Tx, fleet string, from, to desiredstore.ID) error {
	if from == 0 {
		tag, err := tx.Exec(ctx, `INSERT INTO desired_heads (fleet, revision_id) VALUES ($1, $2) ON CONFLICT (fleet) DO NOTHING`, fleet, int64(to))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 { // another first revision won
			return &desiredstore.ConflictError{}
		}
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE desired_heads SET revision_id = $2, updated_at = now() WHERE fleet = $1`, fleet, int64(to))
	return err
}

func audit(ctx context.Context, tx pgx.Tx, fleet, action string, from, to desiredstore.ID, neededAdmin bool, by desiredstore.Author) error {
	_, err := tx.Exec(ctx, `INSERT INTO desired_head_changes (fleet, action, from_revision, to_revision, needed_admin, changed_by, token_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, fleet, action, nullID(from), int64(to), neededAdmin, by.Name, nullIfEmpty(by.TokenID))
	return err
}

// Create stores r and, unless it is pending, moves the head from r.Parent
// to it in the same transaction.
func (s *DesiredRevisions) Create(ctx context.Context, r desiredstore.Record) (desiredstore.Meta, error) {
	var meta desiredstore.Meta
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if !r.Pending {
			head, err := headForUpdate(ctx, tx, r.Fleet)
			if err != nil {
				return err
			}
			if head != r.Parent {
				return &desiredstore.ConflictError{Head: head}
			}
		}
		hashes, err := storeBlobs(ctx, tx, r.Files)
		if err != nil {
			return err
		}
		var id int64
		var created time.Time
		if err = tx.QueryRow(ctx, `INSERT INTO desired_revisions (fleet, parent_id, author, author_token, author_service, message,
				digest, tree_digest, file_count, total_bytes, source, git_commit, needed_admin)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13) RETURNING id, created_at`,
			r.Fleet, nullID(r.Parent), r.Author.Name, nullIfEmpty(r.Author.TokenID), r.Author.Service, r.Message,
			r.Digest, r.TreeDigest, len(r.Files), r.Bytes, r.Source.Kind, nullIfEmpty(r.Source.GitCommit), r.NeededAdmin,
		).Scan(&id, &created); err != nil {
			return err
		}
		rows := make([][]any, len(r.Files))
		for i, f := range r.Files {
			rows[i] = []any{id, f.Path, hashes[i], len(f.Data)}
		}
		if _, err = tx.CopyFrom(ctx, pgx.Identifier{"desired_revision_files"}, []string{"revision_id", "path", "blob", "size"}, pgx.CopyFromRows(rows)); err != nil {
			return err
		}
		meta = r.Meta
		meta.ID, meta.Created, meta.Files = desiredstore.ID(id), created, len(r.Files)
		action := r.Action
		if r.Pending {
			action = desiredstore.ActionHoldPending
			if _, err = tx.Exec(ctx, `INSERT INTO desired_pending (revision_id, fleet, reason) VALUES ($1, $2, $3)`, id, r.Fleet, r.PendingReason); err != nil {
				return err
			}
		} else if err = moveHead(ctx, tx, r.Fleet, r.Parent, meta.ID); err != nil {
			return err
		}
		return audit(ctx, tx, r.Fleet, action, r.Parent, meta.ID, r.NeededAdmin, r.Author)
	})
	var ce *desiredstore.ConflictError
	if errors.As(err, &ce) {
		return desiredstore.Meta{}, err
	}
	if err != nil {
		return desiredstore.Meta{}, fmt.Errorf("storing revision: %w", err)
	}
	return meta, nil
}

// storeBlobs stores the contents not stored yet and returns each file's
// hash, in order.
func storeBlobs(ctx context.Context, tx pgx.Tx, files []desired.SourceFile) ([][]byte, error) {
	hashes := make([][]byte, len(files))
	for i, f := range files {
		sum := sha256.Sum256(f.Data)
		hashes[i] = sum[:]
	}
	rows, err := tx.Query(ctx, `SELECT sha256 FROM desired_blobs WHERE sha256 = ANY($1)`, hashes)
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for rows.Next() {
		var h []byte
		if err = rows.Scan(&h); err != nil {
			rows.Close()
			return nil, err
		}
		have[string(h)] = true
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	batch := &pgx.Batch{}
	for i, f := range files {
		if !have[string(hashes[i])] {
			have[string(hashes[i])] = true
			batch.Queue(`INSERT INTO desired_blobs (sha256, content) VALUES ($1, $2) ON CONFLICT DO NOTHING`, hashes[i], f.Data)
		}
	}
	if batch.Len() > 0 {
		if err = tx.SendBatch(ctx, batch).Close(); err != nil {
			return nil, err
		}
	}
	return hashes, nil
}

// Head is the fleet's head revision.
func (s *DesiredRevisions) Head(ctx context.Context, fleet string) (desiredstore.Meta, error) {
	return scanRevision(s.Pool.QueryRow(ctx, `SELECT `+revisionCols+` FROM desired_revisions r
		WHERE id = (SELECT revision_id FROM desired_heads WHERE fleet = $1)`, fleet))
}

// HeadFleets lists the fleets that have a head revision, sorted.
func (s *DesiredRevisions) HeadFleets(ctx context.Context) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `SELECT fleet FROM desired_heads ORDER BY fleet`)
	if err != nil {
		return nil, fmt.Errorf("listing fleets with a head: %w", err)
	}
	fleets, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("listing fleets with a head: %w", err)
	}
	return fleets, nil
}

// Meta is one revision of the fleet.
func (s *DesiredRevisions) Meta(ctx context.Context, fleet string, id desiredstore.ID) (desiredstore.Meta, error) {
	return scanRevision(s.Pool.QueryRow(ctx, `SELECT `+revisionCols+` FROM desired_revisions r WHERE fleet = $1 AND id = $2`, fleet, int64(id)))
}

// Files are a revision's files, sorted by path.
func (s *DesiredRevisions) Files(ctx context.Context, fleet string, id desiredstore.ID) ([]desired.SourceFile, error) {
	rows, err := s.Pool.Query(ctx, `SELECT f.path, b.content FROM desired_revision_files f
		JOIN desired_revisions r ON r.id = f.revision_id JOIN desired_blobs b ON b.sha256 = f.blob
		WHERE r.fleet = $1 AND r.id = $2 ORDER BY f.path COLLATE "C"`, fleet, int64(id))
	if err != nil {
		return nil, fmt.Errorf("reading revision files: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (desired.SourceFile, error) {
		var f desired.SourceFile
		return f, row.Scan(&f.Path, &f.Data)
	})
	if err != nil {
		return nil, fmt.Errorf("reading revision files: %w", err)
	}
	if len(out) == 0 {
		if _, err = s.Meta(ctx, fleet, id); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Log is the fleet's head chain, newest first: revisions that are or were
// head, before `before` (0: all), at most limit.
func (s *DesiredRevisions) Log(ctx context.Context, fleet string, before desiredstore.ID, limit int) ([]desiredstore.Meta, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	rows, err := s.Pool.Query(ctx, `SELECT `+revisionCols+` FROM desired_revisions r
		WHERE r.fleet = $1 AND ($2::bigint = 0 OR r.id < $2::bigint)
		  AND r.id <= COALESCE((SELECT revision_id FROM desired_heads WHERE fleet = $1), 0)
		  AND NOT EXISTS (SELECT 1 FROM desired_pending p WHERE p.revision_id = r.id AND p.state <> 'applied')
		ORDER BY r.id DESC LIMIT $3`, fleet, int64(before), limit)
	if err != nil {
		return nil, fmt.Errorf("listing revisions: %w", err)
	}
	defer rows.Close()
	var out []desiredstore.Meta
	for rows.Next() {
		m, err := scanRevision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Pending lists the fleet's pending revisions, newest first.
func (s *DesiredRevisions) Pending(ctx context.Context, fleet string, all bool) ([]desiredstore.Pending, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+revisionCols+`, p.reason, p.state, COALESCE(p.decided_by, ''), p.decided_at
		FROM desired_revisions r JOIN desired_pending p ON p.revision_id = r.id
		WHERE r.fleet = $1 AND ($2::boolean OR p.state = 'pending') ORDER BY r.id DESC LIMIT 100`, fleet, all)
	if err != nil {
		return nil, fmt.Errorf("listing pending revisions: %w", err)
	}
	defer rows.Close()
	var out []desiredstore.Pending
	for rows.Next() {
		var p desiredstore.Pending
		var id, parent int64
		m := &p.Meta
		if err := rows.Scan(&id, &m.Fleet, &parent, &m.Author.Name, &m.Author.TokenID, &m.Author.Service,
			&m.Message, &m.Created, &m.Digest, &m.TreeDigest, &m.Files, &m.Bytes, &m.Source.Kind, &m.Source.GitCommit, &m.NeededAdmin,
			&p.Reason, &p.State, &p.DecidedBy, &p.DecidedAt); err != nil {
			return nil, fmt.Errorf("reading pending revision: %w", err)
		}
		m.ID, m.Parent = desiredstore.ID(id), desiredstore.ID(parent)
		out = append(out, p)
	}
	return out, rows.Err()
}

var decisionState = map[string]string{
	desiredstore.ActionApplyPending:  desiredstore.PendingApplied,
	desiredstore.ActionRejectPending: desiredstore.PendingRejected,
	desiredstore.ActionSupersede:     desiredstore.PendingSuperseded,
}

// Decide records a decision on an open pending revision; applying moves
// the head from the revision's parent by compare-and-set.
func (s *DesiredRevisions) Decide(ctx context.Context, fleet string, id desiredstore.ID, d desiredstore.Decision) (desiredstore.Meta, error) {
	state, ok := decisionState[d.Action]
	if !ok {
		return desiredstore.Meta{}, fmt.Errorf("unknown decision %q", d.Action)
	}
	var meta desiredstore.Meta
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var open string
		err := tx.QueryRow(ctx, `SELECT state FROM desired_pending WHERE revision_id = $1 AND fleet = $2 FOR UPDATE`, int64(id), fleet).Scan(&open)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && open != desiredstore.PendingOpen {
			return desiredstore.ErrNotPending
		}
		if err != nil {
			return err
		}
		if meta, err = scanRevision(tx.QueryRow(ctx, `SELECT `+revisionCols+` FROM desired_revisions r WHERE id = $1`, int64(id))); err != nil {
			return err
		}
		if d.Action == desiredstore.ActionApplyPending {
			head, headErr := headForUpdate(ctx, tx, fleet)
			if headErr != nil {
				return headErr
			}
			if head != meta.Parent {
				return &desiredstore.ConflictError{Head: head}
			}
			if err = moveHead(ctx, tx, fleet, meta.Parent, id); err != nil {
				return err
			}
		}
		if _, err = tx.Exec(ctx, `UPDATE desired_pending SET state = $2, decided_by = $3, decided_at = now() WHERE revision_id = $1`,
			int64(id), state, d.By.Name); err != nil {
			return err
		}
		return audit(ctx, tx, fleet, d.Action, meta.Parent, id, meta.NeededAdmin, d.By)
	})
	var ce *desiredstore.ConflictError
	if errors.Is(err, desiredstore.ErrNotPending) || errors.As(err, &ce) {
		return desiredstore.Meta{}, err
	}
	if err != nil {
		return desiredstore.Meta{}, fmt.Errorf("deciding pending revision: %w", err)
	}
	return meta, nil
}

// Audit lists the fleet's audit trail, newest first, before id (0: all).
func (s *DesiredRevisions) Audit(ctx context.Context, fleet string, before int64, limit int) ([]desiredstore.AuditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	rows, err := s.Pool.Query(ctx, `SELECT id, at, fleet, action, COALESCE(from_revision, 0), to_revision, needed_admin, changed_by, COALESCE(token_id, '')
		FROM desired_head_changes WHERE fleet = $1 AND ($2::bigint = 0 OR id < $2::bigint) ORDER BY id DESC LIMIT $3`, fleet, before, limit)
	if err != nil {
		return nil, fmt.Errorf("listing desired-state audit: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (desiredstore.AuditEntry, error) {
		var c desiredstore.AuditEntry
		var from, to int64
		err := row.Scan(&c.ID, &c.At, &c.Fleet, &c.Action, &from, &to, &c.NeededAdmin, &c.ChangedBy, &c.TokenID)
		c.From, c.To = desiredstore.ID(from), desiredstore.ID(to)
		return c, err
	})
}

// Note adds an audit entry that moves no head.
func (s *DesiredRevisions) Note(ctx context.Context, e desiredstore.AuditEntry) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO desired_head_changes (fleet, action, from_revision, to_revision, needed_admin, changed_by, token_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, e.Fleet, e.Action, nullID(e.From), int64(e.To), e.NeededAdmin, e.ChangedBy, nullIfEmpty(e.TokenID))
	if err != nil {
		return fmt.Errorf("recording desired-state audit: %w", err)
	}
	return nil
}

// DesiredTargets lists what must render for a fleet, from the inventory:
// each site, for nodes outside a cluster, and each cluster, with the
// site's labels. It is a desiredstore.Targets.
type DesiredTargets struct {
	Pool *pgxpool.Pool
}

// Targets lists the fleet's sites and clusters.
func (s *DesiredTargets) Targets(ctx context.Context, fleet string) ([]desired.Target, error) {
	rows, err := s.Pool.Query(ctx, `SELECT s.id, s.labels, COALESCE(c.id, '') FROM sites s
		LEFT JOIN clusters c ON c.fleet_id = s.fleet_id AND c.site_id = s.id
		WHERE s.fleet_id = $1 ORDER BY s.id, c.id NULLS FIRST`, fleet)
	if err != nil {
		return nil, fmt.Errorf("listing sites and clusters: %w", err)
	}
	defer rows.Close()
	var out []desired.Target
	last := ""
	for rows.Next() {
		var site, cluster string
		var raw []byte
		if err := rows.Scan(&site, &raw, &cluster); err != nil {
			return nil, fmt.Errorf("reading site: %w", err)
		}
		labels := map[string]string{}
		if err := json.Unmarshal(raw, &labels); err != nil {
			return nil, fmt.Errorf("site %s labels: %w", site, err)
		}
		if site != last {
			out = append(out, desired.Target{Site: site, SiteLabels: labels})
			last = site
		}
		if cluster != "" {
			out = append(out, desired.Target{Site: site, Cluster: cluster, SiteLabels: labels})
		}
	}
	return out, rows.Err()
}
