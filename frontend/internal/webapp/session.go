package webapp

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/quantadude/tomato/internal/auth"
)

// sessionCookie is the web session's own cookie: HttpOnly so scripts never
// read the token, SameSite=Lax so top-level navigations still carry it, and
// host-only (no Domain attribute) so it never leaks to sibling subdomains.
const sessionCookie = "tomato_web_session"

// sessionCookieMaxAge matches the token's lifetime (auth.TokenTTL).
const sessionCookieMaxAge = int(auth.TokenTTL / time.Second)

// setSessionCookie writes the JWT as the session cookie for the token's
// full lifetime; Secure comes from configuration for localhost opt-outs.
func setSessionCookie(w http.ResponseWriter, token string, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   sessionCookieMaxAge,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

// clearSessionCookie expires the session cookie on every path it was set on.
func clearSessionCookie(w http.ResponseWriter, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

// safeNext keeps a ?next= return path local: a leading slash, no scheme,
// netloc, double slash or backslash, so no open redirect can smuggle a
// foreign URL through the login flow.
func safeNext(fallback, next string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") ||
		strings.Contains(next, "\\") {
		return fallback
	}
	if u, err := url.Parse(next); err != nil || u.IsAbs() || u.Host != "" {
		return fallback
	}
	return next
}

// urlQueryEscape is url.QueryEscape under a short local name.
func urlQueryEscape(v string) string { return url.QueryEscape(v) }
