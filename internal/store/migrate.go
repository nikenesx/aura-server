package store

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

//go:embed migrations/*.sql
var migrations embed.FS

// versionTable keeps goose's bookkeeping next to the data: the migrator owns the
// schema, and the public schema stays closed.
const versionTable = "aura.goose_db_version"

// migrationLockID is the advisory lock that keeps two migrations from running at once.
const migrationLockID int64 = 0x41555241 // "AURA"

// MigrationStatus is one embedded migration and whether it is applied.
type MigrationStatus struct {
	Version int64
	Source  string
	Applied bool
}

func newProvider(dsn string) (*goose.Provider, func() error, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, nil, fmt.Errorf("parse migrate DSN: %w", err)
	}
	db := stdlib.OpenDB(*cfg)
	sub, err := fs.Sub(migrations, "migrations")
	if err != nil {
		_ = db.Close()
		return nil, nil, err
	}
	locker, err := lock.NewPostgresSessionLocker(lock.WithLockID(migrationLockID))
	if err != nil {
		_ = db.Close()
		return nil, nil, err
	}
	p, err := goose.NewProvider(goose.DialectPostgres, db, sub,
		goose.WithTableName(versionTable),
		goose.WithSessionLocker(locker),
		goose.WithSlog(slog.Default()),
	)
	if err != nil {
		_ = db.Close()
		return nil, nil, err
	}
	return p, db.Close, nil
}

// Migrate applies every pending migration. dsn must name a role that owns the
// schema (aura_migrator), not the application role.
func Migrate(ctx context.Context, dsn string) error {
	p, closeFn, err := newProvider(dsn)
	if err != nil {
		return err
	}
	defer closeFn()
	results, err := p.Up(ctx)
	for _, r := range results {
		slog.Info("migration applied", "version", r.Source.Version, "file", r.Source.Path, "took", r.Duration)
	}
	if err != nil {
		return fmt.Errorf("migrate up: %w", err)
	}
	return lockDownVersionTable(ctx, dsn)
}

// lockDownVersionTable lets the application role read goose's table (CheckSchema
// does) but not change it. Default privileges would otherwise give it write access.
func lockDownVersionTable(ctx context.Context, dsn string) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return fmt.Errorf("connect to restrict %s: %w", versionTable, err)
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, `DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'aura_app') THEN
    REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON aura.goose_db_version FROM aura_app;
  END IF;
END
$$`)
	if err != nil {
		return fmt.Errorf("restrict %s: %w", versionTable, err)
	}
	return nil
}

// MigrateDownOne rolls the latest migration back.
func MigrateDownOne(ctx context.Context, dsn string) error {
	p, closeFn, err := newProvider(dsn)
	if err != nil {
		return err
	}
	defer closeFn()
	res, err := p.Down(ctx)
	if err != nil {
		return fmt.Errorf("migrate down: %w", err)
	}
	slog.Info("migration rolled back", "version", res.Source.Version, "file", res.Source.Path)
	return nil
}

// MigrationStatuses lists the embedded migrations and which are applied.
func MigrationStatuses(ctx context.Context, dsn string) ([]MigrationStatus, error) {
	p, closeFn, err := newProvider(dsn)
	if err != nil {
		return nil, err
	}
	defer closeFn()
	list, err := p.Status(ctx)
	if err != nil {
		return nil, fmt.Errorf("migration status: %w", err)
	}
	out := make([]MigrationStatus, len(list))
	for i, m := range list {
		out[i] = MigrationStatus{Version: m.Source.Version, Source: m.Source.Path, Applied: m.State == goose.StateApplied}
	}
	return out, nil
}
