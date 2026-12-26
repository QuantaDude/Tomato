package config

import (
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/quantadude/tomato/internal/support"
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
		"DEFAULT_RIDER_CAPACITY", "EVAL_ENABLED", "RUN_WORKER", "LOG_LEVEL",
		"LLM_API_KEY", "LLM_MODEL", "APP_TIMEZONE", "CORS_ALLOWED_ORIGINS"} {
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

// The display zone for support times: an IANA name, defaulted to the
// deployment's own clock, with tzdata embedded (DECISIONS 75).
func TestLoadParsesTimezone(t *testing.T) {
	setMinimalEnv(t, "development")
	t.Setenv("JWT_SECRET", realSecret)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load(): %v", err)
	}
	if cfg.Timezone == nil || cfg.Timezone.String() != DefaultTimezone {
		t.Fatalf("default zone = %v, want %s", cfg.Timezone, DefaultTimezone)
	}

	t.Setenv("APP_TIMEZONE", "Europe/Berlin")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() with a custom zone: %v", err)
	}
	if cfg.Timezone == nil || cfg.Timezone.String() != "Europe/Berlin" {
		t.Fatalf("zone = %v, want Europe/Berlin", cfg.Timezone)
	}

	t.Setenv("APP_TIMEZONE", "Mars/Olympus")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "APP_TIMEZONE") {
		t.Fatalf("Load() error = %v, want it to mention APP_TIMEZONE", err)
	}
}

// The browser origins the API answers cross-origin: the deployment's two
// hosts by default, canonicalized so the Origin header always matches.
func TestLoadParsesCORSOrigins(t *testing.T) {
	setMinimalEnv(t, "development")
	t.Setenv("JWT_SECRET", realSecret)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load(): %v", err)
	}
	want := []string{"https://roop-dev.space", "https://app.roop-dev.space"}
	if got := cfg.CORSAllowedOrigins; !slicesEqual(got, want) {
		t.Fatalf("default origins = %v, want %v", got, want)
	}

	t.Setenv("CORS_ALLOWED_ORIGINS", " https://a.example:8443/, HTTP://localhost:3000, https://a.example:8443")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() with a custom list: %v", err)
	}
	if got := cfg.CORSAllowedOrigins; !slicesEqual(got, []string{"https://a.example:8443", "http://localhost:3000"}) {
		t.Fatalf("origins = %v, want the canonical, deduplicated list", got)
	}

	// the default port is folded away: the Origin header omits it
	t.Setenv("CORS_ALLOWED_ORIGINS", "https://roop-dev.space:443")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() with a default port: %v", err)
	}
	if got := cfg.CORSAllowedOrigins; !slicesEqual(got, []string{"https://roop-dev.space"}) {
		t.Fatalf("origins = %v, want the port folded away", got)
	}

	for _, bad := range []string{
		"https://roop-dev.space/docs", "roop-dev.space", "ftp://roop-dev.space",
		"https://user@roop-dev.space", "https://roop-dev.space?x=1", ",",
	} {
		t.Setenv("CORS_ALLOWED_ORIGINS", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "CORS_ALLOWED_ORIGINS") {
			t.Fatalf("Load() with %q error = %v, want a CORS_ALLOWED_ORIGINS error", bad, err)
		}
	}
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestLoadParsesLLMSettings(t *testing.T) {
	setMinimalEnv(t, "development")
	t.Setenv("JWT_SECRET", realSecret)

	// no key at all: template answers only, and the app still boots
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load without an LLM key: %v", err)
	}
	if cfg.LLMAPIKey != "" || cfg.LLMModel != support.DefaultModel {
		t.Fatalf("defaults = key %q model %q, want empty and %q",
			cfg.LLMAPIKey, cfg.LLMModel, support.DefaultModel)
	}

	t.Setenv("LLM_API_KEY", "an-ops-key")
	t.Setenv("LLM_MODEL", "gemini-3.8-flash")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load with an LLM key: %v", err)
	}
	if cfg.LLMAPIKey != "an-ops-key" || cfg.LLMModel != "gemini-3.8-flash" {
		t.Fatalf("loaded = key %q model %q", cfg.LLMAPIKey, cfg.LLMModel)
	}

	t.Setenv("LLM_MODEL", "not a model id")
	if _, err := Load(); err == nil {
		t.Fatal("Load should refuse a model id with whitespace or slashes")
	}
}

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

	// defaults: one 5 km ring, 30 s offers, 30s..10m cooldown, 1h max wait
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
	if cfg.DispatchMaxWait != time.Hour {
		t.Fatalf("DispatchMaxWait default = %v, want 1h", cfg.DispatchMaxWait)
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

func TestLoadParsesRateLimitSettings(t *testing.T) {
	setMinimalEnv(t, "development")
	t.Setenv("JWT_SECRET", realSecret)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load(): %v", err)
	}
	if !cfg.RateLimitEnabled || cfg.RateRiderPerSec != 100 || cfg.RateUserPerSec != 100 ||
		cfg.RateSupportPerMin != 20 || cfg.RateLoginPerMin != 30 || cfg.RateRegisterPerMin != 30 {
		t.Fatalf("defaults = %v, want limiting on with the generous windows", cfg)
	}
	if cfg.TrustedProxies != nil {
		t.Fatalf("default TrustedProxies = %v, want none", cfg.TrustedProxies)
	}

	t.Setenv("RATE_LIMIT_ENABLED", "false")
	t.Setenv("RATE_LIMIT_RIDER_PER_SEC", "10")
	t.Setenv("RATE_LIMIT_USER_PER_SEC", "5")
	t.Setenv("RATE_LIMIT_SUPPORT_PER_MIN", "12")
	t.Setenv("RATE_LIMIT_LOGIN_PER_MIN", "10")
	t.Setenv("RATE_LIMIT_REGISTER_PER_MIN", "8")
	t.Setenv("TRUSTED_PROXIES", "10.0.0.7, 192.168.0.0/16")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() with custom knobs: %v", err)
	}
	if cfg.RateLimitEnabled || cfg.RateRiderPerSec != 10 || cfg.RateUserPerSec != 5 ||
		cfg.RateSupportPerMin != 12 || cfg.RateLoginPerMin != 10 || cfg.RateRegisterPerMin != 8 {
		t.Fatalf("custom knobs = %+v", cfg)
	}
	want := []netip.Prefix{netip.MustParsePrefix("10.0.0.7/32"), netip.MustParsePrefix("192.168.0.0/16")}
	if len(cfg.TrustedProxies) != 2 || cfg.TrustedProxies[0] != want[0] || cfg.TrustedProxies[1] != want[1] {
		t.Fatalf("TrustedProxies = %v, want %v", cfg.TrustedProxies, want)
	}

	t.Setenv("RATE_LIMIT_RIDER_PER_SEC", "soon")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "RATE_LIMIT_RIDER_PER_SEC") {
		t.Fatalf("non-integer limit error = %v, want a RATE_LIMIT_RIDER_PER_SEC error", err)
	}
	t.Setenv("RATE_LIMIT_RIDER_PER_SEC", "-1")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "RATE_LIMIT_RIDER_PER_SEC") {
		t.Fatalf("negative limit error = %v, want a RATE_LIMIT_RIDER_PER_SEC error", err)
	}
	t.Setenv("RATE_LIMIT_RIDER_PER_SEC", "")
	t.Setenv("TRUSTED_PROXIES", "not-an-ip")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "TRUSTED_PROXIES") {
		t.Fatalf("bad proxy entry error = %v, want a TRUSTED_PROXIES error", err)
	}
}

// TestLoadSucceedsWithEveryEnvExampleValue: the published .env.example
// is the bootable shape operators copy, so every value in it must Load.
func TestLoadSucceedsWithEveryEnvExampleValue(t *testing.T) {
	setMinimalEnv(t, "development")
	raw, err := os.ReadFile("../../.env.example")
	if err != nil {
		t.Fatalf("read .env.example: %v", err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf(".env.example line %q is not KEY=VALUE", line)
		}
		t.Setenv(key, strings.TrimSpace(value))
	}
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() with every .env.example value: %v", err)
	}
	// the metres the example ships parse as metres, never through the
	// kilometre cap that rejected BATCHING_DROP_M=2000 before
	if cfg.BatchDropM != 2000 || cfg.BatchRestaurantM != 500 {
		t.Fatalf("batching thresholds = %v/%v, want 2000/500 m", cfg.BatchDropM, cfg.BatchRestaurantM)
	}
	if !cfg.RateLimitEnabled || !cfg.SurgeEnabled || !cfg.BatchingEnabled {
		t.Fatalf("step 9 switches = %v/%v/%v, want all on", cfg.RateLimitEnabled, cfg.SurgeEnabled, cfg.BatchingEnabled)
	}
}

// TestLoadParsesBatchingSettings: metres parse on their own scale, far
// past the kilometre budgets, and nonsense is refused at boot.
func TestLoadParsesBatchingSettings(t *testing.T) {
	setMinimalEnv(t, "development")
	t.Setenv("JWT_SECRET", realSecret)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load(): %v", err)
	}
	if !cfg.BatchingEnabled || cfg.BatchRestaurantM != 500 || cfg.BatchDropM != 2000 ||
		cfg.BatchETAMax != 8*time.Minute {
		t.Fatalf("defaults = %v, want batching on with 500 m kitchens, 2 km drops, 8 m ETAs", cfg)
	}

	t.Setenv("BATCHING_ENABLED", "false")
	t.Setenv("BATCHING_RESTAURANT_M", "1200.5")
	t.Setenv("BATCHING_DROP_M", "95000")
	t.Setenv("BATCHING_ETA_MAX", "5m")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() with custom thresholds: %v", err)
	}
	if cfg.BatchingEnabled || cfg.BatchRestaurantM != 1200.5 || cfg.BatchDropM != 95000 ||
		cfg.BatchETAMax != 5*time.Minute {
		t.Fatalf("custom thresholds = %+v", cfg)
	}

	t.Setenv("BATCHING_DROP_M", "soon")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "BATCHING_DROP_M") {
		t.Fatalf("non-number drop metres error = %v, want a BATCHING_DROP_M error", err)
	}
	t.Setenv("BATCHING_DROP_M", "0")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "BATCHING_DROP_M") {
		t.Fatalf("zero drop metres error = %v, want a BATCHING_DROP_M error", err)
	}
	t.Setenv("BATCHING_DROP_M", "150000")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "BATCHING_DROP_M") {
		t.Fatalf("over-cap drop metres error = %v, want a BATCHING_DROP_M error", err)
	}
}
