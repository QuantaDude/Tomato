package httpapi

import (
	"embed"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"
)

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
		api.Post("/eval/actors", server.Not_Implemented("evaluation actors"))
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
