package config

import (
	"strings"
	"testing"
	"time"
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

// The dispatch knobs must parse, default sanely and reject nonsense:
// they decide offer windows and the ignore cooldown (section 7).
func TestLoadParsesDispatchSettings(t *testing.T) {
	setMinimalEnv(t, "development")
	t.Setenv("JWT_SECRET", realSecret)
	t.Setenv("OFFER_TTL", "45s")
	t.Setenv("DISPATCH_RINGS_KM", "1,3,5")
	t.Setenv("IGNORE_COOLDOWN_BASE", "90s")
	t.Setenv("IGNORE_COOLDOWN_MAX", "5m")
	t.Setenv("DISPATCH_MAX_WAIT", "3m")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.OfferTTL != 45*time.Second {
		t.Fatalf("OfferTTL = %v, want 45s", cfg.OfferTTL)
	}
	if want := []float64{1, 3, 5}; len(cfg.DispatchRingsKm) != 3 || cfg.DispatchRingsKm[0] != 1 {
		t.Fatalf("DispatchRingsKm = %v, want %v", cfg.DispatchRingsKm, want)
	}
	if cfg.IgnoreCooldownBase != 90*time.Second || cfg.IgnoreCooldownMax != 5*time.Minute {
		t.Fatalf("cooldowns = %v/%v, want 90s/5m", cfg.IgnoreCooldownBase, cfg.IgnoreCooldownMax)
	}
	if cfg.DispatchMaxWait != 3*time.Minute {
		t.Fatalf("DispatchMaxWait = %v, want 3m", cfg.DispatchMaxWait)
	}

	// defaults: one 5 km ring, 30 s offers, 30s..10m cooldown, 10m max wait
	for _, key := range []string{"OFFER_TTL", "DISPATCH_RINGS_KM", "IGNORE_COOLDOWN_BASE", "IGNORE_COOLDOWN_MAX", "DISPATCH_MAX_WAIT"} {
		t.Setenv(key, "")
	}
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() defaults error = %v", err)
	}
	if cfg.OfferTTL != 30*time.Second || len(cfg.DispatchRingsKm) != 1 || cfg.DispatchRingsKm[0] != 5 {
		t.Fatalf("defaults = %v/%v", cfg.OfferTTL, cfg.DispatchRingsKm)
	}
	if cfg.IgnoreCooldownBase != 30*time.Second || cfg.IgnoreCooldownMax != 10*time.Minute {
		t.Fatalf("cooldown defaults = %v/%v, want 30s/10m", cfg.IgnoreCooldownBase, cfg.IgnoreCooldownMax)
	}
	if cfg.DispatchMaxWait != 10*time.Minute {
		t.Fatalf("DispatchMaxWait default = %v, want 10m", cfg.DispatchMaxWait)
	}

	// nonsense is refused at boot, not silently half-configured
	t.Setenv("DISPATCH_RINGS_KM", "soon,5")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "DISPATCH_RINGS_KM") {
		t.Fatalf("rings with a non-number error = %v, want a DISPATCH_RINGS_KM error", err)
	}
	t.Setenv("DISPATCH_RINGS_KM", "5")
	t.Setenv("IGNORE_COOLDOWN_MAX", "20s")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "IGNORE_COOLDOWN_MAX") {
		t.Fatalf("max below base error = %v, want an IGNORE_COOLDOWN_MAX error", err)
	}
	t.Setenv("IGNORE_COOLDOWN_MAX", "10m")
	t.Setenv("DISPATCH_MAX_WAIT", "soon")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "DISPATCH_MAX_WAIT") {
		t.Fatalf("max wait with a non-duration error = %v, want a DISPATCH_MAX_WAIT error", err)
	}
	t.Setenv("DISPATCH_MAX_WAIT", "-5m")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "DISPATCH_MAX_WAIT") {
		t.Fatalf("negative max wait error = %v, want a DISPATCH_MAX_WAIT error", err)
	}
}
