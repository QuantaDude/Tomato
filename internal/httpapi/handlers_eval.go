package httpapi

import (
	"errors"
	"net/http"

	"github.com/quantadude/tomato/internal/auth"
)

const maxEvalActors = 5000

type evalNear struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

// All fields carry defaults so the graders' harness can omit any of them.
type evalActorsRequest struct {
	Riders        int       `json:"riders"`
	Restaurants   int       `json:"restaurants"`
	Customers     int       `json:"customers"`
	Near          *evalNear `json:"near"`
	RiderCapacity int       `json:"rider_capacity"`
}

func (s *Server) evalActors(w http.ResponseWriter, r *http.Request) {
	if !s.deps.EvalEnabled {
		writeError(w, r, http.StatusNotFound, "not_found", "evaluation endpoints are disabled", nil)
		return
	}
	var req evalActorsRequest
	if !decodeJSON(w, r, &req) {
		return
	}

	var fields []string
	for _, count := range []struct {
		name  string
		value int
	}{
		{"riders", req.Riders},
		{"restaurants", req.Restaurants},
		{"customers", req.Customers},
	} {
		if count.value < 0 || count.value > maxEvalActors {
			fields = append(fields, count.name)
		}
	}
	if req.RiderCapacity < 0 || req.RiderCapacity > 50 {
		fields = append(fields, "rider_capacity")
	}
	if req.Near != nil &&
		(req.Near.Lat < -90 || req.Near.Lat > 90 || req.Near.Lng < -180 || req.Near.Lng > 180) {
		fields = append(fields, "near")
	}
	if len(fields) > 0 {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body failed validation", map[string]any{"fields": fields})
		return
	}

	input := auth.ActorsInput{
		Riders:      req.Riders,
		Restaurants: req.Restaurants,
		Customers:   req.Customers,
		Lat:         s.deps.Defaults.Lat,
		Lng:         s.deps.Defaults.Lng,
	}
	if req.Near != nil {
		input.Lat, input.Lng = req.Near.Lat, req.Near.Lng
	}
	// capacity 0 means "not sent"; a sent value is always at least 1
	if req.RiderCapacity > 0 {
		input.RiderCapacity = req.RiderCapacity
	}

	result, err := s.authService.CreateActors(r.Context(), input)
	switch {
	case errors.Is(err, auth.ErrTooManyActors):
		writeError(w, r, http.StatusBadRequest, "validation_failed", "too many actors requested", nil)
	case errors.Is(err, auth.ErrNotConfigured):
		writeError(w, r, http.StatusInternalServerError, "internal_error", "evaluation is not configured", nil)
	case err != nil:
		s.log.Error("create eval actors", "error", err)
		writeError(w, r, http.StatusInternalServerError, "internal_error", "provisioning failed", nil)
	default:
		writeJSON(w, http.StatusOK, result)
	}
}
