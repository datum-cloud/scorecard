package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/datum-cloud/scorecard/internal/measure"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

const timeLayout = time.RFC3339

type SQLite struct {
	db *sql.DB
}

var _ Store = (*SQLite)(nil)

func OpenSQLite(path string) (*SQLite, error) {
	dsn := "file:" + path +
		"?_pragma=journal_mode(WAL)" +
		"&_pragma=busy_timeout(5000)" +
		"&_pragma=synchronous(NORMAL)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	if err := migrate(context.Background(), db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate sqlite %s: %w", path, err)
	}
	return &SQLite{db: db}, nil
}

func migrate(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		name       TEXT    NOT NULL,
		applied_at TEXT    NOT NULL
	)`); err != nil {
		return err
	}

	entries, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)

	for _, name := range names {
		prefix, _, ok := strings.Cut(name, "_")
		if !ok {
			return fmt.Errorf("migration %s: name must start with a version and underscore", name)
		}
		version, err := strconv.Atoi(prefix)
		if err != nil || version <= 0 {
			return fmt.Errorf("migration %s: invalid version", name)
		}

		var applied int
		err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, version).Scan(&applied)
		if err != nil {
			return err
		}
		if applied > 0 {
			continue
		}

		body, err := fs.ReadFile(migrationFiles, path.Join("migrations", name))
		if err != nil {
			return err
		}
		if err := applyMigration(ctx, db, version, name, string(body)); err != nil {
			return fmt.Errorf("migration %s: %w", name, err)
		}
	}
	return nil
}

func applyMigration(ctx context.Context, db *sql.DB, version int, name, body string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, body); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
		version, name, formatTime(time.Now())); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLite) Upsert(ctx context.Context, r measure.Result) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO results (key, week_start, value, numerator, denominator, partial,
			note, query, query_version, pulled_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (key, week_start) DO UPDATE SET
			value         = excluded.value,
			numerator     = excluded.numerator,
			denominator   = excluded.denominator,
			partial       = excluded.partial,
			note          = excluded.note,
			query         = excluded.query,
			query_version = excluded.query_version,
			pulled_at     = excluded.pulled_at`,
		r.Key, formatTime(r.WeekStart), r.Value, r.Numerator, r.Denominator, boolToInt(r.Partial),
		r.Note, r.Query, r.QueryVersion, formatTime(r.PulledAt))
	if err != nil {
		return fmt.Errorf("upsert %s %s: %w", r.Key, formatTime(r.WeekStart), err)
	}
	return nil
}

func (s *SQLite) Range(ctx context.Context, from, to time.Time) ([]measure.Result, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT key, week_start, value, numerator, denominator, partial,
			note, query, query_version, pulled_at
		FROM results
		WHERE week_start >= ? AND week_start < ?
		ORDER BY week_start, key`,
		formatTime(from), formatTime(to))
	if err != nil {
		return nil, fmt.Errorf("query results: %w", err)
	}
	defer rows.Close()

	var out []measure.Result
	for rows.Next() {
		var (
			r                   measure.Result
			weekStart, pulledAt string
			partial             int
		)
		if err := rows.Scan(&r.Key, &weekStart, &r.Value, &r.Numerator, &r.Denominator,
			&partial, &r.Note, &r.Query, &r.QueryVersion, &pulledAt); err != nil {
			return nil, fmt.Errorf("scan results: %w", err)
		}
		if r.WeekStart, err = time.Parse(timeLayout, weekStart); err != nil {
			return nil, fmt.Errorf("parse week_start %q: %w", weekStart, err)
		}
		if r.PulledAt, err = time.Parse(timeLayout, pulledAt); err != nil {
			return nil, fmt.Errorf("parse pulled_at %q: %w", pulledAt, err)
		}
		r.Partial = partial != 0
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate results: %w", err)
	}
	return out, nil
}

func (s *SQLite) Close() error {
	return s.db.Close()
}

func formatTime(t time.Time) string {
	return t.UTC().Format(timeLayout)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
