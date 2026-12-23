package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
)

// Bodies are tiny JSON documents; 1 MiB is far above anything legitimate.
const maxBodyBytes = 1 << 20

var emailPattern = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

// decodeJSON parses a request body of at most 1 MiB holding exactly one JSON
// value and writes the standard 400 envelope when it does not. Trailing
// values or junk after the first value are rejected too: a body like
// `{"a":1} {"b":2}` is malformed as a single API request.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body is not valid JSON or exceeds 1 MiB", nil)
		return false
	}
	// the second decode must find nothing but EOF; whitespace is fine
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body must contain exactly one JSON value", nil)
		return false
	}
	return true
}

func validEmail(email string) bool {
	return len(email) <= 254 && emailPattern.MatchString(email)
}
