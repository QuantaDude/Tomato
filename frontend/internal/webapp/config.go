// Package webapp serves the Tomato Live web frontend: server-rendered
// pages over the same internal services the HTTP API uses.
package webapp

import (
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"strconv"
	"time"
)

// Config carries the web server's own knobs plus the shared limits it must
// honour; database, Redis and JWT secret arrive through Dependencies.
type Config struct {
	// Addr is WEB_ADDR, the listen address for the web server.
	Addr string
	// CookieSecure toggles the Secure flag on the session cookie; a
	// localhost deployment over plain HTTP must turn it off.
	CookieSecure bool
	// LoginPerMin and RegisterPerMin reuse the API's login and register
	// windows; the web pages honour the same budgets.
	LoginPerMin    int64
	RegisterPerMin int64
	// SupportPerMin is the per-user support window the chat honours.
	SupportPerMin int64
	// MockPay gates the checkout's in-process mock payment step.
	MockPay bool
	// CityLat and CityLng centre the catalog and the demo autopilot.
	CityLat float64
	CityLng float64
	// DisplayZone renders every customer-facing time.
	DisplayZone *time.Location
	// TrustedProxies decides whose X-Forwarded-For may be read.
	TrustedProxies []netip.Prefix
	// Logger logs server events; nil means the slog default.
	Logger *slog.Logger
}

// WebConfig reads the WEB_* environment subset the web binary owns.
type WebConfig struct {
	Addr         string
	CookieSecure bool
	// MockPay, DemoAutopilot and CatalogSeed mirror the prompt's flags.
	MockPay       bool
	DemoAutopilot bool
	CatalogSeed   bool
	// CatalogRestaurants caps how many demo restaurants are seeded.
	CatalogRestaurants int
	// CityLat and CityLng override the city centre for the catalog and
	// the demo autopilot; (0,0) means "use DEFAULT_LAT/DEFAULT_LNG".
	CityLat float64
	CityLng float64
}

// LoadWebConfig reads the WEB_* knobs. Secure defaults to true and the
// demo autopilot to false; mock pay and catalog seeding default on.
func LoadWebConfig() (WebConfig, error) {
	cfg := WebConfig{
		Addr:               os.Getenv("WEB_ADDR"),
		CookieSecure:       true,
		MockPay:            true,
		DemoAutopilot:      false,
		CatalogSeed:        true,
		CatalogRestaurants: 6,
	}
	if cfg.Addr == "" {
		cfg.Addr = ":8081"
	}
	for name, target := range map[string]*bool{
		"WEB_COOKIE_SECURE":  &cfg.CookieSecure,
		"WEB_MOCK_PAY":       &cfg.MockPay,
		"WEB_DEMO_AUTOPILOT": &cfg.DemoAutopilot,
		"WEB_CATALOG_SEED":   &cfg.CatalogSeed,
	} {
		if raw := os.Getenv(name); raw != "" {
			v, err := strconv.ParseBool(raw)
			if err != nil {
				return WebConfig{}, errors.New(name + " must be true or false")
			}
			*target = v
		}
	}
	if raw := os.Getenv("WEB_CATALOG_RESTAURANTS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 24 {
			return WebConfig{}, errors.New("WEB_CATALOG_RESTAURANTS must be 1 to 24")
		}
		cfg.CatalogRestaurants = n
	}
	var err error
	if cfg.CityLat, err = readFloatEnv("WEB_CITY_LAT", -90, 90); err != nil {
		return WebConfig{}, err
	}
	if cfg.CityLng, err = readFloatEnv("WEB_CITY_LNG", -180, 180); err != nil {
		return WebConfig{}, err
	}
	return cfg, nil
}

// readFloatEnv parses a bounded decimal knob with the one-line error
// style every WEB_* reader keeps.
func readFloatEnv(name string, min, max float64) (float64, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v < min || v > max {
		return 0, errors.New(name + " must be a decimal in range")
	}
	return v, nil
}
