package tracking

import (
	"math"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/riders"
)

// meridianDegrees converts a straight-line north-south distance to the
// latitude degrees that produce it, so the travel terms are exact.
func meridianDegrees(metres float64) float64 {
	return metres / 6371000.0 * 180 / math.Pi
}

// travelSeconds is the section 8 model spelled out for the test:
// metres x 1.3 at 20 km/h, whole seconds.
func travelSeconds(metres float64) int64 {
	seconds := metres * RoadFactorTest / (20.0 * 1000 / 3600)
	return int64(math.Round(seconds))
}

// RoadFactorTest mirrors geo.RoadFactor without importing the code under
// test into the expectation.
const RoadFactorTest = 1.3

// etaFixture is one order at a known stage, priced by hand.
type etaFixture struct {
	name     string
	status   orders.Status
	rider    *uuid.UUID
	pos      *riders.PingEvent
	stops    []orders.Drop
	age      time.Duration
	wantLegs time.Duration // the wanted ETA offset from now
}

func TestETAStages(t *testing.T) {
	pickup := orders.Drop{Lat: 28.60, Lng: 77.20}
	// the drop sits exactly 3 km north of the restaurant
	drop := orders.Drop{Lat: 28.60 + meridianDegrees(3000), Lng: 77.20}
	restToDrop := time.Duration(travelSeconds(3000)) * time.Second

	// a rider 1 km south of the restaurant (2 km from the drop)
	rider := uuid.MustParse("00000000-0000-4000-8000-000000000d01")
	riderPos := &riders.PingEvent{Lat: 28.60 - meridianDegrees(1000), Lng: 77.20}
	riderToRest := time.Duration(travelSeconds(1000)) * time.Second

	// a pickup position 500 m south of the drop
	pickedPos := &riders.PingEvent{Lat: 28.60 + meridianDegrees(2500), Lng: 77.20}
	toDrop := time.Duration(travelSeconds(500)) * time.Second
	// the leg a chained stop adds: stop-to-drop, 2 km
	toDrop2km := time.Duration(travelSeconds(2000)) * time.Second

	prep := orders.DefaultPrepTime
	cases := []etaFixture{
		{
			name:     "PLACED, fresh: full prep, default pickup and the drop leg",
			status:   orders.StatusPlaced,
			wantLegs: prep + DefaultPickupTime + restToDrop,
		},
		{
			name:     "ACCEPTED, 20 minutes old: prep is over",
			status:   orders.StatusAccepted,
			age:      20 * time.Minute,
			wantLegs: DefaultPickupTime + restToDrop,
		},
		{
			name:     "READY, no rider: no prep, default pickup and the drop leg",
			status:   orders.StatusReady,
			wantLegs: DefaultPickupTime + restToDrop,
		},
		{
			name:     "READY, rider 1 km away: both road legs",
			status:   orders.StatusReady,
			rider:    &rider,
			pos:      riderPos,
			wantLegs: riderToRest + restToDrop,
		},
		{
			name:     "READY, assigned rider without a position: default pickup leg",
			status:   orders.StatusReady,
			rider:    &rider,
			wantLegs: DefaultPickupTime + restToDrop,
		},
		{
			name:     "PICKED_UP, 500 m from the drop",
			status:   orders.StatusPickedUp,
			rider:    &rider,
			pos:      pickedPos,
			wantLegs: toDrop,
		},
		{
			name:     "PICKED_UP without a position: the restaurant-to-drop leg",
			status:   orders.StatusPickedUp,
			rider:    &rider,
			wantLegs: restToDrop,
		},
		{
			// section 8: the picked-up leg includes any earlier batched
			// stop, so the second customer's ETA counts the first drop
			name:   "PICKED_UP carrying an earlier order: both legs chained",
			status: orders.StatusPickedUp,
			rider:  &rider,
			pos:    &riders.PingEvent{Lat: 28.60, Lng: 77.20},
			stops: []orders.Drop{
				// one stop 1 km north of the restaurant, 2 km south of the drop
				{Lat: 28.60 + meridianDegrees(1000), Lng: 77.20},
			},
			wantLegs: time.Duration(travelSeconds(1000))*time.Second + toDrop2km,
		},
		{
			name:   "PICKED_UP carrying two earlier orders: three legs chained",
			status: orders.StatusPickedUp,
			rider:  &rider,
			pos:    &riders.PingEvent{Lat: 28.60, Lng: 77.20},
			stops: []orders.Drop{
				{Lat: 28.60 + meridianDegrees(1000), Lng: 77.20},
				{Lat: 28.60 + meridianDegrees(2000), Lng: 77.20},
			},
			wantLegs: time.Duration(travelSeconds(3000)) * time.Second,
		},
		{
			name:     "PICKED_UP with a stop but no position: the stop chains from the restaurant",
			status:   orders.StatusPickedUp,
			rider:    &rider,
			stops:    []orders.Drop{{Lat: 28.60 + meridianDegrees(1500), Lng: 77.20}},
			wantLegs: time.Duration(travelSeconds(3000)) * time.Second,
		},
	}

	now := time.Now()
	for _, tc := range cases {
		order := orders.Order{
			Status:      tc.status,
			DeliveryLat: drop.Lat,
			DeliveryLng: drop.Lng,
			CreatedAt:   now.Add(-tc.age),
		}
		if tc.rider != nil {
			order.AssignedRiderID = tc.rider
		}
		got, ok := eta(order, pickup, tc.pos, tc.stops, now)
		if !ok {
			t.Fatalf("%s: eta reported no estimate", tc.name)
		}
		want := now.Add(tc.wantLegs)
		if diff := got.Sub(want); diff < -time.Second || diff > time.Second {
			t.Fatalf("%s: eta = %s, want %s (diff %s)", tc.name, got, want, diff)
		}
	}
}

func TestETATerminalStatusesHaveNoEstimate(t *testing.T) {
	pickup := orders.Drop{Lat: 28.60, Lng: 77.20}
	for _, status := range []orders.Status{orders.StatusDelivered, orders.StatusCancelled} {
		order := orders.Order{
			Status:      status,
			DeliveryLat: 28.61, DeliveryLng: 77.21,
			CreatedAt: time.Now(),
		}
		if _, ok := eta(order, pickup, nil, nil, time.Now()); ok {
			t.Fatalf("%s: eta returned an estimate for a terminal order", status)
		}
	}
}

// TestETANumeric pins the numeric faces of one ETA: whole seconds left,
// floored at zero, and the same rounded up to whole minutes, so the two
// fields a client renders can never disagree.
func TestETANumeric(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name        string
		offset      time.Duration
		wantSeconds int64
		wantMinutes int64
	}{
		{"two minutes and change", 125 * time.Second, 125, 3},
		{"sub-second remainder floors the seconds", 90400 * time.Millisecond, 90, 2},
		{"a whole minute", 60 * time.Second, 60, 1},
		{"zero remaining", 0, 0, 0},
		{"a passed ETA floors at zero", -5 * time.Second, 0, 0},
	}
	for _, tc := range cases {
		seconds, minutes := etaNumeric(now.Add(tc.offset), now)
		if seconds != tc.wantSeconds || minutes != tc.wantMinutes {
			t.Fatalf("%s: etaNumeric = (%d, %d), want (%d, %d)",
				tc.name, seconds, minutes, tc.wantSeconds, tc.wantMinutes)
		}
		// the pair stays self-consistent: minutes is ceil(seconds / 60)
		if minutes*60 < seconds || minutes*60 >= seconds+60 {
			t.Fatalf("%s: minutes %d does not ceil seconds %d", tc.name, minutes, seconds)
		}
	}
}
