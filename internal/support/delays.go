// Package support answers POST /api/support/ask with grounded order data
// and classifies order delays for ops (ARCHITECTURE section 10). The
// model may explain a delay, never choose one.
package support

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

// Reason is one delay reason from the deterministic rules below. The
// model never picks one; it only reads the classifier's answer.
type Reason string

// The reasons of ARCHITECTURE section 10, spelled as the wire returns
// them: the support response's delay_reason and admin/delays rows.
const (
	ReasonPaymentPending         Reason = "PAYMENT_PENDING"
	ReasonRestaurantSlowToAccept Reason = "RESTAURANT_SLOW_TO_ACCEPT"
	ReasonKitchenDelay           Reason = "KITCHEN_DELAY"
	ReasonNoRiderAvailable       Reason = "NO_RIDER_AVAILABLE"
	ReasonRiderOffline           Reason = "RIDER_OFFLINE"
	ReasonTravelDelay            Reason = "TRAVEL_DELAY"
	ReasonNotLate                Reason = "NOT_LATE"
	ReasonUnknown                Reason = "UNKNOWN"
)

// Classification thresholds, all recorded in docs/DECISIONS.md. "Late"
// is always measured against promised_at (section 8), never the ETA.
const (
	// LateGrace is how far past promised_at an order still counts as on
	// time: promised_at already carries the 5-minute promise buffer, so
	// this only absorbs clock edges, not real slack.
	LateGrace = time.Minute
	// RestaurantAcceptLimit is how long a paid order may sit in PLACED
	// before the restaurant is the reason (DECISIONS 65).
	RestaurantAcceptLimit = 3 * time.Minute
	// KitchenGrace pads the kitchen's window past the 15-minute default
	// prep time: the kitchen keeps the promise, so it gets no less than
	// promised_at's own prep allowance (DECISIONS 65).
	KitchenGrace = 5 * time.Minute
	// RiderOfflineAfter matches the location store's own freshness rule
	// (riders.OnlineWindow): a rider silent this long is offline.
	RiderOfflineAfter = riders.OnlineWindow
)

// KitchenPrepLimit is how long an ACCEPTED order may stay un-READY
// before the kitchen is the reason.
const KitchenPrepLimit = orders.DefaultPrepTime + KitchenGrace

// DelayReport carries what the rules decided, for the response fields,
// the template and the ops listing.
type DelayReport struct {
	Reason       Reason
	Late         bool
	Lateness     time.Duration // positive when late
	Promised     time.Time
	ClassifiedAt time.Time
}

// LateOrder is one row of the admin delays listing: the order plus the
// report the rules produced for it.
type LateOrder struct {
	Order  orders.Order
	Report DelayReport
}

// classifier applies the deterministic delay rules over the order, its
// event trail and the rider's presence in the location store.
type classifier struct {
	db     *pgxpool.Pool
	orders *orders.Service
	redis  *goredis.Client
	log    *slog.Logger
	now    func() time.Time
}

// classifyDelay runs the rule ladder for one order, in the precedence
// order of DECISIONS 65; terminal orders are NOT_LATE (DECISIONS 66).
func (c *classifier) classifyDelay(ctx context.Context, order orders.Order) DelayReport {
	now := c.now()
	report := DelayReport{Reason: ReasonNotLate, Promised: order.PromisedAt, ClassifiedAt: now}
	if order.Status == orders.StatusDelivered || order.Status == orders.StatusCancelled {
		return report
	}
	lateness := now.Sub(order.PromisedAt)
	if lateness <= LateGrace {
		return report
	}
	report.Late = true
	report.Lateness = lateness
	report.Reason = c.lateReason(ctx, order, now)
	return report
}

// lateReason picks the reason for an order already past its promise.
// The ladder's order is the precedence (DECISIONS 65): whoever blocks
// the pipeline now explains the lateness.
func (c *classifier) lateReason(ctx context.Context, order orders.Order, now time.Time) Reason {
	switch order.Status {
	case orders.StatusPlaced:
		if order.PaymentStatus != orders.PaymentSucceeded &&
			order.PaymentStatus != orders.PaymentRefunded {
			return ReasonPaymentPending
		}
		if now.Sub(order.CreatedAt) > RestaurantAcceptLimit {
			return ReasonRestaurantSlowToAccept
		}
		return ReasonUnknown
	case orders.StatusAccepted:
		accepted, ok := c.acceptedAt(ctx, order.ID)
		if !ok {
			accepted = order.UpdatedAt
		}
		if now.Sub(accepted) > KitchenPrepLimit {
			return ReasonKitchenDelay
		}
		return ReasonUnknown
	case orders.StatusReady:
		if order.AssignedRiderID == nil {
			return ReasonNoRiderAvailable
		}
		return c.riderReason(ctx, *order.AssignedRiderID)
	case orders.StatusPickedUp:
		if order.AssignedRiderID == nil {
			// unreachable through the state machine; stay defensive
			return ReasonUnknown
		}
		return c.riderReason(ctx, *order.AssignedRiderID)
	}
	return ReasonUnknown
}

// riderReason separates an assigned rider who has gone silent
// (RIDER_OFFLINE, decision 8) from one simply taking longer on the road.
func (c *classifier) riderReason(ctx context.Context, riderID uuid.UUID) Reason {
	if c.redis == nil {
		// no location store to confirm freshness: never claim offline
		return ReasonTravelDelay
	}
	seen, err := c.redis.ZScore(ctx, riders.SeenKey, riderID.String()).Result()
	if err != nil {
		if errors.Is(err, goredis.Nil) {
			// swept or never seen: the rider is not confirmed online
			return ReasonRiderOffline
		}
		// the store is unreachable, not the rider: fall through
		c.log.Error("read the rider's freshness", "rider_id", riderID, "error", err)
		return ReasonTravelDelay
	}
	if c.now().Sub(time.Unix(int64(seen), 0)) > RiderOfflineAfter {
		return ReasonRiderOffline
	}
	return ReasonTravelDelay
}

// acceptedAt reads the ACCEPTED transition's event time; the kitchen's
// window runs from there, not from creation.
func (c *classifier) acceptedAt(ctx context.Context, orderID uuid.UUID) (time.Time, bool) {
	var at time.Time
	err := c.db.QueryRow(ctx, `
                SELECT created_at FROM order_events
                 WHERE order_id = $1 AND event_type = 'status_changed'
                   AND payload->>'to' = 'ACCEPTED'
                 ORDER BY created_at LIMIT 1`, orderID).Scan(&at)
	if err != nil {
		return time.Time{}, false
	}
	return at, true
}

// LateOrders lists the currently late orders for ops, most overdue
// first, bounded by limit; more is true when the bound cut rows off.
// Only undelivered orders are actionable, so only they are listed.
func (c *classifier) lateOrders(ctx context.Context, limit int) ([]LateOrder, bool, error) {
	rows, err := c.db.Query(ctx, `
                SELECT id FROM orders
                 WHERE status NOT IN ('DELIVERED','CANCELLED')
                   AND now() > promised_at + $1::interval
                 ORDER BY promised_at ASC, id ASC
                 LIMIT $2`, fmt.Sprintf("%d seconds", int(LateGrace/time.Second)), limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("query late orders: %w", err)
	}
	ids, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (uuid.UUID, error) {
		var id uuid.UUID
		return id, row.Scan(&id)
	})
	if err != nil {
		return nil, false, fmt.Errorf("collect late order ids: %w", err)
	}
	more := len(ids) > limit
	if more {
		ids = ids[:limit]
	}
	list := make([]LateOrder, 0, len(ids))
	for _, id := range ids {
		order, err := c.orders.Get(ctx, id)
		if err != nil {
			return nil, false, err
		}
		list = append(list, LateOrder{Order: order, Report: c.classifyDelay(ctx, order)})
	}
	return list, more, nil
}
