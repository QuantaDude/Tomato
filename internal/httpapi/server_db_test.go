package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/platform/postgres"
)

// The Step 1 "done when" checks, end to end against a real database:
// eval tokens authenticate on a guarded route, a wrong role gets 403,
// another actor's :id gets 403, and a bad body gets the standard error.
func newIntegrationServer(t *testing.T) *Server {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	pool, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return NewServer(Dependencies{
		DB:          pool,
		JWTSecret:   []byte(unitTestSecret),
		EvalEnabled: true,
		Defaults:    auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
	})
}

func TestEvalActorsTokensAuthenticateEndToEnd(t *testing.T) {
	t.Parallel()
	server := newIntegrationServer(t)

	requestBody := `{"riders":2,"restaurants":1,"customers":1,
	                "near":{"lat":28.61,"lng":77.20},"rider_capacity":2}`
	recorder := doJSON(t, server, http.MethodPost, "/api/eval/actors", "", requestBody)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (%s)", recorder.Code, http.StatusOK, recorder.Body.String())
	}

	var actors struct {
		Riders []struct {
			ID       string `json:"id"`
			Token    string `json:"token"`
			Capacity int    `json:"capacity"`
		} `json:"riders"`
		Restaurants []struct {
			ID    string `json:"id"`
			Token string `json:"token"`
		} `json:"restaurants"`
		Customers []struct {
			ID    string `json:"id"`
			Token string `json:"token"`
		} `json:"customers"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &actors); err != nil {
		t.Fatalf("decode actors: %v", err)
	}
	if len(actors.Riders) != 2 || len(actors.Restaurants) != 1 || len(actors.Customers) != 1 {
		t.Fatalf("unexpected actor counts: %d/%d/%d",
			len(actors.Riders), len(actors.Restaurants), len(actors.Customers))
	}
	for _, rider := range actors.Riders {
		if rider.Capacity != 2 {
			t.Fatalf("rider capacity = %d, want 2", rider.Capacity)
		}
	}

	// the eval token authenticates on a guarded route
	recorder = doJSON(t, server, http.MethodGet, "/api/me", actors.Customers[0].Token, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("me: status = %d, want %d (%s)", recorder.Code, http.StatusOK, recorder.Body.String())
	}

	// wrong role: a restaurant token cannot create orders (customer-only)
	recorder = doJSON(t, server, http.MethodPost, "/api/orders", actors.Restaurants[0].Token, `{}`)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("wrong role: status = %d, want %d", recorder.Code, http.StatusForbidden)
	}

	// another actor's :id: rider 0 cannot list rider 1's offers
	recorder = doJSON(t, server, http.MethodGet, "/api/riders/"+actors.Riders[1].ID+"/offers", actors.Riders[0].Token, "")
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("foreign :id: status = %d, want %d", recorder.Code, http.StatusForbidden)
	}
	// own offers now answer with the live list (empty for a fresh actor)
	recorder = doJSON(t, server, http.MethodGet, "/api/riders/"+actors.Riders[0].ID+"/offers", actors.Riders[0].Token, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("own :id: status = %d, want %d", recorder.Code, http.StatusOK)
	}
}

func TestRegisterLoginEndToEnd(t *testing.T) {
	t.Parallel()
	server := newIntegrationServer(t)

	email := "step1-" + uuid.NewString() + "@tomato.test"
	registerBody := `{"email":"` + email + `",
	                  "password":"password123","role":"customer","name":"Step One"}`
	recorder := doJSON(t, server, http.MethodPost, "/api/auth/register", "", registerBody)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("register: status = %d, want %d (%s)",
			recorder.Code, http.StatusCreated, recorder.Body.String())
	}

	recorder = doJSON(t, server, http.MethodPost, "/api/auth/login", "",
		`{"email":"`+email+`","password":"password123"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("login: status = %d, want %d (%s)",
			recorder.Code, http.StatusOK, recorder.Body.String())
	}
	var login loginResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &login); err != nil {
		t.Fatalf("decode login: %v", err)
	}

	recorder = doJSON(t, server, http.MethodGet, "/api/me", login.Token, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("me: status = %d, want %d", recorder.Code, http.StatusOK)
	}
	var who meResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &who); err != nil {
		t.Fatalf("decode me: %v", err)
	}
	if who.ID != login.ID || who.Role != auth.RoleCustomer {
		t.Fatalf("me = %+v, want id %s role customer", who, login.ID)
	}

	// a duplicate email is a 409 with the standard envelope
	recorder = doJSON(t, server, http.MethodPost, "/api/auth/register", "", registerBody)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("duplicate register: status = %d, want %d", recorder.Code, http.StatusConflict)
	}
	if body := decodeErrorEnvelope(t, recorder); body.Code != "email_taken" {
		t.Fatalf("duplicate register: code = %q, want email_taken", body.Code)
	}

	// a wrong password is a 401 with the standard envelope
	recorder = doJSON(t, server, http.MethodPost, "/api/auth/login", "",
		`{"email":"`+email+`","password":"wrong-password"}`)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("bad login: status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
}
