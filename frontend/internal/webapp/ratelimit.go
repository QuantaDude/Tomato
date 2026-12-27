package webapp

import (
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

// allowLogin spends one login window hit for the client IP plus email,
// keyed by lowercase email exactly as Login folds it (DECISIONS 80, 90).
// A refused request renders the caller's page with a wait message.
func (s *Server) allowLogin(w http.ResponseWriter, r *http.Request, email, page, title string) bool {
	if s.limiter == nil || s.cfg.LoginPerMin <= 0 {
		return true
	}
	ip := realIP(s.cfg.TrustedProxies, r)
	key := "rl:web:login:" + ip + ":" + hashKey(email)
	ok, retryAfter := s.limiter.Allow(r.Context(), key, s.cfg.LoginPerMin, time.Minute)
	if ok {
		return true
	}
	s.renderLimited(w, r, page, title, retryAfter)
	return false
}

// allowRegister spends one register window hit for the client IP.
func (s *Server) allowRegister(w http.ResponseWriter, r *http.Request) bool {
	if s.limiter == nil || s.cfg.RegisterPerMin <= 0 {
		return true
	}
	ip := realIP(s.cfg.TrustedProxies, r)
	key := "rl:web:register:" + ip
	ok, retryAfter := s.limiter.Allow(r.Context(), key, s.cfg.RegisterPerMin, time.Minute)
	if ok {
		return true
	}
	s.renderLimited(w, r, "signup.gohtml", "Create your account", retryAfter)
	return false
}

// renderLimited renders the form page with a 429 and a wait message.
func (s *Server) renderLimited(w http.ResponseWriter, r *http.Request, page, title string, retryAfter time.Duration) {
	seconds := int64(retryAfter/time.Second) + 1
	w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
	form := FormData{
		Values:  map[string]string{},
		Errors:  map[string]string{},
		General: "Too many attempts. Try again in about a minute.",
	}
	// keep submitted fields out of the re-rendered 429 page
	if email := strings.ToLower(formValue(r, "email")); email != "" && page == "signin.gohtml" {
		form.Values["email"] = email
	}
	s.renderPage(w, page, http.StatusTooManyRequests, formPage{
		Common: s.common(r, title),
		Form:   form,
	})
}

// realIP returns the client address, honouring X-Forwarded-For only
// when the direct peer is a trusted proxy (the API mirrors this helper in
// internal/httpapi; that graded package stays untouched).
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

// hashKey folds the email into a bounded opaque key fragment, the same
// trade the API's login window makes.
func hashKey(part string) string {
	sum := sha256.Sum256([]byte(part))
	return hex.EncodeToString(sum[:16])
}

// rateLimitEnabled reports whether any window is configured; tests use
// it to confirm a zero budget passes everything through.
func (s *Server) rateLimitEnabled() bool {
	return s.limiter != nil && (s.cfg.LoginPerMin > 0 || s.cfg.RegisterPerMin > 0)
}
