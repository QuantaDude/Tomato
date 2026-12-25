package tracking

import (
	"time"

	"github.com/quantadude/tomato/internal/geo"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/riders"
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

// eta returns the estimated delivery time for the order's current stage,
// section 8's table, or false when the order can no longer be delivered.
func eta(order orders.Order, pickup orders.Drop, pos *riders.PingEvent, now time.Time) (time.Time, bool) {
	switch order.Status {
	case orders.StatusDelivered, orders.StatusCancelled:
		return time.Time{}, false
	}
	restToDrop := geo.TravelTime(geo.DistanceM(
		pickup.Lat, pickup.Lng, order.DeliveryLat, order.DeliveryLng))
	if order.Status == orders.StatusPickedUp {
		// the food is with the rider; without a position the best
		// remaining estimate is the restaurant-to-drop leg
		if pos == nil {
			return now.Add(restToDrop), true
		}
		toDrop := geo.TravelTime(geo.DistanceM(
			pos.Lat, pos.Lng, order.DeliveryLat, order.DeliveryLng))
		return now.Add(toDrop), true
	}
	// the kitchen's remaining prep: the default window counts from
	// creation until READY; after READY the food is done
	prep := time.Duration(0)
	if order.Status != orders.StatusReady {
		if left := order.CreatedAt.Add(orders.DefaultPrepTime).Sub(now); left > 0 {
			prep = left
		}
	}
	if order.AssignedRiderID == nil {
		return now.Add(prep + DefaultPickupTime + restToDrop), true
	}
	riderToRest := DefaultPickupTime
	if pos != nil {
		riderToRest = geo.TravelTime(geo.DistanceM(
			pos.Lat, pos.Lng, pickup.Lat, pickup.Lng))
	}
	if prep > riderToRest {
		riderToRest = prep
	}
	return now.Add(riderToRest + restToDrop), true
}
