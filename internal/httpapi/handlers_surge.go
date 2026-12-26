package httpapi

import (
	"errors"
	"math"
	"net/http"
	"strconv"
)

// errParamRange names a coordinate outside its latitude or longitude
// range, so both parameters share one spelling of "not a coordinate".
var errParamRange = errors.New("value is out of range")

// adminSurge is the Step 9 ops window: the surge state measured around
// the requested point — surge, waiting, free slots and the search radius
// the dispatcher would use there (section 12, DECISIONS 81).
func (s *Server) adminSurge(w http.ResponseWriter, r *http.Request) {
	if s.dispatch == nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"dispatch is not configured", nil)
		return
	}
	lat, err := parseCoordParam(r, "lat", -90, 90)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"query parameter lat must be a latitude between -90 and 90",
			map[string]any{"fields": []string{"lat"}})
		return
	}
	lng, err := parseCoordParam(r, "lng", -180, 180)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"query parameter lng must be a longitude between -180 and 180",
			map[string]any{"fields": []string{"lng"}})
		return
	}
	state, err := s.dispatch.SurgeAt(r.Context(), lat, lng)
	if err != nil {
		s.log.Error("measure surge", "error", err)
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"measuring the surge state failed", nil)
		return
	}
	writeJSON(w, http.StatusOK, state)
}

// parseCoordParam reads one query parameter as a coordinate inside its
// bounds; NaN and infinitudes are refused, not clamped.
func parseCoordParam(r *http.Request, name string, min, max float64) (float64, error) {
	value, err := strconv.ParseFloat(r.URL.Query().Get(name), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < min || value > max {
		return 0, errParamRange
	}
	return value, nil
}
