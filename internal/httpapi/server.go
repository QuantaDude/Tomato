package httpapi

import (
	"embed"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
)

//go:embed openapi.yaml
var openAPISpec embed.FS

type Dependencies struct {
	DB          *pgxpool.Pool
	Redis       *goredis.Client
	EvalEnabled bool
	JWTSecret   []byte
	Defaults    auth.Defaults
	Logger      *slog.Logger
}

type Server struct {
	deps         Dependencies
	authService  *auth.Service
	orderService *orders.Service
	log          *slog.Logger
	router       chi.Router
}

func NewServer(deps Dependencies) *Server {
	server := &Server{
		deps:         deps,
		authService:  auth.NewService(deps.DB, deps.JWTSecret, deps.Defaults),
		orderService: orders.NewService(deps.DB),
		log:          deps.Logger,
	}
	if server.log == nil {
		server.log = slog.Default()
	}

	router := chi.NewRouter()
	router.Use(middleware.RequestID)
	router.Use(middleware.RealIP)
	router.Use(middleware.Recoverer)

	router.Get("/healthz", server.health)
	router.Get("/readyz", server.ready)
	router.Get("/docs", server.docs)
	router.Get("/openapi.yaml", server.openapi)

	router.Route("/api", func(api chi.Router) {
		// public: accounts, the HMAC-authenticated webhook and eval hooks
		api.Post("/auth/register", server.register)
		api.Post("/auth/login", server.login)
		api.Post("/payments/webhook", server.notImplemented("process payment webhook"))
		api.Post("/eval/actors", server.evalActors)

		api.Group(func(g chi.Router) {
			g.Use(auth.Authenticator(deps.JWTSecret))
			g.Get("/me", server.me)

			g.With(auth.RoleGuard(auth.RoleCustomer)).Post("/orders", server.createOrder)
			g.Get("/orders/{id}", server.getOrder)
			g.Post("/orders/{id}/status", server.changeOrderStatus)
			g.With(auth.RoleGuard(auth.RoleCustomer, auth.RoleAdmin)).Get("/orders/{id}/track", server.notImplemented("get order tracking"))

			g.With(auth.RoleGuard(auth.RoleRider), auth.SelfGuard("id")).
				Post("/riders/{id}/location", server.notImplemented("ingest rider location"))
			g.With(auth.RoleGuard(auth.RoleRider), auth.SelfGuard("id")).
				Get("/riders/{id}/offers", server.notImplemented("list rider offers"))
			g.With(auth.RoleGuard(auth.RoleRider), auth.SelfGuard("id")).
				Post("/riders/{id}/offers/{offerId}/accept", server.notImplemented("accept rider offer"))

			g.With(auth.RoleGuard(auth.RoleCustomer)).Post("/support/ask", server.notImplemented("answer support question"))
		})
	})

	server.router = router
	return server
}

func (s *Server) Handler() http.Handler { return s.router }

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

func (s *Server) docs(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Tomato Live API</title><link rel="stylesheet" href="https://unpkg.com/swagger-ui-dist@5/swagger-ui.css"></head>
<body><div id="swagger-ui"></div><script src="https://unpkg.com/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
<script>window.onload=()=>SwaggerUIBundle({url:'/openapi.yaml',dom_id:'#swagger-ui'});</script></body></html>`))
}
