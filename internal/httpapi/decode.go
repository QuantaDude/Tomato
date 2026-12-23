package httpapi

import (
	"encoding/json"
	"net/http"
	"regexp"
)

// Bodies are tiny JSON documents; 1 MiB is far above anything legitimate.
const maxBodyBytes = 1 << 20

var emailPattern = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

// decodeJSON parses a request body of at most 1 MiB and writes the standard
// 400 envelope when it is not valid JSON.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body is not valid JSON or exceeds 1 MiB", nil)
		return false
	}
	return true
}

func validEmail(email string) bool {
	return len(email) <= 254 && emailPattern.MatchString(email)
}
