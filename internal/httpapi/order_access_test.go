package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// A non-owner who knows an order id used to reach the transition-legality
// check first and get a 409 whose message named the order's current status.
// Ownership is now checked before edge legality, so a foreign actor gets the
// bare 403 while the owner still gets the honest 409.
func TestForeignActorTransitionsDoNotLeakStatus(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)
	key := "leak-" + uuid.NewString()
	order := env.createOrder(t, env.customer.Token, key, env.body())
	foreignRestaurant := env.secondRestaurant(t)

	// DELIVERED from PLACED is an illegal edge; a restaurant that does not
	// own the order must not learn that from the response
	recorder := env.doOrder(t, http.MethodPost, "/api/orders/"+order.ID.String()+"/status",
		foreignRestaurant.Token, "", `{"status":"DELIVERED"}`)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("foreign restaurant: status = %d, want %d (%s)",
			recorder.Code, http.StatusForbidden, recorder.Body.String())
	}
	body := decodeErrorEnvelope(t, recorder)
	if body.Code != "forbidden" {
		t.Fatalf("foreign restaurant: code = %q, want forbidden", body.Code)
	}
	if strings.Contains(recorder.Body.String(), "PLACED") {
		t.Fatalf("response leaks the order's status: %s", recorder.Body.String())
	}

	// a foreign customer gets the same bare 403 for a legal-looking edge
	recorder = env.doOrder(t, http.MethodPost, "/api/orders/"+order.ID.String()+"/status",
		env.outsider.Token, "", `{"status":"CANCELLED"}`)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("foreign customer: status = %d, want %d (%s)",
			recorder.Code, http.StatusForbidden, recorder.Body.String())
	}

	// the owning restaurant still gets the honest 409 for the same edge
	recorder = env.doOrder(t, http.MethodPost, "/api/orders/"+order.ID.String()+"/status",
		env.restaurant.Token, "", `{"status":"DELIVERED"}`)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("owning restaurant: status = %d, want %d (%s)",
			recorder.Code, http.StatusConflict, recorder.Body.String())
	}
	if body := decodeErrorEnvelope(t, recorder); body.Code != "invalid_transition" {
		t.Fatalf("owning restaurant: code = %q, want invalid_transition", body.Code)
	}

	// nothing changed under the probes
	var status string
	if err := env.pool.QueryRow(context.Background(),
		`SELECT status FROM orders WHERE id = $1`, order.ID).Scan(&status); err != nil {
		t.Fatalf("load order: %v", err)
	}
	if status != "PLACED" {
		t.Fatalf("order status = %s, want PLACED", status)
	}
}
