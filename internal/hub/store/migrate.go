// Package store owns the hub's Postgres connection and schema migrations.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// ErrBadMigrations means the embedded migration set is malformed.
var ErrBadMigrations = errors.New("bad migrations")

// Migration is one numbered, forward-only SQL migration.
type Migration struct {
	Version int
	Name    string
	SQL     string
}

var migrationFile = regexp.MustCompile(`^(\d{4})_([a-z0-9_]+)\.sql$`)

// Migrations returns the migrations embedded in the binary.
func Migrations() ([]Migration, error) {
	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadMigrations, err)
	}
	return LoadMigrations(sub)
}

// LoadMigrations reads NNNN_name.sql files from the root of fsys. Versions must
// start at 1 and have no gaps or duplicates, so ordering is never ambiguous.
func LoadMigrations(fsys fs.FS) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadMigrations, err)
	}
	var migs []Migration
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := migrationFile.FindStringSubmatch(e.Name())
		if m == nil {
			return nil, fmt.Errorf("%w: %q does not match NNNN_name.sql", ErrBadMigrations, e.Name())
		}
		v, _ := strconv.Atoi(m[1]) // four digits, always parses
		body, err := fs.ReadFile(fsys, path.Clean(e.Name()))
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrBadMigrations, err)
		}
		migs = append(migs, Migration{Version: v, Name: m[2], SQL: string(body)})
	}
	sort.Slice(migs, func(i, j int) bool { return migs[i].Version < migs[j].Version })
	for i, m := range migs {
		if m.Version != i+1 {
			return nil, fmt.Errorf("%w: expected version %04d, found %04d_%s", ErrBadMigrations, i+1, m.Version, m.Name)
		}
	}
	return migs, nil
}

// migrateLockID is the Postgres advisory lock key that serialises migrations
// when several hub replicas start at once ("bp_migr" as an int64).
const migrateLockID int64 = 0x62705f6d69677200

// Migrate applies every migration newer than the database's current version,
// each in its own transaction, holding an advisory lock so concurrent replicas
// don't race. It returns how many migrations it applied.
func Migrate(ctx context.Context, pool *pgxpool.Pool, migs []Migration) (int, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return 0, fmt.Errorf("acquiring connection: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrateLockID); err != nil {
		return 0, fmt.Errorf("taking migration lock: %w", err)
	}
	defer func() {
		// Unlock on a fresh context so a cancelled ctx can't leave the lock held
		// on a pooled connection; the lock dies with the session regardless.
		_, _ = conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", migrateLockID)
	}()

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    integer     PRIMARY KEY,
		name       text        NOT NULL,
		applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return 0, fmt.Errorf("creating schema_migrations: %w", err)
	}

	var current int
	if err := conn.QueryRow(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&current); err != nil {
		return 0, fmt.Errorf("reading schema version: %w", err)
	}
	if current > len(migs) {
		return 0, fmt.Errorf("%w: database is at version %d but this binary only knows %d (downgrade?)", ErrBadMigrations, current, len(migs))
	}

	applied := 0
	for _, m := range migs[current:] {
		if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, m.SQL); err != nil {
				return fmt.Errorf("applying %04d_%s: %w", m.Version, m.Name, err)
			}
			_, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version, name) VALUES ($1, $2)", m.Version, m.Name)
			return err
		}); err != nil {
			return applied, err
		}
		applied++
	}
	return applied, nil
}

// Open connects to Postgres and verifies the connection.
func Open(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connecting to database: %w", err)
	}
	return pool, nil
}
