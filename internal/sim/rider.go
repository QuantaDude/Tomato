package sim

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// doubleAcceptShare of the normal accepts are sent twice concurrently:
// one assignment, both 200. The share lives on the engine as a knob.

// runRider is one rider for the whole run: pings its location every
// 3 to 5 s while polling its offers about once a second, and drives
// the trips whose stages its movement consumes.
func (e *engine) runRider(ctx context.Context, r *simRider) {
	defer e.ridersWG.Done()
	pingTimer := time.NewTimer(e.pingDelay())
	defer pingTimer.Stop()
	offerTicker := time.NewTicker(e.offerPoll)
	defer offerTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-offerTicker.C:
			e.pollOffers(ctx, r)
		case <-pingTimer.C:
			r.advance(e.rng, e.near)
			pos := r.position()
			if err := e.client.PingLocation(ctx, r.token, r.id, pos.Lat, pos.Lng); err != nil &&
				ctx.Err() == nil {
				fmt.Fprintf(e.out, "rider %s location ping failed: %v\n", r.id, err)
			}
			pingTimer.Reset(e.pingDelay())
		}
	}
}

// pollOffers lists the rider's live offers, decides on the fresh ones
// and fires the late attempts whose 35 s passed. The timing comes from
// the board: an expired offer leaves the list before 35 s are up.
func (e *engine) pollOffers(ctx context.Context, r *simRider) {
	offers, status, err := e.client.ListOffers(ctx, r.token, r.id)
	if err != nil || ctx.Err() != nil {
		return
	}
	if status != http.StatusOK {
		e.tracker.UnexpectedStatus("unexpected_status",
			fmt.Sprintf("offer list for rider %s answered %d, want 200", r.id, status))
		return
	}
	now := time.Now()
	for i := range offers {
		offer := offers[i]
		if e.seen(offer.OfferID) != nil {
			continue
		}
		pickup := point{Lat: offer.Pickup.Lat, Lng: offer.Pickup.Lng}
		switch decision := e.rng.decide(e.cfg.IgnoreRate, e.cfg.LateRate); decision {
		case decideIgnore:
			e.markSeen(offer.OfferID, offer.OrderID, r.id, pickup, now, decision)
			e.tracker.OfferOutcome(offer.OfferID, "ignored")
		case decideLate:
			// nothing yet: the accept fires at firstSeen + 35 s
			e.markSeen(offer.OfferID, offer.OrderID, r.id, pickup, now, decision)
		default:
			entry := e.markSeen(offer.OfferID, offer.OrderID, r.id, pickup, now, decision)
			e.acceptOffer(ctx, r, entry)
		}
	}
	e.fireDueLateAccepts(ctx, r, now)
}

// fireDueLateAccepts sends the rider's late-decided offers whose
// 35 s elapsed, whether or not the offer is still listed. Only the
// late decisions fire: an accepted offer must not be re-accepted.
func (e *engine) fireDueLateAccepts(ctx context.Context, r *simRider, now time.Time) {
	e.boardMu.Lock()
	var due []*seenOffer
	for _, entry := range e.board {
		if entry.riderID == r.id && entry.decision == decideLate && !entry.lateFired &&
			now.Sub(entry.firstSeen) >= e.lateDelay {
			entry.lateFired = true
			due = append(due, entry)
		}
	}
	e.boardMu.Unlock()
	for _, entry := range due {
		e.lateWG.Add(1)
		go e.lateAccept(ctx, r, entry)
	}
}

// seen answers the board entry for an offer id, or nil.
func (e *engine) seen(offerID string) *seenOffer {
	e.boardMu.Lock()
	defer e.boardMu.Unlock()
	return e.board[offerID]
}

// markSeen records first sight and the decision; the foreign injector
// reads the same board, so entries exist even for offers never taken.
func (e *engine) markSeen(offerID, orderID, riderID string, pickup point, at time.Time, decision offerDecision) *seenOffer {
	e.tracker.OfferSeen(offerID)
	e.boardMu.Lock()
	defer e.boardMu.Unlock()
	entry := &seenOffer{
		offerID: offerID, orderID: orderID, riderID: riderID,
		pickup: pickup, firstSeen: at, decision: decision,
	}
	e.board[offerID] = entry
	return entry
}

// acceptOffer performs a normal accept, sometimes two at once.
func (e *engine) acceptOffer(ctx context.Context, r *simRider, entry *seenOffer) {
	if e.rng.Float64() < e.doubleAcceptShare {
		var wg sync.WaitGroup
		results := make(chan int, 2)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				code, _, err := e.client.AcceptOffer(ctx, r.token, r.id, entry.offerID, false)
				if err == nil {
					results <- code
				}
			}()
		}
		wg.Wait()
		close(results)
		anyOK := false
		for code := range results {
			if code == http.StatusOK {
				anyOK = true
				continue
			}
			if ctx.Err() == nil {
				e.tracker.UnexpectedStatus("unexpected_status",
					fmt.Sprintf("double accept for order %s by rider %s answered %d, want 200",
						entry.orderID, r.id, code))
			}
		}
		if anyOK {
			e.recordAssignment(ctx, entry, r)
		}
		return
	}
	code, body, err := e.client.AcceptOffer(ctx, r.token, r.id, entry.offerID, false)
	if err != nil || ctx.Err() != nil {
		return
	}
	if code != http.StatusOK {
		e.tracker.UnexpectedStatus("unexpected_status",
			fmt.Sprintf("accept for order %s by rider %s answered %d, want 200",
				entry.orderID, r.id, code))
		return
	}
	e.countBatched(body)
	e.recordAssignment(ctx, entry, r)
}

// countBatched reads the accept echo's stop sequence: more than two
// stops means the rider now carries another order's trip too.
func (e *engine) countBatched(body []byte) {
	var view struct {
		Stops []struct {
			Kind string `json:"kind"`
		} `json:"stops"`
	}
	if err := json.Unmarshal(body, &view); err != nil {
		return
	}
	if len(view.Stops) > 2 {
		e.tracker.BatchedAccept()
	}
}

// recordAssignment counts one 200 accept: the tracker's per-(order,
// rider) rule already folds the deliberate double accept into one.
func (e *engine) recordAssignment(ctx context.Context, entry *seenOffer, r *simRider) {
	e.tracker.OfferAccepted(entry.orderID, r.id, time.Now())
	e.tracker.OfferOutcome(entry.offerID, "accepted")
	e.tracker.HeldAcquired(r.id, entry.orderID)
	e.ordersMu.Lock()
	handle := e.orders[entry.orderID]
	e.ordersMu.Unlock()
	if handle == nil {
		return
	}
	handle.pickup = entry.pickup
	e.tripsWG.Add(1)
	go e.runTrip(ctx, pickRider(e, r.id), handle)
}

// lateAccept sends the 35 s late accept and expects 410.
func (e *engine) lateAccept(ctx context.Context, r *simRider, entry *seenOffer) {
	defer e.lateWG.Done()
	code, _, err := e.client.AcceptOffer(ctx, r.token, r.id, entry.offerID, true)
	if err != nil || ctx.Err() != nil {
		return
	}
	if code == http.StatusGone {
		e.tracker.OfferOutcome(entry.offerID, "late")
		return
	}
	e.tracker.UnexpectedStatus("unexpected_status",
		fmt.Sprintf("late accept for order %s by rider %s answered %d, want 410",
			entry.orderID, r.id, code))
}

// injectForeignAccepts makes riders accept offers that are not theirs:
// every so often a random rider probes a random seen offer and the API
// must answer 404.
func (e *engine) injectForeignAccepts(ctx context.Context) {
	defer e.tripsWG.Done()
	ticker := time.NewTicker(e.foreignEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.boardMu.Lock()
			entries := make([]*seenOffer, 0, len(e.board))
			for _, entry := range e.board {
				entries = append(entries, entry)
			}
			e.boardMu.Unlock()
			if len(entries) == 0 || len(e.riders) < 2 {
				continue
			}
			target := entries[e.rng.Intn(len(entries))]
			attacker := &e.riders[e.rng.Intn(len(e.riders))]
			if attacker.id == target.riderID {
				continue
			}
			e.foreignAccept(ctx, attacker, target)
		}
	}
}

// foreignAccept performs one foreign-rider accept attempt.
func (e *engine) foreignAccept(ctx context.Context, attacker *simRider, target *seenOffer) {
	code, _, err := e.client.AcceptOffer(ctx, attacker.token, attacker.id, target.offerID, true)
	if err != nil || ctx.Err() != nil {
		return
	}
	if code != http.StatusNotFound {
		e.tracker.UnexpectedStatus("unexpected_status",
			fmt.Sprintf("foreign accept for order %s by rider %s answered %d, want 404",
				target.orderID, attacker.id, code))
	}
}

// pickRider answers the simRider for a rider id.
func pickRider(e *engine, riderID string) *simRider {
	for i := range e.riders {
		if e.riders[i].id == riderID {
			return &e.riders[i]
		}
	}
	return nil
}

// runTrip drives pickup and delivery for one accepted order: move to
// the pickup, PICKED_UP, move to the drop, release the held slot just
// before the DELIVERED request, then DELIVERED.
func (e *engine) runTrip(ctx context.Context, r *simRider, handle *orderHandle) {
	defer e.tripsWG.Done()
	if r == nil {
		return
	}
	if err := r.pushStage(ctx, handle.pickup); err != nil {
		return
	}
	if code, err := e.client.SetStatus(ctx, r.token, handle.id, "PICKED_UP"); err != nil || code != http.StatusOK {
		if ctx.Err() == nil && code != 0 {
			e.tracker.UnexpectedStatus("unexpected_status",
				fmt.Sprintf("PICKED_UP for order %s by rider %s answered %d, want 200",
					handle.id, r.id, code))
		}
		return
	}
	if err := r.pushStage(ctx, handle.drop); err != nil {
		return
	}
	// the slot releases just BEFORE the DELIVERED request, so client
	// timing can never fake an over-capacity rider
	e.tracker.HeldReleasing(r.id, handle.id)
	code, err := e.client.SetStatus(ctx, r.token, handle.id, "DELIVERED")
	if err != nil || ctx.Err() != nil {
		return
	}
	if code != http.StatusOK {
		e.tracker.UnexpectedStatus("unexpected_status",
			fmt.Sprintf("DELIVERED for order %s by rider %s answered %d, want 200",
				handle.id, r.id, code))
		return
	}
	e.tracker.OrderDelivered(handle.id)
	handle.signalDelivered()
}
