package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
)

const (
	maxItems    = 100
	maxItemName = 200
	maxQty      = 100
	maxKeyLen   = 128
)

// price stays json.Number: the literal never becomes float64.
type orderItemRequest struct {
	Name  string      `json:"name"`
	Qty   int         `json:"qty"`
	Price json.Number `json:"price"`
}

// dropRequest keeps latitude and longitude as pointers so "absent" and the
// explicit zero stay distinguishable: a half-filled drop is a client error,
// never a silent (0, 0) delivery location.
type dropRequest struct {
	Lat *float64 `json:"lat"`
	Lng *float64 `json:"lng"`
}

type orderCreateRequest struct {
	RestaurantID string             `json:"restaurant_id"`
	Items        []orderItemRequest `json:"items"`
	Drop         *dropRequest       `json:"drop"`
}

func (s *Server) createOrder(w http.ResponseWriter, r *http.Request) {
	claims, ok := auth.ClaimsFromContext(r.Context())
	if !ok {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "authentication is misconfigured", nil)
		return
	}
	actorID, err := uuid.Parse(claims.Subject)
	if err != nil {
		writeError(w, r, http.StatusUnauthorized, "unauthenticated", "token subject is not a UUID", nil)
		return
	}

	// trim first: a whitespace-only key is an absent key, not an empty
	// string to store
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		writeError(w, r, http.StatusBadRequest, "missing_idempotency_key",
			"the Idempotency-Key header is required", nil)
		return
	}
	if len(key) > maxKeyLen {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"the Idempotency-Key header is too long",
			map[string]any{"fields": []string{"Idempotency-Key"}})
		return
	}

	var req orderCreateRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	in, fields := s.validateCreateRequest(req)
	if len(fields) > 0 {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body failed validation", map[string]any{"fields": fields})
		return
	}
	in.CustomerID = actorID

	order, created, err := s.orderService.Create(r.Context(), key, *in)
	switch {
	case errors.Is(err, orders.ErrKeyReused):
		writeError(w, r, http.StatusUnprocessableEntity, "idempotency_key_reused",
			"this Idempotency-Key was used with a different request body", nil)
	case errors.Is(err, orders.ErrRestaurantGone):
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body failed validation", map[string]any{"fields": []string{"restaurant_id"}})
	case errors.Is(err, orders.ErrNoLocation):
		// no drop given and the customer never registered a location:
		// a client error, not a broken server
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body failed validation", map[string]any{"fields": []string{"drop"}})
	case errors.Is(err, orders.ErrMoney):
		// each price passed validation, but the summed total crossed
		// NUMERIC(12,2), or the service saw a qty the handler never checks
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body failed validation", nil)
	case errors.Is(err, orders.ErrNoCustomer):
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"order creation is not configured", nil)
	case err != nil:
		s.log.Error("create order", "error", err)
		writeError(w, r, http.StatusInternalServerError, "internal_error", "order creation failed", nil)
	default:
		// DECISIONS 16: a replay returns the original order under the
		// original 201 status, marked with Idempotent-Replayed, so both
		// responses have the same status and shape
		if !created {
			w.Header().Set("Idempotent-Replayed", "true")
		}
		writeJSON(w, http.StatusCreated, order)
	}
}

// validateCreateRequest normalizes prices to two decimals, so the canonical
// hash sees "40.5" and "40.50" as the same body.
func (s *Server) validateCreateRequest(req orderCreateRequest) (*orders.CreateInput, []string) {
	var fields []string
	restaurantID, err := uuid.Parse(strings.TrimSpace(req.RestaurantID))
	if err != nil {
		fields = append(fields, "restaurant_id")
	}
	if len(req.Items) < 1 || len(req.Items) > maxItems {
		fields = append(fields, "items")
	}
	items := make([]orders.Item, 0, len(req.Items))
	for _, item := range req.Items {
		name := strings.TrimSpace(item.Name)
		if name == "" || len([]rune(name)) > maxItemName {
			fields = append(fields, "items[].name")
		}
		if item.Qty < 1 || item.Qty > maxQty {
			fields = append(fields, "items[].qty")
		}
		price, err := s.parsePrice(item.Price)
		if err != nil {
			fields = append(fields, "items[].price")
		}
		items = append(items, orders.Item{Name: name, Qty: item.Qty, Price: price})
	}
	// a drop must carry both coordinates in range; an omitted drop keeps the
	// "use the customer's registered location" contract
	var drop *orders.Drop
	if req.Drop != nil {
		if req.Drop.Lat == nil || req.Drop.Lng == nil {
			fields = append(fields, "drop")
		} else if *req.Drop.Lat < -90 || *req.Drop.Lat > 90 ||
			*req.Drop.Lng < -180 || *req.Drop.Lng > 180 {
			fields = append(fields, "drop")
		} else {
			drop = &orders.Drop{Lat: *req.Drop.Lat, Lng: *req.Drop.Lng}
		}
	}
	if len(fields) > 0 {
		return nil, fields
	}
	return &orders.CreateInput{
		RestaurantID: restaurantID,
		Items:        items,
		Drop:         drop,
	}, nil
}

// parsePrice normalizes a decimal literal to the canonical two-decimal form.
func (s *Server) parsePrice(raw json.Number) (json.Number, error) {
	literal := raw.String()
	if literal == "" {
		return "", errors.New("empty price")
	}
	cents, err := orders.ParsePrice(literal)
	if err != nil {
		return "", err
	}
	return json.Number(orders.FormatCents(cents)), nil
}

type orderStatusRequest struct {
	Status string `json:"status"`
}

func (s *Server) getOrder(w http.ResponseWriter, r *http.Request) {
	claims, ok := auth.ClaimsFromContext(r.Context())
	if !ok {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "authentication is misconfigured", nil)
		return
	}
	actorID, err := uuid.Parse(claims.Subject)
	if err != nil {
		writeError(w, r, http.StatusUnauthorized, "unauthenticated", "token subject is not a UUID", nil)
		return
	}
	orderID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_failed", "path parameter is not a UUID", nil)
		return
	}

	order, err := s.orderService.Get(r.Context(), orderID)
	switch {
	case errors.Is(err, orders.ErrNotFound):
		writeError(w, r, http.StatusNotFound, "not_found", "order not found", nil)
	case err != nil:
		s.log.Error("get order", "error", err)
		writeError(w, r, http.StatusInternalServerError, "internal_error", "loading the order failed", nil)
	case !orders.CanView(&order, claims.Role, actorID):
		writeError(w, r, http.StatusForbidden, "forbidden", "this order is not yours to view", nil)
	default:
		// the stop sequence rides along, redacted by the reading role
		s.writeOrderView(w, r, order, claims.Role)
	}
}

func (s *Server) changeOrderStatus(w http.ResponseWriter, r *http.Request) {
	claims, ok := auth.ClaimsFromContext(r.Context())
	if !ok {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "authentication is misconfigured", nil)
		return
	}
	actorID, err := uuid.Parse(claims.Subject)
	if err != nil {
		writeError(w, r, http.StatusUnauthorized, "unauthenticated", "token subject is not a UUID", nil)
		return
	}
	orderID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_failed", "path parameter is not a UUID", nil)
		return
	}

	var req orderStatusRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	to := orders.Status(strings.TrimSpace(req.Status))
	if !validStatusString(to) {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body failed validation", map[string]any{"fields": []string{"status"}})
		return
	}

	order, err := s.orderService.Transition(r.Context(), orders.TransitionInput{
		OrderID: orderID, ActorID: actorID, Role: claims.Role, To: to,
	})
	var illegal *orders.ErrIllegalTransition
	switch {
	case errors.As(err, &illegal):
		writeError(w, r, http.StatusConflict, "invalid_transition", illegal.Error(), nil)
	case errors.Is(err, orders.ErrPaymentNeeded):
		writeError(w, r, http.StatusConflict, "payment_required",
			"the order must be paid before the restaurant accepts it", nil)
	case errors.Is(err, orders.ErrForbidden):
		writeError(w, r, http.StatusForbidden, "forbidden",
			"your role or this order does not allow that status change", nil)
	case errors.Is(err, orders.ErrNotFound):
		writeError(w, r, http.StatusNotFound, "not_found", "order not found", nil)
	case err != nil:
		s.log.Error("transition order", "error", err, "order_id", orderID)
		writeError(w, r, http.StatusInternalServerError, "internal_error", "status change failed", nil)
	default:
		// the dispatch task goes out only after the READY transaction
		// committed; a lost enqueue is the reconciler's job to cover
		s.enqueueDispatch(r.Context(), order)
		// a delivery freed a rider slot: the oldest waiting READY order
		// gets its dispatch task now, not at the next reconciler tick
		if order.Status == orders.StatusDelivered {
			s.dispatchAfterDelivery(r.Context())
		}
		// the stream side learns the new status through pub/sub; a lost
		// publish is covered by each stream's periodic re-read
		s.publishOrderStatus(r.Context(), order)
		s.writeOrderView(w, r, order, claims.Role)
	}
}

func validStatusString(status orders.Status) bool {
	switch status {
	case orders.StatusPlaced, orders.StatusAccepted, orders.StatusReady,
		orders.StatusPickedUp, orders.StatusDelivered, orders.StatusCancelled:
		return true
	}
	return false
}
