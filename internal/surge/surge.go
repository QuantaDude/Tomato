// Package surge measures Step 9's demand-and-supply ring around one
// point: waiting READY orders against the free slots of fresh riders
// inside SURGE_RING_KM, and the widened search radius (DECISIONS 81).
package surge

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/geo"
	"github.com/quantadude/tomato/internal/riders"
)

// sqlSeconds renders a duration the interval casts understand.
func sqlSeconds(d time.Duration) string {
	return fmt.Sprintf("%d seconds", int64(d/time.Second))
}

// Settings are the surge knobs from config (DECISIONS 81).
type Settings struct {
	Enabled     bool
	RingKm      float64
	MinWaiting  int
	MaxRadiusKm float64
}

// DefaultSettings matches the documented defaults.
func DefaultSettings() Settings {
	return Settings{Enabled: true, RingKm: 8, MinWaiting: 5, MaxRadiusKm: 10}
}

// State is one measurement around a point: the counters, whether demand
// exceeds supply, and the search radius that follows. It is also the
// admin endpoint's response body.
type State struct {
	Surge     bool    `json:"surge"`
	Waiting   int     `json:"waiting"`
	FreeSlots int     `json:"free_slots"`
	RadiusKm  float64 `json:"radius_km"`
}

// MeasureInput names the point and the dispatch context the surge state
// prices against: the normal search radius the rings reach today, the
// max-wait cutoff that keeps stale orders out of "waiting", and the
// batching hard rule's drop threshold — zero or negative means the rule
// is off and every spare slot counts as supply.
type MeasureInput struct {
	Lat, Lng       float64
	NormalRadiusKm float64
	MaxWait        time.Duration
	BatchDropM     float64
}

// heldDrop is one drop a supply rider still owes; the eligibility check
// mirrors the offer transaction's hard rule (DECISIONS 89).
type heldDrop struct{ lat, lng float64 }

// waitOrder is one piece of counted demand: the restaurant's location
// decides the ring, and the order's own drop decides whose spare slots
// can actually serve it.
type waitOrder struct{ restLat, restLng, dropLat, dropLng float64 }

// Measure counts waiting READY orders inside the surge ring and free
// slots inside the normal dispatch radius, then prices the search
// radius (DECISIONS 81, 88): waiting > free and >= MinWaiting grows.
// Free slots count only when the rider could take one of the waiting
// orders: riders already holding a drop the hard rule would reject are
// not supply today, exactly as the dispatch scan is gated.
func Measure(ctx context.Context, db *pgxpool.Pool, redis *goredis.Client, in MeasureInput, s Settings) (State, error) {
	state := State{RadiusKm: in.NormalRadiusKm}
	ringM := s.RingKm * 1000

	if db == nil {
		return State{}, fmt.Errorf("surge measure: no database")
	}
	rows, err := db.Query(ctx, `
		SELECT r.lat, r.lng, o.delivery_lat, o.delivery_lng FROM orders o
		JOIN restaurants r ON r.id = o.restaurant_id
		WHERE o.status = 'READY' AND o.assigned_rider_id IS NULL
		  AND o.ready_at > now() - $1::interval`,
		sqlSeconds(in.MaxWait))
	if err != nil {
		return State{}, fmt.Errorf("surge count waiting orders: %w", err)
	}
	waiting, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (waitOrder, error) {
		var w waitOrder
		return w, row.Scan(&w.restLat, &w.restLng, &w.dropLat, &w.dropLng)
	})
	if err != nil {
		return State{}, fmt.Errorf("surge collect waiting orders: %w", err)
	}
	var demand []waitOrder
	for _, w := range waiting {
		if geo.DistanceM(in.Lat, in.Lng, w.restLat, w.restLng) <= ringM {
			state.Waiting++
			demand = append(demand, w)
		}
	}

	if redis != nil {
		// free slots live inside the normal dispatch radius:
		// riders beyond it are unreachable supply today (88)
		near, err := riders.Nearest(ctx, redis, in.Lat, in.Lng, in.NormalRadiusKm, 1000)
		if err != nil {
			return State{}, fmt.Errorf("surge scan riders: %w", err)
		}
		ids := make([]uuid.UUID, 0, len(near))
		for _, at := range near {
			if id, err := uuid.Parse(at.ID); err == nil {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			slots, err := db.Query(ctx, `
				SELECT id, capacity - active_orders - reserved_orders
				  FROM riders
				 WHERE id = ANY($1) AND is_available
				   AND (cooldown_until IS NULL OR cooldown_until <= now())`,
				ids)
			if err != nil {
				return State{}, fmt.Errorf("surge read rider slots: %w", err)
			}
			type slotRow struct {
				Rider uuid.UUID
				Spare int
			}
			spares, err := pgx.CollectRows(slots, func(row pgx.CollectableRow) (slotRow, error) {
				var r slotRow
				return r, row.Scan(&r.Rider, &r.Spare)
			})
			if err != nil {
				return State{}, fmt.Errorf("surge collect rider slots: %w", err)
			}
			drops, err := heldDrops(ctx, db, ids, in.BatchDropM > 0)
			if err != nil {
				return State{}, err
			}
			for _, spare := range spares {
				if spare.Spare <= 0 {
					continue
				}
				if servesAny(drops[spare.Rider], demand, in.BatchDropM) {
					state.FreeSlots += spare.Spare
				}
			}
		}
	}

	if state.Waiting > state.FreeSlots && state.Waiting >= s.MinWaiting {
		state.Surge = true
		ratio := float64(state.Waiting) / math.Max(float64(state.FreeSlots), 1)
		state.RadiusKm = math.Min(in.NormalRadiusKm*ratio, s.MaxRadiusKm)
		if state.RadiusKm < in.NormalRadiusKm {
			state.RadiusKm = in.NormalRadiusKm
		}
	}
	return state, nil
}

// servesAny reports whether the rider's spare slots could take at least
// one of the waiting orders: with the hard rule on, every held drop must
// sit within BatchDropM of that order's drop, the same test the offer
// transaction applies (DECISIONS 89). An idle rider holds nothing and
// always serves.
func servesAny(drops []heldDrop, demand []waitOrder, batchDropM float64) bool {
	if batchDropM <= 0 || len(drops) == 0 {
		return true
	}
	for _, w := range demand {
		within := true
		for _, d := range drops {
			if geo.DistanceM(d.lat, d.lng, w.dropLat, w.dropLng) > batchDropM {
				within = false
				break
			}
		}
		if within {
			return true
		}
	}
	return false
}

// heldDrops reads every supply rider's owed drops in one statement —
// assigned orders not yet delivered or cancelled, plus orders behind
// pending offers — the same population the dispatch gate reads.
func heldDrops(ctx context.Context, db *pgxpool.Pool, ids []uuid.UUID, needed bool) (map[uuid.UUID][]heldDrop, error) {
	drops := make(map[uuid.UUID][]heldDrop)
	if !needed {
		return drops, nil
	}
	rows, err := db.Query(ctx, `
		SELECT o.assigned_rider_id, o.delivery_lat, o.delivery_lng
		  FROM orders o
		 WHERE o.assigned_rider_id = ANY($1)
		   AND o.status IN ('READY', 'PICKED_UP')
		 UNION ALL
		SELECT of.rider_id, o.delivery_lat, o.delivery_lng
		  FROM offers of
		  JOIN orders o ON o.id = of.order_id
		 WHERE of.rider_id = ANY($1) AND of.status = 'PENDING'`,
		ids)
	if err != nil {
		return nil, fmt.Errorf("surge read held drops: %w", err)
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
		return nil, fmt.Errorf("surge collect held drops: %w", err)
	}
	for _, r := range scanned {
		drops[r.Rider] = append(drops[r.Rider], heldDrop{lat: r.Lat, lng: r.Lng})
	}
	return drops, nil
}
