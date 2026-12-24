// Package migrations embeds the project's migrations/*.up.sql and applies
// them at startup: a fresh deployment brings its own schema up, so no
// external migrate step is required. The bookkeeping (schema_migrations
// table, version names, one transaction per migration) matches
// scripts/migrate.sh exactly, so either path can run after the other.
package migrations

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

//go:embed *.up.sql
var files embed.FS

// advisoryLockKey identifies "apply tomato migrations" across every binary
// that shares this package, so concurrent boots serialize instead of racing.
const advisoryLockKey = 8_450_721_966

// Apply connects with its own session, holds the migration advisory lock and
// applies every pending migrations/*.up.sql in filename order, returning how
// many it applied. It is safe to call from several processes at once.
func Apply(ctx context.Context, databaseURL string) (int, error) {
	cfg, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		return 0, fmt.Errorf("parse database URL: %w", err)
	}
	// migration files carry several statements, which the extended protocol
	// cannot prepare; the simple protocol can
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return 0, fmt.Errorf("connect for migrations: %w", err)
	}
	defer conn.Close(context.Background())

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", advisoryLockKey); err != nil {
		return 0, fmt.Errorf("take migration lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", advisoryLockKey)
	}()

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		return 0, fmt.Errorf("create schema_migrations: %w", err)
	}

	names, err := fs.Glob(files, "*.up.sql")
	if err != nil {
		return 0, fmt.Errorf("list embedded migrations: %w", err)
	}
	sort.Strings(names)

	applied := 0
	for _, name := range names {
		version := strings.TrimSuffix(name, ".up.sql")
		var done bool
		if err := conn.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, version).
			Scan(&done); err != nil {
			return applied, fmt.Errorf("check migration %s: %w", version, err)
		}
		if done {
			continue
		}
		if err := applyOne(ctx, conn, version, name); err != nil {
			return applied, err
		}
		applied++
	}
	return applied, nil
}

// applyOne runs one migration and its bookkeeping row in a single
// transaction, like scripts/migrate.sh: the file's own BEGIN/COMMIT lines
// are stripped because the wrapper supplies them.
func applyOne(ctx context.Context, conn *pgx.Conn, version, name string) error {
	raw, err := files.ReadFile(name)
	if err != nil {
		return fmt.Errorf("read migration %s: %w", version, err)
	}
	steps := []string{"BEGIN", stripTransactions(string(raw))}
	for _, step := range steps {
		if _, err := conn.Exec(ctx, step); err != nil {
			_, _ = conn.Exec(ctx, "ROLLBACK")
			return fmt.Errorf("apply %s: %w", version, err)
		}
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO schema_migrations (version) VALUES ($1)`, version); err != nil {
		_, _ = conn.Exec(ctx, "ROLLBACK")
		return fmt.Errorf("record %s: %w", version, err)
	}
	if _, err := conn.Exec(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit %s: %w", version, err)
	}
	return nil
}

// stripTransactions drops the BEGIN/COMMIT lines exactly like the sed in
// scripts/migrate.sh: the transaction wrapper is added around them instead.
func stripTransactions(sql string) string {
	kept := make([]string, 0, 64)
	for _, line := range strings.Split(sql, "\n") {
		switch strings.TrimRight(line, " \t\r") {
		case "BEGIN;", "COMMIT;":
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}
