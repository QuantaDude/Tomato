package route

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

var testNow = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

func orderAt(id string, pickup Point, drop Point, pickedUp bool, seq time.Time) Order {
	return Order{ID: uuid.MustParse(id), Pickup: pickup, Drop: drop, PickedUp: pickedUp, Seq: seq}
}

// The sequence is FIFO: the pickups in assignment order, then every
// drop in pickup order, so the first-collected food delivers first.
func TestPlanSequencesPickupsThenDropsInAssignmentOrder(t *testing.T) {
	t.Parallel()
	earlier := testNow
	later := testNow.Add(5 * time.Minute)
	a := orderAt("11111111-1111-1111-1111-111111111111",
		Point{Lat: 28.610, Lng: 77.200}, Point{Lat: 28.615, Lng: 77.205}, false, earlier)
	b := orderAt("22222222-2222-2222-2222-222222222222",
		Point{Lat: 28.611, Lng: 77.201}, Point{Lat: 28.616, Lng: 77.206}, false, later)

	origin := &Point{Lat: 28.612, Lng: 77.202}
	stops := Plan(origin, 10*time.Minute, []Order{b, a}, testNow)

	wantKinds := []StopKind{StopPickup, StopPickup, StopDrop, StopDrop}
	if len(stops) != 4 {
		t.Fatalf("stops = %d, want 4", len(stops))
	}
	for i, stop := range stops {
		if stop.Kind != wantKinds[i] {
			t.Fatalf("stop %d kind = %s, want %s", i, stop.Kind, wantKinds[i])
		}
	}
	if stops[0].OrderID != a.ID || stops[1].OrderID != b.ID {
		t.Fatalf("pickup order = %s, %s, want a then b", stops[0].OrderID, stops[1].OrderID)
	}
	if stops[2].OrderID != a.ID || stops[3].OrderID != b.ID {
		t.Fatalf("drop order = %s, %s, want a then b", stops[2].OrderID, stops[3].OrderID)
	}
	for i := 1; i < len(stops); i++ {
		if stops[i].ArriveAt.Before(stops[i-1].ArriveAt) {
			t.Fatalf("stop %d arrives before its predecessor", i)
		}
	}
}

// A picked-up order contributes no pickup stop, and its drop keeps its
// place in pickup order — the carried model of DECISIONS 61.
func TestPlanChainsACarriedOrderBehindTheRemainingPickup(t *testing.T) {
	t.Parallel()
	picked := orderAt("11111111-1111-1111-1111-111111111111",
		Point{Lat: 28.610, Lng: 77.200}, Point{Lat: 28.615, Lng: 77.205},
		true, testNow)
	pending := orderAt("22222222-2222-2222-2222-222222222222",
		Point{Lat: 28.611, Lng: 77.201}, Point{Lat: 28.616, Lng: 77.206},
		false, testNow.Add(5*time.Minute))

	stops := Plan(&Point{Lat: 28.612, Lng: 77.202}, 10*time.Minute,
		[]Order{pending, picked}, testNow)
	wantKinds := []StopKind{StopPickup, StopDrop, StopDrop}
	if len(stops) != 3 {
		t.Fatalf("stops = %d, want 3", len(stops))
	}
	for i, stop := range stops {
		if stop.Kind != wantKinds[i] {
			t.Fatalf("stop %d kind = %s, want %s", i, stop.Kind, wantKinds[i])
		}
	}
	if stops[1].OrderID != picked.ID || stops[2].OrderID != pending.ID {
		t.Fatal("the carried order's drop must come first, then the pending one's")
	}
}

// Without a live position the first leg prices at the fallback and the
// route chains from the first stop, matching the solo ETA's shape.
func TestPlanPricesTheFirstLegAtTheFallbackWithoutAPosition(t *testing.T) {
	t.Parallel()
	solo := orderAt("11111111-1111-1111-1111-111111111111",
		Point{Lat: 28.610, Lng: 77.200}, Point{Lat: 28.615, Lng: 77.205}, false, testNow)

	stops := Plan(nil, 10*time.Minute, []Order{solo}, testNow)
	if len(stops) != 2 {
		t.Fatalf("stops = %d, want 2", len(stops))
	}
	if got := stops[0].ArriveAt.Sub(testNow); got != 10*time.Minute {
		t.Fatalf("first leg = %v, want the fallback 10m", got)
	}
	if !stops[1].ArriveAt.After(stops[0].ArriveAt) {
		t.Fatal("the drop must chain from the pickup, not the fallback again")
	}
}

// The batching cost of the classic detour: both restaurants at one
// point, A's drop 2 km out, B's drop back at the restaurant leaves B's
// ETA growing by the out-and-back — past the 8-minute limit.
func TestBatchDeltaPricesEachOrderGrowth(t *testing.T) {
	t.Parallel()
	restaurant := Point{Lat: 28.610, Lng: 77.200}
	farDrop := Point{Lat: 28.610, Lng: 77.2238} // ~2.3 km east
	a := orderAt("11111111-1111-1111-1111-111111111111", restaurant, farDrop, false, testNow)
	b := orderAt("22222222-2222-2222-2222-222222222222", restaurant, restaurant, false, testNow.Add(time.Minute))

	// small detours stay small: two nearby drops add almost nothing
	growA, growB := BatchDelta(&Point{Lat: 28.610, Lng: 77.199}, 10*time.Minute, a, a, testNow)
	if growA != 0 || growB != 0 {
		t.Fatalf("an order batched with itself grows %v/%v, want 0/0", growA, growB)
	}

	// the out-and-back grows B's drop by about 4.6 km of riding
	growA, growB = BatchDelta(&Point{Lat: 28.610, Lng: 77.199}, 10*time.Minute, a, b, testNow)
	if growA < 0 {
		t.Fatalf("A's ETA must never shrink: %v", growA)
	}
	if growB <= 8*time.Minute {
		t.Fatalf("B's growth = %v, want past the 8-minute limit for this geometry", growB)
	}
}
