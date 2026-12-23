package httpapi

import (
	"embed"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"
)

//go:embed openapi.yaml
var openAPISpec embed.FS

type Dependencies struct {
	DB          *pgxpool.Pool
	Redis       *goredis.Client
	EvalEnabled bool
}

type Server struct {
	deps   Dependencies
	router chi.Router
}

func New_Server(deps Dependencies) *Server {
	server := &Server{deps: deps}

	router := chi.NewRouter()
	router.Use(middleware.RequestID)
	router.Use(middleware.RealIP)
	router.Use(middleware.Recoverer)

	router.Get("/healthz", server.health)
	router.Get("/readyz", server.ready)
	router.Get("/docs", server.docs)
	router.Get("/openapi.yaml", server.openapi)

	router.Route("/api", func(api chi.Router) {
		api.Post("/orders", server.Not_Implemented("create order"))
		api.Post("/orders/{id}/status", server.Not_Implemented("change order status"))
		api.Get("/orders/{id}", server.Not_Implemented("get order"))
		api.Get("/orders/{id}/track", server.Not_Implemented("get order tracking"))

		api.Post("/riders/{id}/location", server.Not_Implemented("ingest rider location"))
		api.Get("/riders/{id}/offers", server.Not_Implemented("list rider offers"))
		api.Post("/riders/{id}/offers/{offerId}/accept", server.Not_Implemented("accept rider offer"))

		api.Post("/payments/webhook", server.Not_Implemented("process payment webhook"))
		api.Post("/support/ask", server.Not_Implemented("answer support question"))
		api.Post("/eval/actors", server.evalActors)
	})

	server.router = router
	return server
}

func (s *Server) Handler() http.Handler { return s.router }
func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	Write_JSON_Header(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	if s.deps.DB == nil || s.deps.Redis == nil {
		Write_Error(w, r, http.StatusServiceUnavailable, "not_ready", "Database or Redis dependency is unavailable")
		return
	}

	if err := s.deps.DB.Ping(r.Context()); err != nil {
		Write_Error(w, r, http.StatusServiceUnavailable, "not_ready", "database is unavailable")
		return
	}

	if err := s.deps.Redis.Ping(r.Context()).Err(); err != nil {
		Write_Error(w, r, http.StatusServiceUnavailable, "not_ready", "Redis is unavailable")
		return
	}
	Write_JSON_Header(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) Not_Implemented(operation string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		Write_Error(w, r, http.StatusNotImplemented, "not_implemented", operation+" is not implemented yet")
	}
}

func (s *Server) openapi(w http.ResponseWriter, _ *http.Request) {
	body, err := openAPISpec.ReadFile("openapi.yaml")
	if err != nil {
		http.Error(w, "OpenAPI specification unvailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *Server) evalActors(w http.ResponseWriter, r *http.Request) {
	if !s.deps.EvalEnabled {
		Write_Error(w, r, http.StatusNotFound, "not_found", "evaluation endpoints are disabled")
		return
	}
	s.Not_Implemented("provision evaluation actors")(w, r)
}

func (s *Server) docs(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Tomato Live API</title><link rel="stylesheet" href="https://unpkg.com/swagger-ui-dist@5/swagger-ui.css"></head>
<body><div id="swagger-ui"></div><script src="https://unpkg.com/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
<script>window.onload=()=>SwaggerUIBundle({url:'/openapi.yaml',dom_id:'#swagger-ui'});</script></body></html>`))
}
