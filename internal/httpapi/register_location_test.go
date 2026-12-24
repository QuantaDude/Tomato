package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/orders"
)

// Registration may set the location for customers and restaurants (both
// coordinates, in range); riders never carry one, and omitting it keeps the
// configured default. The registered location is what an order without a
// drop delivers to.
func TestRegisterWithOptionalLocation(t *testing.T) {
	t.Parallel()
	server := newIntegrationServer(t)

	suffix := uuid.NewString()
	register := func(body string) (int, registerResponse) {
		recorder := doJSON(t, server, http.MethodPost, "/api/auth/register", "", body)
		var response registerResponse
		_ = json.Unmarshal(recorder.Body.Bytes(), &response)
		return recorder.Code, response
	}

	// a restaurant and a customer register with explicit locations
	status, restaurant := register(`{"email":"place-rest-` + suffix + `@x.test",
		"password":"password123","role":"restaurant","name":"Place Rest",
		"lat":28.6155,"lng":77.2085}`)
	if status != http.StatusCreated {
		t.Fatalf("register restaurant with location: status = %d, want %d", status, http.StatusCreated)
	}
	status, _ = register(`{"email":"place-cust-` + suffix + `@x.test",
		"password":"password123","role":"customer","name":"Place Cust",
		"lat":28.6250,"lng":77.2210}`)
	if status != http.StatusCreated {
		t.Fatalf("register customer with location: status = %d, want %d", status, http.StatusCreated)
	}

	// login as that customer and create an order without a drop
	recorder := doJSON(t, server, http.MethodPost, "/api/auth/login", "",
		`{"email":"place-cust-`+suffix+`@x.test","password":"password123"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("login: status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	var login loginResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &login); err != nil {
		t.Fatalf("decode login: %v", err)
	}

	request := httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader(
		`{"restaurant_id":"`+restaurant.ID.String()+`",
		 "items":[{"name":"Biryani","qty":1,"price":250.00}]}`))
	request.Header.Set("Authorization", "Bearer "+login.Token)
	request.Header.Set("Idempotency-Key", "place-"+suffix)
	request.Header.Set("Content-Type", "application/json")
	served := httptest.NewRecorder()
	server.Handler().ServeHTTP(served, request)
	if served.Code != http.StatusCreated {
		t.Fatalf("create order: status = %d, want %d (%s)",
			served.Code, http.StatusCreated, served.Body.String())
	}
	var order orders.Order
	if err := json.Unmarshal(served.Body.Bytes(), &order); err != nil {
		t.Fatalf("decode order: %v", err)
	}
	if order.DeliveryLat != 28.6250 || order.DeliveryLng != 77.2210 {
		t.Fatalf("delivery point = (%v, %v), want the registered (28.625, 77.221)",
			order.DeliveryLat, order.DeliveryLng)
	}

	// half a location, out-of-range values and rider locations are rejected
	for name, body := range map[string]string{
		"half": `{"email":"place-half-` + suffix + `@x.test","password":"password123",
			"role":"customer","name":"H","lat":28.62}`,
		"out of range": `{"email":"place-range-` + suffix + `@x.test","password":"password123",
			"role":"restaurant","name":"R","lat":91,"lng":77.2}`,
		"rider with location": `{"email":"place-rider-` + suffix + `@x.test","password":"password123",
			"role":"rider","name":"B","lat":28.62,"lng":77.2}`,
	} {
		code, _ := register(body)
		if code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want %d", name, code, http.StatusBadRequest)
		}
	}
}
