package support

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/platform/postgres"
	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
	"github.com/quantadude/tomato/internal/tracking"
)

// The classifier is the deterministic half of M7: every reason comes
// from these rules over real rows, never from a model.

// supportEnv is one database (plus Redis when configured) with the
// actors one order needs.
type supportEnv struct {
	pool       *pgxpool.Pool
	redis      *goredis.Client
	customer   auth.Actor
	restaurant auth.Actor
	rider      auth.Actor
	service    *Service
}

func newSupportEnv(t *testing.T) *supportEnv {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	pool, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)
	// planted rows carry the shared prefix; purge in and out so the
	// global late-order listing sees only this test's orders
	purgePlantedSupportOrders(t, pool)
	t.Cleanup(func() { purgePlantedSupportOrders(t, pool) })
	var redisClient *goredis.Client
	if addr := firstEnv("TEST_SUPPORT_REDIS_ADDR", "TEST_REDIS_ADDR", "REDIS_ADDR"); addr != "" {
		// db 14 is the support tests' own logical database (10 offers,
		// 11 dispatch, 12 worker, 13 httpapi, 15 seed already taken)
		redisClient, err = redisplatform.Open(context.Background(), addr, "", 14)
		if err != nil {
			t.Fatalf("open support-test Redis: %v", err)
		}
		if err := redisClient.FlushDB(context.Background()).Err(); err != nil {
			t.Fatalf("flush support-test Redis: %v", err)
		}
		t.Cleanup(func() { _ = redisClient.Close() })
	}
	actors, err := auth.NewService(pool, []byte(testSecret(32)), auth.Defaults{
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	}).CreateActors(context.Background(), auth.ActorsInput{
		Riders: 1, Restaurants: 1, Customers: 1, Lat: 28.61, Lng: 77.20,
	})
	if err != nil {
		t.Fatalf("provision actors: %v", err)
	}
	service := NewService(pool, redisClient, Settings{
		ETA: tracking.NewService(pool, redisClient, nil).ETA,
	})
	return &supportEnv{
		pool:       pool,
		redis:      redisClient,
		customer:   actors.Customers[0],
		restaurant: actors.Restaurants[0],
		rider:      actors.Riders[0],
		service:    service,
	}
}

// testSecret is a deterministic secret long enough for HMAC.
func testSecret(n int) string {
	return strings.Repeat("s", n)
}

// purgePlantedSupportOrders removes every order any support test
// planted: the delays listing is global, so leftovers across files and
// packages would leak into count assertions.
func purgePlantedSupportOrders(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	for _, stmt := range []string{
		`DELETE FROM order_events WHERE order_id IN
		   (SELECT id FROM orders WHERE idempotency_key LIKE 'support-%')`,
		`DELETE FROM payment_events WHERE order_id IN
		   (SELECT id FROM orders WHERE idempotency_key LIKE 'support-%')`,
		`DELETE FROM offers WHERE order_id IN
		   (SELECT id FROM orders WHERE idempotency_key LIKE 'support-%')`,
		`DELETE FROM orders WHERE idempotency_key LIKE 'support-%'`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("purge planted support orders: %v", err)
		}
	}
}

func firstEnv(names ...string) string {
	for _, name := range names {
		if v := os.Getenv(name); v != "" {
			return v
		}
	}
	return ""
}

// orderSeed describes the row plantOrder plants.
type orderSeed struct {
	status     orders.Status
	payment    orders.PaymentStatus
	promisedIn time.Duration // relative to now; negative is in the past
	rider      bool          // assign the env's rider
	acceptedIn time.Duration // the ACCEPTED event's age; 0 plants no event
}

// plantOrder plants one order for the environment's customer.
func (e *supportEnv) plantOrder(t *testing.T, seed orderSeed) orders.Order {
	t.Helper()
	return e.plantOrderFor(t, e.customer.ID, seed)
}

// plantOrderFor plants one order shaped by the seed for a given customer.
func (e *supportEnv) plantOrderFor(t *testing.T, customerID uuid.UUID, seed orderSeed) orders.Order {
	t.Helper()
	var rider any
	if seed.rider {
		rider = e.rider.ID
	}
	// constraints: terminal/late statuses need ready_at; riders only on
	// READY-and-later; anything past PLACED needs a settled payment
	readyAt := any(nil)
	switch seed.status {
	case orders.StatusReady, orders.StatusPickedUp,
		orders.StatusDelivered, orders.StatusCancelled:
		readyAt = time.Now().Add(-25 * time.Minute)
	}
	ctx := context.Background()
	var id uuid.UUID
	err := e.pool.QueryRow(ctx, `
		INSERT INTO orders (customer_id, restaurant_id, assigned_rider_id,
			idempotency_key, request_hash, status, payment_status, items, total,
			delivery_lat, delivery_lng, promised_at, ready_at, created_at)
		VALUES ($1, $2, $3, $4, 'seed', $5, $6,
			'[{"name":"Biryani","qty":1,"price":250.00}]'::jsonb, 250.00,
			28.615, 77.205, now() + $7::interval, $8, now() - interval '40 minutes')
		RETURNING id`,
		customerID, e.restaurant.ID, rider,
		"support-"+uuid.NewString(), seed.status, seed.payment,
		fmt.Sprintf("%d seconds", int64(seed.promisedIn/time.Second)),
		readyAt).Scan(&id)
	if err != nil {
		t.Fatalf("plant order: %v", err)
	}
	if seed.acceptedIn != 0 {
		if _, err := e.pool.Exec(ctx, `
			INSERT INTO order_events (order_id, event_type, actor_id, payload, created_at)
			VALUES ($1, 'status_changed', $2,
				'{"from":"PLACED","to":"ACCEPTED"}'::jsonb, now() - $3::interval)`,
			id, e.restaurant.ID,
			fmt.Sprintf("%d seconds", int64(seed.acceptedIn/time.Second))); err != nil {
			t.Fatalf("plant accepted event: %v", err)
		}
	}
	order, err := orders.NewService(e.pool).Get(ctx, id)
	if err != nil {
		t.Fatalf("read planted order: %v", err)
	}
	return order
}

// seenAt plants the rider's freshness in the location store.
func (e *supportEnv) seenAt(t *testing.T, ago time.Duration) {
	t.Helper()
	if e.redis == nil {
		t.Skip("Redis not configured; skipping freshness case")
	}
	score := float64(time.Now().Add(-ago).Unix())
	if err := e.redis.ZAdd(context.Background(), "riders:seen",
		goredis.Z{Member: e.rider.ID.String(), Score: score}).Err(); err != nil {
		t.Fatalf("plant rider freshness: %v", err)
	}
}

func TestClassifyDelayReasons(t *testing.T) {
	env := newSupportEnv(t)
	ctx := context.Background()
	cases := []struct {
		name  string
		seed  orderSeed
		setup func(t *testing.T)
		want  Reason
	}{
		{
			name: "on time",
			seed: orderSeed{status: orders.StatusAccepted, payment: orders.PaymentSucceeded,
				promisedIn: 15 * time.Minute, acceptedIn: 5 * time.Minute},
			want: ReasonNotLate,
		},
		{
			name: "payment pending",
			seed: orderSeed{status: orders.StatusPlaced, payment: orders.PaymentPending,
				promisedIn: -30 * time.Minute},
			want: ReasonPaymentPending,
		},
		{
			name: "restaurant slow to accept",
			seed: orderSeed{status: orders.StatusPlaced, payment: orders.PaymentSucceeded,
				promisedIn: -30 * time.Minute},
			want: ReasonRestaurantSlowToAccept,
		},
		{
			name: "kitchen delay",
			seed: orderSeed{status: orders.StatusAccepted, payment: orders.PaymentSucceeded,
				promisedIn: -10 * time.Minute, acceptedIn: 40 * time.Minute},
			want: ReasonKitchenDelay,
		},
		{
			name: "no rider available",
			seed: orderSeed{status: orders.StatusReady, payment: orders.PaymentSucceeded,
				promisedIn: -30 * time.Minute},
			want: ReasonNoRiderAvailable,
		},
		{
			name: "rider offline",
			seed: orderSeed{status: orders.StatusPickedUp, payment: orders.PaymentSucceeded,
				promisedIn: -30 * time.Minute, rider: true},
			setup: func(t *testing.T) { env.seenAt(t, 5*time.Minute) },
			want:  ReasonRiderOffline,
		},
		{
			name: "travel delay",
			seed: orderSeed{status: orders.StatusPickedUp, payment: orders.PaymentSucceeded,
				promisedIn: -30 * time.Minute, rider: true},
			setup: func(t *testing.T) { env.seenAt(t, 5*time.Second) },
			want:  ReasonTravelDelay,
		},
		{
			name: "delivered is never late",
			seed: orderSeed{status: orders.StatusDelivered, payment: orders.PaymentSucceeded,
				promisedIn: -30 * time.Minute, rider: true},
			setup: func(t *testing.T) { env.seenAt(t, 5*time.Second) },
			want:  ReasonNotLate,
		},
		{
			name: "cancelled is never late",
			seed: orderSeed{status: orders.StatusCancelled, payment: orders.PaymentSucceeded,
				promisedIn: -30 * time.Minute},
			want: ReasonNotLate,
		},
		{
			name: "inside the late grace",
			seed: orderSeed{status: orders.StatusAccepted, payment: orders.PaymentSucceeded,
				promisedIn: -30 * time.Second, acceptedIn: time.Minute},
			want: ReasonNotLate,
		},
		{
			name: "kitchen inside its window is unexplained",
			seed: orderSeed{status: orders.StatusAccepted, payment: orders.PaymentSucceeded,
				promisedIn: -2 * time.Minute, acceptedIn: 10 * time.Minute},
			want: ReasonUnknown,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.seed.rider && env.redis == nil {
				t.Skip("no Redis: an assigned rider cannot be confirmed online")
			}
			if tc.setup != nil {
				tc.setup(t)
			} else if tc.seed.rider {
				// assigned riders default to fresh for cases that do not care
				env.seenAt(t, 5*time.Second)
			}
			order := env.plantOrder(t, tc.seed)
			report := env.service.classifier.classifyDelay(ctx, order)
			if report.Reason != tc.want {
				t.Errorf("reason = %s, want %s (late=%v lateness=%v)",
					report.Reason, tc.want, report.Late, report.Lateness)
			}
		})
	}
}

func TestClassifyDelayWithoutRedisNeverClaimsOffline(t *testing.T) {
	env := newSupportEnv(t)
	if env.redis != nil {
		t.Skip("Redis configured: the degraded case cannot be produced")
	}
	order := env.plantOrder(t, orderSeed{
		status: orders.StatusPickedUp, payment: orders.PaymentSucceeded,
		promisedIn: -30 * time.Minute, rider: true,
	})
	report := env.service.classifier.classifyDelay(context.Background(), order)
	if report.Reason != ReasonTravelDelay {
		t.Fatalf("reason = %s, want TRAVEL_DELAY without a location store", report.Reason)
	}
}

func TestLateOrdersListsBoundedAndOrdered(t *testing.T) {
	env := newSupportEnv(t)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		age := time.Duration(40-i*5) * time.Minute
		env.plantOrder(t, orderSeed{
			status: orders.StatusPlaced, payment: orders.PaymentPending,
			promisedIn: -age,
		})
		// an on-time order that must never appear
		env.plantOrder(t, orderSeed{
			status: orders.StatusPlaced, payment: orders.PaymentPending,
			promisedIn: 30 * time.Minute,
		})
	}
	late, more, err := env.service.LateOrders(ctx, 3)
	if err != nil {
		t.Fatalf("LateOrders: %v", err)
	}
	if len(late) != 3 {
		t.Fatalf("listed %d orders, want the bound of 3", len(late))
	}
	if !more {
		t.Error("more should be true when the bound cut rows off")
	}
	for i := 1; i < len(late); i++ {
		if late[i].Order.PromisedAt.Before(late[i-1].Order.PromisedAt) {
			t.Error("listing is not most-overdue-first")
		}
	}
	for _, item := range late {
		if item.Report.Reason != ReasonPaymentPending {
			t.Errorf("order %s reason = %s, want PAYMENT_PENDING",
				item.Order.ID, item.Report.Reason)
		}
	}
	if _, more, err := env.service.LateOrders(ctx, 100); err != nil || more {
		t.Errorf("unbounded listing: more=%v err=%v, want more=false nil", more, err)
	}
}
