package webapp

import (
	"context"
	"strconv"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/riders"
)

// adminCounters is one pre-aggregated tick of the console's KPIs; the
// stream sends these whole so the browser never tallies rows itself.
type adminCounters struct {
	Placed24h    int `json:"placed24h"`
	Delivered24h int `json:"delivered24h"`
	Active       int `json:"active"`
	Late         int `json:"late"`
	ReadyWaiting int `json:"readyWaiting"`
	RidersOnline int `json:"ridersOnline"`
	RidersBusy   int `json:"ridersBusy"`
}

// adminSurge mirrors the surge.State the dispatch service measures.
type adminSurge struct {
	Surge     bool    `json:"surge"`
	Waiting   int     `json:"waiting"`
	FreeSlots int     `json:"freeSlots"`
	RadiusKm  float64 `json:"radiusKm"`
}

// adminRiderPos is one rider's last fix; the id is the rider's uuid.
type adminRiderPos struct {
	ID  string  `json:"id"`
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
	Ts  int64   `json:"ts"`
}

// adminMapSpot is one restaurant marker of the fleet map.
type adminMapSpot struct {
	ID   string  `json:"id"`
	Name string  `json:"name"`
	Lat  float64 `json:"lat"`
	Lng  float64 `json:"lng"`
}

// adminMapDrop is one undelivered order's drop-off marker.
type adminMapDrop struct {
	ID     string  `json:"id"`
	Status string  `json:"status"`
	Lat    float64 `json:"lat"`
	Lng    float64 `json:"lng"`
}

// adminLateStub is one late order of the overview's alert strip.
type adminLateStub struct {
	ID      string `json:"id"`
	Minutes int    `json:"minutes"`
}

// adminSnapshot is the stream's opening frame: everything the console
// paints before the first tick arrives.
type adminSnapshot struct {
	Ts          int64           `json:"ts"`
	Zone        string          `json:"zone,omitempty"`
	Counters    adminCounters   `json:"counters"`
	Surge       adminSurge      `json:"surge"`
	Late        []adminLateStub `json:"late"`
	Riders      []adminRiderPos `json:"riders"`
	Restaurants []adminMapSpot  `json:"restaurants"`
	Drops       []adminMapDrop  `json:"drops"`
}

// fleetPosLimit bounds the rider enumeration: the geo index only ever
// holds online riders, and the map dims the stale ones client-side.
const fleetPosLimit = 500

// adminCountersNow aggregates the KPI band in one round trip; the
// riders' halves come from Redis presence and the riders table.
func (s *Server) adminCountersNow(ctx context.Context) (adminCounters, error) {
	var c adminCounters
	err := s.db.QueryRow(ctx, `
                SELECT
                 count(*) FILTER (WHERE status IN ('PLACED','ACCEPTED','READY','PICKED_UP')),
                 count(*) FILTER (WHERE status NOT IN ('CANCELLED','DELIVERED')
                                   AND promised_at < now()),
                 count(*) FILTER (WHERE status = 'READY' AND assigned_rider_id IS NULL),
                 count(*) FILTER (WHERE status = 'DELIVERED'
                                   AND created_at > now() - interval '24 hours'),
                 count(*) FILTER (WHERE created_at > now() - interval '24 hours')
                  FROM orders`).Scan(
		&c.Active, &c.Late, &c.ReadyWaiting, &c.Delivered24h, &c.Placed24h)
	if err != nil {
		return adminCounters{}, err
	}
	c.RidersOnline = s.ridersOnlineNow(ctx)
	if err := s.db.QueryRow(ctx,
		`SELECT count(*) FROM riders WHERE active_orders > 0`).Scan(&c.RidersBusy); err != nil {
		return adminCounters{}, err
	}
	return c, nil
}

// ridersOnlineNow counts the presence scores still inside the online
// window; without Redis the answer is a silent zero, not a failure.
func (s *Server) ridersOnlineNow(ctx context.Context) int {
	if s.redis == nil {
		return 0
	}
	cutoff := strconv.FormatInt(time.Now().Add(-riders.OnlineWindow).Unix(), 10)
	n, err := s.redis.ZCount(ctx, riders.SeenKey, "("+cutoff, "+inf").Result()
	if err != nil {
		s.log.Error("count online riders", "error", err)
		return 0
	}
	return int(n)
}

// fleetPositions enumerates every rider the geo index holds around the
// city, with each one's last ping time for the stale dimming rules.
func (s *Server) fleetPositions(ctx context.Context) ([]adminRiderPos, error) {
	if s.redis == nil {
		return nil, nil
	}
	found, err := s.redis.GeoSearchLocation(ctx, riders.GeoKey, &goredis.GeoSearchLocationQuery{
		GeoSearchQuery: goredis.GeoSearchQuery{
			Longitude:  s.cityLng,
			Latitude:   s.cityLat,
			Radius:     100,
			RadiusUnit: "km",
			Sort:       "ASC",
			Count:      fleetPosLimit,
		},
		WithCoord: true,
	}).Result()
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, nil
	}
	names := make([]string, len(found))
	for i, at := range found {
		names[i] = at.Name
	}
	scores, err := s.redis.ZMScore(ctx, riders.SeenKey, names...).Result()
	if err != nil {
		return nil, err
	}
	out := make([]adminRiderPos, 0, len(found))
	for i, at := range found {
		var ts int64
		if i < len(scores) && scores[i] >= 0 {
			ts = int64(scores[i])
		}
		out = append(out, adminRiderPos{
			ID: at.Name, Lat: at.Latitude, Lng: at.Longitude, Ts: ts})
	}
	return out, nil
}

// restaurantsForMap lists the seeded catalog's restaurants: the demo
// city the fleet map pins, ordered as the catalog sorts them.
func (s *Server) restaurantsForMap(ctx context.Context) ([]adminMapSpot, error) {
	rows, err := s.db.Query(ctx, `
                SELECT r.id::text, r.name, r.lat, r.lng
                  FROM web_catalog_restaurants c
                  JOIN restaurants r ON r.id = c.restaurant_id
                 ORDER BY c.sort
                 LIMIT 24`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []adminMapSpot
	for rows.Next() {
		var spot adminMapSpot
		if err := rows.Scan(&spot.ID, &spot.Name, &spot.Lat, &spot.Lng); err != nil {
			return nil, err
		}
		out = append(out, spot)
	}
	return out, rows.Err()
}

// activeDrops lists the undelivered orders' drop-offs newest first;
// the bound keeps one heavy evening a single frame.
func (s *Server) activeDrops(ctx context.Context) ([]adminMapDrop, error) {
	rows, err := s.db.Query(ctx, `
                SELECT id::text, status::text, delivery_lat, delivery_lng
                  FROM orders
                 WHERE status IN ('PLACED','ACCEPTED','READY','PICKED_UP')
                 ORDER BY created_at DESC
                 LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []adminMapDrop
	for rows.Next() {
		var drop adminMapDrop
		if err := rows.Scan(&drop.ID, &drop.Status, &drop.Lat, &drop.Lng); err != nil {
			return nil, err
		}
		out = append(out, drop)
	}
	return out, rows.Err()
}

// lateStubs feeds the overview's alert strip: the most overdue orders
// first, bounded, matching the counters' own lateness predicate.
func (s *Server) lateStubs(ctx context.Context, limit int) ([]adminLateStub, error) {
	rows, err := s.db.Query(ctx, `
                SELECT id::text,
                       floor(extract(epoch from (now() - promised_at)) / 60)::int
                  FROM orders
                 WHERE status NOT IN ('CANCELLED','DELIVERED') AND promised_at < now()
                 ORDER BY promised_at
                 LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []adminLateStub
	for rows.Next() {
		var stub adminLateStub
		if err := rows.Scan(&stub.ID, &stub.Minutes); err != nil {
			return nil, err
		}
		out = append(out, stub)
	}
	return out, rows.Err()
}

// surgeStateNow reads the dispatch service's own measurement at the
// city centre; a service that never booted answers "off" instead.
func (s *Server) surgeStateNow(ctx context.Context) adminSurge {
	if s.dispatchSvc == nil {
		return adminSurge{}
	}
	st, err := s.dispatchSvc.SurgeAt(ctx, s.cityLat, s.cityLng)
	if err != nil {
		s.log.Error("measure surge for console", "error", err)
		return adminSurge{}
	}
	return adminSurge{
		Surge: st.Surge, Waiting: st.Waiting,
		FreeSlots: st.FreeSlots, RadiusKm: st.RadiusKm,
	}
}
