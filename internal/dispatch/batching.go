package dispatch

import (
	"context"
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

// stillHeldReady re-reads the pairing order's row under the offer
// transaction's lock: picked up or cancelled meanwhile kills the
// preference; the rider stays a plain candidate. (No deadlock.)
func stillHeldReady(ctx context.Context, tx pgx.Tx, orderID, riderID uuid.UUID) bool {
	var status string
	var assigned *uuid.UUID
	err := tx.QueryRow(ctx, `
                SELECT status, assigned_rider_id FROM orders WHERE id = $1 FOR UPDATE`,
		orderID).Scan(&status, &assigned)
	if err != nil {
		return false
	}
	return status == "READY" && assigned != nil && *assigned == riderID
}
