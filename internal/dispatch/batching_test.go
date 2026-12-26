package dispatch

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
)

// newBatchEnv is a two-restaurant env with the batching knobs
// switchable, so each threshold test flips one setting.
func newBatchEnv(t *testing.T, riderCount int, batching Batching) *testEnv {
	t.Helper()
	env := newTestEnvWith(t, riderCount, 2)
	settings := DefaultSettings()
	settings.Batching = batching
	env.service = NewService(env.pool, env.redis, settings, env.enqueuer, nil)
	return env
}

// assignTo offers the order and accepts it for the rider, the state a
// batching candidate holds.
func (e *testEnv) assignTo(t *testing.T, order orders.Order, rider auth.Actor) {
	t.Helper()
	if err := e.service.DispatchReady(context.Background(), order.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offer := e.offersForOrder(t, order.ID)[0]
	if _, err := e.service.Accept(context.Background(), offer.ID, rider.ID); err != nil {
		t.Fatalf("accept: %v", err)
	}
}

// readyOrderAt walks one paid order to READY at a chosen kitchen.
func (e *testEnv) readyOrderAt(t *testing.T, restaurant auth.Actor, drop orders.Drop) orders.Order {
	t.Helper()
	order, created, err := e.orders.Create(context.Background(), "batch-"+uuid.NewString(), orders.CreateInput{
		CustomerID:   e.customer.ID,
		RestaurantID: restaurant.ID,
		Items:        []orders.Item{{Name: "Biryani", Qty: 1, Price: "250.00"}},
		Drop:         &drop,
	})
	if err != nil || !created {
		t.Fatalf("create order: created=%v err=%v", created, err)
	}
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE orders SET payment_status = 'SUCCEEDED' WHERE id = $1`, order.ID); err != nil {
		t.Fatalf("pay order: %v", err)
	}
	for _, to := range []orders.Status{orders.StatusAccepted, orders.StatusReady} {
		order, err = e.orders.Transition(context.Background(), orders.TransitionInput{
			OrderID: order.ID, ActorID: restaurant.ID,
			Role: auth.RoleRestaurant, To: to,
		})
		if err != nil {
			t.Fatalf("move order to %s: %v", to, err)
		}
	}
	return order
}

// TestBatchingPrefersTheRiderHoldingOneNearbyOrder: the rider holding
// an accepted, not-yet-picked-up order from the same kitchen wins the
// next one even though a nearer free rider is idle.
func TestBatchingPrefersTheRiderHoldingOneNearbyOrder(t *testing.T) {
	env := newBatchEnv(t, 2, DefaultBatching())
	kitchen := env.restaurants[0]

	// only the first rider is online, so the first order is theirs
	env.pingRider(t, env.riders[0], 200)
	held := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.205})
	env.assignTo(t, held, env.riders[0])

	// a nearer free rider is idle when the second order goes out
	env.pingRider(t, env.riders[1], 50)
	target := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.6155, Lng: 77.2055})
	if err := env.service.DispatchReady(context.Background(), target.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offers := env.offersForOrder(t, target.ID)
	if len(offers) != 1 || offers[0].Rider != env.riders[0].ID {
		t.Fatalf("offers = %+v, want the batching rider despite the nearer free one", offers)
	}
}

// TestBatchingOffDispatchesExactlyAsToday: the switch off leaves the
// nearest free rider the winner.
func TestBatchingOffDispatchesExactlyAsToday(t *testing.T) {
	env := newBatchEnv(t, 2, Batching{Enabled: false,
		RestaurantM: 500, DropM: 2000, ETAMax: 8 * time.Minute})
	kitchen := env.restaurants[0]

	env.pingRider(t, env.riders[0], 200)
	held := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.205})
	env.assignTo(t, held, env.riders[0])

	env.pingRider(t, env.riders[1], 50)
	target := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.6155, Lng: 77.2055})
	if err := env.service.DispatchReady(context.Background(), target.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offers := env.offersForOrder(t, target.ID)
	if len(offers) != 1 || offers[0].Rider != env.riders[1].ID {
		t.Fatalf("offers = %+v, want the nearer free rider with batching off", offers)
	}
}

// TestBatchingNeedsTheRestaurantsWithinTheThreshold: kitchens 600 m
// apart do not pair, and the nearer free rider wins.
func TestBatchingNeedsTheRestaurantsWithinTheThreshold(t *testing.T) {
	env := newBatchEnv(t, 2, DefaultBatching())
	near, far := env.restaurants[0], env.restaurants[1]
	// the second kitchen 600 m east of the first
	if _, err := env.pool.Exec(context.Background(),
		`UPDATE restaurants SET lat = 28.61, lng = 77.20 + 600.0/100000 WHERE id = $1`,
		far.ID); err != nil {
		t.Fatalf("move the second kitchen: %v", err)
	}

	env.pingRider(t, env.riders[0], 100)
	held := env.readyOrderAt(t, near, orders.Drop{Lat: 28.615, Lng: 77.205})
	env.assignTo(t, held, env.riders[0])

	env.pingRider(t, env.riders[1], 700)
	target := env.readyOrderAt(t, far, orders.Drop{Lat: 28.6155, Lng: 77.2055})
	if err := env.service.DispatchReady(context.Background(), target.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offers := env.offersForOrder(t, target.ID)
	if len(offers) != 1 || offers[0].Rider != env.riders[1].ID {
		t.Fatalf("offers = %+v, want the nearer free rider: 600 m kitchens do not pair", offers)
	}
}

// TestBatchingNeedsTheDropsWithinTheThreshold: drops 2.5 km apart do
// not pair.
func TestBatchingNeedsTheDropsWithinTheThreshold(t *testing.T) {
	env := newBatchEnv(t, 2, DefaultBatching())
	kitchen := env.restaurants[0]

	env.pingRider(t, env.riders[0], 100)
	held := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.205})
	env.assignTo(t, held, env.riders[0])

	env.pingRider(t, env.riders[1], 50)
	// the target's drop ~2.5 km east of the held one's
	target := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.2295})
	if err := env.service.DispatchReady(context.Background(), target.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offers := env.offersForOrder(t, target.ID)
	if len(offers) != 1 || offers[0].Rider != env.riders[1].ID {
		t.Fatalf("offers = %+v, want the nearer free rider: drops 2.5 km apart do not pair", offers)
	}
}

// TestBatchingNeedsBothETAsInsideTheLimit: same kitchen, drops within
// 2 km, but the target's drop sits at the kitchen while the held one's
// is 2 km out — the out-and-back breaks the 8-minute limit.
func TestBatchingNeedsBothETAsInsideTheLimit(t *testing.T) {
	env := newBatchEnv(t, 2, DefaultBatching())
	kitchen := env.restaurants[0]

	env.pingRider(t, env.riders[0], 100)
	// the held order's drop ~2 km east
	held := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.219})
	env.assignTo(t, held, env.riders[0])

	env.pingRider(t, env.riders[1], 50)
	// the target's drop back at the kitchen
	target := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.6101, Lng: 77.2001})
	if err := env.service.DispatchReady(context.Background(), target.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offers := env.offersForOrder(t, target.ID)
	if len(offers) != 1 || offers[0].Rider != env.riders[1].ID {
		t.Fatalf("offers = %+v, want the nearer free rider: the 4 km detour breaks the limit", offers)
	}
}

// TestBatchingReChecksInsideTheOfferTransaction: a first order picked
// up between the candidate build and the transaction loses the
// preference; the rider's distance-ordered slot still stands.
func TestBatchingReChecksInsideTheOfferTransaction(t *testing.T) {
	env := newBatchEnv(t, 2, DefaultBatching())
	kitchen := env.restaurants[0]

	// the first rider is alone online, so the first order is theirs
	env.pingRider(t, env.riders[0], 100)
	held := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.205})
	env.assignTo(t, held, env.riders[0])

	// the first rider moves off and a nearer free rider comes online
	env.pingRider(t, env.riders[0], 400)
	env.pingRider(t, env.riders[1], 100)

	// the first order is picked up after the candidates were built;
	// the build itself no longer sees a pairing order
	if _, err := env.pool.Exec(context.Background(),
		`UPDATE orders SET status = 'PICKED_UP' WHERE id = $1`, held.ID); err != nil {
		t.Fatalf("pick up the first order: %v", err)
	}

	// a stale pairing reaches the transaction anyway: the re-check must
	// demote it, and the nearer free rider takes over
	target := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.6155, Lng: 77.2055})
	batch := []batchCandidate{{rider: env.riders[0].ID, held: held.ID}}
	normal := []uuid.UUID{env.riders[1].ID, env.riders[0].ID}
	if err := env.service.offerTo(context.Background(), target.ID, batch, normal,
		target.DeliveryLat, target.DeliveryLng); err != nil {
		t.Fatalf("offer with a stale pairing: %v", err)
	}
	offers := env.offersForOrder(t, target.ID)
	if len(offers) != 1 || offers[0].Rider != env.riders[1].ID {
		t.Fatalf("offers = %+v, want the re-check to demote the picked-up pairing", offers)
	}

	// the full dispatch path with a picked-up first order behaves the
	// same: no preference, the nearest free rider wins
	env.pingRider(t, env.riders[1], 100)
	second := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.616, Lng: 77.206})
	if err := env.service.DispatchReady(context.Background(), second.ID.String()); err != nil {
		t.Fatalf("dispatch after pickup: %v", err)
	}
	offers = env.offersForOrder(t, second.ID)
	if len(offers) != 1 || offers[0].Rider != env.riders[1].ID {
		t.Fatalf("offers = %+v, want the nearer free rider once the pairing is picked up", offers)
	}
}

// TestBatchingHardRuleNeedsEveryHeldDropNearby: the only rider holds an
// accepted order whose drop is 2.5 km from the new one's, so nobody
// qualifies and the order waits with no offer at all (DECISIONS 89).
func TestBatchingHardRuleNeedsEveryHeldDropNearby(t *testing.T) {
	env := newBatchEnv(t, 1, DefaultBatching())
	kitchen := env.restaurants[0]

	env.pingRider(t, env.riders[0], 100)
	held := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.205})
	env.assignTo(t, held, env.riders[0])

	// the new order's drop ~2.5 km east of the held one's: too far
	target := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.2295})
	if err := env.service.DispatchReady(context.Background(), target.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if offers := env.offersForOrder(t, target.ID); len(offers) != 0 {
		t.Fatalf("offers = %+v, want none: the held drop is too far, the order waits", offers)
	}
	var status string
	var assigned *uuid.UUID
	if err := env.pool.QueryRow(context.Background(),
		`SELECT status, assigned_rider_id FROM orders WHERE id = $1`, target.ID).
		Scan(&status, &assigned); err != nil {
		t.Fatalf("reload order: %v", err)
	}
	if status != "READY" || assigned != nil {
		t.Fatalf("order = %s/%v, still waiting with no rider", status, assigned)
	}
}

// TestBatchingHardRuleCountsPendingOffers: a pending offer binds the
// rider's route as much as an accepted order — a second order whose
// drop is far from the pending one's waits too.
func TestBatchingHardRuleCountsPendingOffers(t *testing.T) {
	env := newBatchEnv(t, 1, DefaultBatching())
	kitchen := env.restaurants[0]

	env.pingRider(t, env.riders[0], 100)
	first := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.205})
	// dispatched but never accepted: the offer stays PENDING
	if err := env.service.DispatchReady(context.Background(), first.ID.String()); err != nil {
		t.Fatalf("dispatch the first: %v", err)
	}
	if offers := env.offersForOrder(t, first.ID); len(offers) != 1 {
		t.Fatalf("first offers = %+v, want the pending one", offers)
	}

	// the second order's drop ~2.5 km east of the first one's
	target := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.2295})
	if err := env.service.DispatchReady(context.Background(), target.ID.String()); err != nil {
		t.Fatalf("dispatch the second: %v", err)
	}
	if offers := env.offersForOrder(t, target.ID); len(offers) != 0 {
		t.Fatalf("offers = %+v, want none: the pending offer's drop binds the rider too", offers)
	}
}

// TestBatchingHardRuleRaceTwoFarOrdersOneIdleRider: two orders whose
// drops are 2.5 km apart dispatch at once to the only idle rider —
// exactly one offer may exist, and the other order waits.
func TestBatchingHardRuleRaceTwoFarOrdersOneIdleRider(t *testing.T) {
	for round := 0; round < 3; round++ {
		env := newBatchEnv(t, 1, DefaultBatching())
		kitchen := env.restaurants[0]
		env.pingRider(t, env.riders[0], 100)

		east := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.222})
		west := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.197})

		errs := make(chan error, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, order := range []uuid.UUID{east.ID, west.ID} {
			wg.Add(1)
			go func(orderID uuid.UUID) {
				defer wg.Done()
				<-start
				if err := env.service.DispatchReady(context.Background(), orderID.String()); err != nil {
					errs <- fmt.Errorf("round %d order %s: %w", round, orderID, err)
				}
			}(order)
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}

		eastOffers := env.offersForOrder(t, east.ID)
		westOffers := env.offersForOrder(t, west.ID)
		if len(eastOffers)+len(westOffers) != 1 {
			t.Fatalf("round %d: east %d + west %d offers, want exactly one total",
				round, len(eastOffers), len(westOffers))
		}
		offeredRider, waiting := env.riders[0].ID, east.ID
		if len(eastOffers) == 1 {
			offeredRider = eastOffers[0].Rider
		} else {
			offeredRider, waiting = westOffers[0].Rider, west.ID
		}
		if offeredRider != env.riders[0].ID {
			t.Fatalf("round %d: offer went to %s, want the only rider", round, offeredRider)
		}
		var status string
		var assigned *uuid.UUID
		if err := env.pool.QueryRow(context.Background(),
			`SELECT status, assigned_rider_id FROM orders WHERE id = $1`, waiting).
			Scan(&status, &assigned); err != nil {
			t.Fatalf("round %d reload the waiting order: %v", round, err)
		}
		if status != "READY" || assigned != nil {
			t.Fatalf("round %d: the waiting order = %s/%v, want READY with no rider",
				round, status, assigned)
		}
	}
}

// TestBatchingHardRuleFollowsTheSwitch: with batching off the hard rule
// is off too — the rider holding an order may be offered the next one
// whatever the drops, exactly today's behaviour.
func TestBatchingHardRuleFollowsTheSwitch(t *testing.T) {
	env := newBatchEnv(t, 1, Batching{Enabled: false,
		RestaurantM: 500, DropM: 2000, ETAMax: 8 * time.Minute})
	kitchen := env.restaurants[0]

	env.pingRider(t, env.riders[0], 100)
	held := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.205})
	env.assignTo(t, held, env.riders[0])

	target := env.readyOrderAt(t, kitchen, orders.Drop{Lat: 28.615, Lng: 77.2295})
	if err := env.service.DispatchReady(context.Background(), target.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offers := env.offersForOrder(t, target.ID)
	if len(offers) != 1 || offers[0].Rider != env.riders[0].ID {
		t.Fatalf("offers = %+v, want the holding rider: batching off keeps today's rule", offers)
	}
}
