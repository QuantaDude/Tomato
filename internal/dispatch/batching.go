package dispatch

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/quantadude/tomato/internal/geo"
	"github.com/quantadude/tomato/internal/riders"
	"github.com/quantadude/tomato/internal/route"
	"github.com/quantadude/tomato/internal/tracking"
)

// Batching carries the Step 9 preference knobs (DECISIONS 82). The
// preference only reorders candidates; the offer still goes through
// the same conditional UPDATEs — no new assignment path exists.
type Batching struct {
	Enabled     bool
	RestaurantM float64
	DropM       float64
	ETAMax      time.Duration
}

// DefaultBatching matches the documented thresholds.
func DefaultBatching() Batching {
	return Batching{Enabled: true, RestaurantM: 500, DropM: 2000, ETAMax: 8 * time.Minute}
}

// batchCandidate is one preferred candidate: the rider and the single
// accepted, not-yet-picked-up order they hold (the pairing order A).
type batchCandidate struct {
	rider uuid.UUID
	held  uuid.UUID
}

// heldOrder is one rider's assigned-but-not-picked-up order with both
// ends of its trip, as the pairing geometry needs them.
type heldOrder struct {
	rider            uuid.UUID
	id               uuid.UUID
	restLat, restLng float64
	dropLat, dropLng float64
	acceptedAt       *time.Time
}

// orderCandidates splits the nearest-first candidate list into the
// batchable prefix and the plain list (which still carries everyone,
// distance order intact, so a re-check failure costs nothing).
func (s *Service) orderCandidates(ctx context.Context, candidates []uuid.UUID,
	restLat, restLng, dropLat, dropLng float64) ([]batchCandidate, []uuid.UUID) {
	if !s.settings.Batching.Enabled || len(candidates) == 0 {
		return nil, candidates
	}
	held, err := s.heldOrders(ctx, candidates)
	if err != nil {
		// the preference is a bonus: unreadable state means today's order
		s.log.Warn("batch pairing read failed; dispatching by distance",
			"error", err)
		return nil, candidates
	}
	now := time.Now()
	positions := s.candidatePositions(ctx, candidates)

	target := route.Order{
		Pickup: route.Point{Lat: restLat, Lng: restLng},
		Drop:   route.Point{Lat: dropLat, Lng: dropLng},
	}
	var batch []batchCandidate
	for _, rider := range candidates {
		pairs, ok := held[rider]
		if !ok || len(pairs) != 1 {
			continue
		}
		if s.pairable(pairs[0], target, positions[rider], now) {
			batch = append(batch, batchCandidate{rider: rider, held: pairs[0].id})
		}
	}
	return batch, candidates
}

// pairable applies the three thresholds: restaurants within
// RestaurantM, drops within DropM, and neither order's drop ETA growing
// past ETAMax when the two run as one route.
func (s *Service) pairable(pair heldOrder, target route.Order, pos *route.Point, now time.Time) bool {
	b := s.settings.Batching
	if geo.DistanceM(pair.restLat, pair.restLng, target.Pickup.Lat, target.Pickup.Lng) > b.RestaurantM {
		return false
	}
	if geo.DistanceM(pair.dropLat, pair.dropLng, target.Drop.Lat, target.Drop.Lng) > b.DropM {
		return false
	}
	// the held order was accepted before the target would be, so it
	// leads the shared route — the sequence the ETAs must price
	target.Seq = now
	held := route.Order{
		ID:     pair.id,
		Pickup: route.Point{Lat: pair.restLat, Lng: pair.restLng},
		Drop:   route.Point{Lat: pair.dropLat, Lng: pair.dropLng},
		Seq:    seqOrNow(pair.acceptedAt, now),
	}
	growHeld, growTarget := route.BatchDelta(pos, tracking.DefaultPickupTime,
		held, target, time.Now())
	return growHeld <= b.ETAMax && growTarget <= b.ETAMax
}

// heldOrders groups each candidate's accepted, not-yet-picked-up
// orders (assigned and READY): the pairing population.
func (s *Service) heldOrders(ctx context.Context, candidates []uuid.UUID) (map[uuid.UUID][]heldOrder, error) {
	rows, err := s.db.Query(ctx, `
                SELECT o.assigned_rider_id, o.id, r.lat, r.lng,
                       o.delivery_lat, o.delivery_lng, of.responded_at
                  FROM orders o
                  JOIN restaurants r ON r.id = o.restaurant_id
                  LEFT JOIN offers of ON of.order_id = o.id AND of.status = 'ACCEPTED'
                 WHERE o.assigned_rider_id = ANY($1) AND o.status = 'READY'`,
		candidates)
	if err != nil {
		return nil, err
	}
	held, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (heldOrder, error) {
		var h heldOrder
		return h, row.Scan(&h.rider, &h.id, &h.restLat, &h.restLng, &h.dropLat, &h.dropLng, &h.acceptedAt)
	})
	if err != nil {
		return nil, err
	}
	grouped := make(map[uuid.UUID][]heldOrder, len(held))
	for _, h := range held {
		grouped[h.rider] = append(grouped[h.rider], h)
	}
	return grouped, nil
}

// candidatePositions reads every candidate's live position in one geo
// round trip; absent positions price the pairing at the default pickup
// fallback instead (nil point).
func (s *Service) candidatePositions(ctx context.Context, candidates []uuid.UUID) map[uuid.UUID]*route.Point {
	positions := make(map[uuid.UUID]*route.Point, len(candidates))
	if s.redis == nil || len(candidates) == 0 {
		return positions
	}
	ids := make([]string, len(candidates))
	for i, id := range candidates {
		ids[i] = id.String()
	}
	found, err := s.redis.GeoPos(ctx, riders.GeoKey, ids...).Result()
	if err != nil || len(found) != len(ids) {
		return positions
	}
	for i, pos := range found {
		if pos != nil {
			positions[candidates[i]] = &route.Point{Lat: pos.Latitude, Lng: pos.Longitude}
		}
	}
	return positions
}

// seqOrNow anchors an accept time that may be NULL in SQL to now.
func seqOrNow(at *time.Time, now time.Time) time.Time {
	if at != nil {
		return *at
	}
	return now
}

// dropQuerier is the pool or an open transaction: the ring scan reads
// held drops unlocked, the offer transaction re-reads them under the
// candidate locks.
type dropQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// gateScanDrops applies the hard rule to one ring's candidates with an
// unlocked read: a ring with no rider left counts as empty, so the scan
// continues outward; the offer transaction re-checks under the locks.
func (s *Service) gateScanDrops(ctx context.Context, ordered []uuid.UUID,
	dropLat, dropLng float64) ([]uuid.UUID, error) {
	drops, err := heldDrops(ctx, s.db, ordered)
	if err != nil {
		return nil, err
	}
	kept := make([]uuid.UUID, 0, len(ordered))
	for _, rider := range ordered {
		if s.dropsWithinBatching(drops[rider], dropLat, dropLng) {
			kept = append(kept, rider)
		}
	}
	return kept, nil
}

// gateByHeldDrops builds the batching hard rule's gate (DECISIONS 89):
// riders already holding any order — assigned and undelivered, or
// behind a pending offer — qualify only within DropM of every held drop.
func (s *Service) gateByHeldDrops(ctx context.Context, tx pgx.Tx,
	candidates []uuid.UUID, dropLat, dropLng float64) (func(uuid.UUID) bool, error) {
	if len(candidates) == 0 {
		return func(uuid.UUID) bool { return true }, nil
	}
	rows, err := tx.Query(ctx, `
                SELECT id FROM riders WHERE id = ANY($1) ORDER BY id FOR UPDATE`,
		candidates)
	if err != nil {
		return nil, fmt.Errorf("lock candidate riders: %w", err)
	}
	if _, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID]); err != nil {
		return nil, fmt.Errorf("collect locked riders: %w", err)
	}
	drops, err := heldDrops(ctx, tx, candidates)
	if err != nil {
		return nil, err
	}
	gate := make(map[uuid.UUID]bool, len(candidates))
	for _, rider := range candidates {
		gate[rider] = s.dropsWithinBatching(drops[rider], dropLat, dropLng)
	}
	return func(rider uuid.UUID) bool { return gate[rider] }, nil
}

// heldDrops reads every candidate's owed drops in one statement —
// assigned orders not yet delivered or cancelled, plus orders behind
// pending offers — with no order row locked either way.
func heldDrops(ctx context.Context, q dropQuerier, candidates []uuid.UUID) (map[uuid.UUID][]heldDrop, error) {
	rows, err := q.Query(ctx, `
                SELECT o.assigned_rider_id, o.delivery_lat, o.delivery_lng
                  FROM orders o
                 WHERE o.assigned_rider_id = ANY($1)
                   AND o.status IN ('READY', 'PICKED_UP')
                 UNION ALL
                SELECT of.rider_id, o.delivery_lat, o.delivery_lng
                  FROM offers of
                  JOIN orders o ON o.id = of.order_id
                 WHERE of.rider_id = ANY($1) AND of.status = 'PENDING'`,
		candidates)
	if err != nil {
		return nil, fmt.Errorf("read held drops: %w", err)
	}
	type dropRow struct {
		Rider    uuid.UUID
		Lat, Lng float64
	}
	scanned, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (dropRow, error) {
		var r dropRow
		return r, row.Scan(&r.Rider, &r.Lat, &r.Lng)
	})
	if err != nil {
		return nil, fmt.Errorf("collect held drops: %w", err)
	}
	drops := make(map[uuid.UUID][]heldDrop, len(scanned))
	for _, r := range scanned {
		drops[r.Rider] = append(drops[r.Rider], heldDrop{lat: r.Lat, lng: r.Lng})
	}
	return drops, nil
}

// heldDrop is one drop a rider still owes.
type heldDrop struct{ lat, lng float64 }

// dropsWithinBatching applies the hard rule's one threshold: every
// held drop must sit within DropM of the new order's drop.
func (s *Service) dropsWithinBatching(drops []heldDrop, dropLat, dropLng float64) bool {
	for _, d := range drops {
		if geo.DistanceM(d.lat, d.lng, dropLat, dropLng) > s.settings.Batching.DropM {
			return false
		}
	}
	return true
}

// stillHeldReady re-reads the pairing order's row inside the offer
// transaction WITHOUT locking it: picked up or cancelled meanwhile
// kills the preference; a second order lock could deadlock (DECISIONS 89).
func stillHeldReady(ctx context.Context, tx pgx.Tx, orderID, riderID uuid.UUID) bool {
	var status string
	var assigned *uuid.UUID
	err := tx.QueryRow(ctx, `
                SELECT status, assigned_rider_id FROM orders WHERE id = $1`,
		orderID).Scan(&status, &assigned)
	if err != nil {
		return false
	}
	return status == "READY" && assigned != nil && *assigned == riderID
}
