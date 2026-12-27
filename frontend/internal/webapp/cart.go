package webapp

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/payments"
)

// The basket the browser stores is untrusted: every price, total and the
// placed order are resolved against the catalog server-side here.

const (
	// maxCartLines and maxCartQty mirror the API's basket bounds so a web
	// basket can never carry more than the graded API would accept.
	maxCartLines = 100
	maxCartQty   = 100
	maxKeyLen    = 128
)

// basketUnreadable is the one plain-language answer for any basket the
// server cannot price: stale ids, tampering and shape errors all land here.
const basketUnreadable = "Your basket could not be read — please reload the menu."

// cartPayload is the wire shape the menu posts: a restaurant id plus item
// ids mapped to quantities. Items stay `any` so the decoder's UseNumber
// can tell a real number literal apart from a smuggled string or null.
type cartPayload struct {
	Restaurant string         `json:"restaurant"`
	Items      map[string]any `json:"items"`
}

// parseCartJSON validates a posted basket strictly: exact UUIDs, integer
// quantities of 1..100, and 1..100 distinct items. The lines come back
// sorted by item id so one basket always hashes to one idempotent request.
func parseCartJSON(raw string) (uuid.UUID, []cartLine, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var payload cartPayload
	if err := dec.Decode(&payload); err != nil {
		return uuid.Nil, nil, err
	}
	if dec.More() {
		return uuid.Nil, nil, errors.New("trailing data after the basket")
	}
	restaurant, err := uuid.Parse(payload.Restaurant)
	if err != nil {
		return uuid.Nil, nil, err
	}
	if len(payload.Items) < 1 || len(payload.Items) > maxCartLines {
		return uuid.Nil, nil, errors.New("basket must carry 1 to 100 items")
	}
	lines := make([]cartLine, 0, len(payload.Items))
	for id, rawQty := range payload.Items {
		itemID, err := uuid.Parse(id)
		if err != nil {
			return uuid.Nil, nil, err
		}
		// only a JSON number reaches here; its literal must be an integer
		qty, ok := rawQty.(json.Number)
		if !ok {
			return uuid.Nil, nil, errors.New("quantity must be a number")
		}
		n, err := strconv.ParseInt(qty.String(), 10, 0)
		if err != nil {
			return uuid.Nil, nil, err
		}
		if n < 1 || n > maxCartQty {
			return uuid.Nil, nil, errors.New("quantity must be 1 to 100")
		}
		lines = append(lines, cartLine{ItemID: itemID, Qty: int(n)})
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i].ItemID.String() < lines[j].ItemID.String() })
	return restaurant, lines, nil
}

// parseCoord reads one coordinate, rejecting the NaN and infinities that
// ParseFloat would otherwise wave through the plain range checks.
func parseCoord(raw string, limit float64) (float64, error) {
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v < -limit || v > limit || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, errors.New("coordinate is out of range")
	}
	return v, nil
}

// cartSummaryData feeds the cart-summary fragment: rows priced from the
// catalog, or the one error message when the basket could not be priced.
type cartSummaryData struct {
	Error          string
	RestaurantName string
	Rows           []CartRow
	ItemsTotal     string
	Total          string
	Count          int
}

// cartSummaryFragment prices a posted basket against the catalog; anonymous
// requests are fine because menu prices are public.
func (s *Server) cartSummaryFragment(w http.ResponseWriter, r *http.Request) {
	restaurant, lines, err := parseCartJSON(formValue(r, "cart"))
	if err != nil {
		s.renderFragment(w, "cart-summary.gohtml", http.StatusBadRequest, cartSummaryData{Error: basketUnreadable})
		return
	}
	items, rows, err := resolveCart(r.Context(), s.db, restaurant, lines)
	if err != nil {
		// stale ids or an item from another kitchen: unpriceable basket
		s.log.Error("web cart resolve failed", "error", err)
		s.renderFragment(w, "cart-summary.gohtml", http.StatusBadRequest, cartSummaryData{Error: basketUnreadable})
		return
	}
	name, err := s.restaurantName(r.Context(), restaurant)
	if err != nil {
		s.log.Error("web cart restaurant name", "error", err)
		s.renderFragment(w, "cart-summary.gohtml", http.StatusBadRequest, cartSummaryData{Error: basketUnreadable})
		return
	}

	var total int64
	data := cartSummaryData{RestaurantName: name, Rows: rows}
	for _, item := range items {
		cents, err := orders.ParsePrice(item.Price.String())
		if err != nil {
			// resolveCart vouched for these prices; failing now is a bug
			s.log.Error("web cart price", "error", err)
			s.renderFragment(w, "cart-summary.gohtml", http.StatusBadRequest, cartSummaryData{Error: basketUnreadable})
			return
		}
		total += cents * int64(item.Qty)
		data.Count += item.Qty
	}
	data.ItemsTotal = orders.FormatCents(total)
	data.Total = orders.FormatCents(total)
	s.renderFragment(w, "cart-summary.gohtml", http.StatusOK, data)
}

// restaurantName reads one restaurant's display name for the summary
// headings; the catalog seed guarantees it exists for a priced basket.
func (s *Server) restaurantName(ctx context.Context, id uuid.UUID) (string, error) {
	var name string
	err := s.db.QueryRow(ctx, `SELECT name FROM restaurants WHERE id = $1`, id).Scan(&name)
	return name, err
}

// cartPageData is the basket screen's data; the rows themselves are built
// client-side from the stored basket plus the server-priced fragment.
type cartPageData struct{ Common }

// cartPage renders the basket screen.
func (s *Server) cartPage(w http.ResponseWriter, r *http.Request) {
	s.renderPage(w, "cart.gohtml", http.StatusOK, cartPageData{Common: s.common(r, "Your basket")})
}

// checkoutPageData drives the checkout page. Key is the idempotency key
// minted at this render and reused by every retry of the same basket; the
// Form field carries a failed submit's GDS summary and echoed basket.
type checkoutPageData struct {
	Common
	Key       string
	CentreLat float64
	CentreLng float64
	MockPay   bool
	Form      FormData
}

// checkoutPage renders the one-page checkout shell.
func (s *Server) checkoutPage(w http.ResponseWriter, r *http.Request) {
	viewer, ok := viewerFromContext(r.Context())
	if !ok {
		http.Redirect(w, r, "/signin?next="+urlQueryEscape("/checkout"), http.StatusSeeOther)
		return
	}
	if viewer.Role != auth.RoleCustomer {
		s.renderError(w, r, http.StatusForbidden, "Checkout is for customer accounts.")
		return
	}
	lat, lng := s.customerCentre(r.Context(), viewer.ID)
	s.renderPage(w, "checkout.gohtml", http.StatusOK, checkoutPageData{
		Common:    s.common(r, "Checkout"),
		Key:       uuid.NewString(),
		CentreLat: lat,
		CentreLng: lng,
		MockPay:   s.mockPay,
	})
}

// customerCentre returns the map's starting point: the customer's stored
// drop-off when they registered one, else the configured city centre.
func (s *Server) customerCentre(ctx context.Context, id uuid.UUID) (float64, float64) {
	var lat, lng *float64
	err := s.db.QueryRow(ctx, `SELECT lat, lng FROM customers WHERE id = $1`, id).Scan(&lat, &lng)
	if err != nil || lat == nil || lng == nil {
		// a missing row or a location-less profile: the city centre opens
		// the map, and the drop-off is picked explicitly anyway
		return s.cityLat, s.cityLng
	}
	return *lat, *lng
}

// checkoutSubmit places the order with catalog prices only, then runs the
// in-process mock payment when enabled. Re-renders keep the same
// idempotency key so a retry replays instead of double-charging.
func (s *Server) checkoutSubmit(w http.ResponseWriter, r *http.Request) {
	viewer, ok := viewerFromContext(r.Context())
	if !ok {
		http.Redirect(w, r, "/signin?next="+urlQueryEscape("/checkout"), http.StatusSeeOther)
		return
	}
	if viewer.Role != auth.RoleCustomer {
		s.renderError(w, r, http.StatusForbidden, "Checkout is for customer accounts.")
		return
	}

	key := formValue(r, "idempotency_key")
	form := FormData{
		Values: map[string]string{
			"cart":     formValue(r, "cart"),
			"drop_lat": formValue(r, "drop_lat"),
			"drop_lng": formValue(r, "drop_lng"),
		},
		Errors: map[string]string{},
	}
	centreLat, centreLng := s.customerCentre(r.Context(), viewer.ID)
	render := func(status int) {
		s.renderPage(w, "checkout.gohtml", status, checkoutPageData{
			Common:    s.common(r, "Checkout"),
			Key:       key,
			CentreLat: centreLat,
			CentreLng: centreLng,
			MockPay:   s.mockPay,
			Form:      form,
		})
	}

	if key == "" || len(key) > maxKeyLen {
		form.General = "This payment attempt has no valid reference — reload the page and try again."
		render(http.StatusBadRequest)
		return
	}
	restaurant, lines, err := parseCartJSON(form.Values["cart"])
	if err != nil {
		form.General = basketUnreadable
		render(http.StatusBadRequest)
		return
	}
	lat, err := parseCoord(form.Values["drop_lat"], 90)
	if err != nil {
		form.Errors["drop_lat"] = "Enter a latitude between -90 and 90."
	}
	lng, err := parseCoord(form.Values["drop_lng"], 180)
	if err != nil {
		form.Errors["drop_lng"] = "Enter a longitude between -180 and 180."
	}
	if len(form.Errors) > 0 {
		render(http.StatusBadRequest)
		return
	}

	items, _, err := resolveCart(r.Context(), s.db, restaurant, lines)
	if err != nil {
		s.log.Error("web checkout resolve failed", "error", err)
		form.General = basketUnreadable
		render(http.StatusBadRequest)
		return
	}

	order, _, err := s.orders.Create(r.Context(), key, orders.CreateInput{
		CustomerID:   viewer.ID,
		RestaurantID: restaurant,
		Items:        items,
		Drop:         &orders.Drop{Lat: lat, Lng: lng},
	})
	switch {
	case errors.Is(err, orders.ErrKeyReused):
		form.General = "This payment attempt was already used for a different basket — check your orders, or reload checkout."
		render(http.StatusUnprocessableEntity)
		return
	case errors.Is(err, orders.ErrRestaurantGone):
		form.General = "That restaurant is not taking orders right now."
		render(http.StatusBadRequest)
		return
	case errors.Is(err, orders.ErrMoney):
		form.General = "That basket is too large for one order — remove some items."
		render(http.StatusBadRequest)
		return
	case err != nil:
		s.log.Error("web checkout failed", "error", err)
		s.renderError(w, r, http.StatusInternalServerError, "We could not place your order. Please try again.")
		return
	}

	if s.mockPay {
		body, bodyErr := mockPayBody(order)
		_, err = s.payments.Process(r.Context(), payments.Event{
			ID:      "web-" + order.ID.String(),
			OrderID: order.ID,
			Amount:  string(order.Total),
		}, body)
		if bodyErr != nil {
			err = bodyErr
		}
		if err != nil {
			// the order exists and the same key retries safely, so the
			// failure is shown instead of failing the placement
			s.log.Error("web mock pay failed", "order_id", order.ID, "error", err)
			form.General = "We placed your order but the mock payment failed — check order status."
			render(http.StatusOK)
			return
		}
	}
	http.Redirect(w, r, "/orders/"+order.ID.String(), http.StatusSeeOther)
}

// mockPayEvent and its datum build the webhook body the payments service
// verifies; the field order fixes the literal bytes every retry sends.
type mockPayEvent struct {
	ID   string           `json:"id"`
	Type string           `json:"type"`
	Data mockPayEventData `json:"data"`
}

type mockPayEventData struct {
	OrderID string `json:"order_id"`
	Amount  string `json:"amount"`
}

// mockPayBody builds the mock provider's payment.succeeded webhook for one
// order; identical bytes on a retry make the repeat a duplicate, not a
// second charge.
func mockPayBody(order orders.Order) ([]byte, error) {
	return json.Marshal(mockPayEvent{
		ID:   "web-" + order.ID.String(),
		Type: "payment.succeeded",
		Data: mockPayEventData{OrderID: order.ID.String(), Amount: string(order.Total)},
	})
}
