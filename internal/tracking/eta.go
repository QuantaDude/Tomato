package tracking

import (
	"time"

	"github.com/quantadude/tomato/internal/geo"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/riders"
	"github.com/quantadude/tomato/internal/route"
)

// DefaultPickupTime prices the legs no live position can: the assign-
// and-ride-to-restaurant stretch before a rider exists, and an assigned
// rider who has not pinged (an assumption, DECISIONS 50).
const DefaultPickupTime = 10 * time.Minute

// etaNumeric renders one ETA as the wire's numeric faces: the whole
// seconds remaining, floored at zero, and the same rounded up to whole
// minutes, so eta_minutes is always ceil(eta_seconds / 60) (DECISIONS 48).
func etaNumeric(at, now time.Time) (seconds, minutes int64) {
	if left := at.Sub(now); left > 0 {
		seconds = int64(left / time.Second)
	}
	if seconds > 0 {
		minutes = (seconds + 59) / 60
	}
	return seconds, minutes
}

// eta prices the delivery along the rider's planned stop sequence
// (DECISIONS 82): an assigned order rides the full route, replacing
// decision 61's single-order view; unassigned keeps section 8's window.
func eta(order orders.Order, pickup orders.Drop, pos *riders.PingEvent,
	held []route.Order, now time.Time) (time.Time, bool) {
	switch order.Status {
	case orders.StatusDelivered, orders.StatusCancelled:
		return time.Time{}, false
	}

	restToDrop := geo.TravelTime(geo.DistanceM(
		pickup.Lat, pickup.Lng, order.DeliveryLat, order.DeliveryLng))
	if order.AssignedRiderID == nil {
		// the kitchen's remaining prep: the default window counts from
		// creation until READY; after READY the food is done
		prep := time.Duration(0)
		if order.Status != orders.StatusReady {
			if left := order.CreatedAt.Add(orders.DefaultPrepTime).Sub(now); left > 0 {
				prep = left
			}
		}
		return now.Add(prep + DefaultPickupTime + restToDrop), true
	}

	held = withOwn(order, pickup, held)
	for _, stop := range route.Plan(routeOrigin(pos, held, pickup), DefaultPickupTime, held, now) {
		if stop.Kind == route.StopDrop && stop.OrderID == order.ID {
			return stop.ArriveAt, true
		}
	}

	// unreachable while withOwn guarantees the own order a stop; the
	// direct window is the defensive answer if that ever changes
	return now.Add(DefaultPickupTime + restToDrop), true
}

// routeOrigin picks the walk's start: the live position; else the
// restaurant while all the food is aboard (DECISIONS 61's assumption);
// else nil, which leaves the first leg at the default pickup time.
func routeOrigin(pos *riders.PingEvent, held []route.Order, pickup orders.Drop) *route.Point {
	if pos != nil {
		return &route.Point{Lat: pos.Lat, Lng: pos.Lng}
	}
	if !anyPending(held) {
		return &route.Point{Lat: pickup.Lat, Lng: pickup.Lng}
	}
	return nil
}

// anyPending reports whether any order on the route still needs its
// pickup: the position fallback differs between the two shapes.
func anyPending(held []route.Order) bool {
	for _, order := range held {
		if !order.PickedUp {
			return true
		}
	}
	return false
}

// withOwn guarantees the own order rides its rider's route: the fresh
// route read may have raced the caller's cached order row, and a
// degraded read (database unreachable) must still price a solo route.
func withOwn(order orders.Order, pickup orders.Drop, held []route.Order) []route.Order {
	for _, carried := range held {
		if carried.ID == order.ID {
			return held
		}
	}
	own := route.Order{
		ID:       order.ID,
		Pickup:   route.Point{Lat: pickup.Lat, Lng: pickup.Lng},
		Drop:     route.Point{Lat: order.DeliveryLat, Lng: order.DeliveryLng},
		PickedUp: order.Status == orders.StatusPickedUp,
		// the best anchor a degraded read has; the next route read
		// corrects it
		Seq: order.UpdatedAt,
	}
	return append(append([]route.Order{}, held...), own)
}
