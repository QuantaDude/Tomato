package httpapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// Emails are case-insensitive identifiers: A@x.com and a@x.com are one
// account, so register and login normalize them instead of creating twins.
func TestRegisterLoginEmailsAreCaseInsensitive(t *testing.T) {
	t.Parallel()
	server := newIntegrationServer(t)

	registerBody := func(email string) string {
		return `{"email":"` + email + `","password":"password123",` +
			`"role":"customer","name":"Case Test"}`
	}

	mixed := "Case.Test." + uuid.NewString() + "@Example.COM"
	recorder := doJSON(t, server, http.MethodPost, "/api/auth/register", "", registerBody(mixed))
	if recorder.Code != http.StatusCreated {
		t.Fatalf("register: status = %d, want %d (%s)",
			recorder.Code, http.StatusCreated, recorder.Body.String())
	}

	// both spellings reach the same account
	for _, email := range []string{mixed, strings.ToLower(mixed)} {
		recorder = doJSON(t, server, http.MethodPost, "/api/auth/login", "",
			`{"email":"`+email+`","password":"password123"}`)
		if recorder.Code != http.StatusOK {
			t.Fatalf("login with %q: status = %d, want %d (%s)",
				email, recorder.Code, http.StatusOK, recorder.Body.String())
		}
	}

	// re-registering the same address in any spelling is one duplicate
	for _, email := range []string{strings.ToUpper(mixed), strings.ToLower(mixed)} {
		recorder = doJSON(t, server, http.MethodPost, "/api/auth/register", "", registerBody(email))
		if recorder.Code != http.StatusConflict {
			t.Fatalf("register %q: status = %d, want %d (email_taken)",
				email, recorder.Code, http.StatusConflict)
		}
	}

	// a wrong password still fails after normalization
	recorder = doJSON(t, server, http.MethodPost, "/api/auth/login", "",
		`{"email":"`+strings.ToLower(mixed)+`","password":"wrong-password"}`)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("login with wrong password: status = %d, want %d",
			recorder.Code, http.StatusUnauthorized)
	}
}
