package seed

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/platform/postgres"
	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
)

// The harness gives every seed integration test its own PostgreSQL schema and
// its own Redis logical database, so no test ever writes the public schema
// or the application's Redis DB 0.
type harness struct {
	schema string
	admin  *pgxpool.Pool   // schema lifecycle only, no search_path
	pool   *pgxpool.Pool   // search_path = schema on every connection
	redis  *goredis.Client // seed-test logical DB, or nil without an address
}

// newHarness creates the unique schema, applies the real migrations/ files to
// it and registers the teardown that drops it, even when a later step fails.
// Every setup error is fatal — there is no fallback to the public schema.
func newHarness(t *testing.T) *harness {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	ctx := context.Background()

	h := &harness{schema: "seedtest_" + strings.ReplaceAll(uuid.NewString(), "-", "")}
	admin, err := postgres.Open(ctx, databaseURL)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	h.admin = admin
	if err := createSchema(ctx, admin, h.schema); err != nil {
		admin.Close()
		t.Fatalf("create isolated schema %q: %v\n"+
			"the role in TEST_DATABASE_URL needs CREATE privilege on its database for this test;"+
			" point TEST_DATABASE_URL at a scratch database you own", h.schema, err)
	}
	// registered this early so a Fatalf below still drops the schema
	t.Cleanup(func() { h.close(t) })

	migrations, err := newSchemaPool(ctx, databaseURL, h.schema, true)
	if err != nil {
		t.Fatalf("open migration pool: %v", err)
	}
	applyMigrations(ctx, t, migrations)
	migrations.Close()

	h.pool, err = newSchemaPool(ctx, databaseURL, h.schema, false)
	if err != nil {
		t.Fatalf("open test pool: %v", err)
	}
	h.redis = openTestRedis(ctx, t)
	return h
}

// close tears the resources down in dependency order and reports leftovers as
// test errors, never silently: a schema or Redis members that survive a
// passing run mean the cleanup failed and the test must not look green.
func (h *harness) close(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if h.pool != nil {
		h.pool.Close()
	}
	if h.redis != nil {
		members := make([]any, 0, len(riders))
		for _, r := range riders {
			members = append(members, r.id.String())
		}
		if err := h.redis.ZRem(ctx, ridersSeenKey, members...).Err(); err != nil {
			t.Errorf("cleanup riders:seen in the test Redis DB: %v", err)
		}
		if err := h.redis.ZRem(ctx, ridersGeoKey, members...).Err(); err != nil {
			t.Errorf("cleanup riders:geo in the test Redis DB: %v", err)
		}
		h.redis.Close()
	}
	if h.admin != nil {
		if err := dropSchema(ctx, h.admin, h.schema); err != nil {
			t.Errorf("drop isolated schema %q — remove it manually with "+
				"DROP SCHEMA %s CASCADE: %v", h.schema, h.schema, err)
		}
		h.admin.Close()
	}
}

var schemaNameRE = regexp.MustCompile(`^[a-z0-9_]+$`)

func createSchema(ctx context.Context, admin *pgxpool.Pool, schema string) error {
	if !schemaNameRE.MatchString(schema) {
		return fmt.Errorf("schema name %q is not a plain identifier", schema)
	}
	_, err := admin.Exec(ctx, "CREATE SCHEMA "+schema)
	return err
}

func dropSchema(ctx context.Context, admin *pgxpool.Pool, schema string) error {
	if !schemaNameRE.MatchString(schema) {
		return fmt.Errorf("schema name %q is not a plain identifier", schema)
	}
	_, err := admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	return err
}

// newSchemaPool builds a pool whose every connection resolves unqualified
// names in the isolated schema (search_path); the migration pool runs the
// simple protocol because migration files carry several statements each.
func newSchemaPool(ctx context.Context, databaseURL, schema string, simple bool) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse TEST_DATABASE_URL: %w", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	if simple {
		cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pool for schema %s: %w", schema, err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping pool for schema %s: %w", schema, err)
	}
	return pool, nil
}

// repoRoot walks up from this source file to the directory holding go.mod,
// so the migrations load from the real tree whatever the working directory
// of the test run is.
func repoRoot(t *testing.T) string {
	t.Helper()
	var dir string
	if _, file, _, ok := runtime.Caller(0); ok {
		dir = filepath.Dir(file)
	} else {
		wd, err := os.Getwd()
		if err != nil {
			t.Fatalf("get working directory: %v", err)
		}
		dir = wd
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("cannot locate the repository root: no go.mod above " + dir)
		}
		dir = parent
	}
}

// applyMigrations replays the real migrations/*.up.sql into the schema in
// the order and transaction shape of scripts/migrate.sh: one transaction
// per migration including its schema_migrations row; SQL is never copied.
func applyMigrations(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repoRoot(t), "migrations", "*.up.sql"))
	if err != nil {
		t.Fatalf("glob migrations: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("no migrations/*.up.sql found under the repository root")
	}
	sort.Strings(files)
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	for _, file := range files {
		version := strings.TrimSuffix(filepath.Base(file), ".up.sql")
		var applied bool
		if err := pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, version).
			Scan(&applied); err != nil {
			t.Fatalf("check migration %s: %v", version, err)
		}
		if applied {
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read migration %s: %v", version, err)
		}
		err = postgres.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, stripTransactions(string(raw))); err != nil {
				return fmt.Errorf("apply %s: %w", version, err)
			}
			_, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, version)
			return err
		})
		if err != nil {
			t.Fatalf("migration %s: %v", version, err)
		}
	}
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

// openTestRedis connects to the logical database reserved for seed tests,
// TEST_SEED_REDIS_DB (default 15); db 0 is never selected and nothing is
// ever flushed. Returns nil when no Redis address is configured.
func openTestRedis(ctx context.Context, t *testing.T) *goredis.Client {
	t.Helper()
	addr := firstEnv("TEST_SEED_REDIS_ADDR", "TEST_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		return nil
	}
	db := 15
	if raw := os.Getenv("TEST_SEED_REDIS_DB"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			t.Fatalf("TEST_SEED_REDIS_DB = %q: must be a non-negative integer", raw)
		}
		db = parsed
	}
	client, err := redisplatform.Open(ctx, addr, "", db)
	if err != nil {
		t.Fatalf("open seed-test Redis db %d at %s: %v (the test needs a "+
			"SELECTable logical database; it never uses db 0)", db, addr, err)
	}
	return client
}

func firstEnv(names ...string) string {
	for _, name := range names {
		if v := os.Getenv(name); v != "" {
			return v
		}
	}
	return ""
}
