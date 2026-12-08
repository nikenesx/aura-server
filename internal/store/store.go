// Package store keeps clinics, users, sessions, appointments and the audit log
// in PostgreSQL.
//
// The schema is in migrations/ and is applied by cmd/migrate (or Migrate), never
// by the API itself: the API connects as a role that cannot change the schema.
package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound means the row does not exist or belongs to another user.
var ErrNotFound = errors.New("not found")

// ErrTooLong means a value is longer than the store allows.
var ErrTooLong = errors.New("too long")

// ErrConflict means a unique constraint was violated (for example, a username that is taken).
var ErrConflict = errors.New("already exists")

// PoolOptions tunes the connection pool. Zero values mean the defaults.
type PoolOptions struct {
	MaxConns int32
	MinConns int32
	// ConnectTimeout is how long Open keeps retrying while the database is unreachable.
	ConnectTimeout time.Duration
}

type DB struct {
	pool *pgxpool.Pool
}

// Open connects to PostgreSQL. A database that is still starting (after a reboot
// it may come up later than the API) is retried with backoff for up to
// opts.ConnectTimeout (60 s by default).
func Open(ctx context.Context, dsn string, opts PoolOptions) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	cfg.MaxConns = 10
	if opts.MaxConns > 0 {
		cfg.MaxConns = opts.MaxConns
	}
	cfg.MinConns = min(2, cfg.MaxConns)
	if opts.MinConns > 0 {
		cfg.MinConns = min(opts.MinConns, cfg.MaxConns)
	}
	cfg.MaxConnLifetime = time.Hour
	cfg.MaxConnIdleTime = 30 * time.Minute
	cfg.HealthCheckPeriod = 30 * time.Second
	if cfg.ConnConfig.RuntimeParams["application_name"] == "" {
		cfg.ConnConfig.RuntimeParams["application_name"] = "aura-api"
	}

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open database pool: %w", err)
	}
	timeout := opts.ConnectTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if err := waitForDB(ctx, pool, timeout); err != nil {
		pool.Close()
		return nil, err
	}
	return &DB{pool: pool}, nil
}

func waitForDB(ctx context.Context, pool *pgxpool.Pool, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	delay := 500 * time.Millisecond
	for {
		pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := pool.Ping(pingCtx)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().Add(delay).After(deadline) {
			return fmt.Errorf("database is not reachable: %w", err)
		}
		slog.Warn("database is not reachable yet, retrying", "error", err, "in", delay)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, 8*time.Second)
	}
}

// Close releases the pool. Call it last, after everything that uses the database has stopped.
func (s *DB) Close() error {
	s.pool.Close()
	return nil
}

// Ping checks the database for /health.
func (s *DB) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

// CheckSchema fails when the database is behind the migrations built into this
// binary, so the API never runs against a schema it does not know.
func (s *DB) CheckSchema(ctx context.Context) error {
	want, err := latestMigration()
	if err != nil {
		return err
	}
	var have int64
	err = s.pool.QueryRow(ctx,
		`SELECT COALESCE(max(version_id), 0) FROM aura.goose_db_version WHERE is_applied`).Scan(&have)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42P01" { // undefined_table
			return errors.New("the database schema is missing: run `migrate up` first")
		}
		return fmt.Errorf("read schema version: %w", err)
	}
	if have < want {
		return fmt.Errorf("the database schema is at version %d, this build needs %d: run `migrate up` first", have, want)
	}
	return nil
}

// latestMigration is the highest version among the embedded migrations.
func latestMigration() (int64, error) {
	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		return 0, err
	}
	var latest int64
	for _, e := range entries {
		num, _, _ := strings.Cut(e.Name(), "_")
		v, err := strconv.ParseInt(num, 10, 64)
		if err != nil {
			continue
		}
		latest = max(latest, v)
	}
	return latest, nil
}

// exec runs a statement that must change a row; ErrNotFound when none matched.
func (s *DB) exec(ctx context.Context, query string, args ...any) error {
	return execOn(ctx, s.pool, query, args...)
}

type execer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

func execOn(ctx context.Context, e execer, query string, args ...any) error {
	tag, err := e.Exec(ctx, query, args...)
	if err != nil {
		return mapErr(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// mapErr turns driver errors the callers care about into the package's errors.
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505": // unique_violation
			return fmt.Errorf("%w: %s", ErrConflict, pgErr.ConstraintName)
		case "22P02": // invalid_text_representation, e.g. a malformed uuid
			return fmt.Errorf("%w: %s", ErrNotFound, pgErr.Message)
		}
	}
	return err
}

// NewID makes a time-ordered UUID (v7), so new rows land at the end of the indexes.
func NewID() string {
	id, err := uuid.NewV7()
	if err != nil {
		// Only fails when the system has no randomness; there is nothing to do then.
		panic(err)
	}
	return id.String()
}

// validID reports whether id is a UUID. Lookups by a malformed id mean "not
// found" instead of a database error.
func validID(id string) bool {
	_, err := uuid.Parse(id)
	return err == nil
}
