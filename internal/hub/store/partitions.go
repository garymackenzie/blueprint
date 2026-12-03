package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// monthly manages a history table partitioned by month on recorded_at,
// with a <table>_default partition: observed_history (#26) and
// drift_history (#33). Partitions are named <table>_yYYYYmMM.
type monthly struct {
	table string
	re    *regexp.Regexp
}

func newMonthly(table string) monthly {
	return monthly{table: table, re: regexp.MustCompile(`^` + regexp.QuoteMeta(table) + `_y(\d{4})m(\d{2})$`)}
}

var (
	observedHistory = newMonthly("observed_history")
	driftHistory    = newMonthly("drift_history")
)

func monthStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func (m monthly) partition(month time.Time) string {
	return fmt.Sprintf("%s_y%04dm%02d", m.table, month.Year(), int(month.Month()))
}

// ensure creates the monthly partitions from the month containing now
// through monthsAhead more. Safe to call repeatedly. If rows for a month
// already sit in the default partition (partition creation fell behind),
// they are moved into the new partition. Errors don't stop the later
// months; all are returned.
func (m monthly) ensure(ctx context.Context, pool *pgxpool.Pool, now time.Time, monthsAhead int) error {
	first := monthStart(now.UTC())
	var errs []error
	for i := 0; i <= monthsAhead; i++ {
		if err := m.create(ctx, pool, first.AddDate(0, i, 0)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m monthly) create(ctx context.Context, pool *pgxpool.Pool, from time.Time) error {
	name, to := m.partition(from), from.AddDate(0, 1, 0)
	// Names and bounds are generated here, never from input.
	bounds := fmt.Sprintf(`FROM ('%s') TO ('%s')`, from.Format(time.RFC3339), to.Format(time.RFC3339))
	_, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS `+name+` PARTITION OF `+m.table+` FOR VALUES `+bounds)
	var pg *pgconn.PgError
	if err == nil || !errors.As(err, &pg) || pg.Code != "23514" { // check_violation: rows in the default partition
		if err != nil {
			return fmt.Errorf("creating history partition %s: %w", name, err)
		}
		return nil
	}
	// Move that month's rows out of the default partition into a new one.
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("creating history partition %s: beginning: %w", name, err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // a no-op after Commit
	window := fmt.Sprintf(`recorded_at >= '%s' AND recorded_at < '%s'`, from.Format(time.RFC3339), to.Format(time.RFC3339))
	for _, q := range []string{
		// Don't queue every history insert behind a long-running transaction.
		`SET LOCAL lock_timeout = '5s'`,
		`ALTER TABLE ` + m.table + ` DETACH PARTITION ` + m.table + `_default`,
		`CREATE TABLE ` + name + ` PARTITION OF ` + m.table + ` FOR VALUES ` + bounds,
		`INSERT INTO ` + m.table + ` SELECT * FROM ` + m.table + `_default WHERE ` + window,
		`DELETE FROM ` + m.table + `_default WHERE ` + window,
		`ALTER TABLE ` + m.table + ` ATTACH PARTITION ` + m.table + `_default DEFAULT`,
	} {
		if _, err = tx.Exec(ctx, q); err != nil {
			return fmt.Errorf("creating history partition %s from the default partition: %w", name, err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("creating history partition %s from the default partition: %w", name, err)
	}
	return nil
}

// dropBefore drops monthly partitions that end on or before cutoff
// (retention) and returns their names.
func (m monthly) dropBefore(ctx context.Context, pool *pgxpool.Pool, cutoff time.Time) ([]string, error) {
	rows, err := pool.Query(ctx, `SELECT c.relname FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid JOIN pg_class p ON p.oid = i.inhparent
		JOIN pg_namespace n ON n.oid = p.relnamespace
		WHERE p.relname = $1 AND n.nspname = current_schema()`, m.table)
	if err != nil {
		return nil, fmt.Errorf("listing %s partitions: %w", m.table, err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("listing %s partitions: %w", m.table, err)
	}
	var dropped []string
	for _, n := range names {
		match := m.re.FindStringSubmatch(n)
		if match == nil {
			continue // the default partition
		}
		year, _ := strconv.Atoi(match[1])
		month, _ := strconv.Atoi(match[2])
		end := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0)
		if end.After(cutoff) {
			continue
		}
		if _, err = pool.Exec(ctx, "DROP TABLE "+pgx.Identifier{n}.Sanitize()); err != nil {
			return dropped, fmt.Errorf("dropping history partition %s: %w", n, err)
		}
		dropped = append(dropped, n)
	}
	return dropped, nil
}
