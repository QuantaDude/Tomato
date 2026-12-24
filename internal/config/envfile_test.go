package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeTempEnv(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp .env: %v", err)
	}
	return path
}

// .env values must survive without shell interpretation — that is exactly
// what the old `sh -c '. ./.env'` sourcing broke.
func TestApplyDotEnvParsesLiteralValues(t *testing.T) {
	t.Setenv("ENVFILE_PLAIN", "")
	t.Setenv("ENVFILE_SPACED", "")
	t.Setenv("ENVFILE_DOLLAR", "")
	t.Setenv("ENVFILE_EQUALS", "")
	t.Setenv("ENVFILE_DQUOTED", "")
	t.Setenv("ENVFILE_SQUOTED", "")
	t.Setenv("ENVFILE_EMPTY", "")
	t.Setenv("ENVFILE_URL", "")

	path := writeTempEnv(t, `# a comment line
ENVFILE_PLAIN=value
ENVFILE_SPACED=a value with spaces
ENVFILE_DOLLAR=$HOME and ${PWD}
ENVFILE_EQUALS=a=b and # not a comment
ENVFILE_DQUOTED="double quoted value"
ENVFILE_SQUOTED='single quoted value'
ENVFILE_EMPTY=
ENVFILE_URL=postgres://tomato:tom@127.0.0.1:5433/tomato?sslmode=disable
# trailing comment
`)
	if err := ApplyDotEnv(path); err != nil {
		t.Fatalf("ApplyDotEnv() error = %v", err)
	}

	want := map[string]string{
		"ENVFILE_PLAIN":   "value",
		"ENVFILE_SPACED":  "a value with spaces",
		"ENVFILE_DOLLAR":  "$HOME and ${PWD}",
		"ENVFILE_EQUALS":  "a=b and # not a comment",
		"ENVFILE_DQUOTED": "double quoted value",
		"ENVFILE_SQUOTED": "single quoted value",
		"ENVFILE_EMPTY":   "",
		"ENVFILE_URL":     "postgres://tomato:tom@127.0.0.1:5433/tomato?sslmode=disable",
	}
	for key, expected := range want {
		if got := os.Getenv(key); got != expected {
			t.Errorf("%s = %q, want %q", key, got, expected)
		}
	}
}

// The real environment always wins; a missing file is a no-op; a broken
// line is an error instead of a silently skipped variable.
func TestApplyDotEnvPrecedenceAndErrors(t *testing.T) {
	t.Setenv("ENVFILE_PRECEDENCE", "from-environment")
	path := writeTempEnv(t, "ENVFILE_PRECEDENCE=from-file\nENVFILE_FRESH=from-file\n")
	if err := ApplyDotEnv(path); err != nil {
		t.Fatalf("ApplyDotEnv() error = %v", err)
	}
	if got := os.Getenv("ENVFILE_PRECEDENCE"); got != "from-environment" {
		t.Fatalf("precedence: %q, want the environment value", got)
	}
	if got := os.Getenv("ENVFILE_FRESH"); got != "from-file" {
		t.Fatalf("fresh variable: %q, want from-file", got)
	}

	if err := ApplyDotEnv(filepath.Join(t.TempDir(), "absent.env")); err != nil {
		t.Fatalf("missing file: error = %v, want nil", err)
	}

	broken := writeTempEnv(t, "VALID=1\nthis line has no equals sign\n")
	if err := ApplyDotEnv(broken); err == nil {
		t.Fatal("malformed line accepted")
	}
	badKey := writeTempEnv(t, "1INVALID=x\n")
	if err := ApplyDotEnv(badKey); err == nil {
		t.Fatal("invalid key accepted")
	}
}
