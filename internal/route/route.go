// Package route plans one rider's stop sequence (section 12,
// DECISIONS 82): pending pickups in accept order, then every drop in
// pickup order — FIFO, first-collected food delivers first.
package route

import (
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/geo"
)

// StopKind names one stop of the sequence.
type StopKind string

const (
	StopPickup StopKind = "pickup"
	StopDrop   StopKind = "drop"
)

// Point is a latitude/longitude pair the planner starts from.
type Point struct {
	Lat, Lng float64
}

// Order is one order the rider carries, in route terms: both ends of
// its trip, whether the food is already collected, and the sequence key
// — the pickup time when picked up, else the accept time (DECISIONS 82).
type Order struct {
	ID       uuid.UUID
	Pickup   Point
	Drop     Point
	PickedUp bool
	Seq      time.Time
}

// Stop is one planned stop with its estimated arrival time.
type Stop struct {
	Kind     StopKind
	OrderID  uuid.UUID
	Point    Point
	ArriveAt time.Time
}

// Plan walks the sequence: pending pickups in sequence order, then
// drops in the same order. firstLeg prices the first leg when no live
// position exists; later legs chain from the first stop (DECISIONS 50).
func Plan(from *Point, firstLeg time.Duration, held []Order, now time.Time) []Stop {
	ordered := make([]Order, len(held))
	copy(ordered, held)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Seq.Equal(ordered[j].Seq) {
			return ordered[i].ID.String() < ordered[j].ID.String()
		}
		return ordered[i].Seq.Before(ordered[j].Seq)
	})

	var stops []Stop
	at := now
	origin := from
	price := func(to Point) {
		if origin == nil {
			at = at.Add(firstLeg)
		} else {
			at = at.Add(geo.TravelTime(geo.DistanceM(origin.Lat, origin.Lng, to.Lat, to.Lng)))
		}
		origin = &to
	}
	for _, order := range ordered {
		if order.PickedUp {
			continue
		}
		price(order.Pickup)
		stops = append(stops, Stop{Kind: StopPickup, OrderID: order.ID, Point: order.Pickup, ArriveAt: at})
	}
	for _, order := range ordered {
		price(order.Drop)
		stops = append(stops, Stop{Kind: StopDrop, OrderID: order.ID, Point: order.Drop, ArriveAt: at})
	}
	return stops
}

// BatchDelta prices the batching cost of two orders on one route: each
// drop ETA's growth versus its solo route. from nil prices the first
// leg at firstLeg, so an unpinged rider still gets a decidable pair.
func BatchDelta(from *Point, firstLeg time.Duration, a, b Order, now time.Time) (growA, growB time.Duration) {
	soloDrop := func(o Order) time.Time {
		at := now
		if from == nil {
			at = at.Add(firstLeg)
		} else {
			at = at.Add(geo.TravelTime(geo.DistanceM(from.Lat, from.Lng, o.Pickup.Lat, o.Pickup.Lng)))
		}
		return at.Add(geo.TravelTime(geo.DistanceM(o.Pickup.Lat, o.Pickup.Lng, o.Drop.Lat, o.Drop.Lng)))
	}
	var batchA, batchB time.Time
	for _, stop := range Plan(from, firstLeg, []Order{a, b}, now) {
		if stop.Kind != StopDrop {
			continue
		}
		if stop.OrderID == a.ID {
			batchA = stop.ArriveAt
		}
		if stop.OrderID == b.ID {
			batchB = stop.ArriveAt
		}
	}
	return batchA.Sub(soloDrop(a)), batchB.Sub(soloDrop(b))
}
