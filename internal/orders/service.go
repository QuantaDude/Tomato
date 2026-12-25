package orders

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/geo"
	"github.com/quantadude/tomato/internal/platform/postgres"
)

var (
	ErrNotFound         = errors.New("order not found")
	ErrForbidden        = errors.New("actor is not allowed on this order")
	ErrKeyReused        = errors.New("idempotency key was used with a different body")
	ErrPaymentNeeded    = errors.New("payment required before acceptance")
	ErrNoCustomer       = errors.New("customer profile is missing")
	ErrNoLocation       = errors.New("customer has no registered location")
	ErrRestaurantGone   = errors.New("restaurant does not exist")
	ErrConcurrentChange = errors.New("order changed under the transition")
)

// DefaultPrepTime is the kitchen's prep time; promised_at also counts
// travel and a buffer on top of it (section 8, decision 17).
const DefaultPrepTime = 15 * time.Minute

// PromiseBuffer pads promised_at past prep and travel, so a rider who
// arrives exactly as computed is on time, not already late.
const PromiseBuffer = 5 * time.Minute

type Service struct {
	db *pgxpool.Pool
}

func NewService(db *pgxpool.Pool) *Service {
	return &Service{db: db}
}

// CreateInput is the validated request; drop nil means the customer's
// stored location.
type CreateInput struct {
	CustomerID   uuid.UUID
	RestaurantID uuid.UUID
	Items        []Item
	Drop         *Drop
}

// Create is the idempotent order creation from ARCHITECTURE section 5:
// ON CONFLICT DO NOTHING, then compare request_hash. created is false on a
// replay of the same body; ErrKeyReused means the same key with a new body.
func (s *Service) Create(ctx context.Context, key string, in CreateInput) (order Order, created bool, err error) {
	if s.db == nil {
		return Order{}, false, ErrNoCustomer
	}
	total, err := totalCents(in.Items)
	if err != nil {
		return Order{}, false, err
	}
	// hash covers the body as sent (drop omitted stays omitted), not the
	// defaults the server filled in; DECISIONS entry 16
	canonical, err := canonicalJSON(in.RestaurantID, in.Items, in.Drop)
	if err != nil {
		return Order{}, false, fmt.Errorf("canonicalize request: %w", err)
	}
	sum := sha256.Sum256(canonical)
	digest := hex.EncodeToString(sum[:])

	err = postgres.WithTx(ctx, s.db, func(ctx context.Context, tx pgx.Tx) error {
		// the schema allows a customer without a location; scan nullable
		// columns and only fall back to them when both exist
		var lat, lng *float64
		if err := tx.QueryRow(ctx,
			`SELECT lat, lng FROM customers WHERE id = $1`, in.CustomerID).
			Scan(&lat, &lng); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNoCustomer
			}
			return fmt.Errorf("load customer: %w", err)
		}
		drop := in.Drop
		if drop == nil {
			if lat == nil || lng == nil {
				return ErrNoLocation
			}
			drop = &Drop{Lat: *lat, Lng: *lng}
		}

		// promised_at counts prep, road travel from the restaurant and a
		// buffer: prep alone marked nearly every order late
		var restLat, restLng float64
		if err := tx.QueryRow(ctx,
			`SELECT lat, lng FROM restaurants WHERE id = $1`, in.RestaurantID).
			Scan(&restLat, &restLng); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrRestaurantGone
			}
			return fmt.Errorf("load restaurant: %w", err)
		}
		travel := geo.TravelTime(geo.DistanceM(restLat, restLng, drop.Lat, drop.Lng))
		promise := DefaultPrepTime + travel + PromiseBuffer

		var id uuid.UUID
		err := tx.QueryRow(ctx, `
                        INSERT INTO orders (customer_id, restaurant_id, idempotency_key,
                                            request_hash, items, total,
                                            delivery_lat, delivery_lng, promised_at)
                        VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now() + $9::interval)
                        ON CONFLICT (customer_id, idempotency_key) DO NOTHING
                        RETURNING id`,
			in.CustomerID, in.RestaurantID, key, digest,
			in.Items, formatCents(total), drop.Lat, drop.Lng,
			fmt.Sprintf("%d seconds", int64(promise/time.Second))).Scan(&id)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			// a concurrent or earlier request used this key: compare hashes
			stored, hashErr := storedHash(ctx, tx, in.CustomerID, key)
			if hashErr != nil {
				return hashErr
			}
			if stored != digest {
				return ErrKeyReused
			}
			order, err = orderByKey(ctx, tx, in.CustomerID, key)
			return err
		case err != nil:
			if isFKViolation(err) {
				return ErrRestaurantGone
			}
			return fmt.Errorf("insert order: %w", err)
		}

		created = true
		var loadErr error
		order, loadErr = orderByKey(ctx, tx, in.CustomerID, key)
		if loadErr != nil {
			return loadErr
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO order_events (order_id, event_type, actor_id, payload)
                         VALUES ($1, 'created', $2, $3::jsonb)`,
			id, in.CustomerID, fmt.Sprintf(`{"idempotency_key":%q}`, key))
		return err
	})
	if err != nil {
		return Order{}, false, err
	}
	return order, created, nil
}

// storedHash reads request_hash on the creation transaction.
func storedHash(ctx context.Context, tx pgx.Tx, customer uuid.UUID, key string) (string, error) {
	var stored string
	err := tx.QueryRow(ctx,
		`SELECT request_hash FROM orders WHERE customer_id = $1 AND idempotency_key = $2`,
		customer, key).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		// the conflicting insert aborted after all; the caller retries
		return "", ErrNotFound
	}
	return stored, err
}

// Get loads one order by id.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (Order, error) {
	if s.db == nil {
		return Order{}, ErrNotFound
	}
	order, err := scanOrder(s.db.QueryRow(ctx, orderQuery+` WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, ErrNotFound
	}
	return order, err
}

// Newest returns the customer's newest order — the support target when
// the request names none (section 10): the newest active one, else the
// newest of any status. found is false when the customer has no order.
func (s *Service) Newest(ctx context.Context, customer uuid.UUID, activeOnly bool) (Order, bool, error) {
	if s.db == nil {
		return Order{}, false, ErrNotFound
	}
	query := orderQuery + ` WHERE customer_id = $1`
	if activeOnly {
		// active = undelivered and uncalled; a finished order is not
		// the order the customer is asking about
		query += ` AND status NOT IN ('DELIVERED','CANCELLED')`
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT 1`
	order, err := scanOrder(s.db.QueryRow(ctx, query, customer))
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, false, nil
	}
	if err != nil {
		return Order{}, false, err
	}
	return order, true, nil
}

const orderQuery = `
        SELECT id, customer_id, restaurant_id, assigned_rider_id, status,
               payment_status, items, total, delivery_lat, delivery_lng,
               promised_at, ready_at, created_at, updated_at
          FROM orders`

func orderByKey(ctx context.Context, tx pgx.Tx, customer uuid.UUID, key string) (Order, error) {
	return scanOrder(tx.QueryRow(ctx, orderQuery+`
                WHERE customer_id = $1 AND idempotency_key = $2`, customer, key))
}

func scanOrder(row pgx.Row) (Order, error) {
	var order Order
	var items []byte
	err := row.Scan(&order.ID, &order.CustomerID, &order.RestaurantID,
		&order.AssignedRiderID, &order.Status, &order.PaymentStatus,
		&items, &order.Total, &order.DeliveryLat, &order.DeliveryLng,
		&order.PromisedAt, &order.ReadyAt, &order.CreatedAt, &order.UpdatedAt)
	if err != nil {
		return Order{}, err
	}
	if len(items) > 0 {
		if err := json.Unmarshal(items, &order.Items); err != nil {
			return Order{}, fmt.Errorf("decode items: %w", err)
		}
	}
	order.Total = normalizeMoney(order.Total)
	return order, nil
}

// normalizeMoney restores the two-decimal rendering of a scanned total: pgx
// turns the NUMERIC zero into "0" instead of "0.00".
func normalizeMoney(raw MoneyJSON) MoneyJSON {
	s := string(raw)
	whole, frac, hasFrac := strings.Cut(s, ".")
	if whole == "" {
		whole = "0"
	}
	switch {
	case !hasFrac || frac == "":
		return MoneyJSON(whole + ".00")
	case len(frac) == 1:
		return MoneyJSON(whole + "." + frac + "0")
	default:
		return raw
	}
}

// TransitionInput identifies the caller and the target status.
type TransitionInput struct {
	OrderID uuid.UUID
	ActorID uuid.UUID
	Role    auth.Role
	To      Status
}

// Transition applies the Go table under SELECT ... FOR UPDATE (lock order:
// order first), after checking roles, ownership and the paid gate. Every
// transition writes order_events and releases a finished rider's slot.
func (s *Service) Transition(ctx context.Context, in TransitionInput) (order Order, err error) {
	if s.db == nil {
		return Order{}, ErrNotFound
	}
	var items []byte
	err = postgres.WithTx(ctx, s.db, func(ctx context.Context, tx pgx.Tx) error {
		row := tx.QueryRow(ctx, orderQuery+` WHERE id = $1 FOR UPDATE`, in.OrderID)
		if err := row.Scan(&order.ID, &order.CustomerID, &order.RestaurantID,
			&order.AssignedRiderID, &order.Status, &order.PaymentStatus,
			&items, &order.Total, &order.DeliveryLat, &order.DeliveryLng,
			&order.PromisedAt, &order.ReadyAt, &order.CreatedAt, &order.UpdatedAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("lock order: %w", err)
		}

		// ownership before edge legality: a foreign actor gets the bare 403
		// and never a 409 whose message reveals the order's current status
		if !ownsOrder(&order, in.Role, in.ActorID) {
			return ErrForbidden
		}
		roles, err := AllowedRoles(order.Status, in.To)
		var illegal *ErrIllegalTransition
		if errors.As(err, &illegal) {
			return illegal
		}
		if !roleIn(roles, in.Role) {
			return ErrForbidden
		}
		if order.Status == StatusPlaced && in.To == StatusAccepted &&
			order.PaymentStatus != PaymentSucceeded && order.PaymentStatus != PaymentRefunded {
			return ErrPaymentNeeded
		}

		from := order.Status
		if err := updateStatus(ctx, tx, &order, from, in.To); err != nil {
			return err
		}
		if err := recordEvent(ctx, tx, order.ID, in.ActorID, from, in.To); err != nil {
			return err
		}
		return releaseSlot(ctx, tx, &order, in.To)
	})
	if err != nil {
		return Order{}, err
	}
	if len(items) > 0 {
		if err := json.Unmarshal(items, &order.Items); err != nil {
			return Order{}, fmt.Errorf("decode items: %w", err)
		}
	}
	order.Total = normalizeMoney(order.Total)
	return order, nil
}

// updateStatus pins the from-status so even a lost FOR UPDATE cannot apply
// an illegal edge, and refreshes the returned row from RETURNING. A paid
// order being cancelled flips to REFUND_REQUIRED in the same statement.
func updateStatus(ctx context.Context, tx pgx.Tx, order *Order, from, to Status) error {
	err := tx.QueryRow(ctx, `
                UPDATE orders SET status = $1, updated_at = now(),
                                  ready_at = CASE WHEN $1 = 'READY' THEN now() ELSE ready_at END,
                                  payment_status = CASE
                                      WHEN $1 = 'CANCELLED' AND payment_status = 'SUCCEEDED'
                                      THEN 'REFUND_REQUIRED' ELSE payment_status END
                 WHERE id = $2 AND status = $3
                 RETURNING updated_at, ready_at, payment_status`,
		string(to), order.ID, string(from)).
		Scan(&order.UpdatedAt, &order.ReadyAt, &order.PaymentStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConcurrentChange
	}
	if err != nil {
		return fmt.Errorf("update order status: %w", err)
	}
	order.Status = to
	return nil
}

func recordEvent(ctx context.Context, tx pgx.Tx, orderID, actor uuid.UUID, from, to Status) error {
	_, err := tx.Exec(ctx, `
                INSERT INTO order_events (order_id, event_type, actor_id, payload)
                VALUES ($1, 'status_changed', $2, $3::jsonb)`,
		orderID, actor, fmt.Sprintf(`{"from":%q,"to":%q}`, from, to))
	return err
}

// releaseSlot frees the rider of a finished order and cancels any
// pending offer, inside the transition transaction: capacity is never
// leaked and an ignore penalty is never applied for a cancellation.
func releaseSlot(ctx context.Context, tx pgx.Tx, order *Order, to Status) error {
	if to != StatusDelivered && to != StatusCancelled {
		return nil
	}
	if order.AssignedRiderID != nil {
		// idle_since moves only when the last live slot is freed; the
		// right-hand side sees the old row, so the check is exact
		if _, err := tx.Exec(ctx, `
                        UPDATE riders SET active_orders = active_orders - 1,
                               idle_since = CASE WHEN active_orders - 1 + reserved_orders = 0
                                                 THEN now() ELSE idle_since END
                         WHERE id = $1 AND active_orders > 0`, *order.AssignedRiderID); err != nil {
			return err
		}
	}
	if to != StatusCancelled {
		return nil
	}
	// the pending offer dies with the order, releasing its reservation;
	// the later expiry job finds no pending row and adds no penalty
	_, err := tx.Exec(ctx, `
                WITH cancelled AS (
                  UPDATE offers SET status = 'CANCELLED', responded_at = now()
                   WHERE order_id = $1 AND status = 'PENDING'
                   RETURNING rider_id)
                UPDATE riders SET reserved_orders = reserved_orders - 1
                 WHERE id IN (SELECT rider_id FROM cancelled) AND reserved_orders > 0`,
		order.ID)
	if err != nil {
		return err
	}
	// an accept that won the race keeps its responded_at: only the live
	// status dies with the order, so ACCEPTED always implies an active
	// slot and a repeat accept answers 410 (DECISIONS 39)
	_, err = tx.Exec(ctx, `
                UPDATE offers SET status = 'CANCELLED'
                 WHERE order_id = $1 AND status = 'ACCEPTED'`, order.ID)
	return err
}

func ownsOrder(order *Order, role auth.Role, actor uuid.UUID) bool {
	switch role {
	case auth.RoleAdmin:
		return true
	case auth.RoleCustomer:
		return order.CustomerID == actor
	case auth.RoleRestaurant:
		return order.RestaurantID == actor
	case auth.RoleRider:
		return order.AssignedRiderID != nil && *order.AssignedRiderID == actor
	}
	return false
}

func roleIn(roles []auth.Role, role auth.Role) bool {
	for _, allowed := range roles {
		if allowed == role {
			return true
		}
	}
	return false
}

func isFKViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}
