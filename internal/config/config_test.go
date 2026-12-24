package config

import (
	"strings"
	"testing"
)

// Long enough to satisfy the length check, and not the published value.
const realSecret = "a-real-operations-secret-with-plenty-of-entropy-1234"
const realPassword = "a-real-admin-password"

func setMinimalEnv(t *testing.T, appEnv string) {
	t.Helper()
	// an empty APP_ENV behaves exactly like an unset one in os.Getenv
	for _, key := range []string{"APP_ENV", "JWT_SECRET", "ADMIN_PASSWORD",
		"ADMIN_EMAIL", "DATABASE_URL", "REDIS_ADDR", "HTTP_ADDR",
		"WEBHOOK_SECRET", "DEFAULT_LAT", "DEFAULT_LNG", "REDIS_DB",
		"DEFAULT_RIDER_CAPACITY", "EVAL_ENABLED", "RUN_WORKER", "LOG_LEVEL"} {
		t.Setenv(key, "")
	}
	t.Setenv("APP_ENV", appEnv)
	t.Setenv("WEBHOOK_SECRET", "whsec_config_test")
}

func TestLoadRefusesPublishedSecretsOutsideDevelopment(t *testing.T) {
	cases := []struct {
		name    string
		appEnv  string
		jwt     string
		admin   string
		wantErr string
	}{
		{"production with published JWT secret", "production", PublishedJWTSecret, realPassword, "JWT_SECRET"},
		{"production with default admin password", "production", realSecret, DefaultAdminPassword, "ADMIN_PASSWORD"},
		{"unset APP_ENV is strict", "", realSecret, DefaultAdminPassword, "ADMIN_PASSWORD"},
		{"staging is strict too", "staging", PublishedJWTSecret, realPassword, "JWT_SECRET"},
		{"development allows the published values", "development", PublishedJWTSecret, DefaultAdminPassword, ""},
		{"test allows the published values", "test", PublishedJWTSecret, DefaultAdminPassword, ""},
		{"production with real values boots", "production", realSecret, realPassword, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setMinimalEnv(t, tc.appEnv)
			t.Setenv("JWT_SECRET", tc.jwt)
			t.Setenv("ADMIN_PASSWORD", tc.admin)

			_, err := Load()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Load() error = %v, want none", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Load() error = %v, want it to mention %q", err, tc.wantErr)
			}
		})
	}
}

func TestIsDevelopmentEnv(t *testing.T) {
	for _, yes := range []string{"development", "Development", " dev ", "test", "TESTING"} {
		if !IsDevelopmentEnv(yes) {
			t.Errorf("IsDevelopmentEnv(%q) = false, want true", yes)
		}
	}
	for _, no := range []string{"", "production", "staging", "prod", "banana"} {
		if IsDevelopmentEnv(no) {
			t.Errorf("IsDevelopmentEnv(%q) = true, want false", no)
		}
	}
}

// RUN_WORKER defaults to false: two processes stay the default shape.
func TestLoadParsesRunWorker(t *testing.T) {
	setMinimalEnv(t, "development")
	t.Setenv("JWT_SECRET", realSecret)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.RunWorker {
		t.Fatal("RunWorker defaults to true, want false")
	}

	t.Setenv("RUN_WORKER", "true")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() with RUN_WORKER=true error = %v", err)
	}
	if !cfg.RunWorker {
		t.Fatal("RunWorker = false after RUN_WORKER=true")
	}

	t.Setenv("RUN_WORKER", "maybe")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "RUN_WORKER") {
		t.Fatalf("Load() with RUN_WORKER=maybe error = %v, want a RUN_WORKER error", err)
	}
}
