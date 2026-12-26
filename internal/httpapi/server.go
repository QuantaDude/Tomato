package httpapi

import (
	"embed"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/dispatch"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/payments"
	"github.com/quantadude/tomato/internal/ratelimit"
	"github.com/quantadude/tomato/internal/support"
	"github.com/quantadude/tomato/internal/tracking"
)

//go:embed openapi.yaml swagger-ui
var openAPISpec embed.FS

type Dependencies struct {
	DB          *pgxpool.Pool
	Redis       *goredis.Client
	EvalEnabled bool
	JWTSecret   []byte
	Defaults    auth.Defaults
	// Dispatch offers, expires and lists offers; nil builds a default
	// service over DB and Redis (enqueuer-less, the reconciler's shape).
	Dispatch *dispatch.Service
	// Tracking serves the SSE order stream; nil builds a default service
	// over DB and Redis when both are present.
	Tracking *tracking.Service
	// WebhookSecret verifies the payment provider's HMAC; with it and a
	// DB the payments service is built, without them the route is 500.
	WebhookSecret []byte
	// Support answers /api/support/ask and lists /api/admin/delays;
	// nil builds the template-only service over the DB (section 10).
	Support *support.Service
	// AllowedOrigins is the CORS allowlist; exact origins are echoed
	// for browser requests carrying them and preflights are answered
	// by the middleware. Empty installs no CORS stack at all.
	AllowedOrigins []string
	// Enqueue sends the dispatch task after a READY commit; nil skips
	// the fast path, which tests without a worker use.
	Enqueue dispatch.Enqueuer
	// RateLimits scopes the Step 9 Redis counters (section 12); the
	// zero value installs pass-through middleware everywhere.
	RateLimits RateLimits
	Logger     *slog.Logger
}

type Server struct {
	deps              Dependencies
	authService       *auth.Service
	orderService      *orders.Service
	dispatch          *dispatch.Service
	tracking          *tracking.Service
	support           *support.Service
	enqueue           dispatch.Enqueuer
	payments          *payments.Service
	log               *slog.Logger
	router            chi.Router
	heartbeatInterval time.Duration
	// limiter counts the Step 9 windows; nil means no limiting
	limiter    *ratelimit.Limiter
	rateLimits RateLimits
	// sseShutdown closes when the surrounding http.Server starts
	// shutting down, waking every open track stream (section 8)
	sseShutdown     chan struct{}
	sseShutdownOnce sync.Once
}

func NewServer(deps Dependencies) *Server {
	dispatchService := deps.Dispatch
	if dispatchService == nil && deps.DB != nil {
		dispatchService = dispatch.NewService(deps.DB, deps.Redis,
			dispatch.DefaultSettings(), nil, nil)
	}
	trackingService := deps.Tracking
	if trackingService == nil && deps.DB != nil && deps.Redis != nil {
		trackingService = tracking.NewService(deps.DB, deps.Redis, nil)
	}
	supportService := deps.Support
	if supportService == nil && deps.DB != nil {
		// the ETA prices legs even without Redis: an absent rider
		// position falls back to the default pickup time (section 8)
		etaTracking := trackingService
		if etaTracking == nil {
			etaTracking = tracking.NewService(deps.DB, deps.Redis, nil)
		}
		// template-only until a model is wired in: no API key, still boots
		supportService = support.NewService(deps.DB, deps.Redis,
			support.Settings{ETA: etaTracking.ETA})
	}
	server := &Server{
		deps:         deps,
		authService:  auth.NewService(deps.DB, deps.JWTSecret, deps.Defaults),
		orderService: orders.NewService(deps.DB),
		dispatch:     dispatchService,
		tracking:     trackingService,
		support:      supportService,
		enqueue:      deps.Enqueue,
		payments:     payments.NewService(deps.DB, deps.WebhookSecret),
		log:          deps.Logger,
		rateLimits:   deps.RateLimits,
		sseShutdown:  make(chan struct{}),
	}
	if server.log == nil {
		server.log = slog.Default()
	}
	// the Redis counters exist only when limiting is on and a store
	// is wired; otherwise every limiter middleware passes through
	if deps.RateLimits.Enabled && deps.Redis != nil {
		server.limiter = ratelimit.New(deps.Redis, server.log)
	}

	router := chi.NewRouter()
	server.installMiddleware(router)

	router.Get("/healthz", server.health)
	router.Get("/readyz", server.ready)
	router.Get("/docs", server.docs)
	router.Get("/docs/assets/*", server.swaggerAsset)
	router.Get("/openapi.yaml", server.openapi)

	router.Route("/api", func(api chi.Router) {
		// public accounts, the HMAC webhook and eval hooks. The webhook and
		// eval actors are never limited (DECISIONS 80); register counts per
		// IP, login in its own handler on IP plus email.
		api.With(server.rateLimitPerIP("register", deps.RateLimits.RegisterPerMin, time.Minute)).
			Post("/auth/register", server.register)
		api.Post("/auth/login", server.login)
		api.Post("/payments/webhook", server.paymentWebhook)
		api.Post("/eval/actors", server.evalActors)

		api.Group(func(g chi.Router) {
			g.Use(auth.Authenticator(deps.JWTSecret))
			// per-user windows on the authenticated routes; the
			// rider routes and support/ask carry their own scopes
			userLimit := server.rateLimitPerUser("user", deps.RateLimits.UserPerSec, time.Second)
			g.With(userLimit).Get("/me", server.me)
			g.With(auth.RoleGuard(auth.RoleCustomer), userLimit).
				Post("/orders", server.createOrder)
			g.With(userLimit).Get("/orders/{id}", server.getOrder)
			g.With(userLimit).Post("/orders/{id}/status", server.changeOrderStatus)

			riderLimit := server.rateLimitPerUser("rider", deps.RateLimits.RiderPerSec, time.Second)
			g.With(auth.RoleGuard(auth.RoleRider), auth.SelfGuard("id"), riderLimit).
				Post("/riders/{id}/location", server.riderLocation)
			g.With(auth.RoleGuard(auth.RoleRider), auth.SelfGuard("id"), riderLimit).
				Get("/riders/{id}/offers", server.listRiderOffers)
			g.With(auth.RoleGuard(auth.RoleRider), auth.SelfGuard("id"), riderLimit).
				Post("/riders/{id}/offers/{offerId}/accept", server.acceptRiderOffer)

			g.With(auth.RoleGuard(auth.RoleCustomer),
				server.rateLimitPerUser("support", deps.RateLimits.SupportPerMin, time.Minute)).
				Post("/support/ask", server.supportAsk)

			g.With(auth.RoleGuard(auth.RoleAdmin), userLimit).
				Get("/admin/delays", server.adminDelays)
			g.With(auth.RoleGuard(auth.RoleAdmin), userLimit).
				Get("/admin/surge", server.adminSurge)
		})

		// The SSE stream keeps its own chain: ?access_token= is lifted into
		// the header first (decision 37) and no timeout or compression
		// middleware ever wraps it. The connect still counts per user.
		api.With(accessTokenFromQuery, auth.Authenticator(deps.JWTSecret),
			auth.RoleGuard(auth.RoleCustomer, auth.RoleAdmin),
			server.rateLimitPerUser("user", deps.RateLimits.UserPerSec, time.Second)).
			Get("/orders/{id}/track", server.trackOrder)
	})

	server.router = router
	return server
}

func (s *Server) Handler() http.Handler { return s.router }

// RegisterOnShutdown wires the open SSE streams to the HTTP server's
// shutdown path: the hook closes the streams' wake channel, so every
// track stream ends and Shutdown returns promptly (section 8).
func (s *Server) RegisterOnShutdown(srv *http.Server) {
	srv.RegisterOnShutdown(func() {
		// Once guards a double Shutdown and a second registration
		s.sseShutdownOnce.Do(func() { close(s.sseShutdown) })
	})
}

// installMiddleware configures the shared stack on a router: the CORS
// allowlist when set, RequestID, the envelope-writing recoverer and the
// envelope 404/405 handlers of the single M1 error format.
func (s *Server) installMiddleware(router chi.Router) {
	// outermost, so 404/405 envelopes and preflights carry CORS too
	if len(s.deps.AllowedOrigins) > 0 {
		router.Use(CORS(s.deps.AllowedOrigins))
	}
	router.Use(middleware.RequestID)
	router.Use(s.recoverer)
	router.NotFound(s.notFound)
	router.MethodNotAllowed(s.methodNotAllowed)
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, http.StatusNotFound, "not_found", "route not found", nil)
}

func (s *Server) methodNotAllowed(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, http.StatusMethodNotAllowed, "method_not_allowed",
		"method not allowed for this route", nil)
}

// recoverer renders a panic as the standard 500 envelope and logs the stack,
// instead of chi's plain-text response. http.ErrAbortHandler is re-panicked
// as the net/http contract requires.
func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}
			// net/http's abort signal is not a bug: let it propagate
			if recovered == http.ErrAbortHandler {
				panic(recovered)
			}
			s.log.Error("panic while handling request", "panic", fmt.Sprint(recovered),
				"method", r.Method, "path", r.URL.Path, "stack", string(debug.Stack()))
			writeError(w, r, http.StatusInternalServerError, "internal_error",
				"the server hit an unexpected error handling this request", nil)
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	if s.deps.DB == nil || s.deps.Redis == nil {
		writeError(w, r, http.StatusServiceUnavailable, "not_ready", "Database or Redis dependency is unavailable", nil)
		return
	}
	if err := s.deps.DB.Ping(r.Context()); err != nil {
		writeError(w, r, http.StatusServiceUnavailable, "not_ready", "database is unavailable", nil)
		return
	}
	if err := s.deps.Redis.Ping(r.Context()).Err(); err != nil {
		writeError(w, r, http.StatusServiceUnavailable, "not_ready", "Redis is unavailable", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

// notImplemented marks a route that later steps will implement. It runs only
// after the route's auth guards, so the guards are testable from day one.
func (s *Server) notImplemented(operation string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, http.StatusNotImplemented, "not_implemented", operation+" is not implemented yet", nil)
	}
}

func (s *Server) openapi(w http.ResponseWriter, _ *http.Request) {
	body, err := openAPISpec.ReadFile("openapi.yaml")
	if err != nil {
		http.Error(w, "OpenAPI specification unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// docs serves the Swagger UI page with fully local assets, so the
// documentation works even when a CDN like unpkg is blocked.
func (s *Server) docs(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Tomato Live API</title><link rel="stylesheet" href="/docs/assets/swagger-ui.css"></head>
<body><div id="swagger-ui"></div><script src="/docs/assets/swagger-ui-bundle.js"></script>
<script>window.onload=()=>SwaggerUIBundle({url:'/openapi.yaml',dom_id:'#swagger-ui'});</script></body></html>`))
}

// swaggerAsset serves the vendored Swagger UI files (Apache-2.0, see
// swagger-ui/LICENSE in the source tree) from an allowlist; the names are
// fixed, so no path parameter reaches the filesystem.
func (s *Server) swaggerAsset(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "*")
	var contentType string
	switch name {
	case "swagger-ui.css":
		contentType = "text/css; charset=utf-8"
	case "swagger-ui-bundle.js":
		contentType = "application/javascript; charset=utf-8"
	default:
		writeError(w, r, http.StatusNotFound, "not_found", "asset not found", nil)
		return
	}
	body, err := openAPISpec.ReadFile("swagger-ui/" + name)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "asset unavailable", nil)
		return
	}
	// the assets only change with a new binary; cache them hard
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("Content-Type", contentType)
	_, _ = w.Write(body)
}
