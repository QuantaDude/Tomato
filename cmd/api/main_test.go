package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
