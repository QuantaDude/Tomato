package webapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/riders"
	"github.com/quantadude/tomato/internal/tracking"
)

// streamHeartbeat is the SSE keepalive and re-read tick, the same interval
// the API's own stream (internal/httpapi/handlers_track.go) beats at.
const streamHeartbeat = 15 * time.Second

// orderRow is one history row, pre-formatted: the template never sees a
// machine status or a raw money string.
type orderRow struct {
	ID         uuid.UUID
	Restaurant string
	Status     string
	StatusTag  string
	Items      string
	Total      string
	When       string
	Track      bool
}

// ordersPageData feeds the history page: active orders first.
type ordersPageData struct {
	Common
	Active []orderRow
	Past   []orderRow
}

// timelineStep is one step of the progress rail. State is "done",
// "current" or "todo", the classes the CSS and JS both key on.
type timelineStep struct {
	Label string
	State string
}

// eventRow is one order_events row worded for customers.
type eventRow struct {
	Words string
	When  string
}

// receiptRow prices one stored line for the receipt; the stored prices
// are the truth, so the page never re-queries the catalog.
type receiptRow struct {
	Name  string
	Qty   int
	Price string
	Line  string
}

// TrackData is the #track-data bridge: html/template renders it as JSON
// inside the application/json script block, which is how the page hands
// _patch-track.js its server-side view.
type TrackData struct {
	OrderID    string `json:"orderID"`
	Status     string `json:"status"`
	Terminal   bool   `json:"terminal"`
	CanCancel  bool   `json:"canCancel"`
	Restaurant struct {
		Name string  `json:"name"`
		Lat  float64 `json:"lat"`
		Lng  float64 `json:"lng"`
	} `json:"restaurant"`
	Drop struct {
		Lat float64 `json:"lat"`
		Lng float64 `json:"lng"`
	} `json:"drop"`
	Rider struct {
		Has bool    `json:"has"`
		Lat float64 `json:"lat"`
		Lng float64 `json:"lng"`
	} `json:"rider"`
	ETA struct {
		Has     bool   `json:"has"`
		At      string `json:"at,omitempty"`
		Minutes int    `json:"minutes"`
	} `json:"eta"`
	// Zone is the display zone's IANA name; the page's JS formats
	// live ETAs with it so browser and server agree.
	Zone string `json:"zone,omitempty"`
}

// orderPageData feeds one order's page.
type orderPageData struct {
	Common
	Order          orders.Order
	RestaurantName string
	StatusWord     string
	StatusTag      string
	Timeline       []timelineStep
	Events         []eventRow
	Rider          struct {
		Has      bool
		Lat, Lng float64
		Seen     bool
	}
	ETA struct {
		Has     bool
		At      time.Time
		Minutes int
	}
	ETAWhen   string
	ETASub    string
	Items     []receiptRow
	Total     string
	CanCancel bool
	Terminal  bool
	Delivered bool
	Cancelled bool
	Notice    string
	Track     TrackData
}

// historyRow is the raw scan of one history order.
type historyRow struct {
	ID            uuid.UUID
	Name          string
	Status        orders.Status
	PaymentStatus orders.PaymentStatus
	Items         []orders.Item
	Total         orders.MoneyJSON
	CreatedAt     time.Time
}

// ordersPage renders the customer's order history: active orders on top.
func (s *Server) ordersPage(w http.ResponseWriter, r *http.Request) {
	viewer, ok := viewerFromContext(r.Context())
	if !ok {
		http.Redirect(w, r, "/signin?next="+urlQueryEscape("/orders"), http.StatusSeeOther)
		return
	}
	if viewer.Role != auth.RoleCustomer {
		s.renderError(w, r, http.StatusForbidden, "Order history is for customer accounts.")
		return
	}
	rows, err := s.orderHistory(r.Context(), viewer.ID)
	if err != nil {
		s.log.Error("load order history", "customer_id", viewer.ID, "error", err)
		s.renderError(w, r, http.StatusInternalServerError, "We could not load your orders. Please try again.")
		return
	}
	active, past := s.historyRows(rows)
	s.renderPage(w, "orders.gohtml", http.StatusOK, ordersPageData{
		Common: s.common(r, "Your orders"),
		Active: active,
		Past:   past,
	})
}

// orderPage renders one order with its timeline, map, receipt and events.
func (s *Server) orderPage(w http.ResponseWriter, r *http.Request) {
	viewer, ok := viewerFromContext(r.Context())
	if !ok {
		http.Redirect(w, r, "/signin?next="+urlQueryEscape(r.URL.Path), http.StatusSeeOther)
		return
	}
	s.renderOrderPage(w, r, viewer, "", http.StatusOK)
}

// renderOrderPage assembles the order page data; orderCancel re-uses it
// with a notice and the 409 it answers with.
func (s *Server) renderOrderPage(w http.ResponseWriter, r *http.Request,
	viewer Viewer, notice string, status int) {
	orderID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		s.renderError(w, r, http.StatusNotFound, "We can't find that order.")
		return
	}
	if s.orders == nil {
		s.renderError(w, r, http.StatusInternalServerError, "Orders are unavailable right now.")
		return
	}
	order, err := s.orders.Get(r.Context(), orderID)
	switch {
	case errors.Is(err, orders.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound, "We can't find that order.")
		return
	case err != nil:
		s.log.Error("load order for page", "order_id", orderID, "error", err)
		s.renderError(w, r, http.StatusInternalServerError, "We could not load that order. Please try again.")
		return
	}
	if !orders.CanView(&order, viewer.Role, viewer.ID) {
		s.renderError(w, r, http.StatusForbidden, "That order is not yours to view.")
		return
	}

	var data orderPageData
	data.Common = s.common(r, "Order")
	data.Order = order
	data.Notice = notice
	data.StatusWord = statusAdjective(order.Status)
	data.StatusTag = statusTag(order.Status)
	data.Terminal = order.Status == orders.StatusDelivered || order.Status == orders.StatusCancelled
	data.Delivered = order.Status == orders.StatusDelivered
	data.Cancelled = order.Status == orders.StatusCancelled
	data.CanCancel = order.Status == orders.StatusPlaced &&
		viewer.Role == auth.RoleCustomer && order.CustomerID == viewer.ID

	spot, err := s.restaurantSpot(r.Context(), order.RestaurantID)
	if err != nil {
		s.log.Error("load restaurant for order page", "order_id", orderID, "error", err)
		s.renderError(w, r, http.StatusInternalServerError, "We could not load that order. Please try again.")
		return
	}
	data.RestaurantName = spot.Name
	data.Timeline = orderTimeline(order.Status)
	events, err := s.orderEvents(r.Context(), order.ID)
	if err != nil {
		s.log.Error("load order events", "order_id", orderID, "error", err)
		s.renderError(w, r, http.StatusInternalServerError, "We could not load that order. Please try again.")
		return
	}
	data.Events = events
	data.Items = receiptRows(order.Items)
	data.Total = inrMoney(string(order.Total))
	data.Rider.Has, data.Rider.Lat, data.Rider.Lng, data.Rider.Seen =
		s.riderSpot(r.Context(), order.AssignedRiderID)
	if s.tracking != nil {
		if at, ok := s.tracking.ETA(r.Context(), order); ok {
			data.ETA.Has = true
			data.ETA.At = at
			data.ETA.Minutes = etaMinutes(at, time.Now())
		}
	}
	if data.ETA.Has {
		data.ETAWhen = "Arriving ~" + etaClock(data.ETA.At, s.zone())
		data.ETASub = fmt.Sprintf("%d min", data.ETA.Minutes)
	} else {
		data.ETAWhen = "On its way"
	}

	data.Track = s.trackData(order, spot, data)
	s.renderPage(w, "order.gohtml", status, data)
}

// trackData fills the #track-data bridge from the same reads the page
// already did, so JS and HTML cannot disagree.
func (s *Server) trackData(order orders.Order, spot restaurantSpot, data orderPageData) TrackData {
	var bridge TrackData
	bridge.OrderID = order.ID.String()
	bridge.Zone = s.zone().String()
	bridge.Status = string(order.Status)
	bridge.Terminal = data.Terminal
	bridge.CanCancel = data.CanCancel
	bridge.Restaurant.Name = spot.Name
	bridge.Restaurant.Lat = spot.Lat
	bridge.Restaurant.Lng = spot.Lng
	bridge.Drop.Lat = order.DeliveryLat
	bridge.Drop.Lng = order.DeliveryLng
	bridge.Rider.Has = data.Rider.Has
	bridge.Rider.Lat = data.Rider.Lat
	bridge.Rider.Lng = data.Rider.Lng
	bridge.ETA.Has = data.ETA.Has
	bridge.ETA.Minutes = data.ETA.Minutes
	if data.ETA.Has {
		bridge.ETA.At = data.ETA.At.Format(time.RFC3339)
	}
	return bridge
}

// orderCancel cancels a PLACED order owned by the signed-in customer.
func (s *Server) orderCancel(w http.ResponseWriter, r *http.Request) {
	viewer, ok := viewerFromContext(r.Context())
	if !ok {
		http.Redirect(w, r, "/signin?next="+urlQueryEscape(r.URL.Path), http.StatusSeeOther)
		return
	}
	orderID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		s.renderError(w, r, http.StatusNotFound, "We can't find that order.")
		return
	}
	if s.orders == nil {
		s.renderError(w, r, http.StatusInternalServerError, "Orders are unavailable right now.")
		return
	}
	order, err := s.orders.Get(r.Context(), orderID)
	switch {
	case errors.Is(err, orders.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound, "We can't find that order.")
		return
	case err != nil:
		s.log.Error("load order for cancel", "order_id", orderID, "error", err)
		s.renderError(w, r, http.StatusInternalServerError, "We could not load that order. Please try again.")
		return
	}
	// customer owner only: a restaurant or admin owner passes CanView but
	// this surface's cancel button belongs to the customer who placed it
	if viewer.Role != auth.RoleCustomer || order.CustomerID != viewer.ID {
		s.renderError(w, r, http.StatusForbidden, "That order is not yours to cancel.")
		return
	}
	_, err = s.orders.Transition(r.Context(), orders.TransitionInput{
		OrderID: orderID,
		ActorID: viewer.ID,
		Role:    auth.RoleCustomer,
		To:      orders.StatusCancelled,
	})
	var illegal *orders.ErrIllegalTransition
	switch {
	case err == nil:
	case errors.Is(err, orders.ErrPaymentNeeded),
		errors.Is(err, orders.ErrConcurrentChange),
		errors.As(err, &illegal):
		s.renderOrderPage(w, r, viewer,
			"This order can no longer be cancelled.", http.StatusConflict)
		return
	case errors.Is(err, orders.ErrForbidden):
		s.renderError(w, r, http.StatusForbidden, "That order is not yours to cancel.")
		return
	default:
		s.log.Error("cancel order", "order_id", orderID, "error", err)
		s.renderError(w, r, http.StatusInternalServerError, "We could not cancel that order. Please try again.")
		return
	}
	// announce the committed transition to open streams; each stream
	// re-reads the order periodically, so a lost publish only delays it
	if s.redis != nil {
		if err := tracking.PublishStatus(r.Context(), s.redis, orderID, orders.StatusCancelled); err != nil {
			s.log.Error("publish cancel status", "order_id", orderID, "error", err)
		}
	}
	http.Redirect(w, r, "/orders/"+orderID.String(), http.StatusSeeOther)
}

// orderStream re-serves the tracking SSE stream to the web session,
// mirroring the API's handlers_track.go loop: snapshot first, then the
// status, assigned and location events, ending after DELIVERED/CANCELLED.
func (s *Server) orderStream(w http.ResponseWriter, r *http.Request) {
	viewer, ok := viewerFromContext(r.Context())
	if !ok {
		http.Redirect(w, r, "/signin?next="+urlQueryEscape(r.URL.Path), http.StatusSeeOther)
		return
	}
	orderID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		s.renderError(w, r, http.StatusBadRequest, "That order link is not valid.")
		return
	}
	if s.orders == nil {
		s.renderError(w, r, http.StatusInternalServerError, "Live tracking is unavailable right now.")
		return
	}
	order, err := s.orders.Get(r.Context(), orderID)
	switch {
	case errors.Is(err, orders.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound, "We can't find that order.")
		return
	case err != nil:
		s.log.Error("load order for stream", "order_id", orderID, "error", err)
		s.renderError(w, r, http.StatusInternalServerError, "We could not load that order. Please try again.")
		return
	}
	if !orders.CanView(&order, viewer.Role, viewer.ID) {
		s.renderError(w, r, http.StatusForbidden, "This order is not yours to track.")
		return
	}
	if s.tracking == nil {
		s.renderError(w, r, http.StatusInternalServerError, "Live tracking is unavailable right now.")
		return
	}
	flusher, canFlush := w.(http.Flusher)
	if !canFlush {
		s.renderError(w, r, http.StatusInternalServerError, "Streaming is unavailable right now.")
		return
	}
	stream, snapshot, err := s.tracking.Open(r.Context(), orderID)
	if err != nil {
		s.log.Error("open tracking stream", "order_id", orderID, "error", err)
		s.renderError(w, r, http.StatusInternalServerError, "Opening the live stream failed.")
		return
	}
	defer stream.Close()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if endOrderStreamEvent(w, flusher, *snapshot) {
		return
	}

	ticker := time.NewTicker(streamHeartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.sseShutdown:
			// the server is draining: end now so Shutdown returns promptly
			return
		case <-ticker.C:
			// the queue is the truth: drain before the re-read renders a
			// diff, or queued events would be skipped and the client jumped
			for _, event := range stream.Drain(r.Context()) {
				if endOrderStreamEvent(w, flusher, event) {
					return
				}
			}
			events, err := stream.Refresh(r.Context())
			if err != nil && r.Context().Err() == nil {
				s.log.Error("refresh tracking stream", "order_id", orderID, "error", err)
			}
			for _, event := range events {
				if endOrderStreamEvent(w, flusher, event) {
					return
				}
			}
			if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-stream.Ready():
			for _, event := range stream.Drain(r.Context()) {
				if endOrderStreamEvent(w, flusher, event) {
					return
				}
			}
		}
	}
}

// endOrderStreamEvent writes one event, flushes it and reports whether it
// ends the stream — the mirror of the API's endStreamEvent.
func endOrderStreamEvent(w io.Writer, flusher http.Flusher, event tracking.Event) bool {
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Name, event.Data); err != nil {
		return true
	}
	flusher.Flush()
	return event.Terminal()
}

// orderHistory reads the last 50 orders straight off the customer index.
func (s *Server) orderHistory(ctx context.Context, customer uuid.UUID) ([]historyRow, error) {
	rows, err := s.db.Query(ctx, `
                SELECT o.id, o.status, o.payment_status, o.items, o.total,
                       o.created_at, r.name
                  FROM orders o JOIN restaurants r ON r.id = o.restaurant_id
                 WHERE o.customer_id = $1
                 ORDER BY o.created_at DESC, o.id DESC LIMIT 50`, customer)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []historyRow
	for rows.Next() {
		var row historyRow
		var items []byte
		if err := rows.Scan(&row.ID, &row.Status, &row.PaymentStatus,
			&items, &row.Total, &row.CreatedAt, &row.Name); err != nil {
			return nil, err
		}
		if len(items) > 0 {
			if err := json.Unmarshal(items, &row.Items); err != nil {
				return nil, fmt.Errorf("decode items on %s: %w", row.ID, err)
			}
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// historyRows splits the raw rows into the page's two groups and formats
// each for display.
func (s *Server) historyRows(rows []historyRow) (active, past []orderRow) {
	for _, row := range rows {
		live := row.Status != orders.StatusDelivered && row.Status != orders.StatusCancelled
		out := orderRow{
			ID:         row.ID,
			Restaurant: row.Name,
			Status:     statusAdjective(row.Status),
			StatusTag:  statusTag(row.Status),
			Items:      itemsSummary(row.Items),
			Total:      inrMoney(string(row.Total)),
			When:       formatWhen(row.CreatedAt, s.zone()),
			Track:      live,
		}
		if live {
			active = append(active, out)
		} else {
			past = append(past, out)
		}
	}
	return active, past
}

// restaurantSpot loads one restaurant's name and coordinates: one leg of
// the map, the ETA and the bridge.
type restaurantSpot struct {
	Name string
	Lat  float64
	Lng  float64
}

func (s *Server) restaurantSpot(ctx context.Context, id uuid.UUID) (restaurantSpot, error) {
	var spot restaurantSpot
	err := s.db.QueryRow(ctx,
		`SELECT name, lat, lng FROM restaurants WHERE id = $1`, id).
		Scan(&spot.Name, &spot.Lat, &spot.Lng)
	return spot, err
}

// orderEvents reads the event log and words each row for customers.
func (s *Server) orderEvents(ctx context.Context, orderID uuid.UUID) ([]eventRow, error) {
	rows, err := s.db.Query(ctx, `
                SELECT event_type, payload, created_at
                  FROM order_events WHERE order_id = $1
                 ORDER BY created_at, id`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []eventRow
	for rows.Next() {
		var kind string
		var payload []byte
		var at time.Time
		if err := rows.Scan(&kind, &payload, &at); err != nil {
			return nil, err
		}
		events = append(events, eventRow{
			Words: eventWords(kind, payload),
			When:  formatWhen(at, s.zone()),
		})
	}
	return events, rows.Err()
}

// eventWords renders one order_events row in plain language; an unknown
// kind falls back to its name with underscores opened.
func eventWords(kind string, payload []byte) string {
	switch kind {
	case "created":
		return "Order placed"
	case "status_changed":
		var change struct {
			To string `json:"to"`
		}
		if err := json.Unmarshal(payload, &change); err == nil && change.To != "" {
			return statusAdjective(orders.Status(change.To))
		}
	}
	return strings.ReplaceAll(kind, "_", " ")
}

// riderSpot reads the rider's last position the way the tracking service
// does: the geo store for the position, the seen score for its freshness.
func (s *Server) riderSpot(ctx context.Context, riderID *uuid.UUID) (has bool, lat, lng float64, seen bool) {
	if riderID == nil || s.redis == nil {
		return false, 0, 0, false
	}
	id := riderID.String()
	positions, err := s.redis.GeoPos(ctx, riders.GeoKey, id).Result()
	if err != nil {
		s.log.Error("read the rider position", "rider_id", id, "error", err)
		return false, 0, 0, false
	}
	if len(positions) == 0 || positions[0] == nil {
		return false, 0, 0, false
	}
	// no freshness score yet: the position stands without a timestamp
	if _, err := s.redis.ZScore(ctx, riders.SeenKey, id).Result(); err != nil {
		return true, positions[0].Latitude, positions[0].Longitude, false
	}
	return true, positions[0].Latitude, positions[0].Longitude, true
}

// statusAdjective is the customer-facing word for one status: tags and
// timelines speak adjectives, never the raw uppercase machine state.
func statusAdjective(status orders.Status) string {
	switch status {
	case orders.StatusPlaced:
		return "Placed"
	case orders.StatusAccepted:
		return "Accepted"
	case orders.StatusReady:
		return "Getting ready"
	case orders.StatusPickedUp:
		return "On the way"
	case orders.StatusDelivered:
		return "Delivered"
	case orders.StatusCancelled:
		return "Cancelled"
	default:
		return string(status)
	}
}

// statusTag is the tag class for one status.
func statusTag(status orders.Status) string {
	return "tag--" + strings.ToLower(string(status))
}

// orderTimeline builds the five-step rail, or the short cancelled
// variant: a cancelled order never continues past the cancellation.
func orderTimeline(status orders.Status) []timelineStep {
	if status == orders.StatusCancelled {
		return []timelineStep{
			{Label: "Placed", State: "done"},
			{Label: "Cancelled", State: "current"},
		}
	}
	labels := []string{"Placed", "Accepted", "Getting ready", "On the way", "Delivered"}
	steps := make([]timelineStep, len(labels))
	rank := orders.StatusRank(status)
	for i, label := range labels {
		state := "todo"
		switch {
		case rank > i+1, status == orders.StatusDelivered:
			state = "done"
		case rank == i+1:
			state = "current"
		}
		steps[i] = timelineStep{Label: label, State: state}
	}
	return steps
}

// itemsSummary words the row's items: the count plus the first item.
func itemsSummary(items []orders.Item) string {
	if len(items) == 0 {
		return "No items"
	}
	noun := "items"
	if len(items) == 1 {
		noun = "item"
	}
	if name := items[0].Name; name != "" {
		return fmt.Sprintf("%d %s · %s", len(items), noun, name)
	}
	return fmt.Sprintf("%d %s", len(items), noun)
}

// receiptRows prices the stored lines through the orders package's own
// money math, so no float64 ever touches a price.
func receiptRows(items []orders.Item) []receiptRow {
	rows := make([]receiptRow, 0, len(items))
	for _, item := range items {
		cents, err := orders.ParsePrice(item.Price.String())
		if err != nil {
			cents = 0
		}
		line := orders.FormatCents(cents * int64(item.Qty))
		rows = append(rows, receiptRow{
			Name:  item.Name,
			Qty:   item.Qty,
			Price: inrMoney(item.Price.String()),
			Line:  inrMoney(line),
		})
	}
	return rows
}

// etaMinutes rounds one ETA up to whole minutes, floored at zero.
func etaMinutes(at, now time.Time) int {
	if left := at.Sub(now); left > 0 {
		return int((left + time.Minute - 1) / time.Minute)
	}
	return 0
}

// etaClock renders the ETA's clock time in the display zone, "7:45 pm".
func etaClock(at time.Time, zone *time.Location) string {
	return strings.ToLower(at.In(zone).Format("3:04 PM"))
}

// zone returns the display zone, UTC when unset.
func (s *Server) zone() *time.Location {
	if s.displayZone != nil {
		return s.displayZone
	}
	return time.UTC
}
