package webapp

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/support"
)

// adminLateLimit matches the support service's own listing bound, so
// the truncated notice says exactly what was cut off.
const adminLateLimit = 100

// adminWaitingLimit bounds the waiting list: the ten oldest orders are
// the dispatch queue's head, all an operator can chase at once.
const adminWaitingLimit = 10

// adminDelayRow is one late order, pre-worded: the template never sees a
// machine status, a reason code or an unformatted time.
type adminDelayRow struct {
	OrderID      string
	OrderIDShort string
	Customer     string
	StatusWord   string
	StatusTag    string
	PromisedWhen string
	MinutesLate  string
	Reason       string
	ReasonTag    string
}

// adminWaitingRow is one READY order still waiting for a rider.
type adminWaitingRow struct {
	OrderID      string
	OrderIDShort string
	Restaurant   string
	ReadyWhen    string
}

// adminDelaysData feeds the delays page: the late table with its
// truncated flag, the surge state and the waiting-for-a-rider list.
type adminDelaysData struct {
	Common
	Late      []adminDelayRow
	Truncated bool
	Surge     adminSurge
	Waiting   []adminWaitingRow
}

// HasLate answers the late table's empty-state branch.
func (d adminDelaysData) HasLate() bool { return len(d.Late) > 0 }

// HasWaiting answers the waiting list's empty-state branch.
func (d adminDelaysData) HasWaiting() bool { return len(d.Waiting) > 0 }

// SurgeStateWord words the surge state for the panel's headline.
func (d adminDelaysData) SurgeStateWord() string {
	if d.Surge.Surge {
		return "Surge is on"
	}
	return "Surge is off"
}

// SurgeRadiusWord words the current search radius; an unmeasured state
// renders a dash, never a fake zero.
func (d adminDelaysData) SurgeRadiusWord() string {
	if d.Surge.RadiusKm > 0 {
		return fmt.Sprintf("%.1f km", d.Surge.RadiusKm)
	}
	return "—"
}

// adminDelaysPage renders the read-only delays and surge console: the
// support service's own late listing, the waiting list and the surge
// state. Nothing on this page mutates anything.
func (s *Server) adminDelaysPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.supportSvc == nil {
		s.renderError(w, r, http.StatusInternalServerError,
			"Delay analysis is unavailable right now.")
		return
	}
	late, more, err := s.supportSvc.LateOrders(ctx, adminLateLimit)
	if err != nil {
		s.log.Error("list late orders for the console", "error", err)
		s.renderError(w, r, http.StatusInternalServerError,
			"Delay analysis is unavailable right now.")
		return
	}
	ids := make([]uuid.UUID, 0, len(late))
	for _, l := range late {
		ids = append(ids, l.Order.CustomerID)
	}
	emails, err := s.lateCustomerEmails(ctx, ids)
	if err != nil {
		s.log.Error("load the late orders' customers", "error", err)
		s.renderError(w, r, http.StatusInternalServerError,
			"Delay analysis is unavailable right now.")
		return
	}
	data := adminDelaysData{
		Common:    s.adminCommon(r, "Delays & surge", "delays"),
		Late:      make([]adminDelayRow, 0, len(late)),
		Truncated: more,
		Surge:     s.surgeStateNow(ctx),
	}
	for _, l := range late {
		data.Late = append(data.Late, s.delayRow(l, emails[l.Order.CustomerID]))
	}
	waiting, err := s.waitingRows(ctx)
	if err != nil {
		s.log.Error("load the waiting list", "error", err)
		s.renderError(w, r, http.StatusInternalServerError,
			"Delay analysis is unavailable right now.")
		return
	}
	data.Waiting = waiting
	s.renderPage(w, "admin-delays.gohtml", http.StatusOK, data)
}

// delayRow words one late order: the classifier's report decides the
// reason and the lateness, this page only formats them.
func (s *Server) delayRow(l support.LateOrder, email string) adminDelayRow {
	order := l.Order
	customer := email
	if customer == "" {
		// the account row is gone; the order still owes a delivery
		customer = "—"
	}
	return adminDelayRow{
		OrderID:      order.ID.String(),
		OrderIDShort: order.ID.String()[:8],
		Customer:     customer,
		StatusWord:   statusAdjective(order.Status),
		StatusTag:    statusTag(order.Status),
		PromisedWhen: formatWhen(order.PromisedAt, s.zone()),
		MinutesLate:  fmt.Sprintf("%d min", int(l.Report.Lateness/time.Minute)),
		Reason:       delayReasonWord(l.Report.Reason),
		ReasonTag:    delayReasonTag(l.Report.Reason),
	}
}

// lateCustomerEmails resolves the late orders' customer emails in one
// batched read: the listing is one page, not a query per row.
func (s *Server) lateCustomerEmails(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `SELECT id, email FROM users WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[uuid.UUID]string, len(ids))
	for rows.Next() {
		var id uuid.UUID
		var email string
		if err := rows.Scan(&id, &email); err != nil {
			return nil, err
		}
		out[id] = email
	}
	return out, rows.Err()
}

// waitingRows lists the READY orders still waiting for a rider, oldest
// first: the head of the queue the surge state prices.
func (s *Server) waitingRows(ctx context.Context) ([]adminWaitingRow, error) {
	rows, err := s.db.Query(ctx, `
                SELECT o.id::text, r.name, o.ready_at
                  FROM orders o
                  JOIN restaurants r ON r.id = o.restaurant_id
                 WHERE o.status = 'READY' AND o.assigned_rider_id IS NULL
                 ORDER BY o.ready_at
                 LIMIT $1`, adminWaitingLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []adminWaitingRow
	for rows.Next() {
		var row adminWaitingRow
		var readyAt *time.Time
		if err := rows.Scan(&row.OrderID, &row.Restaurant, &readyAt); err != nil {
			return nil, err
		}
		row.OrderIDShort = row.OrderID[:8]
		if readyAt != nil {
			row.ReadyWhen = formatWhen(*readyAt, s.zone())
		} else {
			row.ReadyWhen = "—"
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// delayReasonWord maps one classifier reason to the operator's wording;
// the map is the slice contract's, nothing here re-classifies.
func delayReasonWord(reason support.Reason) string {
	switch reason {
	case support.ReasonPaymentPending:
		return "Payment pending"
	case support.ReasonRestaurantSlowToAccept:
		return "Restaurant slow to accept"
	case support.ReasonKitchenDelay:
		return "Kitchen delay"
	case support.ReasonNoRiderAvailable:
		return "No rider available"
	case support.ReasonRiderOffline:
		return "Rider went offline"
	case support.ReasonTravelDelay:
		return "Rider running behind"
	case support.ReasonNotLate:
		return "Not late"
	case support.ReasonUnknown:
		return "Unknown"
	}
	return "Unknown"
}

// delayReasonTag picks the reason tag's tint: soft and bounded, with the
// red tint reserved for the one reason an operator can act on now.
func delayReasonTag(reason support.Reason) string {
	switch reason {
	case support.ReasonNoRiderAvailable:
		return "dly-reason--red"
	case support.ReasonKitchenDelay, support.ReasonRestaurantSlowToAccept,
		support.ReasonTravelDelay, support.ReasonRiderOffline:
		return "dly-reason--amber"
	case support.ReasonNotLate:
		return "dly-reason--muted"
	case support.ReasonPaymentPending, support.ReasonUnknown:
		return "dly-reason--grey"
	}
	return "dly-reason--grey"
}
