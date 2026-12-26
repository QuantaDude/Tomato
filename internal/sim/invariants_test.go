package sim

import (
	"strings"
	"testing"
	"time"
)

// The step's own requirement: feed the tracker a double assignment and
// an over-capacity rider and confirm both are caught.
func TestTrackerCatchesDoubleAssignment(t *testing.T) {
	t.Parallel()
	tracker := NewTracker(2)
	tracker.OfferAccepted("order-1", "rider-a", time.Now())
	tracker.OfferAccepted("order-1", "rider-b", time.Now())

	violations := tracker.Violations()
	if len(violations) != 1 {
		t.Fatalf("violations = %d, want 1", len(violations))
	}
	detail := violations[0].String()
	for _, want := range []string{"order-1", "rider-a", "rider-b"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("violation %q does not name %s", detail, want)
		}
	}
}

// The same rider accepting twice is one assignment, not a violation.
func TestTrackerSameRiderTwiceIsOneAssignment(t *testing.T) {
	t.Parallel()
	tracker := NewTracker(2)
	tracker.OfferAccepted("order-1", "rider-a", time.Now())
	tracker.OfferAccepted("order-1", "rider-a", time.Now())

	if got := len(tracker.Violations()); got != 0 {
		t.Fatalf("violations = %d, want 0", got)
	}
	if rider, ok := tracker.AcceptingRider("order-1"); !ok || rider != "rider-a" {
		t.Fatalf("accepting rider = %q %v, want rider-a", rider, ok)
	}
}

// The step's own requirement: an over-capacity rider must be caught.
func TestTrackerCatchesOverCapacityRider(t *testing.T) {
	t.Parallel()
	tracker := NewTracker(2)
	tracker.HeldAcquired("rider-a", "order-1")
	tracker.HeldAcquired("rider-a", "order-2")
	tracker.HeldAcquired("rider-a", "order-3")

	violations := tracker.Violations()
	if len(violations) != 1 {
		t.Fatalf("violations = %d, want 1", len(violations))
	}
	detail := violations[0].String()
	for _, want := range []string{"rider-a", "order-3", "capacity 2"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("violation %q does not name %q", detail, want)
		}
	}
}

// Releasing just before DELIVERED means capacity counts never fake a
// failure: acquire 2, release 1, acquire again and stay at the limit.
func TestTrackerReleaseBeforeDeliveredAvoidsFalsePositive(t *testing.T) {
	t.Parallel()
	tracker := NewTracker(2)
	tracker.HeldAcquired("rider-a", "order-1")
	tracker.HeldAcquired("rider-a", "order-2")
	// the DELIVERED request for order-2 is about to go out
	tracker.HeldReleasing("rider-a", "order-2")
	tracker.HeldAcquired("rider-a", "order-3")

	if got := len(tracker.Violations()); got != 0 {
		t.Fatalf("violations = %d, want 0 (held stays at capacity)", got)
	}
}

// A paid order that never reaches DELIVERED is a violation and a stuck
// count in the report.
func TestTrackerPaidNotDeliveredIsAViolation(t *testing.T) {
	t.Parallel()
	tracker := NewTracker(2)
	tracker.OrderCreated("order-1")
	tracker.OrderPaid("order-1")

	created, paid, _, delivered, stuck, _ := tracker.Finalize(1)
	if created != 1 || paid != 1 || delivered != 0 || stuck != 1 {
		t.Fatalf("counters = created %d paid %d delivered %d stuck %d, want 1 1 0 1",
			created, paid, delivered, stuck)
	}
	// both the per-order rule and the counts rule fire: delivered 0
	// of 1 expected is also orders_incomplete
	violations := tracker.Violations()
	if len(violations) != 2 {
		t.Fatalf("violations = %v, want not_delivered and orders_incomplete", violations)
	}
	if violations[0].Kind != "not_delivered" || violations[1].Kind != "orders_incomplete" {
		t.Fatalf("violation kinds = %q %q, want not_delivered then orders_incomplete",
			violations[0].Kind, violations[1].Kind)
	}
	if !strings.Contains(violations[0].String(), "order-1") {
		t.Fatalf("violation does not name the order")
	}
}

// The counts must reach --orders exactly: a run cut short by --timeout
// (orders still missing here) fails even though nothing else broke.
func TestTrackerIncompleteOrdersFail(t *testing.T) {
	t.Parallel()
	tracker := NewTracker(2)
	tracker.OrderCreated("order-1")
	tracker.OrderPaid("order-1")
	tracker.OfferAccepted("order-1", "rider-a", time.Now())
	tracker.OrderDelivered("order-1")

	created, paid, _, delivered, _, _ := tracker.Finalize(2)
	if created != 1 || paid != 1 || delivered != 1 {
		t.Fatalf("counters = created %d paid %d delivered %d, want all 1", created, paid, delivered)
	}
	violations := tracker.Violations()
	if len(violations) != 1 || violations[0].Kind != "orders_incomplete" {
		t.Fatalf("violations = %v, want exactly orders_incomplete", violations)
	}
	if !strings.Contains(violations[0].Detail, "of 2 expected") {
		t.Fatalf("violation %q does not state the expected count", violations[0].Detail)
	}
}

// The offer buckets: the late one counts only accepts answered 410;
// offers that simply expired sit in their own bucket.
func TestTrackerOfferBuckets(t *testing.T) {
	t.Parallel()
	tracker := NewTracker(2)
	tracker.OfferSeen("offer-1")
	tracker.OfferOutcome("offer-1", "accepted")
	tracker.OfferSeen("offer-2")
	tracker.OfferOutcome("offer-2", "ignored")
	tracker.OfferSeen("offer-3")
	tracker.OfferOutcome("offer-3", "late")
	tracker.OfferSeen("offer-4")            // seen, never answered: expired
	tracker.OfferOutcome("offer-1", "late") // first outcome wins

	accepted, ignored, late, expired := tracker.OfferCounts()
	if accepted != 1 || ignored != 1 || late != 1 || expired != 1 {
		t.Fatalf("buckets = accepted %d ignored %d late %d expired %d, want 1 1 1 1",
			accepted, ignored, late, expired)
	}
}

// Latencies come out sorted so the percentiles answer in order.
func TestTrackerLatenciesSortedAndPercentile(t *testing.T) {
	t.Parallel()
	tracker := NewTracker(2)
	base := time.Now()
	for i, order := range []string{"a", "b", "c"} {
		tracker.OrderReady(order, base)
		tracker.OfferAccepted(order, "rider-1", base.Add(time.Duration(i+1)*time.Second))
	}
	_, _, _, _, _, latencies := tracker.Finalize(3)
	if len(latencies) != 3 {
		t.Fatalf("latencies = %v, want 3 entries", latencies)
	}
	if latencies[0] != time.Second || Percentile(latencies, 0.5) != 2*time.Second {
		t.Fatalf("latencies = %v, want 1s 2s 3s sorted", latencies)
	}
}

// Config parsing: defaults, the webhook secret fallback chain, and the
// guards the engine depends on.
func TestParseFlagsDefaultsAndSecretChain(t *testing.T) {
	t.Parallel()
	cfg, err := ParseFlags(nil, func(string) string { return "" })
	if err != nil {
		t.Fatalf("ParseFlags(): %v", err)
	}
	if cfg.Riders != 100 || cfg.Orders != 200 || cfg.Duration != 2*time.Minute ||
		cfg.Timeout != 10*time.Minute || cfg.Capacity != 2 ||
		cfg.Restaurants != 10 || cfg.Customers != 50 ||
		cfg.IgnoreRate != 0.1 || cfg.LateRate != 0.05 || cfg.SSE != 10 {
		t.Fatalf("defaults drifted: %+v", cfg)
	}
	if cfg.WebhookSecret != DefaultWebhookSecret {
		t.Fatalf("secret = %q, want the development default", cfg.WebhookSecret)
	}

	cfg, err = ParseFlags([]string{"--webhook-secret", "flag-secret"},
		func(string) string { return "" })
	if err != nil || cfg.WebhookSecret != "flag-secret" {
		t.Fatalf("flag secret: %v %q", err, cfg.WebhookSecret)
	}

	cfg, err = ParseFlags(nil, func(key string) string {
		if key == "WEBHOOK_SECRET" {
			return "env-secret"
		}
		return ""
	})
	if err != nil || cfg.WebhookSecret != "env-secret" {
		t.Fatalf("env secret: %v %q", err, cfg.WebhookSecret)
	}

	if _, err := ParseFlags([]string{"--timeout", "1m", "--duration", "2m"},
		func(string) string { return "" }); err == nil {
		t.Fatal("timeout below duration must be refused")
	}
	if _, err := ParseFlags([]string{"--sse", "20", "--orders", "10"},
		func(string) string { return "" }); err == nil {
		t.Fatal("sse above orders must be refused")
	}
}

// The seed resolves deterministically: 0 draws one, a given one stays.
func TestResolveSeed(t *testing.T) {
	t.Parallel()
	if resolveSeed(0) == resolveSeed(0) {
		t.Fatal("seed 0 must resolve to distinct random values")
	}
	if resolveSeed(42) != 42 {
		t.Fatalf("resolveSeed(42) = %d, want 42", resolveSeed(42))
	}
}

// Batched counts accepts made while the rider already carries an order,
// not the accept echo's stop count (DECISIONS 91).
func TestTrackerBatchedCountsAcceptsWhileCarrying(t *testing.T) {
	t.Parallel()
	tracker := NewTracker(2)

	// a first accept on an empty rider: not batched
	tracker.BatchedAccept("rider-a")
	tracker.OfferAccepted("order-1", "rider-a", time.Now())
	tracker.HeldAcquired("rider-a", "order-1")

	// the second accept rides on the first one: batched
	tracker.BatchedAccept("rider-a")
	tracker.OfferAccepted("order-2", "rider-a", time.Now())
	tracker.HeldAcquired("rider-a", "order-2")

	// both delivered, the next accept carries nothing again
	tracker.HeldReleasing("rider-a", "order-1")
	tracker.HeldReleasing("rider-a", "order-2")
	tracker.BatchedAccept("rider-a")
	tracker.OfferAccepted("order-3", "rider-a", time.Now())

	if got := tracker.Batched(); got != 1 {
		t.Fatalf("batched = %d, want 1: only the accept while carrying counted", got)
	}
}
