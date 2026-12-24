package migrations

import (
	"context"
	"net/url"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quantadude/tomato/internal/platform/postgres"
)

// withTempSchema creates a private schema and returns a pool bound to it
// plus the URL Apply must use to reach the same schema: the options
// parameter sets search_path the way libpq clients expect.
func withTempSchema(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	schema := "migrtest_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	admin, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	t.Cleanup(admin.Close)
	if _, err := admin.Exec(context.Background(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Errorf("drop schema: %v", err)
		}
	})

	optionsURL := databaseURL
	separator := "?"
	if strings.Contains(optionsURL, "?") {
		separator = "&"
	}
	optionsURL += separator + "options=" + url.QueryEscape("-csearch_path="+schema)

	pool, err := postgres.Open(context.Background(), optionsURL)
	if err != nil {
		t.Fatalf("open schema pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, optionsURL
}

func TestApplyBuildsTheSchemaAndIsIdempotent(t *testing.T) {
	t.Parallel()
	pool, schemaURL := withTempSchema(t)

	applied, err := Apply(context.Background(), schemaURL)
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	want := embeddedUpFiles()
	if applied != len(want) {
		t.Fatalf("first Apply() applied = %d, want %d", applied, len(want))
	}

	// every version recorded once, exactly as scripts/migrate.sh names them
	rows, err := pool.Query(context.Background(),
		`SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			t.Fatalf("scan version: %v", err)
		}
		got = append(got, version)
	}
	var wantVersions []string
	for _, name := range want {
		wantVersions = append(wantVersions, strings.TrimSuffix(name, ".up.sql"))
	}
	if strings.Join(got, ",") != strings.Join(wantVersions, ",") {
		t.Fatalf("schema_migrations = %v, want %v", got, wantVersions)
	}

	// the schema the application needs exists in the private namespace
	for _, table := range []string{"users", "customers", "restaurants", "riders",
		"orders", "offers", "order_events", "payment_events"} {
		var exists bool
		if err := pool.QueryRow(context.Background(),
			`SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil || !exists {
			t.Fatalf("table %s missing (err = %v)", table, err)
		}
	}

	// a second run applies nothing and changes nothing
	again, err := Apply(context.Background(), schemaURL)
	if err != nil {
		t.Fatalf("second Apply() error = %v", err)
	}
	if again != 0 {
		t.Fatalf("second Apply() applied = %d, want 0", again)
	}
}

// TestApplySkipsVersionsMigrateShRecorded proves the two paths share
// bookkeeping: a version the shell script already wrote is never re-applied.
func TestApplySkipsVersionsMigrateShRecorded(t *testing.T) {
	t.Parallel()
	pool, schemaURL := withTempSchema(t)

	// replicate migrate.sh for the first migration: bookkeeping table, one
	// transaction with the body and the version row
	raw, err := files.ReadFile("000001_init.up.sql")
	if err != nil {
		t.Fatalf("read first migration: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `CREATE TABLE IF NOT EXISTS schema_migrations (
		version TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	if err := postgres.WithTx(context.Background(), pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, stripTransactions(string(raw))); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ('000001_init')`)
		return err
	}); err != nil {
		t.Fatalf("apply first migration like migrate.sh: %v", err)
	}

	applied, err := Apply(context.Background(), schemaURL)
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if want := len(embeddedUpFiles()) - 1; applied != want {
		t.Fatalf("Apply() applied = %d, want %d (all but the first)", applied, want)
	}

	var count int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM schema_migrations WHERE version = '000001_init'`).Scan(&count); err != nil {
		t.Fatalf("count 000001_init rows: %v", err)
	}
	if count != 1 {
		t.Fatalf("000001_init recorded %d times, want 1", count)
	}
}

// TestApplyWaitsForTheAdvisoryLock: another session holding the lock makes
// Apply block until its context dies rather than racing on the schema.
func TestApplyWaitsForTheAdvisoryLock(t *testing.T) {
	t.Parallel()
	_, schemaURL := withTempSchema(t)

	blocker, err := pgx.Connect(context.Background(), schemaURL)
	if err != nil {
		t.Fatalf("connect blocker: %v", err)
	}
	defer blocker.Close(context.Background())
	if _, err := blocker.Exec(context.Background(), "SELECT pg_advisory_lock($1)", advisoryLockKey); err != nil {
		t.Fatalf("take lock: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := Apply(ctx, schemaURL); err == nil {
		t.Fatal("Apply() succeeded while another session held the lock")
	}
	if elapsed := time.Since(started); elapsed < 400*time.Millisecond {
		t.Fatalf("Apply() gave up after %v; it should have waited for the lock", elapsed)
	}
}

// embeddedUpFiles lists the embedded migration files in sorted order.
func embeddedUpFiles() []string {
	entries, err := files.ReadDir(".")
	if err != nil {
		panic("read embedded migrations: " + err.Error())
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".up.sql") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	return names
}
