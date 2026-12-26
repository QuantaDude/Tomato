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
// prices against: the normal search radius the rings reach today, and
// the max-wait cutoff that keeps stale orders out of "waiting".
type MeasureInput struct {
        Lat, Lng       float64
        NormalRadiusKm float64
        MaxWait        time.Duration
}

// Measure counts waiting READY orders inside the surge ring and the
// riders' free slots inside the normal dispatch radius, and prices the
// search radius (DECISIONS 81, 88): surge needs waiting > free and
// >= MinWaiting, then radius grows, capped.
func Measure(ctx context.Context, db *pgxpool.Pool, redis *goredis.Client, in MeasureInput, s Settings) (State, error) {
        state := State{RadiusKm: in.NormalRadiusKm}
        ringM := s.RingKm * 1000

        if db == nil {
                return State{}, fmt.Errorf("surge measure: no database")
        }
        rows, err := db.Query(ctx, `
                SELECT r.lat, r.lng FROM orders o
                JOIN restaurants r ON r.id = o.restaurant_id
                WHERE o.status = 'READY' AND o.assigned_rider_id IS NULL
                  AND o.ready_at > now() - $1::interval`,
                sqlSeconds(in.MaxWait))
        if err != nil {
                return State{}, fmt.Errorf("surge count waiting orders: %w", err)
        }
        type restLoc struct{ Lat, Lng float64 }
        waiting, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (restLoc, error) {
                var r restLoc
                return r, row.Scan(&r.Lat, &r.Lng)
        })
        if err != nil {
                return State{}, fmt.Errorf("surge collect waiting orders: %w", err)
        }
        for _, r := range waiting {
                if geo.DistanceM(in.Lat, in.Lng, r.Lat, r.Lng) <= ringM {
                        state.Waiting++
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
                                SELECT capacity - active_orders - reserved_orders
                                  FROM riders
                                 WHERE id = ANY($1) AND is_available
                                   AND (cooldown_until IS NULL OR cooldown_until <= now())`,
                                ids)
                        if err != nil {
                                return State{}, fmt.Errorf("surge read rider slots: %w", err)
                        }
                        spares, err := pgx.CollectRows(slots, pgx.RowTo[int])
                        if err != nil {
                                return State{}, fmt.Errorf("surge collect rider slots: %w", err)
                        }
                        for _, spare := range spares {
                                if spare > 0 {
                                        state.FreeSlots += spare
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
