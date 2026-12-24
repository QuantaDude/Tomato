package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
)

// The customers schema allows a NULL location (the (lat IS NULL) = (lng IS
// NULL) check). An order without a drop used to 500 on the scan; it must
// answer 400 telling the client to send a drop, and an explicit drop must
// still work.
func TestCreateOrderWithoutDropAndCustomerLocation(t *testing.T) {
	t.Parallel()
	env := newOrderTestEnv(t)

	// this customer never registered a location
	env.exec(t, `UPDATE customers SET lat = NULL, lng = NULL WHERE id = $1`, env.customer.ID)

	key := "no-location-" + uuid.NewString()
	recorder := env.doOrder(t, http.MethodPost, "/api/orders", env.customer.Token, key, env.body())
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d (%s)", recorder.Code, http.StatusBadRequest, recorder.Body.String())
	}
	body := decodeErrorEnvelope(t, recorder)
	if body.Code != "validation_failed" {
		t.Fatalf("code = %q, want validation_failed", body.Code)
	}
	fields, _ := body.Details["fields"].([]any)
	if len(fields) != 1 || fields[0] != "drop" {
		t.Fatalf("fields = %v, want [drop]", body.Details["fields"])
	}

	// an explicit drop succeeds despite the NULL location
	withDrop := fmt.Sprintf(`{"restaurant_id":"%s",
	  "items":[{"name":"Biryani","qty":1,"price":250.00}],
	  "drop":{"lat":28.615,"lng":77.212}}`, env.restaurant.ID)
	recorder = env.doOrder(t, http.MethodPost, "/api/orders", env.customer.Token, key, withDrop)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("status with an explicit drop = %d, want %d (%s)",
			recorder.Code, http.StatusCreated, recorder.Body.String())
	}

	// nothing was stored by the failed attempt
	var count int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM orders WHERE idempotency_key = $1`, key).Scan(&count); err != nil {
		t.Fatalf("count orders: %v", err)
	}
	if count != 1 {
		t.Fatalf("orders with key = %d, want 1", count)
	}
	// the stored delivery point is the explicit drop
	var lat, lng float64
	if err := env.pool.QueryRow(context.Background(),
		`SELECT delivery_lat, delivery_lng FROM orders WHERE idempotency_key = $1`, key).
		Scan(&lat, &lng); err != nil {
		t.Fatalf("load delivery point: %v", err)
	}
	if lat != 28.615 || lng != 77.212 {
		t.Fatalf("delivery point = (%v, %v), want the explicit drop", lat, lng)
	}
}
