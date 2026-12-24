package httpapi

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/quantadude/tomato/internal/riders"
)

type riderLocationRequest struct {
	Lat *float64 `json:"lat"`
	Lng *float64 `json:"lng"`
}

// riderLocation ingests one location ping. The route is mounted behind
// the rider role and self guards, so the path id is the pinging rider.
func (s *Server) riderLocation(w http.ResponseWriter, r *http.Request) {
	var req riderLocationRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	fields := validateLocationFields(req.Lat, req.Lng)
	if len(fields) > 0 {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body failed validation", map[string]any{"fields": fields})
		return
	}
	riderID := chi.URLParam(r, "id")
	if err := riders.Ping(r.Context(), s.deps.Redis, riderID, *req.Lat, *req.Lng); err != nil {
		s.log.Error("record rider location", "rider_id", riderID, "error", err)
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"the server hit an unexpected error handling this request", nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// validateLocationFields returns the offending field names: both are
// required and range-checked, so a missing coordinate is never a silent 0.
func validateLocationFields(lat, lng *float64) []string {
	var fields []string
	if lat == nil || *lat < -90 || *lat > 90 {
		fields = append(fields, "lat")
	}
	if lng == nil || *lng < -180 || *lng > 180 {
		fields = append(fields, "lng")
	}
	return fields
}
