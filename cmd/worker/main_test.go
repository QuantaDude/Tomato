package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/platform/postgres"
)

// The worker's first act must be the schema: bootSchema brings every
// embedded migration up before the first task can run, and a second boot
// alongside the API applies nothing new.
func TestBootSchemaAppliesEveryMigrationOnce(t *testing.T) {
	t.Parallel()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}

	// a private schema per run, bound the same way the migrations tests
	// bind it: search_path on every pooled connection
	schema := "workerboot_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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

	schemaURL := databaseURL
	separator := "?"
	if strings.Contains(schemaURL, "?") {
		separator = "&"
	}
	schemaURL += separator + "options=" + url.QueryEscape("-csearch_path="+schema)
	pool, err := postgres.Open(context.Background(), schemaURL)
	if err != nil {
		t.Fatalf("open schema pool: %v", err)
	}
	t.Cleanup(pool.Close)

	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	applied, err := bootSchema(context.Background(), schemaURL, logger)
	if err != nil {
		t.Fatalf("bootSchema() error = %v", err)
	}
	if applied == 0 {
		t.Fatal("bootSchema() applied = 0, want every embedded migration")
	}
	var recorded int
	if err := pool.QueryRow(context.Background(),
		"SELECT count(*) FROM schema_migrations").Scan(&recorded); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if applied != recorded {
		t.Fatalf("bootSchema() applied = %d, schema_migrations rows = %d, want equal", applied, recorded)
	}

	// a worker booting next to the API: the advisory lock serializes them
	// and the second run finds every version already recorded
	again, err := bootSchema(context.Background(), schemaURL, logger)
	if err != nil {
		t.Fatalf("second bootSchema() error = %v", err)
	}
	if again != 0 {
		t.Fatalf("second bootSchema() applied = %d, want 0", again)
	}
}

// `make worker` runs cmd/worker with no shell sourcing .env, so the binary
// itself must read it: a database host only the file carries has to reach
// the boot, where the migrations fail on it before Redis is ever touched.
func TestMainReadsDotEnvBeforeConfig(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not in PATH; cannot build cmd/worker")
	}
	bin := filepath.Join(t.TempDir(), "worker")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build cmd/worker: %v\n%s", err, out)
	}

	dir := t.TempDir()
	dotenv := "APP_ENV=development\n" +
		"DATABASE_URL=postgres://tomato:tomato@dotenv-marker-host.invalid:5432/tomato?sslmode=disable\n" +
		"JWT_SECRET=test-secret-that-is-long-enough-32\n" +
		"WEBHOOK_SECRET=whsec_test\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(dotenv), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	run := exec.CommandContext(ctx, bin)
	run.Dir = dir
	// a minimal environment: nothing but the .env file may set the config
	run.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir}
	var out bytes.Buffer
	run.Stdout = &out
	run.Stderr = &out
	if err := run.Run(); err == nil {
		t.Fatalf("startup should fail on the unresolvable host; output:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "dotenv-marker-host.invalid") {
		t.Fatalf("output does not carry the .env marker value, so .env was not applied:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "apply database migrations") {
		t.Fatalf("boot did not reach the migrations before anything else:\n%s", out.String())
	}
}
