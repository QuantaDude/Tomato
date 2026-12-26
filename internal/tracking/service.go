package tracking

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/riders"
	"github.com/quantadude/tomato/internal/route"
)

// ErrNotConfigured answers a stream request when the service was built
// without the Redis client pub/sub needs.
var ErrNotConfigured = errors.New("tracking is not configured")

// Service opens live order streams: the hub fans pub/sub out, each
// stream renders snapshot, status, assigned and location events with an
// ETA, and the HTTP layer publishes the committed changes (section 8).
type Service struct {
	db     *pgxpool.Pool
	orders *orders.Service
	redis  *goredis.Client
	hub    *Hub
	log    *slog.Logger
}

func NewService(db *pgxpool.Pool, redisClient *goredis.Client, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		db:     db,
		orders: orders.NewService(db),
		redis:  redisClient,
		hub:    newHub(redisClient, logger),
		log:    logger,
	}
}

// Open starts one stream: it subscribes before reading the snapshot, so
// no change falls in the gap (section 8), and returns the first event.
// The caller owns the stream and must Close it.
func (s *Service) Open(ctx context.Context, orderID uuid.UUID) (*Stream, *Event, error) {
	if s.redis == nil {
		return nil, nil, ErrNotConfigured
	}
	sub, err := s.hub.Subscribe(ctx, orderChannel(orderID))
	if err != nil {
		return nil, nil, err
	}
	order, err := s.orders.Get(ctx, orderID)
	if err != nil {
		sub.Close()
		return nil, nil, err
	}
	pickup, err := s.pickup(ctx, order.RestaurantID)
	if err != nil {
		sub.Close()
		return nil, nil, err
	}
	stream := &Stream{
		svc: s, sub: sub, order: order, pickup: pickup,
		lastStatus: order.Status,
	}
	if order.AssignedRiderID != nil {
		rider := *order.AssignedRiderID
		stream.lastRider = &rider
	}
	stream.pos = s.position(ctx, order.AssignedRiderID)
	stream.lastLocation = stream.pos
	if order.AssignedRiderID != nil {
		if err := sub.Add(ctx, riderChannel(*order.AssignedRiderID)); err != nil {
			s.log.Error("follow the assigned rider",
				"order_id", orderID, "error", err)
		}
	}
	// the snapshot prices the route the rider carries; a failed read
	// degrades to the solo route (DECISIONS 82)
	stream.route, err = s.riderRoute(ctx, order.AssignedRiderID)
	if err != nil {
		s.log.Error("read the rider's route",
			"order_id", orderID, "error", err)
		stream.route = nil
	}
	snapshot, err := stream.snapshotEvent()
	if err != nil {
		sub.Close()
		return nil, nil, err
	}
	return stream, &snapshot, nil
}

// pickup loads the restaurant's coordinates: one leg of every ETA stage.
func (s *Service) pickup(ctx context.Context, restaurantID uuid.UUID) (orders.Drop, error) {
	var pickup orders.Drop
	if s.db == nil {
		return pickup, ErrNotConfigured
	}
	err := s.db.QueryRow(ctx,
		`SELECT lat, lng FROM restaurants WHERE id = $1`, restaurantID).
		Scan(&pickup.Lat, &pickup.Lng)
	if err != nil {
		return orders.Drop{}, fmt.Errorf("load the pickup location: %w", err)
	}
	return pickup, nil
}

// ETA prices one order exactly as the stream's snapshot would: the
// same pickup, position and route reads feed the same eta(). Support's
// get_eta calls it, so estimates agree with the stream.
func (s *Service) ETA(ctx context.Context, order orders.Order) (time.Time, bool) {
	pickup, err := s.pickup(ctx, order.RestaurantID)
	if err != nil {
		return time.Time{}, false
	}
	// a failed route read degrades to the solo route, the stream's shape
	held, err := s.riderRoute(ctx, order.AssignedRiderID)
	if err != nil {
		held = nil
	}
	pos := s.position(ctx, order.AssignedRiderID)
	return eta(order, pickup, pos, held, time.Now())
}

// Stops is the assigned rider's full planned sequence with arrival
// estimates — the REST order view renders it, redacted by role there.
// An unassigned or terminal order has no sequence to report.
func (s *Service) Stops(ctx context.Context, order orders.Order) ([]route.Stop, error) {
	if order.AssignedRiderID == nil ||
		order.Status == orders.StatusDelivered || order.Status == orders.StatusCancelled {
		return nil, nil
	}
	pickup, err := s.pickup(ctx, order.RestaurantID)
	if err != nil {
		return nil, err
	}
	held, err := s.riderRoute(ctx, order.AssignedRiderID)
	if err != nil {
		return nil, err
	}
	pos := s.position(ctx, order.AssignedRiderID)
	held = withOwn(order, pickup, held)
	return route.Plan(routeOrigin(pos, held, pickup), DefaultPickupTime, held, time.Now()), nil
}

// riderRoute returns what the assigned rider still carries, in route
// terms: both trip ends, whether the food is collected, and the seq
// key — pickup time when picked up, else accept time (DECISIONS 82).
func (s *Service) riderRoute(ctx context.Context, riderID *uuid.UUID) ([]route.Order, error) {
	if riderID == nil {
		return nil, nil
	}
	if s.db == nil {
		// an unconfigured database is a failed read, not "no route":
		// the caller must keep the route it already has
		return nil, ErrNotConfigured
	}
	rows, err := s.db.Query(ctx, `
		SELECT o.id, r.lat, r.lng, o.delivery_lat, o.delivery_lng,
		       (SELECT e.created_at FROM order_events e
		         WHERE e.order_id = o.id AND e.event_type = 'status_changed'
		           AND e.payload->>'to' = 'PICKED_UP' LIMIT 1),
		       of.responded_at
		  FROM orders o
		  JOIN restaurants r ON r.id = o.restaurant_id
		  LEFT JOIN offers of ON of.order_id = o.id AND of.rider_id = $1
		                       AND of.status = 'ACCEPTED'
		 WHERE o.assigned_rider_id = $1
		   AND o.status IN ('READY', 'PICKED_UP')
		 ORDER BY COALESCE((SELECT e.created_at FROM order_events e
		                     WHERE e.order_id = o.id AND e.event_type = 'status_changed'
		                       AND e.payload->>'to' = 'PICKED_UP' LIMIT 1),
		                  of.responded_at), o.id`, *riderID)
	if err != nil {
		return nil, fmt.Errorf("load the rider's route: %w", err)
	}
	type routeRow struct {
		ID         uuid.UUID
		RestLat    float64
		RestLng    float64
		DropLat    float64
		DropLng    float64
		PickedAt   *time.Time
		AcceptedAt *time.Time
	}
	scanned, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (routeRow, error) {
		var r routeRow
		err := row.Scan(&r.ID, &r.RestLat, &r.RestLng, &r.DropLat, &r.DropLng,
			&r.PickedAt, &r.AcceptedAt)
		return r, err
	})
	if err != nil {
		return nil, fmt.Errorf("collect the rider's route: %w", err)
	}
	held := make([]route.Order, 0, len(scanned))
	for _, r := range scanned {
		seq := time.Time{}
		if r.PickedAt != nil {
			seq = *r.PickedAt
		} else if r.AcceptedAt != nil {
			seq = *r.AcceptedAt
		}
		held = append(held, route.Order{
			ID:       r.ID,
			Pickup:   route.Point{Lat: r.RestLat, Lng: r.RestLng},
			Drop:     route.Point{Lat: r.DropLat, Lng: r.DropLng},
			PickedUp: r.PickedAt != nil,
			Seq:      seq,
		})
	}
	return held, nil
}

// position reads the rider's live position and last-ping time from the
// location store; nil when there is none (never pinged, or swept after
// 60 s of silence — the stream keeps the last known position, DECISIONS 50).
func (s *Service) position(ctx context.Context, riderID *uuid.UUID) *riders.PingEvent {
	if riderID == nil || s.redis == nil {
		return nil
	}
	id := riderID.String()
	positions, err := s.redis.GeoPos(ctx, riders.GeoKey, id).Result()
	if err != nil {
		s.log.Error("read the rider position", "rider_id", id, "error", err)
		return nil
	}
	if len(positions) == 0 || positions[0] == nil {
		return nil
	}
	ts, err := s.redis.ZScore(ctx, riders.SeenKey, id).Result()
	if err != nil {
		// no freshness score yet: the position stands without a timestamp
		ts = 0
	}
	return &riders.PingEvent{
		Lat: positions[0].Latitude,
		Lng: positions[0].Longitude,
		Ts:  int64(ts),
	}
}
