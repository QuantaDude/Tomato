package httpapi

import (
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/route"
)

// stopView is one stop as a role sees it: customers and restaurants
// read only their own stops — kind, stops_before, ETA — never another
// order's id or coordinates; riders and admins see the full stop.
type stopView struct {
	Kind string `json:"kind"`
	// OrderID, Lat and Lng ride only on the rider and admin views
	OrderID     string     `json:"order_id,omitempty"`
	Lat         *float64   `json:"lat,omitempty"`
	Lng         *float64   `json:"lng,omitempty"`
	StopsBefore int        `json:"stops_before"`
	ETA         *time.Time `json:"eta"`
}

// orderView is the order plus its stop sequence: the route the assigned
// rider carries, redacted by the caller's role.
type orderView struct {
	orders.Order
	Stops []stopView `json:"stops,omitempty"`
}

// writeOrderView renders one order with its stop sequence for the
// reading role. Unassigned and terminal orders carry no stops; a
// failed route read omits them and logs, keeping the view alive.
func (s *Server) writeOrderView(w http.ResponseWriter, r *http.Request,
	order orders.Order, role auth.Role) {
	view := orderView{Order: order}
	if s.tracking != nil {
		stops, err := s.tracking.Stops(r.Context(), order)
		if err != nil {
			s.log.Error("read the stop sequence",
				"order_id", order.ID, "error", err)
		} else {
			view.Stops = stopViews(stops, order.ID, role)
		}
	}
	writeJSON(w, http.StatusOK, view)
}

// stopViews redacts the planned sequence per role: stops_before counts
// the stops that come first in the full sequence, so a customer reads
// their place in the queue without learning who else rides along.
func stopViews(stops []route.Stop, ownID uuid.UUID, role auth.Role) []stopView {
	full := role == auth.RoleRider || role == auth.RoleAdmin
	views := make([]stopView, 0, len(stops))
	for i, stop := range stops {
		if !full && stop.OrderID != ownID {
			continue
		}
		view := stopView{
			Kind:        string(stop.Kind),
			StopsBefore: i,
			ETA:         &stop.ArriveAt,
		}
		if full {
			view.OrderID = stop.OrderID.String()
			lat, lng := stop.Point.Lat, stop.Point.Lng
			view.Lat, view.Lng = &lat, &lng
		}
		views = append(views, view)
	}
	if len(views) == 0 {
		return nil
	}
	return views
}
