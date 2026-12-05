// Command migrate applies the database migrations.
//
//	migrate up        apply every pending migration
//	migrate status    list the migrations and whether they are applied
//	migrate down-one  roll the latest migration back
//
// It connects with DATABASE_MIGRATE_URL: a role that owns the schema
// (aura_migrator), not the application role. The API never changes the schema.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/nikenesx/aura-server/internal/store"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: migrate up|status|down-one")
	}
	dsn := os.Getenv("DATABASE_MIGRATE_URL")
	if dsn == "" {
		return fmt.Errorf("DATABASE_MIGRATE_URL must be set")
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch args[0] {
	case "up":
		return store.Migrate(ctx, dsn)
	case "down-one":
		return store.MigrateDownOne(ctx, dsn)
	case "status":
		list, err := store.MigrationStatuses(ctx, dsn)
		if err != nil {
			return err
		}
		for _, m := range list {
			state := "pending"
			if m.Applied {
				state = "applied"
			}
			fmt.Printf("%-8s %s\n", state, m.Source)
		}
		return nil
	default:
		return fmt.Errorf("unknown command %q (want up, status or down-one)", args[0])
	}
}
