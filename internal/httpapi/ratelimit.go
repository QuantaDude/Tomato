package httpapi

import (
        "crypto/sha256"
        "encoding/hex"
        "net"
        "net/http"
        "net/netip"
        "strconv"
        "strings"
        "time"

        "github.com/quantadude/tomato/internal/auth"
)

// RateLimits carries the Step 9 limiter knobs from config. Zero limits
// and a disabled flag install pass-through middleware, so the routes
// and the router table stay the same in every shape.
type RateLimits struct {
        Enabled        bool
        RiderPerSec    int64
        UserPerSec     int64
        SupportPerMin  int64
        LoginPerMin    int64
        RegisterPerMin int64
        TrustedProxies []netip.Prefix
}

// rateLimitPerUser answers 429 past limit requests per authenticated
// user (the JWT subject) in a fixed window. The limiter runs after the
// authenticator, so a tokenless request never spends a user's budget.
func (s *Server) rateLimitPerUser(scope string, limit int64, window time.Duration) func(http.Handler) http.Handler {
        return s.rateLimit(scope, limit, window, func(r *http.Request) string {
                claims, ok := auth.ClaimsFromContext(r.Context())
                if !ok {
                        // no authenticated subject: nothing to count against
                        return ""
                }
                return claims.Subject
        })
}

// rateLimitPerIP counts the client IP, which honors X-Forwarded-For
// only when the direct peer is a trusted proxy (TRUSTED_PROXIES).
func (s *Server) rateLimitPerIP(scope string, limit int64, window time.Duration) func(http.Handler) http.Handler {
        return s.rateLimit(scope, limit, window, func(r *http.Request) string {
                return realIP(s.rateLimits.TrustedProxies, r)
        })
}

// rateLimit builds one scoped middleware; an empty key (nothing to
// count against) or a missing limiter passes the request through.
func (s *Server) rateLimit(scope string, limit int64, window time.Duration, key func(*http.Request) string) func(http.Handler) http.Handler {
        return func(next http.Handler) http.Handler {
                return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
                        if s.limiter == nil || limit <= 0 {
                                next.ServeHTTP(w, r)
                                return
                        }
                        subject := key(r)
                        if subject == "" {
                                next.ServeHTTP(w, r)
                                return
                        }
                        // the window is shared by the scope and the subject
                        prefix := "rl:" + scope + ":" + subject
                        ok, retryAfter := s.limiter.Allow(r.Context(), prefix, limit, window)
                        if !ok {
                                seconds := int64(retryAfter/time.Second) + 1
                                w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
                                writeError(w, r, http.StatusTooManyRequests, "rate_limited",
                                        "too many requests for this window; retry after the Retry-After seconds", nil)
                                return
                        }
                        next.ServeHTTP(w, r)
                })
        }
}

// rateLimitLogin is the login budget: keyed by the client IP plus the
// account's email, so one account being hammered from one address is
// capped without touching anyone else's login (DECISIONS 80). The
// email folds to lowercase exactly as Login does, so case variants of
// one address share the one budget (DECISIONS 90).
func (s *Server) rateLimitLogin(w http.ResponseWriter, r *http.Request, email string) bool {
        if s.limiter == nil || s.rateLimits.LoginPerMin <= 0 {
                return true
        }
        ip := realIP(s.rateLimits.TrustedProxies, r)
        email = strings.ToLower(strings.TrimSpace(email))
        key := "rl:login:" + ip + ":" + hashKey(email)
        ok, _ := s.limiter.Allow(r.Context(), key, s.rateLimits.LoginPerMin, time.Minute)
        if !ok {
                w.Header().Set("Retry-After", "60")
                writeError(w, r, http.StatusTooManyRequests, "rate_limited",
                        "too many login attempts; retry after the Retry-After seconds", nil)
        }
        return ok
}

// realIP returns the client address: X-Forwarded-For is honored only
// when the direct peer (RemoteAddr) is a trusted proxy, and then the
// rightmost non-trusted hop is the client. RemoteAddr is never rewritten.
func realIP(trusted []netip.Prefix, r *http.Request) string {
        peer, _, err := net.SplitHostPort(r.RemoteAddr)
        if err != nil {
                peer = r.RemoteAddr
        }
        addr, err := netip.ParseAddr(peer)
        if err != nil || len(trusted) == 0 || !prefixContains(trusted, addr) {
                return peer
        }
        forwarded := r.Header.Get("X-Forwarded-For")
        if forwarded == "" {
                return peer
        }
        hops := strings.Split(forwarded, ",")
        for i := len(hops) - 1; i >= 0; i-- {
                hop, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
                if err != nil {
                        continue
                }
                if prefixContains(trusted, hop) {
                        continue
                }
                return hop.String()
        }
        return peer
}

// prefixContains reports whether the address falls inside any prefix.
func prefixContains(prefixes []netip.Prefix, addr netip.Addr) bool {
        for _, prefix := range prefixes {
                if prefix.Contains(addr) {
                        return true
                }
        }
        return false
}

// hashKey folds the email into a bounded opaque key fragment: the
// digest is enough to key the counter, and the raw address never
// travels into the store as part of a long, mixed-case string.
func hashKey(part string) string {
        sum := sha256.Sum256([]byte(part))
        return hex.EncodeToString(sum[:16])
}
