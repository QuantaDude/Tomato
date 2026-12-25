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
	// the snapshot prices the picked-up route through any earlier stop
	// the rider still carries; a failed read degrades to the direct leg
	stream.stops, err = s.batchedStops(ctx, order)
	if err != nil {
		s.log.Error("read the rider's earlier stops",
			"order_id", orderID, "error", err)
		stream.stops = nil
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
// same pickup, position and carried-stops reads feed the same eta().
// Support's get_eta calls it, so estimates agree with the stream.
func (s *Service) ETA(ctx context.Context, order orders.Order) (time.Time, bool) {
	pickup, err := s.pickup(ctx, order.RestaurantID)
	if err != nil {
		return time.Time{}, false
	}
	// a failed stops read degrades to the direct leg, the stream's shape
	stops, err := s.batchedStops(ctx, order)
	if err != nil {
		stops = nil
	}
	pos := s.position(ctx, order.AssignedRiderID)
	return eta(order, pickup, pos, stops, time.Now())
}

// batchedStops returns the earlier stops of a picked-up order (in
// serving order, DECISIONS 61): the rider's other undelivered picked-up
// orders picked up earlier. The order's own row ends the prefix.
func (s *Service) batchedStops(ctx context.Context, order orders.Order) ([]orders.Drop, error) {
	if order.AssignedRiderID == nil || order.Status != orders.StatusPickedUp {
		return nil, nil
	}
	if s.db == nil {
		// an unconfigured database is a failed read, not "no stops":
		// the caller must keep the stops it already has
		return nil, ErrNotConfigured
	}
	rows, err := s.db.Query(ctx, `
                SELECT o.id, o.delivery_lat, o.delivery_lng
                  FROM orders o
                  JOIN order_events e ON e.order_id = o.id
                   AND e.event_type = 'status_changed' AND e.payload->>'to' = 'PICKED_UP'
                 WHERE o.assigned_rider_id = $1 AND o.status = 'PICKED_UP'
                 ORDER BY e.created_at, o.id`, *order.AssignedRiderID)
	if err != nil {
		return nil, fmt.Errorf("load the rider's carried orders: %w", err)
	}
	type carried struct {
		ID          uuid.UUID
		DeliveryLat float64
		DeliveryLng float64
	}
	withRider, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (carried, error) {
		var c carried
		err := row.Scan(&c.ID, &c.DeliveryLat, &c.DeliveryLng)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("collect the rider's carried orders: %w", err)
	}
	stops := make([]orders.Drop, 0, len(withRider))
	for _, c := range withRider {
		if c.ID == order.ID {
			return stops, nil
		}
		stops = append(stops, orders.Drop{Lat: c.DeliveryLat, Lng: c.DeliveryLng})
	}
	// the order is no longer picked up (a delivery raced the read): the
	// direct leg is the honest estimate
	return nil, nil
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
