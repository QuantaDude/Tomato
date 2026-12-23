package httpapi

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5/middleware"
)

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details"`
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// writeError renders the single error envelope from ARCHITECTURE section 4.
// details always exists and carries the request id when the router set one.
func writeError(w http.ResponseWriter, r *http.Request, status int, code, message string, extra map[string]any) {
	details := map[string]any{}
	if requestID := middleware.GetReqID(r.Context()); requestID != "" {
		details["request_id"] = requestID
	}
	for key, value := range extra {
		details[key] = value
	}
	writeJSON(w, status, errorEnvelope{
		Error: errorBody{Code: code, Message: message, Details: details},
	})
}
