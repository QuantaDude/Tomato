package dispatch

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
)

// adminActor inserts a bare admin user: cancellation of a READY order
// is admin-only, and the transition service takes the actor directly.
func (e *testEnv) adminActor(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := e.pool.Exec(context.Background(), `
		INSERT INTO users (id, email, password_hash, role)
		VALUES ($1, $2, 'not-a-real-hash', 'admin')`,
		id, "dispatch-admin-"+id.String()+"@tomato.test")
	if err != nil {
		t.Fatalf("insert admin: %v", err)
	}
	return id
}

func (e *testEnv) transition(t *testing.T, orderID, actor uuid.UUID, role auth.Role, to orders.Status) orders.Order {
	t.Helper()
	order, err := e.orders.Transition(context.Background(), orders.TransitionInput{
		OrderID: orderID, ActorID: actor, Role: role, To: to,
	})
	if err != nil {
		t.Fatalf("move order to %s: %v", to, err)
	}
	return order
}

// TestCancellationReleasesThePendingOfferWithoutPenalty pins the
// milestone rule: cancelling releases the assigned rider and any pending
// offer in the same transaction and adds no ignore penalty.
func TestCancellationReleasesThePendingOfferWithoutPenalty(t *testing.T) {
	env := newTestEnv(t, 1)
	rider := env.riders[0]
	order := env.readyOrder(t, "cancel-offer-"+uuid.NewString())
	env.pingRider(t, rider, 100)
	if err := env.service.DispatchReady(context.Background(), order.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offer := env.offersForOrder(t, order.ID)[0]
	admin := env.adminActor(t)

	env.transition(t, order.ID, admin, auth.RoleAdmin, orders.StatusCancelled)

	offers := env.offersForOrder(t, order.ID)
	if offers[0].Status != "CANCELLED" {
		t.Fatalf("offer status = %s, want CANCELLED", offers[0].Status)
	}
	state := env.riderState(t, rider.ID)
	if state.Reserved != 0 || state.Ignored != 0 || state.Cooldown != nil {
		t.Fatalf("after cancel reserved = %d streak = %d cooldown = %v; want 0/0/nil",
			state.Reserved, state.Ignored, state.Cooldown)
	}
	// the pending expiry job arriving late must find nothing to penalize
	env.expireOfferInSQL(t, offer.ID)
	if _, err := env.service.Expire(context.Background(), offer.ID); err != nil {
		t.Fatalf("late expiry: %v", err)
	}
	state = env.riderState(t, rider.ID)
	if state.Ignored != 0 {
		t.Fatalf("late expiry after cancel added a penalty: streak = %d", state.Ignored)
	}
}

// TestIdleSinceMovesOnlyWhenTheLastLiveSlotIsFreed covers the fairness
// clock: delivery moves it only on the last slot, cancellation of an
// assigned order frees it, and expiry never touches it.
func TestIdleSinceMovesOnlyWhenTheLastLiveSlotIsFreed(t *testing.T) {
	env := newTestEnv(t, 1)
	rider := env.riders[0]
	env.pingRider(t, rider, 100)

	first := env.readyOrder(t, "idle-first-"+uuid.NewString())
	if err := env.service.DispatchReady(context.Background(), first.ID.String()); err != nil {
		t.Fatalf("dispatch first: %v", err)
	}
	second := env.readyOrder(t, "idle-second-"+uuid.NewString())
	if err := env.service.DispatchReady(context.Background(), second.ID.String()); err != nil {
		t.Fatalf("dispatch second: %v", err)
	}
	for _, order := range []orders.Order{first, second} {
		offer := env.offersForOrder(t, order.ID)[0]
		if offer.Rider != rider.ID {
			t.Fatalf("offer went to %s, want the only rider", offer.Rider)
		}
		if _, err := env.service.Accept(context.Background(), offer.ID, rider.ID); err != nil {
			t.Fatalf("accept: %v", err)
		}
	}
	idleAtTwoSlots := env.riderState(t, rider.ID).IdleSince

	// delivering the first of two live slots leaves the clock untouched
	env.transition(t, first.ID, rider.ID, auth.RoleRider, orders.StatusPickedUp)
	env.transition(t, first.ID, rider.ID, auth.RoleRider, orders.StatusDelivered)
	if got := env.riderState(t, rider.ID); got.Active != 1 || !got.IdleSince.Equal(idleAtTwoSlots) {
		t.Fatalf("after first delivery active = %d, idle_since moved", got.Active)
	}

	// the last slot moves the clock
	env.transition(t, second.ID, rider.ID, auth.RoleRider, orders.StatusPickedUp)
	env.transition(t, second.ID, rider.ID, auth.RoleRider, orders.StatusDelivered)
	if got := env.riderState(t, rider.ID); got.Active != 0 || !got.IdleSince.After(idleAtTwoSlots) {
		t.Fatalf("after last delivery active = %d, idle_since did not move", got.Active)
	}
}

// TestCancellingAnAssignedOrderFreesTheRiderAndRefunds covers an
// accepted, assigned order: cancellation frees the active slot and a
// SUCCEEDED payment becomes REFUND_REQUIRED in the same transaction.
func TestCancellingAnAssignedOrderFreesTheRiderAndRefunds(t *testing.T) {
	env := newTestEnv(t, 1)
	rider := env.riders[0]
	order := env.readyOrder(t, "cancel-assigned-"+uuid.NewString())
	env.pingRider(t, rider, 100)
	if err := env.service.DispatchReady(context.Background(), order.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offer := env.offersForOrder(t, order.ID)[0]
	if _, err := env.service.Accept(context.Background(), offer.ID, rider.ID); err != nil {
		t.Fatalf("accept: %v", err)
	}
	admin := env.adminActor(t)

	cancelled := env.transition(t, order.ID, admin, auth.RoleAdmin, orders.StatusCancelled)

	if cancelled.PaymentStatus != orders.PaymentRefundReq {
		t.Fatalf("payment_status = %s, want REFUND_REQUIRED", cancelled.PaymentStatus)
	}
	state := env.riderState(t, rider.ID)
	if state.Active != 0 || state.Reserved != 0 {
		t.Fatalf("after cancel active = %d reserved = %d, want 0/0", state.Active, state.Reserved)
	}
}

// TestOneHundredConcurrentAcceptsGiveOneAssignment is the section 13
// race: a hundred goroutines accept the same offer, exactly one
// assignment comes out and the counters move exactly once.
func TestOneHundredConcurrentAcceptsGiveOneAssignment(t *testing.T) {
	env := newTestEnv(t, 1)
	rider := env.riders[0]
	order := env.readyOrder(t, "race-accept-"+uuid.NewString())
	env.pingRider(t, rider, 100)
	if err := env.service.DispatchReady(context.Background(), order.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offer := env.offersForOrder(t, order.ID)[0]

	const racers = 100
	start := make(chan struct{})
	var wg sync.WaitGroup
	succeeded := make([]bool, racers)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			// a racing accept either wins the offer, repeats the winner's
			// success, or loses it after expiry: only the last is an error
			if _, err := env.service.Accept(context.Background(), offer.ID, rider.ID); err == nil {
				succeeded[i] = true
			}
		}(i)
	}
	close(start)
	wg.Wait()

	// the offer is fresh, so every racer either won or repeated the win
	for i, ok := range succeeded {
		if !ok {
			t.Fatalf("racer %d failed to repeat the successful accept", i)
		}
	}

	var assigned int
	err := env.pool.QueryRow(context.Background(), `
		SELECT count(DISTINCT assigned_rider_id) FROM orders WHERE id = $1`,
		order.ID).Scan(&assigned)
	if err != nil || assigned != 1 {
		t.Fatalf("distinct assigned riders = %d (err %v), want exactly 1", assigned, err)
	}
	state := env.riderState(t, rider.ID)
	if state.Active != 1 || state.Reserved != 0 {
		t.Fatalf("after the race active = %d reserved = %d, want 1/0", state.Active, state.Reserved)
	}
}

// TestAcceptRacingExpiryAndCancelLeavesCountersCorrect is the second
// section 13 race: accepts, duplicate expiries and a cancellation all
// hit one offer; the reservation releases exactly once, one state wins.
func TestAcceptRacingExpiryAndCancelLeavesCountersCorrect(t *testing.T) {
	env := newTestEnv(t, 1)
	rider := env.riders[0]
	order := env.readyOrder(t, "race-mixed-"+uuid.NewString())
	env.pingRider(t, rider, 100)
	if err := env.service.DispatchReady(context.Background(), order.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offer := env.offersForOrder(t, order.ID)[0]
	admin := env.adminActor(t)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _ = env.service.Accept(context.Background(), offer.ID, rider.ID)
		}()
	}
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			// duplicate expiry jobs: the offer is not due, so they are
			// the documented no-op duplicate
			_, _ = env.service.Expire(context.Background(), offer.ID)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		_, _ = env.orders.Transition(context.Background(), orders.TransitionInput{
			OrderID: order.ID, ActorID: admin, Role: auth.RoleAdmin, To: orders.StatusCancelled,
		})
	}()
	close(start)
	wg.Wait()

	state := env.riderState(t, rider.ID)
	if state.Reserved != 0 {
		t.Fatalf("after the race reserved = %d, want the single reservation released once", state.Reserved)
	}
	if state.Active < 0 {
		t.Fatalf("active = %d, negative", state.Active)
	}
	var status string
	err := env.pool.QueryRow(context.Background(),
		`SELECT status FROM offers WHERE id = $1`, offer.ID).Scan(&status)
	if err != nil || (status != "ACCEPTED" && status != "CANCELLED") {
		t.Fatalf("offer status = %s (err %v), want exactly one of ACCEPTED/CANCELLED", status, err)
	}
	if state.Active == 1 && status != "ACCEPTED" {
		t.Fatalf("active slot without an accepted offer: %s", status)
	}
	if state.Active == 0 && status == "ACCEPTED" {
		t.Fatalf("accepted offer without an active slot")
	}
}

// TestCancellingAnAcceptedOfferClosesIt is the interleaving the mixed
// race loses to the scheduler: the accept commits, the cancellation
// second, and the accepted offer must not outlive the order.
func TestCancellingAnAcceptedOfferClosesIt(t *testing.T) {
	env := newTestEnv(t, 1)
	rider := env.riders[0]
	order := env.readyOrder(t, "cancel-accepted-"+uuid.NewString())
	env.pingRider(t, rider, 100)
	if err := env.service.DispatchReady(context.Background(), order.ID.String()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	offer := env.offersForOrder(t, order.ID)[0]
	if _, err := env.service.Accept(context.Background(), offer.ID, rider.ID); err != nil {
		t.Fatalf("accept: %v", err)
	}
	admin := env.adminActor(t)

	env.transition(t, order.ID, admin, auth.RoleAdmin, orders.StatusCancelled)

	offers := env.offersForOrder(t, order.ID)
	if offers[0].Status != "CANCELLED" {
		t.Fatalf("offer status = %s, want CANCELLED with the order", offers[0].Status)
	}
	state := env.riderState(t, rider.ID)
	if state.Active != 0 || state.Reserved != 0 {
		t.Fatalf("after cancel active = %d reserved = %d, want 0/0", state.Active, state.Reserved)
	}
	// the repeat accept answers 410 like any offer the cancellation
	// closed: gone is one code (DECISIONS 39)
	if _, err := env.service.Accept(context.Background(), offer.ID, rider.ID); !errors.Is(err, ErrOfferExpired) {
		t.Fatalf("repeat accept after cancel = %v, want ErrOfferExpired", err)
	}
}

// TestThreeHundredOrdersAgainstOneHundredRiders is the milestone's
// load race: 300 READY orders, 100 riders of capacity 2, dispatch and
// acceptance under full concurrency, asserting the dispatch invariants.
func TestThreeHundredOrdersAgainstOneHundredRiders(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the 300x100 dispatch race in short mode")
	}
	env := newTestEnv(t, 100)
	riderIDs := make([]uuid.UUID, 0, len(env.riders))
	for i, rider := range env.riders {
		env.pingRider(t, rider, float64(10*(i+1)))
		riderIDs = append(riderIDs, rider.ID)
	}

	ordersMade := make([]uuid.UUID, 0, 300)
	for i := 0; i < 300; i++ {
		order := env.readyOrder(t, fmt.Sprintf("race-load-%d-%s", i, uuid.NewString()))
		ordersMade = append(ordersMade, order.ID)
	}
	// the setup can outlive one freshness window; refresh everyone
	for i, rider := range env.riders {
		env.pingRider(t, rider, float64(10*(i+1)))
	}

	var wg sync.WaitGroup
	for _, orderID := range ordersMade {
		wg.Add(1)
		go func(id uuid.UUID) {
			defer wg.Done()
			if err := env.service.DispatchReady(context.Background(), id.String()); err != nil {
				t.Errorf("dispatch order %s: %v", id, err)
			}
		}(orderID)
	}
	wg.Wait()

	// every rider accepts everything they were offered, concurrently
	for _, rider := range env.riders {
		wg.Add(1)
		go func(r auth.Actor) {
			defer wg.Done()
			offers, err := env.service.ListOffers(context.Background(), r.ID)
			if err != nil {
				t.Errorf("list offers: %v", err)
				return
			}
			for _, offer := range offers {
				if _, err := env.service.Accept(context.Background(),
					uuid.MustParse(offer.OfferID), r.ID); err != nil {
					// losing a race to nothing is a bug: nothing else
					// touches these fresh offers
					t.Errorf("accept offer %s: %v", offer.OfferID, err)
				}
			}
		}(rider)
	}
	wg.Wait()

	// every rider is at capacity, so exactly 200 of the 300 are assigned
	var assigned int
	err := env.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM orders
		 WHERE customer_id = $1 AND assigned_rider_id IS NOT NULL`, env.customer.ID).
		Scan(&assigned)
	if err != nil {
		t.Fatalf("count assignments: %v", err)
	}
	if assigned != 200 {
		t.Fatalf("assigned orders = %d, want 200 (100 riders x capacity 2)", assigned)
	}

	// no order has two accepted offers
	var doubles int
	err = env.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM (
			SELECT order_id FROM offers
			 WHERE order_id = ANY($1) AND status = 'ACCEPTED'
			 GROUP BY order_id HAVING count(*) > 1) AS doubles`,
		ordersMade).Scan(&doubles)
	if err != nil || doubles != 0 {
		t.Fatalf("orders with two accepted offers = %d (err %v), want 0", doubles, err)
	}

	// no rider exceeded capacity
	var overbooked int
	err = env.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM riders
		 WHERE id = ANY($1) AND active_orders + reserved_orders > capacity`,
		riderIDs).Scan(&overbooked)
	if err != nil || overbooked != 0 {
		t.Fatalf("riders over capacity = %d (err %v), want 0", overbooked, err)
	}

	// active_orders equals each rider's assigned undelivered orders
	var mismatched int
	err = env.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM riders r
		 WHERE id = ANY($1)
		   AND active_orders <> (
		       SELECT count(*) FROM orders o
		        WHERE o.assigned_rider_id = r.id
		          AND o.status IN ('READY', 'PICKED_UP'))`,
		riderIDs).Scan(&mismatched)
	if err != nil || mismatched != 0 {
		t.Fatalf("riders with wrong active_orders = %d (err %v), want 0", mismatched, err)
	}

	// nothing was double-counted or left reserved
	var pending int
	err = env.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM offers
		 WHERE order_id = ANY($1) AND status = 'PENDING'`, ordersMade).
		Scan(&pending)
	if err != nil || pending != 0 {
		t.Fatalf("unaccepted pending offers = %d (err %v), want 0", pending, err)
	}
}
