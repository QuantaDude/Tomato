// Package webapp serves the Tomato Live web frontend: server-rendered
// pages over the same internal services the HTTP API uses.
package webapp

import (
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"strconv"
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
	// TrustedProxies decides whose X-Forwarded-For may be read.
	TrustedProxies []netip.Prefix
	// Logger logs server events; nil means the slog default.
	Logger *slog.Logger
}

// WebConfig reads the WEB_* environment subset the web binary owns.
type WebConfig struct {
	Addr         string
	CookieSecure bool
}

// LoadWebConfig reads WEB_ADDR and WEB_COOKIE_SECURE. Secure defaults to
// true: production sits behind HTTPS, and localhost opt-outs are explicit.
func LoadWebConfig() (WebConfig, error) {
	cfg := WebConfig{
		Addr:         os.Getenv("WEB_ADDR"),
		CookieSecure: true,
	}
	if cfg.Addr == "" {
		cfg.Addr = ":8081"
	}
	raw := os.Getenv("WEB_COOKIE_SECURE")
	if raw != "" {
		secure, err := strconv.ParseBool(raw)
		if err != nil {
			return WebConfig{}, errors.New("WEB_COOKIE_SECURE must be true or false")
		}
		cfg.CookieSecure = secure
	}
	return cfg, nil
}
