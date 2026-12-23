package seed

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
)

// TestResetRestoresScenarios proves the reset contract: after manual play
// mutates seed-owned orders, offers, payment events and Redis presence,
// Reset restores the documented scenarios and unrelated records survive.
func TestResetRestoresScenarios(t *testing.T) {
	// not parallel: shares the reserved seed-test Redis logical database
	// with TestSeedIsIdempotent; the package runs its two tests sequentially
	h := newHarness(t)
	ctx := context.Background()

	if err := Run(ctx, Deps{DB: h.pool, Redis: h.redis}); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	// unrelated records the reset must not touch
	outsider := uuid.New()
	outsiderOrder := plantUnrelatedOrder(t, h.pool, outsider)

	// manual play: deliver the seeded READY order through the real service,
	// like test/manual/order-lifecycle.http does before a reset
	service := orders.NewService(h.pool)
	ready := orderIDForKey(t, h.pool, "dev-seed-ready-assigned")
	for _, to := range []orders.Status{orders.StatusPickedUp, orders.StatusDelivered} {
		if _, err := service.Transition(ctx, orders.TransitionInput{
			OrderID: ready, ActorID: riders[4].id, Role: auth.RoleRider, To: to,
		}); err != nil {
			t.Fatalf("manually progress dev-seed-ready-assigned to %s: %v", to, err)
		}
	}

	// leftover rows a reset must remove: a webhook payment event on the
	// unpaid seeded order and a dispatch offer on the unassigned seeded one
	plantPaymentEvent(t, h.pool, orderIDForKey(t, h.pool, "dev-seed-unpaid-placed"))
	plantOffer(t, h.pool, orderIDForKey(t, h.pool, "dev-seed-ready-unassigned"), riders[1].id)
	if h.redis != nil {
		// stale presence for an offline rider, as a manual ping would leave
		if err := h.redis.GeoAdd(ctx, ridersGeoKey, &goredis.GeoLocation{
			Name: riders[7].id.String(), Longitude: 77.2151, Latitude: 28.6191}).Err(); err != nil {
			t.Fatalf("plant stale geo presence: %v", err)
		}
		if err := h.redis.ZAdd(ctx, ridersSeenKey, goredis.Z{
			Member: riders[7].id.String(), Score: 1}).Err(); err != nil {
			t.Fatalf("plant stale seen presence: %v", err)
		}
	}

	if err := Reset(ctx, Deps{DB: h.pool, Redis: h.redis}); err != nil {
		t.Fatalf("Reset() error = %v", err)
	}
	assertSeededState(t, h.pool, h.redis)
	assertOutsiderIntact(t, h.pool, outsider, outsiderOrder)

	// resetting twice in a row must be as safe as seeding twice
	if err := Reset(ctx, Deps{DB: h.pool, Redis: h.redis}); err != nil {
		t.Fatalf("second Reset() error = %v", err)
	}
	assertSeededState(t, h.pool, h.redis)
	assertOutsiderIntact(t, h.pool, outsider, outsiderOrder)
}

// plantUnrelatedOrder creates a foreign customer and order (at a seeded
// restaurant, exactly what test/manual/orders.http produces) that the reset
// must leave completely alone.
func plantUnrelatedOrder(t *testing.T, pool *pgxpool.Pool, customer uuid.UUID) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, email, password_hash, role)
		VALUES ($1, 'outsider@example.com', 'not-a-seed-hash', 'customer')`, customer); err != nil {
		t.Fatalf("plant outsider user: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO customers (id, name, lat, lng) VALUES ($1, 'Outsider', 28.61, 77.21)`,
		customer); err != nil {
		t.Fatalf("plant outsider customer: %v", err)
	}
	order, _, err := orders.NewService(pool).Create(ctx, "outsider-key-1", orders.CreateInput{
		CustomerID: customer, RestaurantID: restaurants[0].id,
		Items: []orders.Item{item("Samosa", 2, "30.00")}})
	if err != nil {
		t.Fatalf("plant outsider order: %v", err)
	}
	return order.ID
}

func plantPaymentEvent(t *testing.T, pool *pgxpool.Pool, order uuid.UUID) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO payment_events (provider_event_id, order_id, event_type, amount, payload_hash)
		VALUES ('dev-manual-webhook-1', $1, 'payment.succeeded', 10.00, 'hash')`, order); err != nil {
		t.Fatalf("plant payment event: %v", err)
	}
}

func plantOffer(t *testing.T, pool *pgxpool.Pool, order, rider uuid.UUID) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO offers (order_id, rider_id, status, expires_at)
		VALUES ($1, $2, 'PENDING', now() + interval '30 seconds')`, order, rider); err != nil {
		t.Fatalf("plant offer: %v", err)
	}
}

func orderIDForKey(t *testing.T, pool *pgxpool.Pool, key string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`SELECT id FROM orders WHERE idempotency_key = $1`, key).Scan(&id); err != nil {
		t.Fatalf("load order %s: %v", key, err)
	}
	return id
}

func assertOutsiderIntact(t *testing.T, pool *pgxpool.Pool, customer, order uuid.UUID) {
	t.Helper()
	var status string
	var events, account int
	if err := pool.QueryRow(context.Background(), `
		SELECT (SELECT status FROM orders WHERE id = $2),
		       (SELECT count(*) FROM order_events WHERE order_id = $2),
		       (SELECT count(*) FROM users WHERE id = $1)`,
		customer, order).Scan(&status, &events, &account); err != nil {
		t.Fatalf("load outsider rows: %v", err)
	}
	if account != 1 || status != "PLACED" || events != 1 {
		t.Fatalf("outsider rows changed by the reset: user = %d, order status = %s, events = %d; "+
			"want 1/PLACED/1 (untouched)", account, status, events)
	}
}
