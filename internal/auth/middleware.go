package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
)

type ctxKey int

const claimsKey ctxKey = iota

// ClaimsFromContext returns the claims stored by Authenticator.
func ClaimsFromContext(ctx context.Context) (*Claims, bool) {
	claims, ok := ctx.Value(claimsKey).(*Claims)
	return claims, ok
}

// Authenticator rejects requests without a valid Bearer JWT and puts the
// claims in the request context for the guards and handlers.
func Authenticator(secret []byte) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			parts := strings.SplitN(r.Header.Get("Authorization"), " ", 2)
			if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
				writeAuthError(w, r, http.StatusUnauthorized, "unauthenticated", "missing or malformed Authorization header")
				return
			}
			claims, err := ParseToken(secret, parts[1])
			if err != nil {
				writeAuthError(w, r, http.StatusUnauthorized, "unauthenticated", "invalid or expired token")
				return
			}
			if _, err := uuid.Parse(claims.Subject); err != nil {
				writeAuthError(w, r, http.StatusUnauthorized, "unauthenticated", "token subject is not a UUID")
				return
			}
			ctx := context.WithValue(r.Context(), claimsKey, claims)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// RoleGuard lets only the listed roles through. It must run after Authenticator.
func RoleGuard(roles ...Role) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, ok := ClaimsFromContext(r.Context())
			if !ok {
				writeAuthError(w, r, http.StatusInternalServerError, "internal_error", "authenticator did not run before the role guard")
				return
			}
			for _, role := range roles {
				if claims.Role == role {
					next.ServeHTTP(w, r)
					return
				}
			}
			writeAuthError(w, r, http.StatusForbidden, "forbidden", "role is not allowed for this endpoint")
		})
	}
}

// SelfGuard restricts a route like /riders/{id} to the authenticated actor.
// It must run after Authenticator.
func SelfGuard(param string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, ok := ClaimsFromContext(r.Context())
			if !ok {
				writeAuthError(w, r, http.StatusInternalServerError, "internal_error", "authenticator did not run before the self guard")
				return
			}
			subject, err := uuid.Parse(claims.Subject)
			if err != nil {
				writeAuthError(w, r, http.StatusUnauthorized, "unauthenticated", "token subject is not a UUID")
				return
			}
			target, err := uuid.Parse(chi.URLParam(r, param))
			if err != nil {
				writeAuthError(w, r, http.StatusBadRequest, "validation_failed", "path parameter is not a UUID")
				return
			}
			if subject != target {
				writeAuthError(w, r, http.StatusForbidden, "forbidden", "path id does not match the authenticated actor")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// writeAuthError renders the same envelope as httpapi (ARCHITECTURE section 4);
// the two writers must stay in sync.
func writeAuthError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	details := map[string]any{}
	if requestID := middleware.GetReqID(r.Context()); requestID != "" {
		details["request_id"] = requestID
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorEnvelope{
		Error: errorBody{Code: code, Message: message, Details: details},
	})
}

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details"`
}
