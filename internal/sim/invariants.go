package sim

import (
	"fmt"
	"sort"
	"sync"
	"time"
)

// Violation is one broken invariant, with the order and rider ids the
// step's report format asks for.
type Violation struct {
	Kind   string
	Detail string
}

func (v Violation) String() string {
	return fmt.Sprintf("%s: %s", v.Kind, v.Detail)
}

// Tracker is the thread-safe accumulator for invariants and counters.
// A 200 accept counts per (order, rider): the deliberate double accept
// is one assignment; a held slot releases just before DELIVERED.
type Tracker struct {
	capacity int

	mu         sync.Mutex
	acceptedBy map[string]string    // orderID -> riderID that got the 200
	assignedAt map[string]time.Time // orderID -> first 200 accept time
	held       map[string]int       // riderID -> live held orders
	batched    int                  // accepts made while already carrying an order
	readyAt    map[string]time.Time
	paid       map[string]bool
	created    map[string]bool
	delivered  map[string]bool
	offers     map[string]string        // offerID -> outcome ("" = seen, unresolved)
	latencies  map[string]time.Duration // orderID -> ready to assigned
	violations []Violation
}

func NewTracker(capacity int) *Tracker {
	return &Tracker{
		capacity:   capacity,
		acceptedBy: map[string]string{},
		assignedAt: map[string]time.Time{},
		held:       map[string]int{},
		readyAt:    map[string]time.Time{},
		paid:       map[string]bool{},
		created:    map[string]bool{},
		delivered:  map[string]bool{},
		offers:     map[string]string{},
		latencies:  map[string]time.Duration{},
	}
}

func (t *Tracker) violation(kind, detail string) {
	t.mu.Lock()
	t.violations = append(t.violations, Violation{Kind: kind, Detail: detail})
	t.mu.Unlock()
}

// Violations copies the accumulated list.
func (t *Tracker) Violations() []Violation {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Violation, len(t.violations))
	copy(out, t.violations)
	return out
}

// OfferAccepted records a 200 accept for (order, rider). A second,
// different rider on the same order is the double assignment.
// BatchedAccept counts one accept made while the rider already
// carries an order (DECISIONS 91).
func (t *Tracker) BatchedAccept(riderID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.held[riderID] > 0 {
		t.batched++
	}
}

// Batched answers how many orders were accepted while already carrying.
func (t *Tracker) Batched() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.batched
}

func (t *Tracker) OfferAccepted(orderID, riderID string, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if first, ok := t.acceptedBy[orderID]; ok {
		if first != riderID {
			t.violations = append(t.violations, Violation{
				Kind: "double_assignment",
				Detail: fmt.Sprintf("order %s accepted by rider %s and rider %s",
					orderID, first, riderID),
			})
		}
		return
	}
	t.acceptedBy[orderID] = riderID
	t.assignedAt[orderID] = at
	if ready, ok := t.readyAt[orderID]; ok {
		t.latencies[orderID] = at.Sub(ready)
	}
}

// HeldAcquired counts one order onto the rider from the accept's 200.
func (t *Tracker) HeldAcquired(riderID, orderID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.held[riderID]++
	if t.held[riderID] > t.capacity {
		t.violations = append(t.violations, Violation{
			Kind: "over_capacity",
			Detail: fmt.Sprintf("rider %s holds %d orders (capacity %d) with order %s",
				riderID, t.held[riderID], t.capacity, orderID),
		})
	}
}

// HeldReleasing drops one order off the rider just before DELIVERED.
func (t *Tracker) HeldReleasing(riderID, orderID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.held[riderID] > 0 {
		t.held[riderID]--
	}
}

// OfferSeen seeds the offer universe: markSeen funnels every first
// sight here, so an offer that never gets a 200 accept still lands in
// exactly one report bucket.
func (t *Tracker) OfferSeen(offerID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.offers[offerID]; !ok {
		t.offers[offerID] = ""
	}
}

// OfferOutcome records what happened to one seen offer: accepted,
// ignored (the injected skip), late (the injected 35 s attempt that
// the API answered 410). The first real outcome wins.
func (t *Tracker) OfferOutcome(offerID, outcome string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if prev, ok := t.offers[offerID]; ok && prev != "" {
		return
	}
	t.offers[offerID] = outcome
}

// Counters the order goroutines and the report need.
func (t *Tracker) OrderCreated(orderID string) {
	t.mu.Lock()
	t.created[orderID] = true
	t.mu.Unlock()
}

func (t *Tracker) OrderPaid(orderID string) {
	t.mu.Lock()
	t.paid[orderID] = true
	t.mu.Unlock()
}

func (t *Tracker) OrderReady(orderID string, at time.Time) {
	t.mu.Lock()
	t.readyAt[orderID] = at
	t.mu.Unlock()
}

func (t *Tracker) OrderDelivered(orderID string) {
	t.mu.Lock()
	t.delivered[orderID] = true
	t.mu.Unlock()
}

// AcceptingRider answers which rider got the 200 for an order.
func (t *Tracker) AcceptingRider(orderID string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rider, ok := t.acceptedBy[orderID]
	return rider, ok
}

// UnexpectedStatus records a non-2xx the injected behaviours do not
// deliberately provoke; the API's own 5xx rule lives here too.
func (t *Tracker) UnexpectedStatus(kind string, detail string) {
	t.violation(kind, detail)
}

// Finalize runs the end-of-run invariants and answers the report
// counters. expected is --orders: created, paid and delivered must all
// reach it — a run cut short by --timeout fails here.
func (t *Tracker) Finalize(expected int) (created, paid, assigned, delivered, stuck int, latencies []time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	created = len(t.created)
	paid = len(t.paid)
	assigned = len(t.acceptedBy)
	delivered = len(t.delivered)
	for orderID := range t.paid {
		if !t.delivered[orderID] {
			stuck++
			t.violations = append(t.violations, Violation{
				Kind: "not_delivered",
				Detail: fmt.Sprintf("order %s is paid but did not reach DELIVERED before the timeout",
					orderID),
			})
		}
	}
	if created != expected || paid != expected || delivered != expected {
		t.violations = append(t.violations, Violation{
			Kind: "orders_incomplete",
			Detail: fmt.Sprintf("created %d, paid %d, delivered %d of %d expected",
				created, paid, delivered, expected),
		})
	}
	// the latency is computed at finalize from both stamps, so an
	// accept that beats the READY response's arrival still counts
	for orderID, assignedAt := range t.assignedAt {
		if ready, ok := t.readyAt[orderID]; ok {
			if delay := assignedAt.Sub(ready); delay > 0 {
				t.latencies[orderID] = delay
			}
		}
	}
	for _, delay := range t.latencies {
		latencies = append(latencies, delay)
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	return created, paid, assigned, delivered, stuck, latencies
}

// OfferCounts answers the four offer buckets: accepted, ignored,
// late-answered-410, and expired (seen, but no 200 accept arrived).
func (t *Tracker) OfferCounts() (accepted, ignored, late, expired int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, outcome := range t.offers {
		switch outcome {
		case "accepted":
			accepted++
		case "ignored":
			ignored++
		case "late":
			late++
		default:
			expired++
		}
	}
	return
}

// Percentile answers p50/p95 of the sorted latencies.
func Percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	index := int(float64(len(sorted)-1) * p)
	return sorted[index]
}
