package webapp

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// stub: replaced by the catalog implementation agent.

// SeedCatalog idempotently seeds the demo catalog around a centre.
func SeedCatalog(ctx context.Context, db *pgxpool.Pool, lat, lng float64, count int) error {
	return nil
}

// browsePage renders the restaurant list landing page.
func (s *Server) browsePage(w http.ResponseWriter, r *http.Request) {
	s.renderError(w, r, http.StatusNotImplemented, "The catalog is arriving.")
}

// menuPage renders one catalog restaurant's menu.
func (s *Server) menuPage(w http.ResponseWriter, r *http.Request) {
	_, _ = uuid.Parse(chi.URLParam(r, "id"))
	s.renderError(w, r, http.StatusNotImplemented, "The menu is arriving.")
}
