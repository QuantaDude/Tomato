package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
)

// A whitespace-only Idempotency-Key is an absent key: it must fail the
// missing-key check instead of becoming an order stored under "".
func TestWhitespaceIdempotencyKeyIsRejected(t *testing.T) {
	t.Parallel()
	server := newUnitServer(false)

	body := `{"restaurant_id": "00000000-0000-4000-8000-000000000e01",
	          "items": [{"name": "Naan", "qty": 1, "price": 45.00}]}`
	request := httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+issueUnitToken(t, uuid.NewString(), auth.RoleCustomer))
	request.Header.Set("Idempotency-Key", "   ")

	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d (%s)", recorder.Code, http.StatusBadRequest, recorder.Body.String())
	}
	if body := decodeErrorEnvelope(t, recorder); body.Code != "missing_idempotency_key" {
		t.Fatalf("code = %q, want missing_idempotency_key", body.Code)
	}
}
