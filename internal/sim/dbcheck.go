package sim

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// dbCheckTimeout bounds the direct database checks.
const dbCheckTimeout = 30 * time.Second

// dbChecks runs the --database-url invariants directly against the
// schema: one ACCEPTED offer per order, counters matching the tables,
// capacity held. No URL: SKIPPED, never a pass.
func (e *engine) dbChecks() string {
	if e.cfg.DatabaseURL == "" {
		return "SKIPPED (no --database-url)"
	}
	ctx, cancel := context.WithTimeout(context.Background(), dbCheckTimeout)
	defer cancel()
	conn, err := pgx.Connect(ctx, e.cfg.DatabaseURL)
	if err != nil {
		e.tracker.UnexpectedStatus("db_check", fmt.Sprintf("connect --database-url: %v", err))
		return "FAILED (connect)"
	}
	defer conn.Close(ctx)

	if !e.checkOneAcceptedOffer(ctx, conn) || !e.checkRiderCounters(ctx, conn) {
		return "FAILED (see violations)"
	}
	return "3 checks passed"
}

// checkOneAcceptedOffer flags orders with more than one ACCEPTED offer.
func (e *engine) checkOneAcceptedOffer(ctx context.Context, conn *pgx.Conn) bool {
	rows, err := conn.Query(ctx, `
		SELECT order_id, count(*) FROM offers
		 WHERE status = 'ACCEPTED' AND order_id = ANY($1)
		 GROUP BY order_id HAVING count(*) > 1`, e.orderIDs())
	if err != nil {
		e.tracker.UnexpectedStatus("db_check", fmt.Sprintf("accepted offers query: %v", err))
		return false
	}
	defer rows.Close()
	ok := true
	for rows.Next() {
		var orderID uuid.UUID
		var count int64
		if err := rows.Scan(&orderID, &count); err != nil {
			e.tracker.UnexpectedStatus("db_check", fmt.Sprintf("scan offers: %v", err))
			ok = false
			continue
		}
		e.tracker.UnexpectedStatus("db_check",
			fmt.Sprintf("order %s has %d ACCEPTED offers, want at most 1", orderID, count))
		ok = false
	}
	return ok && rows.Err() == nil
}

// checkRiderCounters compares active_orders and reserved_orders with
// the orders and offers tables and asserts capacity holds.
func (e *engine) checkRiderCounters(ctx context.Context, conn *pgx.Conn) bool {
	rows, err := conn.Query(ctx, `
		SELECT r.id, r.active_orders, r.reserved_orders, r.capacity,
		       (SELECT count(*) FROM orders o
		          WHERE o.assigned_rider_id = r.id AND o.status IN ('READY','PICKED_UP')),
		       (SELECT count(*) FROM offers f
		          WHERE f.rider_id = r.id AND f.status = 'PENDING')
		  FROM riders r WHERE r.id = ANY($1)`, e.riderIDs())
	if err != nil {
		e.tracker.UnexpectedStatus("db_check", fmt.Sprintf("rider counters query: %v", err))
		return false
	}
	defer rows.Close()
	ok := true
	for rows.Next() {
		var riderID uuid.UUID
		var active, reserved, capacity, wantActive, wantReserved int64
		if err := rows.Scan(&riderID, &active, &reserved, &capacity, &wantActive, &wantReserved); err != nil {
			e.tracker.UnexpectedStatus("db_check", fmt.Sprintf("scan riders: %v", err))
			ok = false
			continue
		}
		if active != wantActive || reserved != wantReserved {
			e.tracker.UnexpectedStatus("db_check",
				fmt.Sprintf("rider %s: active_orders/reserved_orders = %d/%d, want %d/%d",
					riderID, active, reserved, wantActive, wantReserved))
			ok = false
		}
		if active+reserved > capacity {
			e.tracker.UnexpectedStatus("db_check",
				fmt.Sprintf("rider %s: %d active + %d reserved exceeds capacity %d",
					riderID, active, reserved, capacity))
			ok = false
		}
	}
	return ok && rows.Err() == nil
}

// orderIDs collects the run's order ids for the DB scoping.
func (e *engine) orderIDs() []uuid.UUID {
	e.ordersMu.Lock()
	defer e.ordersMu.Unlock()
	ids := make([]uuid.UUID, 0, len(e.orders))
	for id := range e.orders {
		if parsed, err := uuid.Parse(id); err == nil {
			ids = append(ids, parsed)
		}
	}
	return ids
}

// riderIDs collects the run's rider ids for the DB scoping.
func (e *engine) riderIDs() []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(e.riders))
	for i := range e.riders {
		if parsed, err := uuid.Parse(e.riders[i].id); err == nil {
			ids = append(ids, parsed)
		}
	}
	return ids
}
