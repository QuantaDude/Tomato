// Package demo drives the optional demo autopilot behind
// WEB_DEMO_AUTOPILOT: catalog restaurants that accept and ready paid
// orders, and demo riders that ping, accept, move, pick up, deliver.
package demo

import (
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math"
	rand "math/rand"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/dispatch"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/riders"
	"github.com/quantadude/tomato/internal/tracking"
)

// Deps carries the shared services the autopilot drives directly.
type Deps struct {
	DB       *pgxpool.Pool
	Redis    *goredis.Client
	Auth     *auth.Service
	Orders   *orders.Service
	Dispatch *dispatch.Service
	Enqueue  dispatch.Enqueuer
	Log      *slog.Logger
	// Riders is how many demo riders to run; zero means three.
	Riders int
	// PrepDelay is how long food takes to be ready after accept.
	PrepDelay time.Duration
	CentreLat float64
	CentreLng float64
}

// Loop cadences and the movement world, mirroring sim/rider.go so the
// demo behaves like the simulator it must never share a server with.
const (
	restaurantEvery  = 5 * time.Second
	riderEvery       = 3 * time.Second
	ensureRetryEvery = 10 * time.Second
	defaultRiders    = 3
	defaultPrepDelay = 25 * time.Second
	defaultLat       = 28.6139
	defaultLng       = 77.2090
	startRadiusM     = 2000.0
	walkStepM        = 250.0
	arriveM          = 50.0
	jumpM            = 400.0
	metresPerDeg     = 111_320.0
)

// Run drives the autopilot until the context ends; start it in a
// goroutine behind WEB_DEMO_AUTOPILOT.
func Run(ctx context.Context, deps Deps) error {
	if deps.Log == nil {
		deps.Log = slog.Default()
	}
	deps.Log.Warn("demo autopilot is ON — never with graders or simulator on this server")
	if deps.DB == nil || deps.Auth == nil || deps.Orders == nil || deps.Dispatch == nil {
		return errors.New("demo autopilot: DB, Auth, Orders and Dispatch must be wired")
	}
	if deps.Riders <= 0 {
		deps.Riders = defaultRiders
	}
	if deps.PrepDelay <= 0 {
		deps.PrepDelay = defaultPrepDelay
	}
	if deps.CentreLat == 0 && deps.CentreLng == 0 {
		deps.CentreLat, deps.CentreLng = defaultLat, defaultLng
	}

	fleet, err := ensureRiders(ctx, deps)
	for err != nil {
		// provisioning is retried rather than fatal: a demo boot must
		// survive a database that is still coming up
		if ctx.Err() != nil {
			return nil
		}
		deps.Log.Error("demo rider provisioning failed; retrying", "error", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(ensureRetryEvery):
		}
		fleet, err = ensureRiders(ctx, deps)
	}

	go restaurantLoop(ctx, deps)
	for _, r := range fleet {
		go riderLoop(ctx, deps, r)
	}
	<-ctx.Done()
	return nil
}

// demoRider is one rider's in-memory movement state; everything else
// (presence, capacity, assignments) lives in Redis and Postgres.
type demoRider struct {
	id  uuid.UUID
	pos point
	rng *rand.Rand
}

// point is a plain lat/lng pair for the movement math.
type point struct {
	Lat float64
	Lng float64
}

// ensureRiders provisions the demo rider accounts; ErrEmailTaken means
// a previous run created them, so the ids are re-read instead.
func ensureRiders(ctx context.Context, deps Deps) ([]*demoRider, error) {
	fleet := make([]*demoRider, 0, deps.Riders)
	for i := 0; i < deps.Riders; i++ {
		r := &demoRider{rng: rand.New(rand.NewSource(time.Now().UnixNano() + int64(i)*7919))}
		email := fmt.Sprintf("demo-rider-%d@demo.tomato.local", i)
		password, err := randomPassword()
		if err != nil {
			return nil, fmt.Errorf("ensure demo rider %d: %w", i, err)
		}
		lat, lng := offsetWithin(deps.CentreLat, deps.CentreLng, startRadiusM, r.rng)
		id, err := deps.Auth.Register(ctx, auth.RegisterInput{
			Email: email, Password: password,
			Name: fmt.Sprintf("Demo rider %d", i),
			Role: auth.RoleRider, Lat: &lat, Lng: &lng,
		})
		if errors.Is(err, auth.ErrEmailTaken) {
			err = deps.DB.QueryRow(ctx,
				`SELECT id FROM users WHERE email = $1`, email).Scan(&id)
		}
		if err != nil {
			return nil, fmt.Errorf("ensure demo rider %d: %w", i, err)
		}
		r.id, r.pos = id, point{Lat: lat, Lng: lng}
		fleet = append(fleet, r)
		deps.Log.Info("demo rider ready", "rider_id", id, "email", email)
	}
	return fleet, nil
}

// randomPassword mints the throwaway 24-char hex secret of a demo
// rider; nobody ever logs in with it.
func randomPassword() (string, error) {
	raw := make([]byte, 12) // 12 random bytes render as 24 hex chars
	if _, err := crand.Read(raw); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return fmt.Sprintf("%x", raw), nil
}

// restaurantLoop is the kitchen side of the demo, ticked every 5 s.
func restaurantLoop(ctx context.Context, deps Deps) {
	ticker := time.NewTicker(restaurantEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := restaurantTick(ctx, deps); err != nil {
				deps.Log.Error("demo restaurant tick failed", "error", err)
			}
		}
	}
}

// catalogOrder is one catalog row the kitchen loop may act on.
type catalogOrder struct {
	id        uuid.UUID
	status    string
	updatedAt time.Time
	actorID   uuid.UUID
}

// restaurantTick mirrors handlers_orders.go for catalog orders: paid
// PLACED becomes ACCEPTED, ACCEPTED past PrepDelay becomes READY with
// the dispatch task behind it.
func restaurantTick(ctx context.Context, deps Deps) error {
	rows, err := deps.DB.Query(ctx, `
                SELECT o.id, o.status, o.updated_at, u.id
                  FROM orders o
                  JOIN users u ON u.id = o.restaurant_id AND u.role = 'restaurant'
                 WHERE o.restaurant_id IN (SELECT restaurant_id FROM web_catalog_restaurants)
                   AND ((o.status = 'PLACED' AND o.payment_status = 'SUCCEEDED')
                        OR o.status = 'ACCEPTED')
                 ORDER BY o.created_at`)
	if err != nil {
		return fmt.Errorf("list catalog orders: %w", err)
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (catalogOrder, error) {
		var o catalogOrder
		err := row.Scan(&o.id, &o.status, &o.updatedAt, &o.actorID)
		return o, err
	})
	if err != nil {
		return fmt.Errorf("collect catalog orders: %w", err)
	}
	for _, o := range list {
		switch o.status {
		case "PLACED":
			transitionAndPublish(ctx, deps, o.id, o.actorID, auth.RoleRestaurant,
				orders.StatusAccepted, "demo restaurant accepted order")
		case "ACCEPTED":
			if time.Since(o.updatedAt) >= deps.PrepDelay {
				readyOrder(ctx, deps, o)
			}
		}
	}
	return nil
}

// readyOrder finishes the kitchen tick: the READY transition commits
// first, the dispatch task follows only its success (the handlers'
// ordering).
func readyOrder(ctx context.Context, deps Deps, o catalogOrder) {
	if !transitionAndPublish(ctx, deps, o.id, o.actorID, auth.RoleRestaurant,
		orders.StatusReady, "demo restaurant readied order") {
		return
	}
	enqueueDispatch(ctx, deps, o.id)
}

// riderLoop is one demo rider, ticked every 3 s.
func riderLoop(ctx context.Context, deps Deps, r *demoRider) {
	ticker := time.NewTicker(riderEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			riderTick(ctx, deps, r)
		}
	}
}

// carriedOrder is one assigned order a rider is moving for.
type carriedOrder struct {
	id     uuid.UUID
	status string
	pickup point
	drop   point
}

// riderTick is one beat of a demo rider: ping, offers, carrying, or the
// idle random walk when nothing is assigned.
func riderTick(ctx context.Context, deps Deps, r *demoRider) {
	if err := riders.Ping(ctx, deps.Redis, r.id.String(), r.pos.Lat, r.pos.Lng); err != nil {
		deps.Log.Error("demo rider ping failed", "rider_id", r.id, "error", err)
	}
	acceptOffers(ctx, deps, r)
	carried, err := loadCarried(ctx, deps, r.id)
	if err != nil {
		deps.Log.Error("demo rider load carried orders failed", "rider_id", r.id, "error", err)
		return
	}
	if len(carried) == 0 {
		r.pos = drift(r.pos, point{Lat: deps.CentreLat, Lng: deps.CentreLng}, r.rng)
		return
	}
	target := carried[0].drop
	if carried[0].status == "READY" {
		target = carried[0].pickup
	}
	r.pos = advanceToward(r.pos, target, r.rng)
	for _, c := range carried {
		if c.status == "READY" && distanceM(r.pos, c.pickup) < arriveM {
			transitionAndPublish(ctx, deps, c.id, r.id, auth.RoleRider,
				orders.StatusPickedUp, "demo rider picked up order")
		} else if c.status == "PICKED_UP" && distanceM(r.pos, c.drop) < arriveM {
			if transitionAndPublish(ctx, deps, c.id, r.id, auth.RoleRider,
				orders.StatusDelivered, "demo rider delivered order") {
				dispatchAfterDelivery(ctx, deps)
			}
		}
	}
}

// acceptOffers mirrors handlers_dispatch.go's acceptRiderOffer: the
// assignment publish goes out right after the committed accept.
func acceptOffers(ctx context.Context, deps Deps, r *demoRider) {
	offers, err := deps.Dispatch.ListOffers(ctx, r.id)
	if err != nil {
		deps.Log.Error("demo rider offer poll failed", "rider_id", r.id, "error", err)
		return
	}
	for _, offer := range offers {
		offerID, err := uuid.Parse(offer.OfferID)
		if err != nil {
			deps.Log.Error("demo offer id malformed", "offer_id", offer.OfferID, "error", err)
			continue
		}
		orderID, err := deps.Dispatch.Accept(ctx, offerID, r.id)
		switch {
		case errors.Is(err, dispatch.ErrOfferExpired), errors.Is(err, dispatch.ErrOfferGone):
			// a lost race is normal demo life; the next tick moves on
			deps.Log.Warn("demo offer no longer live", "offer_id", offerID, "rider_id", r.id, "error", err)
		case err != nil:
			deps.Log.Error("demo accept offer failed", "offer_id", offerID, "rider_id", r.id, "error", err)
		default:
			deps.Log.Info("demo rider accepted offer",
				"rider_id", r.id, "order_id", orderID, "offer_id", offerID)
			if err := tracking.PublishAssigned(ctx, deps.Redis, orderID, r.id); err != nil {
				deps.Log.Error("demo publish assignment failed", "order_id", orderID, "error", err)
			}
		}
	}
}

// loadCarried lists the rider's assigned live orders with their pickup
// and drop coordinates.
func loadCarried(ctx context.Context, deps Deps, riderID uuid.UUID) ([]carriedOrder, error) {
	rows, err := deps.DB.Query(ctx, `
                SELECT o.id, o.status, r.lat, r.lng, o.delivery_lat, o.delivery_lng
                  FROM orders o
                  JOIN restaurants r ON r.id = o.restaurant_id
                 WHERE o.assigned_rider_id = $1 AND o.status IN ('READY', 'PICKED_UP')
                 ORDER BY o.created_at`, riderID)
	if err != nil {
		return nil, fmt.Errorf("list carried orders: %w", err)
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (carriedOrder, error) {
		var c carriedOrder
		err := row.Scan(&c.id, &c.status, &c.pickup.Lat, &c.pickup.Lng,
			&c.drop.Lat, &c.drop.Lng)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("collect carried orders: %w", err)
	}
	return list, nil
}

// dispatchAfterDelivery mirrors handlers_orders.go's freed-slot fast
// path: the oldest waiting READY order gets a dispatch task now.
func dispatchAfterDelivery(ctx context.Context, deps Deps) {
	if deps.Dispatch == nil || deps.Enqueue == nil {
		return
	}
	orderID, waiting, err := deps.Dispatch.OldestWaiting(ctx)
	if err != nil {
		deps.Log.Error("demo find the oldest waiting order failed", "error", err)
		return
	}
	if !waiting {
		return
	}
	enqueueDispatch(ctx, deps, orderID)
}

// enqueueDispatch schedules one dispatch task; a lost enqueue is the
// reconciler's job to cover, so the failure is only logged.
func enqueueDispatch(ctx context.Context, deps Deps, orderID uuid.UUID) {
	if deps.Enqueue == nil {
		return
	}
	if err := deps.Enqueue.EnqueueDispatch(ctx, orderID.String()); err != nil {
		deps.Log.Error("demo enqueue dispatch failed", "order_id", orderID, "error", err)
	}
}

// transitionAndPublish runs one committed transition with the demo log
// line and the stream publish; errors are logged, never fatal.
func transitionAndPublish(ctx context.Context, deps Deps,
	orderID, actorID uuid.UUID, role auth.Role, to orders.Status, event string) bool {
	if _, err := deps.Orders.Transition(ctx, orders.TransitionInput{
		OrderID: orderID, ActorID: actorID, Role: role, To: to,
	}); err != nil {
		deps.Log.Error("demo transition failed", "event", event,
			"order_id", orderID, "to", to, "error", err)
		return false
	}
	if err := tracking.PublishStatus(ctx, deps.Redis, orderID, to); err != nil {
		deps.Log.Error("demo publish status failed", "order_id", orderID, "error", err)
	}
	deps.Log.Info(event, "order_id", orderID, "to", to, "actor_id", actorID)
	return true
}

func distanceM(a, b point) float64 {
	// longitude shrinks with cos(lat): an unscaled degree would read east-
	// west hops ~12% long at the demo latitude
	dLat := (a.Lat - b.Lat) * metresPerDeg
	dLng := (a.Lng - b.Lng) * metresPerDeg * math.Cos(a.Lat*math.Pi/180)
	return math.Hypot(dLat, dLng)
}

// stepToward closes frac of the remaining distance in one tick.
func stepToward(from, to point, frac float64) point {
	return point{
		Lat: from.Lat + (to.Lat-from.Lat)*frac,
		Lng: from.Lng + (to.Lng-from.Lng)*frac,
	}
}

// advanceToward mirrors sim/rider.go: 75% of the remainder per tick,
// with the last few hundred metres closing in one hop.
func advanceToward(pos, target point, g *rand.Rand) point {
	remaining := distanceM(pos, target)
	if remaining < arriveM || (remaining < jumpM && g.Float64() < 0.5) {
		return target
	}
	return stepToward(pos, target, 0.75)
}

// drift walks an idle rider 250 m at random, kept inside the 2 km disc
// around the centre.
func drift(pos, centre point, g *rand.Rand) point {
	bearing := g.Float64() * 2 * math.Pi
	steps := walkStepM / metresPerDeg
	next := point{
		Lat: pos.Lat + math.Cos(bearing)*steps,
		Lng: pos.Lng + math.Sin(bearing)*steps,
	}
	if distanceM(next, centre) > startRadiusM {
		return stepToward(pos, centre, 0.3)
	}
	return next
}

// offsetWithin draws a random point inside the radius circle.
func offsetWithin(lat, lng float64, radiusM float64, g *rand.Rand) (float64, float64) {
	dist := math.Sqrt(g.Float64()) * radiusM
	bearing := g.Float64() * 2 * math.Pi
	lngScale := metresPerDeg * math.Cos(lat*math.Pi/180)
	return lat + math.Cos(bearing)*dist/metresPerDeg,
		lng + math.Sin(bearing)*dist/lngScale
}
