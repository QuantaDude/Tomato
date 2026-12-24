package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/config"
	"github.com/quantadude/tomato/internal/platform/postgres"
)

// `make api` runs cmd/api with no shell sourcing .env, so the binary itself
// must read it: a value only the file carries (a database host that cannot
// resolve) has to reach the configuration and stop startup right there.
func TestMainReadsDotEnvBeforeConfig(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not in PATH; cannot build cmd/api")
	}
	bin := filepath.Join(t.TempDir(), "api")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build cmd/api: %v\n%s", err, out)
	}

	dir := t.TempDir()
	dotenv := "APP_ENV=development\n" +
		"DATABASE_URL=postgres://tomato:tomato@dotenv-marker-host.invalid:5432/tomato?sslmode=disable\n" +
		"JWT_SECRET=test-secret-that-is-long-enough-32\n" +
		"WEBHOOK_SECRET=whsec_test\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(dotenv), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	run := exec.Command(bin)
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
}

// startWorker must stop cleanly with the context: worker.Run returns
// after a cancellation, so the API's shutdown is never blocked. It
// boots against a throwaway empty database (see emptyWorkerDatabaseURL).
func TestStartWorkerStopsWithTheContext(t *testing.T) {
	addr := firstSetEnv("TEST_API_REDIS_ADDR", "TEST_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping in-process worker test")
	}
	// logical database 11: away from db 0 (app), 12 (worker), 13 (httpapi),
	// 14 (riders) and 15 (seed)
	cfg := config.Config{
		RedisAddr:   addr,
		RedisDB:     11,
		DatabaseURL: emptyWorkerDatabaseURL(t),
	}
	logs := make(chan string, 16)
	logger := slog.New(slog.NewJSONHandler(&channelWriter{logs}, nil))

	ctx, cancel := context.WithCancel(context.Background())
	done := startWorker(ctx, cfg, logger)

	// cancelling during boot would race the connection; wait for the
	// worker to announce itself, the way a long-lived process would
	bootDeadline := time.After(10 * time.Second)
	for started := false; !started; {
		select {
		case line := <-logs:
			started = strings.Contains(line, "worker started")
		case <-bootDeadline:
			t.Fatal("in-process worker never started")
		}
	}
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("startWorker returned %v, want nil after cancel", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("startWorker did not stop after the context was cancelled")
	}
}

// channelWriter hands each log line to the test as it is emitted.
type channelWriter struct{ out chan string }

func (w *channelWriter) Write(p []byte) (int, error) {
	w.out <- string(p)
	return len(p), nil
}

func firstSetEnv(names ...string) string {
	for _, name := range names {
		if v := os.Getenv(name); v != "" {
			return v
		}
	}
	return ""
}

// emptyWorkerDatabaseURL creates a database with no schema for the
// in-process worker: the reconciler's queries fail harmlessly instead
// of dispatching other tests' orders. Dropped when the test is done.
func emptyWorkerDatabaseURL(t *testing.T) string {
	t.Helper()
	base := firstSetEnv("TEST_DATABASE_URL", "DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping in-process worker test")
	}
	parsed, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	name := "worker_boot_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	admin, err := postgres.Open(context.Background(), base)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	if _, err := admin.Exec(context.Background(), "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create worker boot database: %v", err)
	}
	admin.Close()
	t.Cleanup(func() {
		closer, err := postgres.Open(context.Background(), base)
		if err != nil {
			return
		}
		defer closer.Close()
		_, _ = closer.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name)
	})
	parsed.Path = "/" + name
	return parsed.String()
}

// A worker that fails at startup - while the context is still live -
// must exit the process non-zero instead of serving a half-running
// deployment.
func TestAwaitExitFailsOnWorkerStartupError(t *testing.T) {
	serverErr := make(chan error, 1)
	workerDone := make(chan error, 1)
	workerDone <- fmt.Errorf("connect sweeper Redis: ping Redis: connection refused")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))

	if code := awaitExit(&http.Server{}, serverErr, workerDone, ctx, logger); code != 1 {
		t.Fatalf("awaitExit = %d, want 1 on a worker startup failure", code)
	}
}

// A worker that returns because the signal cancelled the context is the
// normal shutdown, not a failure: exit 0 either way the select breaks
// the tie between the two ready cases.
func TestAwaitExitWorkerStopsWithTheSignal(t *testing.T) {
	serverErr := make(chan error, 1)
	workerDone := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	workerDone <- nil
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))

	if code := awaitExit(&http.Server{}, serverErr, workerDone, ctx, logger); code != 0 {
		t.Fatalf("awaitExit = %d, want 0 when the worker stops with the signal", code)
	}
}
