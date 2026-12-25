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

// eta returns the estimated delivery time for the order's stage
// (section 8's table), or false when the order can no longer be
// delivered. stops are the earlier batched stops (DECISIONS 61).
func eta(order orders.Order, pickup orders.Drop, pos *riders.PingEvent,
	stops []orders.Drop, now time.Time) (time.Time, bool) {
	switch order.Status {
	case orders.StatusDelivered, orders.StatusCancelled:
		return time.Time{}, false
	}
	if order.Status == orders.StatusPickedUp {
		// the food is with the rider; without a position the route is
		// priced from the restaurant, the best remaining estimate
		fromLat, fromLng := pickup.Lat, pickup.Lng
		if pos != nil {
			fromLat, fromLng = pos.Lat, pos.Lng
		}
		var total time.Duration
		for _, stop := range stops {
			total += geo.TravelTime(geo.DistanceM(fromLat, fromLng, stop.Lat, stop.Lng))
			fromLat, fromLng = stop.Lat, stop.Lng
		}
		total += geo.TravelTime(geo.DistanceM(
			fromLat, fromLng, order.DeliveryLat, order.DeliveryLng))
		return now.Add(total), true
	}
	restToDrop := geo.TravelTime(geo.DistanceM(
		pickup.Lat, pickup.Lng, order.DeliveryLat, order.DeliveryLng))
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
