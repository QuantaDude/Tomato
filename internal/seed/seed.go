// Package seed builds the deterministic development dataset (users, riders,
// six order scenarios) in Postgres plus rider presence in Redis. `make
// seed-dev` reruns safely; `make reset-seed-dev` also rewinds seed orders.
package seed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/platform/postgres"
	riderstore "github.com/quantadude/tomato/internal/riders"
)

// Redis keys follow ARCHITECTURE section 6: the GEO index and the freshness
// sorted set that dispatch filters on. The riders package owns the
// spellings; the seed only re-uses them.
const (
	ridersGeoKey  = riderstore.GeoKey
	ridersSeenKey = riderstore.SeenKey
)

// Development passwords are documented in README.md and test/manual/README.md
// and are stored as bcrypt hashes, never plaintext.
const (
	adminPassword      = "dev-admin"
	customerPassword   = "dev-customer"
	restaurantPassword = "dev-restaurant"
	riderPassword      = "dev-rider"
)

// seedID derives the stable UUID of a seed row from its 12-hex-digit tail,
// so repeated runs address the same records instead of adding new ones.
func seedID(tail string) uuid.UUID {
	return uuid.MustParse("00000000-0000-4000-8000-" + tail)
}

type profileSeed struct {
	id    uuid.UUID
	email string
	name  string
	lat   float64
	lng   float64
}

var (
	adminID = seedID("000000000a01")

	customers = []profileSeed{
		{seedID("000000000c01"), "dev-customer-1@tomato.local", "Dev Customer One", 28.6200, 77.2100},
		{seedID("000000000c02"), "dev-customer-2@tomato.local", "Dev Customer Two", 28.6150, 77.2050},
		{seedID("000000000c03"), "dev-customer-3@tomato.local", "Dev Customer Three", 28.6100, 77.2200},
	}

	restaurants = []profileSeed{
		{seedID("000000000e01"), "dev-restaurant-1@tomato.local", "Dev Dhaba One", 28.6130, 77.2090},
		{seedID("000000000e02"), "dev-restaurant-2@tomato.local", "Dev Bistro Two", 28.6180, 77.2120},
		{seedID("000000000e03"), "dev-restaurant-3@tomato.local", "Dev Curry House Three", 28.6090, 77.2050},
	}
)

// riderSeed spreads capacity, availability, idle time, ignored-offer streaks
// and cooldowns across the fleet. Location is Redis-only (ARCHITECTURE 3).
type riderSeed struct {
	id        uuid.UUID
	email     string
	lat       float64
	lng       float64
	capacity  int
	available bool
	idleFor   time.Duration
	ignored   int
	cooldown  time.Duration
	online    bool
	seenAgo   time.Duration
}

var riders = []riderSeed{
	{seedID("000000000d01"), "dev-rider-1@tomato.local", 28.6135, 77.2095, 1, true, 45 * time.Minute, 0, 0, true, 20 * time.Second},
	{seedID("000000000d02"), "dev-rider-2@tomato.local", 28.6160, 77.2110, 2, true, 10 * time.Minute, 0, 0, true, 35 * time.Second},
	{seedID("000000000d03"), "dev-rider-3@tomato.local", 28.6120, 77.2070, 3, false, 2 * time.Hour, 0, 0, false, 0},
	{seedID("000000000d04"), "dev-rider-4@tomato.local", 28.6155, 77.2085, 2, true, 5 * time.Minute, 3, 5 * time.Minute, true, 10 * time.Second},
	{seedID("000000000d05"), "dev-rider-5@tomato.local", 28.6140, 77.2105, 4, true, 30 * time.Minute, 0, 0, true, 15 * time.Second},
	{seedID("000000000d06"), "dev-rider-6@tomato.local", 28.6110, 77.2130, 2, true, 90 * time.Minute, 0, 0, true, 45 * time.Second},
	{seedID("000000000d07"), "dev-rider-7@tomato.local", 28.6170, 77.2060, 5, true, 25 * time.Minute, 1, 0, true, 50 * time.Second},
	{seedID("000000000d08"), "dev-rider-8@tomato.local", 28.6190, 77.2150, 1, true, 60 * time.Minute, 0, 0, false, 0},
}

// scenarioSeed describes one order workflow. Steps run through the real
// service operations; `paid` is the exception because the payment webhook is
// Step 6 and not implemented yet, so the seed marks the row paid directly.
type scenarioSeed struct {
	key         string
	customer    uuid.UUID
	restaurant  uuid.UUID
	items       []orders.Item
	paid        bool
	accepted    bool
	ready       bool
	assignRider uuid.UUID
	pickedUp    bool
	delivered   bool
}

func item(name string, qty int, price string) orders.Item {
	return orders.Item{Name: name, Qty: qty, Price: json.Number(price)}
}

var scenarios = []scenarioSeed{
	{
		key:        "dev-seed-unpaid-placed",
		customer:   customers[0].id,
		restaurant: restaurants[0].id,
		items:      []orders.Item{item("Biryani", 2, "250.00"), item("Paneer Tikka", 1, "180.00")},
	},
	{
		key:        "dev-seed-paid-placed",
		customer:   customers[1].id,
		restaurant: restaurants[0].id,
		items:      []orders.Item{item("Butter Chicken", 1, "320.00"), item("Garlic Naan", 4, "45.00")},
		paid:       true,
	},
	{
		key:        "dev-seed-accepted",
		customer:   customers[1].id,
		restaurant: restaurants[1].id,
		items:      []orders.Item{item("Masala Dosa", 2, "120.00")},
		paid:       true,
		accepted:   true,
	},
	{
		key:        "dev-seed-ready-unassigned",
		customer:   customers[2].id,
		restaurant: restaurants[0].id,
		items:      []orders.Item{item("Chole Bhature", 1, "150.00"), item("Lassi", 2, "60.00")},
		paid:       true,
		accepted:   true,
		ready:      true,
	},
	{
		key:        "dev-seed-ready-assigned",
		customer:   customers[2].id,
		restaurant: restaurants[1].id,
		items:      []orders.Item{item("Rogan Josh", 1, "380.00"), item("Jeera Rice", 1, "140.00")},
		paid:       true,
		accepted:   true,
		ready:      true,
		// assignment is a dispatch (Step 4) concern, so the seed sets the
		// column directly; the slot reconcile keeps active_orders honest
		assignRider: riders[4].id,
	},
	{
		key:         "dev-seed-delivered",
		customer:    customers[0].id,
		restaurant:  restaurants[2].id,
		items:       []orders.Item{item("Thali", 3, "210.00")},
		paid:        true,
		accepted:    true,
		ready:       true,
		assignRider: riders[5].id,
		pickedUp:    true,
		delivered:   true,
	},
}

// Deps carries the connections the seed needs. A nil Redis client skips the
// presence stage (useful for Postgres-only tests).
type Deps struct {
	DB    *pgxpool.Pool
	Redis *goredis.Client
	Log   *slog.Logger
}

// Run seeds or re-seeds the development dataset: stable-id upserts, missing
// scenarios created, orders a developer manually progressed are never
// rewound — use Reset for that.
func Run(ctx context.Context, deps Deps) error {
	log := deps.Log
	if log == nil {
		log = slog.Default()
	}
	if err := upsertUsers(ctx, deps.DB); err != nil {
		return err
	}
	if deps.Redis != nil {
		if err := seedRiderPresence(ctx, deps.Redis); err != nil {
			return err
		}
		log.Info("seeded rider presence in Redis", "riders", onlineRiders())
	}
	service := orders.NewService(deps.DB)
	created, err := seedScenarios(ctx, deps.DB, service)
	if err != nil {
		return err
	}
	if err := reconcileRiderSlots(ctx, deps.DB); err != nil {
		return err
	}
	log.Info("seed complete", "users", len(customers)+len(restaurants)+len(riders)+1,
		"orders", created, "scenarios", len(scenarios))
	return nil
}

func onlineRiders() int {
	count := 0
	for _, r := range riders {
		if r.online {
			count++
		}
	}
	return count
}

// upsertUsers writes every account and profile with stable ids. Users are
// updated, not skipped, so the documented password always works.
func upsertUsers(ctx context.Context, pool *pgxpool.Pool) error {
	type user struct {
		id       uuid.UUID
		email    string
		password string
		role     string
	}
	all := []user{{adminID, "dev-admin@tomato.local", adminPassword, "admin"}}
	for _, c := range customers {
		all = append(all, user{c.id, c.email, customerPassword, "customer"})
	}
	for _, r := range restaurants {
		all = append(all, user{r.id, r.email, restaurantPassword, "restaurant"})
	}
	for _, r := range riders {
		all = append(all, user{r.id, r.email, riderPassword, "rider"})
	}

	return postgres.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		for _, u := range all {
			// documented throwaway passwords, so MinCost keeps reruns fast
			// (same trade-off as the eval actors)
			hash, err := bcrypt.GenerateFromPassword([]byte(u.password), bcrypt.MinCost)
			if err != nil {
				return fmt.Errorf("hash %s: %w", u.email, err)
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO users (id, email, password_hash, role)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (id) DO UPDATE
				    SET email = EXCLUDED.email, password_hash = EXCLUDED.password_hash,
				        updated_at = now()`,
				u.id, u.email, string(hash), u.role); err != nil {
				return fmt.Errorf("upsert user %s: %w", u.email, err)
			}
		}
		for _, c := range customers {
			if _, err := tx.Exec(ctx, `
				INSERT INTO customers (id, name, lat, lng) VALUES ($1, $2, $3, $4)
				ON CONFLICT (id) DO UPDATE
				    SET name = EXCLUDED.name, lat = EXCLUDED.lat, lng = EXCLUDED.lng`,
				c.id, c.name, c.lat, c.lng); err != nil {
				return fmt.Errorf("upsert customer %s: %w", c.email, err)
			}
		}
		for _, r := range restaurants {
			if _, err := tx.Exec(ctx, `
				INSERT INTO restaurants (id, name, lat, lng) VALUES ($1, $2, $3, $4)
				ON CONFLICT (id) DO UPDATE
				    SET name = EXCLUDED.name, lat = EXCLUDED.lat, lng = EXCLUDED.lng`,
				r.id, r.name, r.lat, r.lng); err != nil {
				return fmt.Errorf("upsert restaurant %s: %w", r.email, err)
			}
		}
		for _, r := range riders {
			var cooldown any
			if r.cooldown > 0 {
				cooldown = int64(r.cooldown / time.Second)
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO riders (id, capacity, is_available, idle_since,
				                    ignored_streak, cooldown_until)
				VALUES ($1, $2, $3, now() - make_interval(secs => $4), $5,
				        now() + ($6::bigint * interval '1 second'))
				ON CONFLICT (id) DO UPDATE
				    SET capacity = EXCLUDED.capacity, is_available = EXCLUDED.is_available,
				        idle_since = EXCLUDED.idle_since, ignored_streak = EXCLUDED.ignored_streak,
				        cooldown_until = EXCLUDED.cooldown_until`,
				r.id, r.capacity, r.available, int64(r.idleFor/time.Second),
				r.ignored, cooldown); err != nil {
				return fmt.Errorf("upsert rider %s: %w", r.email, err)
			}
		}
		return nil
	})
}

// seedRiderPresence writes the GEO entries and freshness scores for the
// online riders. GEOADD and ZADD upsert by member, so reruns never duplicate.
func seedRiderPresence(ctx context.Context, client *goredis.Client) error {
	pipe := client.Pipeline()
	now := time.Now().Unix()
	for _, r := range riders {
		if !r.online {
			continue
		}
		pipe.GeoAdd(ctx, ridersGeoKey, &goredis.GeoLocation{
			Name: r.id.String(), Longitude: r.lng, Latitude: r.lat,
		})
		pipe.ZAdd(ctx, ridersSeenKey, goredis.Z{
			Score:  float64(now - int64(r.seenAgo/time.Second)),
			Member: r.id.String(),
		})
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("seed rider presence: %w", err)
	}
	return nil
}

func seedScenarios(ctx context.Context, pool *pgxpool.Pool, service *orders.Service) (int, error) {
	created := 0
	for _, sc := range scenarios {
		order, fresh, err := service.Create(ctx, sc.key, orders.CreateInput{
			CustomerID: sc.customer, RestaurantID: sc.restaurant, Items: sc.items})
		if err != nil {
			return 0, fmt.Errorf("create %s: %w (run `make reset-seed-dev` to restore the seed scenarios)", sc.key, err)
		}
		if fresh {
			created++
		}
		if err := advance(ctx, pool, service, sc, order); err != nil {
			return 0, err
		}
	}
	return created, nil
}

// advance walks one scenario toward its target state, skipping the steps a
// previous run already applied, so reruns converge instead of erroring.
func advance(ctx context.Context, pool *pgxpool.Pool, service *orders.Service, sc scenarioSeed, order orders.Order) error {
	if sc.paid && order.PaymentStatus != orders.PaymentSucceeded {
		if _, err := pool.Exec(ctx,
			`UPDATE orders SET payment_status = 'SUCCEEDED' WHERE id = $1 AND payment_status = 'PENDING'`,
			order.ID); err != nil {
			return fmt.Errorf("pay %s: %w", sc.key, err)
		}
	}
	if sc.accepted && order.Status == orders.StatusPlaced {
		if _, err := service.Transition(ctx, orders.TransitionInput{
			OrderID: order.ID, ActorID: sc.restaurant, Role: auth.RoleRestaurant, To: orders.StatusAccepted,
		}); err != nil {
			return fmt.Errorf("accept %s: %w", sc.key, err)
		}
		order.Status = orders.StatusAccepted
	}
	if sc.ready && order.Status == orders.StatusAccepted {
		if _, err := service.Transition(ctx, orders.TransitionInput{
			OrderID: order.ID, ActorID: sc.restaurant, Role: auth.RoleRestaurant, To: orders.StatusReady,
		}); err != nil {
			return fmt.Errorf("ready %s: %w", sc.key, err)
		}
		order.Status = orders.StatusReady
	}
	if sc.assignRider != uuid.Nil && order.Status == orders.StatusReady {
		if _, err := pool.Exec(ctx,
			`UPDATE orders SET assigned_rider_id = $1
			  WHERE id = $2 AND status = 'READY' AND assigned_rider_id IS NULL`,
			sc.assignRider, order.ID); err != nil {
			return fmt.Errorf("assign %s: %w", sc.key, err)
		}
	}
	if sc.assignRider != uuid.Nil {
		// an assigned order carries its ACCEPTED offer row, the shape
		// dispatch and ops code will expect; the WHERE keeps reruns and
		// backfills idempotent
		if _, err := pool.Exec(ctx, `
			INSERT INTO offers (order_id, rider_id, status, expires_at, responded_at)
			SELECT $1, $2, 'ACCEPTED', now() + interval '1 hour', now()
			 WHERE EXISTS (SELECT 1 FROM orders WHERE id = $1 AND assigned_rider_id = $2)
			   AND NOT EXISTS (SELECT 1 FROM offers WHERE order_id = $1 AND status = 'ACCEPTED')`,
			order.ID, sc.assignRider); err != nil {
			return fmt.Errorf("offer %s: %w", sc.key, err)
		}
	}
	if sc.pickedUp && order.Status == orders.StatusReady {
		if _, err := service.Transition(ctx, orders.TransitionInput{
			OrderID: order.ID, ActorID: sc.assignRider, Role: auth.RoleRider, To: orders.StatusPickedUp,
		}); err != nil {
			return fmt.Errorf("pick up %s: %w", sc.key, err)
		}
		order.Status = orders.StatusPickedUp
	}
	if sc.delivered && order.Status == orders.StatusPickedUp {
		if _, err := service.Transition(ctx, orders.TransitionInput{
			OrderID: order.ID, ActorID: sc.assignRider, Role: auth.RoleRider, To: orders.StatusDelivered,
		}); err != nil {
			return fmt.Errorf("deliver %s: %w", sc.key, err)
		}
	}
	return nil
}

// reconcileRiderSlots resets active_orders to the number of live assignments
// for the seeded riders only — the invariant dispatch will maintain — so reruns
// (or manual play in between) end consistent without touching foreign riders.
func reconcileRiderSlots(ctx context.Context, pool *pgxpool.Pool) error {
	ids := make([]uuid.UUID, 0, len(riders))
	for _, r := range riders {
		ids = append(ids, r.id)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE riders SET active_orders = (
			SELECT count(*) FROM orders o
			WHERE o.assigned_rider_id = riders.id AND o.status IN ('READY', 'PICKED_UP'))
		WHERE id = ANY($1::uuid[])`, ids); err != nil {
		return fmt.Errorf("reconcile rider slots: %w", err)
	}
	return nil
}
