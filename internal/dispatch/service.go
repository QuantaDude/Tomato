// Package dispatch owns the offering workflow of ARCHITECTURE section 7:
// nearest eligible rider, capacity reservation, offer expiry with the
// ignore cooldown, and the reconciler safety net.
package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/geo"
	"github.com/quantadude/tomato/internal/platform/postgres"
	"github.com/quantadude/tomato/internal/riders"
	"github.com/quantadude/tomato/internal/surge"
)

var (
	// ErrOfferGone is 404: the offer does not exist for this rider.
	ErrOfferGone = errors.New("no such offer for this rider")
	// ErrOfferExpired is 410: the 30-second window is over.
	ErrOfferExpired = errors.New("the offer has expired")
	// ErrOrderUnavailable is 409: the order no longer takes a rider.
	ErrOrderUnavailable = errors.New("the order cannot take a rider")
)

// Settings carries the dispatch knobs from config (section 14).
type Settings struct {
	Rings        []float64
	OfferTTL     time.Duration
	CooldownBase time.Duration
	CooldownMax  time.Duration
	MaxWait      time.Duration
	Surge        surge.Settings
	Batching     Batching
}

// DefaultSettings matches the documented defaults, so tests and a
// minimal deployment describe the same behaviour.
func DefaultSettings() Settings {
	return Settings{
		Rings:        []float64{5},
		OfferTTL:     30 * time.Second,
		CooldownBase: 30 * time.Second,
		CooldownMax:  10 * time.Minute,
		MaxWait:      time.Hour,
		Surge:        surge.DefaultSettings(),
		Batching:     DefaultBatching(),
	}
}

// Enqueuer schedules dispatch-path tasks; queue.Enqueuer implements it
// and tests fake it. Jobs always run in the worker, never in-process.
type Enqueuer interface {
	EnqueueDispatch(ctx context.Context, orderID string) error
	EnqueueOfferExpiry(ctx context.Context, offerID string, in time.Duration) error
}

type Service struct {
	db       *pgxpool.Pool
	redis    *goredis.Client
	settings Settings
	enqueue  Enqueuer
	log      *slog.Logger

	// surgeMu guards surgeCache: the last measured state per
	// restaurant, cached for the cacheTTL and logged on transitions
	surgeMu    sync.Mutex
	surgeCache map[uuid.UUID]surgeEntry
}

// surgeCacheTTL keeps one measurement per restaurant per reconciler
// tick: the cadence the queue already asks at, so surge adds no more
// than one extra pair of counts per restaurant per tick.
const surgeCacheTTL = 2 * time.Second

type surgeEntry struct {
	state surge.State
	lat   float64
	lng   float64
	at    time.Time
}

func NewService(db *pgxpool.Pool, redisClient *goredis.Client, settings Settings, enqueue Enqueuer, logger *slog.Logger) *Service {
	if len(settings.Rings) == 0 || settings.MaxWait <= 0 {
		// partial settings keep the documented defaults: a zero
		// MaxWait would exclude every waiting order
		defaults := DefaultSettings()
		if len(settings.Rings) == 0 {
			settings.Rings = defaults.Rings
		}
		if settings.MaxWait <= 0 {
			settings.MaxWait = defaults.MaxWait
		}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{db: db, redis: redisClient, settings: settings,
		enqueue: enqueue, log: logger, surgeCache: map[uuid.UUID]surgeEntry{}}
}

// eligibilitySQL is section 7 step 2: availability, spare capacity, no
// active cooldown, and not offered this order in the last 2 minutes.
const eligibilitySQL = `
        SELECT id FROM riders
         WHERE id = ANY($1) AND is_available
           AND active_orders + reserved_orders < capacity
           AND (cooldown_until IS NULL OR cooldown_until <= now())
           AND id NOT IN (SELECT rider_id FROM offers
                           WHERE order_id = $2 AND created_at > now() - interval '2 minutes')`

// reserveSQL reserves one capacity slot, repeating the eligibility
// conditions so a rider who filled up since the candidate scan is
// skipped instead of overbooked.
const reserveSQL = `
        UPDATE riders SET reserved_orders = reserved_orders + 1
         WHERE id = $1 AND is_available
           AND active_orders + reserved_orders < capacity
           AND (cooldown_until IS NULL OR cooldown_until <= now())`

// DispatchReady offers one READY order to the nearest eligible rider.
// No rider free is not an error: the reconciler retries until one is.
func (s *Service) DispatchReady(ctx context.Context, orderID string) error {
	id, err := uuid.Parse(orderID)
	if err != nil {
		// a malformed id can never succeed, so retrying it 25 times
		// would only hide the problem; log and drop the task
		s.log.Error("dispatch task carries a malformed order id", "order_id", orderID)
		return nil
	}

	var restID uuid.UUID
	var restLat, restLng, dropLat, dropLng float64
	err = s.db.QueryRow(ctx, `
                SELECT r.id, r.lat, r.lng, o.delivery_lat, o.delivery_lng
                  FROM orders o
                  JOIN restaurants r ON r.id = o.restaurant_id
                 WHERE o.id = $1`, id).Scan(&restID, &restLat, &restLng, &dropLat, &dropLng)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load order for dispatch: %w", err)
	}

	// the surge ring only widens the scan when demand exceeds supply;
	// a failed measurement must never fail the mandatory dispatch
	rings := s.settings.Rings
	if s.settings.Surge.Enabled {
		state, err := s.surgeState(ctx, restID, restLat, restLng)
		if err != nil {
			s.log.Warn("surge measurement failed; dispatching on the normal rings",
				"restaurant_id", restID, "error", err)
		} else if state.Surge && state.RadiusKm > rings[len(rings)-1] {
			rings = append(append([]float64{}, rings...), state.RadiusKm)
		}
	}

	candidates, err := s.candidates(ctx, restLat, restLng, dropLat, dropLng, id, rings)
	if err != nil {
		return err
	}
	if len(candidates) == 0 {
		return nil
	}
	batch, normal := s.orderCandidates(ctx, candidates, restLat, restLng, dropLat, dropLng)
	return s.offerTo(ctx, id, batch, normal, dropLat, dropLng)
}

// candidates runs the section 7 ring scan over the given rings — the
// configured ones plus a widened surge ring when surge is on — stopping
// at the first ring that yields a rider the hard drop rule lets through.
func (s *Service) candidates(ctx context.Context, lat, lng, dropLat, dropLng float64,
	orderID uuid.UUID, rings []float64) ([]uuid.UUID, error) {
	for _, ringKm := range rings {
		found, err := riders.Nearest(ctx, s.redis, lat, lng, ringKm, 200)
		if err != nil {
			return nil, fmt.Errorf("scan riders near the restaurant: %w", err)
		}
		if len(found) == 0 {
			continue
		}
		ids := make([]uuid.UUID, 0, len(found))
		for _, at := range found {
			if id, err := uuid.Parse(at.ID); err == nil {
				ids = append(ids, id)
			}
		}
		rows, err := s.db.Query(ctx, eligibilitySQL, ids, orderID)
		if err != nil {
			return nil, fmt.Errorf("filter eligible riders: %w", err)
		}
		eligible, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return nil, fmt.Errorf("collect eligible riders: %w", err)
		}
		if len(eligible) == 0 {
			continue
		}
		eligibleSet := make(map[uuid.UUID]bool, len(eligible))
		for _, id := range eligible {
			eligibleSet[id] = true
		}
		ordered := make([]uuid.UUID, 0, len(eligible))
		for _, id := range ids {
			if eligibleSet[id] {
				ordered = append(ordered, id)
			}
		}
		// the hard rule gates the scan too: a ring whose riders all
		// fail it counts as empty and the wider rings are still
		// reached; the offer transaction re-checks under the locks
		if s.settings.Batching.Enabled {
			gated, err := s.gateScanDrops(ctx, ordered, dropLat, dropLng)
			if err != nil {
				s.log.Warn("held-drop scan failed; offering the ring ungated", "error", err)
			} else if len(gated) == 0 {
				continue
			} else {
				ordered = gated
			}
		}
		return ordered, nil
	}
	return nil, nil
}

// measureSurge is the seam the failure tests swap: the mandatory
// dispatch must keep offering when the bonus measurement errors.
var measureSurge = surge.Measure

// surgeState measures the restaurant's ring, cached for one cache
// window, and logs the start and stop of every surge (DECISIONS 81).
func (s *Service) surgeState(ctx context.Context, restaurantID uuid.UUID, lat, lng float64) (surge.State, error) {
	s.surgeMu.Lock()
	if entry, ok := s.surgeCache[restaurantID]; ok && time.Since(entry.at) < surgeCacheTTL {
		s.surgeMu.Unlock()
		return entry.state, nil
	}
	s.surgeMu.Unlock()

	normal := s.settings.Rings[len(s.settings.Rings)-1]
	state, err := measureSurge(ctx, s.db, s.redis, surge.MeasureInput{
		Lat: lat, Lng: lng, NormalRadiusKm: normal, MaxWait: s.settings.MaxWait,
		BatchDropM: s.batchDropM(),
	}, s.settings.Surge)
	if err != nil {
		return surge.State{}, err
	}

	s.surgeMu.Lock()
	prev, had := s.surgeCache[restaurantID]
	s.surgeCache[restaurantID] = surgeEntry{state: state, lat: lat, lng: lng, at: time.Now()}
	s.surgeMu.Unlock()
	// a stop only exists after a start: the first measurement of a
	// quiet restaurant logs nothing at all (DECISIONS 88)
	if state.Surge && (!had || !prev.state.Surge) {
		s.log.Info("surge started", "restaurant_id", restaurantID,
			"waiting", state.Waiting, "free_slots", state.FreeSlots,
			"radius_km", state.RadiusKm)
	} else if had && prev.state.Surge && !state.Surge {
		s.log.Info("surge stopped", "restaurant_id", restaurantID,
			"waiting", state.Waiting, "free_slots", state.FreeSlots,
			"radius_km", state.RadiusKm)
	}
	return state, nil
}

// SurgeAt measures the surge state around any point, freshly: the
// admin endpoint reads it, so a stale cache entry must never answer.
func (s *Service) SurgeAt(ctx context.Context, lat, lng float64) (surge.State, error) {
	normal := s.settings.Rings[len(s.settings.Rings)-1]
	return measureSurge(ctx, s.db, s.redis, surge.MeasureInput{
		Lat: lat, Lng: lng, NormalRadiusKm: normal, MaxWait: s.settings.MaxWait,
		BatchDropM: s.batchDropM(),
	}, s.settings.Surge)
}

// offerTo reserves a slot on the first qualifying candidate and
// inserts the pending offer under the order row lock, so two
// dispatchers never offer one order to two riders.
func (s *Service) offerTo(ctx context.Context, orderID uuid.UUID,
	batch []batchCandidate, candidates []uuid.UUID, dropLat, dropLng float64) error {
	var offerID uuid.UUID
	err := postgres.WithTx(ctx, s.db, func(ctx context.Context, tx pgx.Tx) error {
		var status string
		var assigned *uuid.UUID
		err := tx.QueryRow(ctx, `
                        SELECT status, assigned_rider_id FROM orders WHERE id = $1 FOR UPDATE`,
			orderID).Scan(&status, &assigned)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock order for offering: %w", err)
		}
		if status != "READY" || assigned != nil {
			return nil
		}
		var pending bool
		if err := tx.QueryRow(ctx, `
                        SELECT EXISTS (SELECT 1 FROM offers
                                        WHERE order_id = $1 AND status = 'PENDING')`,
			orderID).Scan(&pending); err != nil {
			return fmt.Errorf("check pending offer: %w", err)
		}
		if pending {
			return nil
		}

		// the hard rule runs with batching on only: rider rows
		// lock in one ascending-id statement, then the held
		// drops are read unlocked — never a second order lock
		batchingOn := s.settings.Batching.Enabled
		gate := func(uuid.UUID) bool { return true }
		if batchingOn {
			held, err := s.gateByHeldDrops(ctx, tx, candidates, dropLat, dropLng)
			if err != nil {
				return err
			}
			gate = held
		}

		insertOffer := func(riderID uuid.UUID) (bool, error) {
			tag, err := tx.Exec(ctx, reserveSQL, riderID)
			if err != nil {
				return false, fmt.Errorf("reserve rider slot: %w", err)
			}
			if tag.RowsAffected() != 1 {
				return false, nil
			}
			err = tx.QueryRow(ctx, `
                                INSERT INTO offers (order_id, rider_id, status, expires_at)
                                VALUES ($1, $2, 'PENDING', now() + $3::interval)
                                RETURNING id`,
				orderID, riderID, sqlSeconds(s.settings.OfferTTL)).Scan(&offerID)
			if err != nil {
				return false, fmt.Errorf("insert offer: %w", err)
			}
			return true, nil
		}
		for _, candidate := range batch {
			if !gate(candidate.rider) {
				continue
			}
			// re-check inside the transaction: the first order may
			// have been picked up since the candidates were built
			if !stillHeldReady(ctx, tx, candidate.held, candidate.rider) {
				continue
			}
			if offered, err := insertOffer(candidate.rider); err != nil {
				return err
			} else if offered {
				return nil
			}
		}
		for _, riderID := range candidates {
			if !gate(riderID) {
				continue
			}
			if offered, err := insertOffer(riderID); err != nil {
				return err
			} else if offered {
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if offerID == uuid.Nil {
		return nil
	}
	if s.enqueue == nil {
		// no enqueuer wired (unit tests): the reconciler's expiry sweep
		// is the documented backstop for a missing expiry job anyway
		s.log.Warn("no enqueuer wired; offer expiry left to the reconciler",
			"offer_id", offerID)
		return nil
	}
	// the expiry job only makes sense after the offer row committed; if
	// the enqueue fails the reconciler's expiry sweep is the backstop
	if err := s.enqueue.EnqueueOfferExpiry(ctx, offerID.String(), s.settings.OfferTTL); err != nil {
		s.log.Error("enqueue offer expiry", "offer_id", offerID, "error", err)
	}
	return nil
}

// Accept assigns the order to the accepting rider. The whole check and
// move runs in one transaction under the order lock (order, offer,
// rider), so a 100-way race yields one assignment; repeats succeed.
func (s *Service) Accept(ctx context.Context, offerID, riderID uuid.UUID) (uuid.UUID, error) {
	var orderID uuid.UUID
	err := s.db.QueryRow(ctx,
		`SELECT order_id FROM offers WHERE id = $1 AND rider_id = $2`,
		offerID, riderID).Scan(&orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ErrOfferGone
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("load offer: %w", err)
	}

	err = postgres.WithTx(ctx, s.db, func(ctx context.Context, tx pgx.Tx) error {
		var status string
		var assigned *uuid.UUID
		err := tx.QueryRow(ctx, `
                        SELECT status, assigned_rider_id FROM orders WHERE id = $1 FOR UPDATE`,
			orderID).Scan(&status, &assigned)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrOrderUnavailable
		}
		if err != nil {
			return fmt.Errorf("lock order for accept: %w", err)
		}

		var offerStatus string
		err = tx.QueryRow(ctx,
			`SELECT status FROM offers WHERE id = $1 AND rider_id = $2`,
			offerID, riderID).Scan(&offerStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrOfferGone
		}
		if err != nil {
			return fmt.Errorf("load offer status: %w", err)
		}
		if offerStatus == "ACCEPTED" {
			if assigned != nil && *assigned == riderID {
				// the caller already accepted; repeating is a success
				return nil
			}
			return ErrOrderUnavailable
		}

		tag, err := tx.Exec(ctx, `
                        UPDATE offers SET status = 'ACCEPTED', responded_at = now()
                         WHERE id = $1 AND rider_id = $2
                           AND status = 'PENDING' AND expires_at > now()`,
			offerID, riderID)
		if err != nil {
			return fmt.Errorf("accept offer: %w", err)
		}
		if tag.RowsAffected() != 1 {
			// expired, cancelled or already taken by someone else
			return ErrOfferExpired
		}
		tag, err = tx.Exec(ctx, `
                        UPDATE orders SET assigned_rider_id = $1, updated_at = now()
                         WHERE id = $2 AND assigned_rider_id IS NULL AND status = 'READY'`,
			riderID, orderID)
		if err != nil {
			return fmt.Errorf("assign order: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return ErrOrderUnavailable
		}
		_, err = tx.Exec(ctx, `
                        UPDATE riders SET reserved_orders = reserved_orders - 1,
                                          active_orders = active_orders + 1,
                                          ignored_streak = 0, cooldown_until = NULL
                         WHERE id = $1`, riderID)
		if err != nil {
			return fmt.Errorf("move rider counters: %w", err)
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	return orderID, nil
}

// Expire closes one offer past its TTL. Only a row change applies the
// penalty and re-enqueues dispatch, so a duplicate expiry job adds no
// cooldown and never double-frees a slot.
func (s *Service) Expire(ctx context.Context, offerID uuid.UUID) (bool, error) {
	var orderID uuid.UUID
	err := s.db.QueryRow(ctx,
		`SELECT order_id FROM offers WHERE id = $1`, offerID).Scan(&orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("load offer for expiry: %w", err)
	}

	changed := false
	err = postgres.WithTx(ctx, s.db, func(ctx context.Context, tx pgx.Tx) error {
		// lock order, then offer, then rider (section 7)
		var status string
		err := tx.QueryRow(ctx,
			`SELECT status FROM orders WHERE id = $1 FOR UPDATE`, orderID).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock order for expiry: %w", err)
		}

		var riderID uuid.UUID
		err = tx.QueryRow(ctx, `
                        UPDATE offers SET status = 'EXPIRED', responded_at = now()
                         WHERE id = $1 AND status = 'PENDING' AND expires_at <= now()
                         RETURNING rider_id`, offerID).Scan(&riderID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("expire offer: %w", err)
		}
		_, err = tx.Exec(ctx, `
                        UPDATE riders SET reserved_orders = reserved_orders - 1,
                               ignored_streak = ignored_streak + 1,
                               cooldown_until = now() + LEAST($1::interval * (ignored_streak + 1),
                                                            $2::interval)
                         WHERE id = $3`,
			sqlSeconds(s.settings.CooldownBase), sqlSeconds(s.settings.CooldownMax), riderID)
		if err != nil {
			return fmt.Errorf("apply ignore penalty: %w", err)
		}
		changed = true
		return nil
	})
	if err != nil || !changed {
		return changed, err
	}
	if s.enqueue == nil {
		return true, nil
	}
	// the order still needs a rider: dispatch moves to the next one
	if err := s.enqueue.EnqueueDispatch(ctx, orderID.String()); err != nil {
		s.log.Error("re-enqueue dispatch after expiry", "order_id", orderID, "error", err)
	}
	return true, nil
}

// Offer is one pending offer as the rider sees it (decision 36).
type Offer struct {
	OfferID   string    `json:"offer_id"`
	OrderID   string    `json:"order_id"`
	ExpiresAt time.Time `json:"expires_at"`
	Pickup    Point     `json:"pickup"`
	Drop      Point     `json:"drop"`
	DistanceM float64   `json:"distance_m"`
}

// Point is a {lat,lng} pair in the offers response.
type Point struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

// ListOffers returns the caller's live offers only: pending and still
// inside the 30-second window, earliest deadline first.
func (s *Service) ListOffers(ctx context.Context, riderID uuid.UUID) ([]Offer, error) {
	rows, err := s.db.Query(ctx, `
                SELECT o.id, o.order_id, o.expires_at,
                       r.lat, r.lng, ord.delivery_lat, ord.delivery_lng
                  FROM offers o
                  JOIN orders ord ON ord.id = o.order_id
                  JOIN restaurants r ON r.id = ord.restaurant_id
                 WHERE o.rider_id = $1 AND o.status = 'PENDING' AND o.expires_at > now()
                 ORDER BY o.expires_at ASC`, riderID)
	if err != nil {
		return nil, fmt.Errorf("list rider offers: %w", err)
	}
	type offerRow struct {
		OfferID, OrderID uuid.UUID
		ExpiresAt        time.Time
		RestLat, RestLng float64
		DropLat, DropLng float64
	}
	scanned, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (offerRow, error) {
		var r offerRow
		err := row.Scan(&r.OfferID, &r.OrderID, &r.ExpiresAt,
			&r.RestLat, &r.RestLng, &r.DropLat, &r.DropLng)
		return r, err
	})
	if err != nil {
		return nil, fmt.Errorf("collect rider offers: %w", err)
	}

	// the rider's live position decides distance_m: their last ping to
	// the pickup, not the route, which is the number they decide on
	var live *goredis.GeoPos
	if s.redis != nil {
		positions, err := s.redis.GeoPos(ctx, riders.GeoKey, riderID.String()).Result()
		if err == nil && len(positions) > 0 {
			live = positions[0]
		}
	}

	offers := make([]Offer, 0, len(scanned))
	for _, r := range scanned {
		distance := 0.0
		if live != nil {
			distance = geo.DistanceM(live.Latitude, live.Longitude, r.RestLat, r.RestLng)
		}
		offers = append(offers, Offer{
			OfferID:   r.OfferID.String(),
			OrderID:   r.OrderID.String(),
			ExpiresAt: r.ExpiresAt,
			Pickup:    Point{Lat: r.RestLat, Lng: r.RestLng},
			Drop:      Point{Lat: r.DropLat, Lng: r.DropLng},
			DistanceM: distance,
		})
	}
	return offers, nil
}

// waitingSQL is the shared riderless-order predicate: the reconciler's
// redispatch list and the delivery fast path ask the same question, with
// MaxWait as the parameter: older READY orders are skipped, never cancelled.
const waitingSQL = `
  WHERE status = 'READY' AND assigned_rider_id IS NULL
    AND ready_at > now() - $1::interval
    AND NOT EXISTS (SELECT 1 FROM offers
                    WHERE order_id = orders.id AND status = 'PENDING')`

// OldestWaiting returns the longest-waiting READY order with no rider
// and no pending offer, inside the MaxWait cutoff: the one a freed
// rider slot should reach first.
func (s *Service) OldestWaiting(ctx context.Context) (uuid.UUID, bool, error) {
	var id uuid.UUID
	err := s.db.QueryRow(ctx,
		`SELECT id FROM orders`+waitingSQL+` ORDER BY ready_at LIMIT 1`,
		sqlSeconds(s.settings.MaxWait)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("find the oldest waiting order: %w", err)
	}
	return id, true, nil
}

// Reconcile is the 2-second safety net: expire overdue offers, then
// re-dispatch riderless READY orders inside the MaxWait cutoff. It
// runs in the worker; the enqueue's Unique window limits duplicates.
func (s *Service) Reconcile(ctx context.Context) error {
	rows, err := s.db.Query(ctx, `
                SELECT id FROM offers
                 WHERE status = 'PENDING' AND expires_at <= now()
                 ORDER BY order_id, id`)
	if err != nil {
		return fmt.Errorf("find overdue offers: %w", err)
	}
	overdue, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return fmt.Errorf("collect overdue offers: %w", err)
	}
	for _, offerID := range overdue {
		if _, err := s.Expire(ctx, offerID); err != nil {
			s.log.Error("reconciler expire offer", "offer_id", offerID, "error", err)
		}
	}
	if s.enqueue == nil {
		return nil
	}

	rows, err = s.db.Query(ctx, `
                SELECT id FROM orders`+waitingSQL+`
                 ORDER BY ready_at
                 LIMIT 500`,
		sqlSeconds(s.settings.MaxWait))
	if err != nil {
		return fmt.Errorf("find riderless ready orders: %w", err)
	}
	waiting, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return fmt.Errorf("collect riderless ready orders: %w", err)
	}
	for _, orderID := range waiting {
		if err := s.enqueue.EnqueueDispatch(ctx, orderID.String()); err != nil {
			s.log.Error("reconciler enqueue dispatch", "order_id", orderID, "error", err)
		}
	}

	// a surge's stop must be observable without the restaurant
	// dispatching again: re-measure every stale surging entry,
	// so the transition log lands within the reconciler cadence
	s.surgeMu.Lock()
	stale := make([]uuid.UUID, 0, len(s.surgeCache))
	points := make(map[uuid.UUID]surgeEntry, len(s.surgeCache))
	for id, entry := range s.surgeCache {
		if entry.state.Surge && time.Since(entry.at) >= surgeCacheTTL {
			stale = append(stale, id)
			points[id] = entry
		}
	}
	s.surgeMu.Unlock()
	for _, id := range stale {
		entry := points[id]
		if _, err := s.surgeState(ctx, id, entry.lat, entry.lng); err != nil {
			s.log.Warn("reconciler re-measure surge",
				"restaurant_id", id, "error", err)
		}
	}
	return nil
}

// sqlSeconds renders a duration the interval casts understand.
func sqlSeconds(d time.Duration) string {
	return fmt.Sprintf("%d seconds", int64(d/time.Second))
}

// batchDropM exposes the hard rule's threshold to the surge measurement:
// zero when batching is off, so its supply count falls back to today's
// shape and never prices a rule the dispatch cannot apply.
func (s *Service) batchDropM() float64 {
	if !s.settings.Batching.Enabled {
		return 0
	}
	return s.settings.Batching.DropM
}
