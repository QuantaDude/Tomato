package orders

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
)

type Status string

const (
	StatusPlaced    Status = "PLACED"
	StatusAccepted  Status = "ACCEPTED"
	StatusReady     Status = "READY"
	StatusPickedUp  Status = "PICKED_UP"
	StatusDelivered Status = "DELIVERED"
	StatusCancelled Status = "CANCELLED"
)

// PaymentStatus mirrors the payment_status CHECK in migration 000002.
type PaymentStatus string

const (
	PaymentPending   PaymentStatus = "PENDING"
	PaymentSucceeded PaymentStatus = "SUCCEEDED"
	PaymentFailed    PaymentStatus = "FAILED"
	PaymentRefundReq PaymentStatus = "REFUND_REQUIRED"
	PaymentRefunded  PaymentStatus = "REFUNDED"
)

func validStatus(s Status) bool {
	switch s {
	case StatusPlaced, StatusAccepted, StatusReady, StatusPickedUp,
		StatusDelivered, StatusCancelled:
		return true
	}
	return false
}

// Item carries price as the exact decimal literal from the request
// (json.Number), so items stay numbers in JSONB and in responses; totals
// are computed from these, never from float64.
type Item struct {
	Name  string      `json:"name"`
	Qty   int         `json:"qty"`
	Price json.Number `json:"price"`
}

// MoneyJSON renders a decimal string like "250.00" as a JSON number, because
// the brief says order JSON carries total as a number.
type MoneyJSON string

// UnmarshalJSON accepts the numeric form so tests and clients can decode a
// response back into an Order.
func (m *MoneyJSON) UnmarshalJSON(data []byte) error {
	text := strings.TrimSpace(string(data))
	if text == "" || text == "null" {
		*m = "0.00"
		return nil
	}
	for _, ch := range text {
		if (ch < '0' || ch > '9') && ch != '.' && ch != '-' {
			return fmt.Errorf("money %q is not a plain decimal", text)
		}
	}
	*m = MoneyJSON(text)
	return nil
}

func (m MoneyJSON) MarshalJSON() ([]byte, error) {
	if m == "" {
		return []byte("0.00"), nil
	}
	for _, ch := range string(m) {
		if (ch < '0' || ch > '9') && ch != '.' && ch != '-' {
			return nil, fmt.Errorf("money %q is not a plain decimal", string(m))
		}
	}
	return []byte(m), nil
}

// Drop is the delivery location; nil means "use the customer's stored one".
type Drop struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

type Order struct {
	ID              uuid.UUID     `json:"id"`
	CustomerID      uuid.UUID     `json:"customer_id"`
	RestaurantID    uuid.UUID     `json:"restaurant_id"`
	AssignedRiderID *uuid.UUID    `json:"assigned_rider_id"`
	Status          Status        `json:"status"`
	PaymentStatus   PaymentStatus `json:"payment_status"`
	Items           []Item        `json:"items"`
	Total           MoneyJSON     `json:"total"`
	DeliveryLat     float64       `json:"delivery_lat"`
	DeliveryLng     float64       `json:"delivery_lng"`
	PromisedAt      time.Time     `json:"promised_at"`
	ReadyAt         *time.Time    `json:"ready_at"`
	CreatedAt       time.Time     `json:"created_at"`
	UpdatedAt       time.Time     `json:"updated_at"`
}

// The restaurant and customer roles also require owning the order, and the
// rider requires being the assigned rider (ARCHITECTURE section 5).
type transitionRule struct {
	roles []auth.Role
}

// transitions is the single Go table from ARCHITECTURE section 5; the
// cancellation matrix is folded into the same table.
var transitions = map[Status]map[Status]transitionRule{
	StatusPlaced: {
		StatusAccepted:  {roles: []auth.Role{auth.RoleRestaurant, auth.RoleAdmin}},
		StatusCancelled: {roles: []auth.Role{auth.RoleCustomer, auth.RoleRestaurant, auth.RoleAdmin}},
	},
	StatusAccepted: {
		StatusReady:     {roles: []auth.Role{auth.RoleRestaurant, auth.RoleAdmin}},
		StatusCancelled: {roles: []auth.Role{auth.RoleRestaurant, auth.RoleAdmin}},
	},
	StatusReady: {
		StatusPickedUp:  {roles: []auth.Role{auth.RoleRider}},
		StatusCancelled: {roles: []auth.Role{auth.RoleAdmin}},
	},
	StatusPickedUp: {
		StatusDelivered: {roles: []auth.Role{auth.RoleRider}},
	},
	StatusDelivered: {},
	StatusCancelled: {},
}

// ErrIllegalTransition describes a from->to edge that does not exist at all.
type ErrIllegalTransition struct {
	From Status
	To   Status
}

func (e *ErrIllegalTransition) Error() string {
	return fmt.Sprintf("%s cannot move to %s", e.From, e.To)
}

// AllowedRoles returns the roles permitted on the from->to edge, or
// *ErrIllegalTransition when the edge does not exist.
func AllowedRoles(from, to Status) ([]auth.Role, error) {
	rules, ok := transitions[from]
	if !ok {
		return nil, &ErrIllegalTransition{From: from, To: to}
	}
	rule, ok := rules[to]
	if !ok {
		return nil, &ErrIllegalTransition{From: from, To: to}
	}
	return rule.roles, nil
}

// StatusRank orders the statuses along the state machine: every legal
// transition strictly increases it, so a rank that does not advance is
// a stale view (DELIVERED and CANCELLED tie: neither follows the other).
func StatusRank(s Status) int {
	switch s {
	case StatusPlaced:
		return 1
	case StatusAccepted:
		return 2
	case StatusReady:
		return 3
	case StatusPickedUp:
		return 4
	case StatusDelivered, StatusCancelled:
		return 5
	}
	return 0
}

// AllStatuses is used by tests to walk the full transition matrix.
func AllStatuses() []Status {
	return []Status{StatusPlaced, StatusAccepted, StatusReady,
		StatusPickedUp, StatusDelivered, StatusCancelled}
}

// CanView reports read access: owner customer, owning restaurant, assigned
// rider or admin (ARCHITECTURE section 4).
func CanView(order *Order, role auth.Role, actor uuid.UUID) bool {
	switch role {
	case auth.RoleAdmin:
		return true
	case auth.RoleCustomer:
		return order.CustomerID == actor
	case auth.RoleRestaurant:
		return order.RestaurantID == actor
	case auth.RoleRider:
		return order.AssignedRiderID != nil && *order.AssignedRiderID == actor
	}
	return false
}

// canonicalCreateRequest is the hash input: restaurant, normalized prices
// and drop as sent. The restaurant must be in the digest: the same key with
// the same items at another restaurant is a different request, not a replay.
type canonicalCreateRequest struct {
	RestaurantID uuid.UUID `json:"restaurant_id"`
	Items        []Item    `json:"items"`
	Drop         *Drop     `json:"drop"`
}

func canonicalJSON(restaurant uuid.UUID, items []Item, drop *Drop) ([]byte, error) {
	return json.Marshal(canonicalCreateRequest{
		RestaurantID: restaurant,
		Items:        items,
		Drop:         drop,
	})
}
