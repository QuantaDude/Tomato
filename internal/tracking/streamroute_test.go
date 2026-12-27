package tracking

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/platform/postgres"
	"github.com/quantadude/tomato/migrations"
)

// routeEnv is the database-backed harness the route-loading tests need:
// one schema, one restaurant, one rider, real orders. The stream unit
// tests stay Postgres-free; these cannot, because the carried route is
// a database read.
type routeEnv struct {
	pool       *pgxpool.Pool
	svc        *Service
	customer   auth.Actor
	restaurant auth.Actor
	rider      auth.Actor
}

// newRouteEnv opens a throwaway schema, applies the migrations and
// provisions one customer, one restaurant and one rider.
func newRouteEnv(t *testing.T) *routeEnv {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	if os.Getenv("REDIS_ADDR") == "" {
		t.Skip("REDIS_ADDR not set; skipping database test")
	}
	admin, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open schema admin pool: %v", err)
	}
	schema := "trackingroute_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(context.Background(), "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatalf("create isolated schema %q: %v", schema, err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		admin.Close()
	})
	schemaURL := databaseURL
	separator := "?"
	if strings.Contains(schemaURL, "?") {
		separator = "&"
	}
	schemaURL += separator + "options=" + url.QueryEscape("-csearch_path="+schema)
	if _, err := migrations.Apply(context.Background(), schemaURL); err != nil {
		t.Fatalf("apply migrations into the isolated schema: %v", err)
	}
	pool, err := postgres.Open(context.Background(), schemaURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)

	provisioner := auth.NewService(pool, []byte("tracking-route-secret-0123456789abcdef"), auth.Defaults{
		Lat: 28.60, Lng: 77.20, RiderCapacity: 2,
	})
	actors, err := provisioner.CreateActors(context.Background(), auth.ActorsInput{
		Riders: 1, Restaurants: 1, Customers: 1,
		Lat: 28.60, Lng: 77.20, RiderCapacity: 2,
	})
	if err != nil {
		t.Fatalf("provision actors: %v", err)
	}
	return &routeEnv{
		pool:       pool,
		svc:        NewService(pool, openTestRedis(t), nil),
		customer:   actors.Customers[0],
		restaurant: actors.Restaurants[0],
		rider:      actors.Riders[0],
	}
}

// readyOrderAt creates one paid order at the kitchen and walks it to
// READY, the state an assignment needs.
func (e *routeEnv) readyOrderAt(t *testing.T, drop orders.Drop) orders.Order {
	t.Helper()
	service := orders.NewService(e.pool)
	order, created, err := service.Create(context.Background(), "route-"+uuid.NewString(), orders.CreateInput{
		CustomerID:   e.customer.ID,
		RestaurantID: e.restaurant.ID,
		Items:        []orders.Item{{Name: "Biryani", Qty: 1, Price: json.Number("250.00")}},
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
		order, err = service.Transition(context.Background(), orders.TransitionInput{
			OrderID: order.ID, ActorID: e.restaurant.ID,
			Role: auth.RoleRestaurant, To: to,
		})
		if err != nil {
			t.Fatalf("move order to %s: %v", to, err)
		}
	}
	return order
}

// assign hands the order to the rider directly, the accept the dispatch
// tests simulate: assignment state, no offer round-trip.
func (e *routeEnv) assign(t *testing.T, order orders.Order) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE orders SET assigned_rider_id = $1, updated_at = now() WHERE id = $2`,
		e.rider.ID, order.ID); err != nil {
		t.Fatalf("assign order: %v", err)
	}
}

// TestStreamAssignmentLoadsTheCarriedRoute (DECISIONS 82): the stream
// opens on an unassigned order, the assignment arrives as a pub/sub
// message, and the assigned event's ETA must already count the stops
// the rider carries — a batched order otherwise shows a solo ETA until
// the next periodic refresh.
func TestStreamAssignmentLoadsTheCarriedRoute(t *testing.T) {
	env := newRouteEnv(t)
	ctx := context.Background()

	// the rider already holds an earlier order whose drop sits 1 km
	// south of the kitchen; the new order's drop sits 3 km north
	held := env.readyOrderAt(t, orders.Drop{Lat: 28.60 - 0.01, Lng: 77.20})
	env.assign(t, held)
	target := env.readyOrderAt(t, orders.Drop{Lat: 28.60 + 0.03, Lng: 77.20})

	// the stream opens before any rider exists, so no route is loaded
	stream, _, err := env.svc.Open(ctx, target.ID)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer stream.Close()
	if stream.route != nil {
		t.Fatalf("route = %+v before assignment, want nil", stream.route)
	}

	pushOrder(t, stream, OrderMessage{
		Type: messageTypeAssigned, RiderID: env.rider.ID.String()})
	events := stream.Drain(ctx)
	if len(events) != 1 || events[0].Name != eventNameAssigned {
		t.Fatalf("assignment produced %v, want one assigned event", events)
	}

	// the carried route must load with the assignment: the held order's
	// stop is what separates the batched ETA from a solo one
	if len(stream.route) != 1 || stream.route[0].ID != held.ID {
		t.Fatalf("route = %+v, want the held order %s on it", stream.route, held.ID)
	}
	var payload AssignedEvent
	if err := json.Unmarshal(events[0].Data, &payload); err != nil {
		t.Fatalf("decode assigned event: %v", err)
	}
	if payload.ETA == nil {
		t.Fatalf("assigned event carries no ETA: %s", events[0].Data)
	}
	// the ETA must promise the detour: the held drop's 2 km detour puts
	// the batched ETA past the solo window's rest-to-drop leg alone
	var solo Event
	soloStream := *stream
	soloStream.route = nil
	solo, err = soloStream.renderAssignedForTest()
	if err != nil {
		t.Fatalf("render the solo control: %v", err)
	}
	var soloPayload AssignedEvent
	if err := json.Unmarshal(solo.Data, &soloPayload); err != nil {
		t.Fatalf("decode solo control: %v", err)
	}
	if !payload.ETA.After(*soloPayload.ETA) {
		t.Fatalf("assigned ETA %s is not later than the solo %s: the detour is missing",
			payload.ETA.Format(time.RFC3339), soloPayload.ETA.Format(time.RFC3339))
	}
}

// renderAssignedForTest renders the same assigned event shape with the
// stream's current view, for the solo-ETA control above.
func (st *Stream) renderAssignedForTest() (Event, error) {
	return render(eventNameAssigned, "", AssignedEvent{
		Type:      eventNameAssigned,
		eventCore: st.envelope(string(st.order.Status)),
		RiderID:   st.order.AssignedRiderID.String(),
	})
}
