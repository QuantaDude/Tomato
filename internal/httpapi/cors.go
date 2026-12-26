package httpapi

import (
	"net/http"
	"strings"
)

// The header names of the browser exchange; the block keeps the preflight
// response auditable against the Fetch spec's CORS rules.
const (
	corsAllowMethods  = "Access-Control-Allow-Methods"
	corsAllowHeaders  = "Access-Control-Allow-Headers"
	corsMaxAgeHeader  = "Access-Control-Max-Age"
	corsRequestMethod = "Access-Control-Request-Method"
)

// corsMethods is every verb the router registers; corsHeaders is every
// request header the handlers actually read: the API surface, nothing else.
const (
	corsMethods = "GET, POST, OPTIONS"
	corsHeaders = "Authorization, Content-Type, Idempotency-Key, X-Signature"
	corsMaxAge  = "86400"
)

// CORS answers browser cross-origin requests for the exact origins in the
// allowlist: each is echoed, never a wildcard; preflights end here.
func CORS(origins []string) func(http.Handler) http.Handler {
	allowed := make(map[string]bool, len(origins))
	for _, origin := range origins {
		allowed[origin] = true
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// the allow is origin-specific, so caches must key on Origin
			w.Header().Add("Vary", "Origin")
			origin := normalizeOrigin(r.Header.Get("Origin"))
			allowed := origin != "" && allowed[origin]
			if allowed {
				grantOrigin(w, origin)
			}
			// a preflight never reaches the router: chi has no OPTIONS
			// verb, and a refused one must not surface as a 405
			if r.Method == http.MethodOptions && r.Header.Get(corsRequestMethod) != "" {
				if allowed {
					w.Header().Set(corsAllowMethods, corsMethods)
					w.Header().Set(corsAllowHeaders, corsHeaders)
					w.Header().Set(corsMaxAgeHeader, corsMaxAge)
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// grantOrigin writes the per-origin allow pair: the exact origin is
// echoed, never a wildcard, so allowing credentials stays spec-safe.
// Retry-After is exposed so a browser can read a 429's wait (section 12).
func grantOrigin(w http.ResponseWriter, origin string) {
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Set("Access-Control-Allow-Credentials", "true")
	w.Header().Set("Access-Control-Expose-Headers", "Retry-After")
}

// normalizeOrigin folds an Origin header onto the lowercase scheme://host
// form browsers serialize, tolerating the trailing slash some clients add.
func normalizeOrigin(origin string) string {
	origin = strings.ToLower(strings.TrimSpace(origin))
	return strings.TrimSuffix(origin, "/")
}
