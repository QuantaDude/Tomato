package tracking

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/riders"
	"github.com/quantadude/tomato/internal/route"
)

// The SSE event names of section 8.
const (
	eventNameSnapshot = "snapshot"
	eventNameStatus   = "status"
	eventNameAssigned = "assigned"
	eventNameLocation = "location"
)

// positionEpsilon is the position change that counts as movement: about
// a metre, past the jitter of the geo store's 52-bit geohash.
const positionEpsilon = 1e-5

// Event is one rendered SSE event: the wire name, the JSON data and the
// status a status event carries (for terminal detection).
type Event struct {
	Name   string
	Data   []byte
	Status orders.Status
}

// Terminal reports whether the event ends the stream: a DELIVERED or
// CANCELLED status, or the snapshot of an order that is already over.
func (e Event) Terminal() bool {
	if e.Status != orders.StatusDelivered && e.Status != orders.StatusCancelled {
		return false
	}
	return e.Name == eventNameStatus || e.Name == eventNameSnapshot
}

// eventCore is the envelope every event shares (DECISIONS 48): the
// order it belongs to, the order's current status and the ETA triple,
// so a client can route and render an event without the snapshot.
type eventCore struct {
	OrderID    string     `json:"order_id"`
	Status     string     `json:"status"`
	ETA        *time.Time `json:"eta,omitempty"`
	ETASeconds *int64     `json:"eta_seconds,omitempty"`
	ETAMinutes *int64     `json:"eta_minutes,omitempty"`
}

// SnapshotEvent is the first event: the full order JSON, the assigned
// rider's live position and the current ETA.
type SnapshotEvent struct {
	Type string `json:"type"`
	eventCore
	Order orders.Order `json:"order"`
	Rider *LiveRider   `json:"rider,omitempty"`
}

// LiveRider is the assigned rider's last known position, the nested
// shape the snapshot and the location events share.
type LiveRider struct {
	RiderID string  `json:"rider_id"`
	Lat     float64 `json:"lat"`
	Lng     float64 `json:"lng"`
	Ts      int64   `json:"ts"`
}

// StatusEvent announces one committed transition.
type StatusEvent struct {
	Type string `json:"type"`
	eventCore
}

// AssignedEvent announces the rider the order went to.
type AssignedEvent struct {
	Type string `json:"type"`
	eventCore
	RiderID string `json:"rider_id"`
}

// LocationEvent carries the rider's position and the ETA it implies;
// the flat fields stay, and the position also rides nested in a rider
// object shaped like the snapshot's (DECISIONS 48).
type LocationEvent struct {
	Type string `json:"type"`
	eventCore
	RiderID string    `json:"rider_id"`
	Lat     float64   `json:"lat"`
	Lng     float64   `json:"lng"`
	Ts      int64     `json:"ts"`
	Rider   LiveRider `json:"rider"`
}

// Stream is one open connection's state: the last known order view, the
// rider's live position, and the dedup marks of what the client saw.
// All of it belongs to the consuming goroutine; only the queue locks.
type Stream struct {
	svc          *Service
	sub          *Subscriber
	order        orders.Order
	pickup       orders.Drop
	route        []route.Order
	pos          *riders.PingEvent
	done         bool
	lastStatus   orders.Status
	lastRider    *uuid.UUID
	lastLocation *riders.PingEvent
}

// Close unsubscribes the stream from the hub.
func (st *Stream) Close() { st.sub.Close() }

// Ready fires when the hub queued messages; Drain then converts them.
func (st *Stream) Ready() <-chan struct{} { return st.sub.Ready() }

// snapshotEvent renders the first event from the current view; it
// carries the status, so a terminal order's snapshot ends the stream.
func (st *Stream) snapshotEvent() (Event, error) {
	payload := SnapshotEvent{
		Type:      eventNameSnapshot,
		eventCore: st.envelope(string(st.order.Status)),
		Order:     st.order,
	}
	if st.pos != nil && st.order.AssignedRiderID != nil {
		payload.Rider = &LiveRider{
			RiderID: st.order.AssignedRiderID.String(),
			Lat:     st.pos.Lat,
			Lng:     st.pos.Lng,
			Ts:      st.pos.Ts,
		}
	}
	return render(eventNameSnapshot, st.order.Status, payload)
}

// Drain converts everything the hub queued into client events, folding
// each message into the view. Malformed messages are logged and skipped:
// the periodic Refresh re-reads the same state anyway.
func (st *Stream) Drain(ctx context.Context) []Event {
	var events []Event
	for _, msg := range st.sub.take() {
		switch {
		case msg.channel == orderChannel(st.order.ID):
			events = append(events, st.applyOrderMessage(ctx, msg.payload)...)
		case strings.HasPrefix(msg.channel, riders.ChannelPrefix):
			events = append(events, st.applyPing(ctx, msg.payload)...)
		}
	}
	return events
}

// Refresh re-reads the order and the rider position — the safety net for
// lost pub/sub (section 8) — and renders what changed since the last
// event the client saw.
func (st *Stream) Refresh(ctx context.Context) ([]Event, error) {
	if st.done {
		return nil, nil
	}
	order, err := st.svc.orders.Get(ctx, st.order.ID)
	if err != nil {
		return nil, err
	}
	pickup, err := st.svc.pickup(ctx, order.RestaurantID)
	if err != nil {
		return nil, err
	}
	st.order = order
	st.pickup = pickup
	st.refreshRoute(ctx, order)

	var events []Event
	if order.Status != st.lastStatus {
		events = append(events, st.applyStatus(ctx, string(order.Status))...)
	}
	if order.AssignedRiderID != nil &&
		(st.lastRider == nil || *st.lastRider != *order.AssignedRiderID) {
		events = append(events,
			st.applyAssignment(ctx, order.AssignedRiderID.String())...)
	}
	if pos := st.svc.position(ctx, order.AssignedRiderID); pos != nil {
		if st.lastLocation == nil || moved(st.lastLocation, pos) {
			events = append(events, st.locationEvent(*pos)...)
		}
	}
	return events, nil
}

// refreshRoute re-reads the rider's route while the view is live: the
// other order's events publish on its channel, so only a re-read
// teaches this order's ETA that the route changed (DECISIONS 61, 82).
func (st *Stream) refreshRoute(ctx context.Context, order orders.Order) {
	if order.AssignedRiderID == nil ||
		order.Status == orders.StatusDelivered || order.Status == orders.StatusCancelled {
		st.route = nil
		return
	}
	held, err := st.svc.riderRoute(ctx, order.AssignedRiderID)
	if err != nil {
		st.svc.log.Error("read the rider's route",
			"order_id", order.ID, "error", err)
		return
	}
	st.route = held
}

// applyOrderMessage folds one order-channel message into the view and
// renders the event it implies.
func (st *Stream) applyOrderMessage(ctx context.Context, payload []byte) []Event {
	var msg OrderMessage
	if err := json.Unmarshal(payload, &msg); err != nil {
		st.svc.log.Error("decode order message",
			"order_id", st.order.ID, "error", err)
		return nil
	}
	switch msg.Type {
	case messageTypeStatus:
		return st.applyStatus(ctx, msg.Status)
	case messageTypeAssigned:
		return st.applyAssignment(ctx, msg.RiderID)
	}
	st.svc.log.Warn("unknown order message type",
		"order_id", st.order.ID, "type", msg.Type)
	return nil
}

// applyStatus updates the view and renders a status event, skipping
// repeats, older-than-rendered statuses and unknown names, so the
// wire stays monotonic (DECISIONS 62).
func (st *Stream) applyStatus(ctx context.Context, status string) []Event {
	next := orders.Status(status)
	if orders.StatusRank(next) <= orders.StatusRank(st.lastStatus) {
		return nil
	}
	st.lastStatus = next
	st.order.Status = orders.Status(status)
	// the event's ETA chains the route, and only a fresh read knows
	// it: the view was last priced while the order was not picked up
	if next == orders.StatusPickedUp {
		st.refreshRoute(ctx, st.order)
	}
	event, err := render(eventNameStatus, st.order.Status, StatusEvent{
		Type:      eventNameStatus,
		eventCore: st.envelope(status),
	})
	if err != nil {
		st.svc.log.Error("render status event", "order_id", st.order.ID, "error", err)
		return nil
	}
	if event.Terminal() {
		st.done = true
	}
	return []Event{event}
}

// applyAssignment follows the new rider's ping channel and renders the
// assigned event, skipping assignments the client already saw.
func (st *Stream) applyAssignment(ctx context.Context, riderID string) []Event {
	id, err := uuid.Parse(riderID)
	if err != nil {
		st.svc.log.Error("assignment message carries a malformed rider id",
			"order_id", st.order.ID, "rider_id", riderID)
		return nil
	}
	if st.lastRider != nil && *st.lastRider == id {
		return nil
	}
	st.lastRider = &id
	st.order.AssignedRiderID = &id
	// the carried route prices this event's ETA: without the load a
	// batched order shows a solo ETA until the next periodic refresh
	st.refreshRoute(ctx, st.order)
	if err := st.sub.Add(ctx, riderChannel(id)); err != nil {
		st.svc.log.Error("follow the assigned rider", "rider_id", id, "error", err)
	}
	st.pos = st.svc.position(ctx, &id)
	// the assigned event carries no position, so this one is not seen
	// yet: the next re-read must still render it (the snapshot's rider
	// object, in contrast, the client has seen)
	event, err := render(eventNameAssigned, "", AssignedEvent{
		Type:      eventNameAssigned,
		eventCore: st.envelope(string(st.order.Status)),
		RiderID:   id.String(),
	})
	if err != nil {
		st.svc.log.Error("render assigned event", "order_id", st.order.ID, "error", err)
		return nil
	}
	return []Event{event}
}

// applyPing renders one rider ping as a location event, re-reading
// the carried stops first: the earlier order's delivery publishes on
// its own channel, so the ping is the only cue the route shortened.
func (st *Stream) applyPing(ctx context.Context, payload []byte) []Event {
	if st.order.AssignedRiderID == nil {
		return nil
	}
	var ping riders.PingEvent
	if err := json.Unmarshal(payload, &ping); err != nil {
		st.svc.log.Error("decode rider ping",
			"order_id", st.order.ID, "error", err)
		return nil
	}
	// the re-read may render a position from the geo store while the
	// same ping's pub/sub copy is still in flight; a stationary rider's
	// next ping is newer and still renders
	if st.lastLocation != nil && ping.Ts <= st.lastLocation.Ts &&
		!moved(st.lastLocation, &ping) {
		return nil
	}
	// the shared route may have changed since the last read: the other
	// order's events publish on its channel, not here
	if len(st.route) > 0 {
		st.refreshRoute(ctx, st.order)
	}
	return st.locationEvent(ping)
}

// locationEvent renders a position as the location event and adopts it
// as the stream's freshest position.
func (st *Stream) locationEvent(ping riders.PingEvent) []Event {
	if st.order.AssignedRiderID == nil {
		return nil
	}
	st.pos = &ping
	st.lastLocation = &ping
	flat := LiveRider{
		RiderID: st.order.AssignedRiderID.String(),
		Lat:     ping.Lat, Lng: ping.Lng, Ts: ping.Ts,
	}
	event, err := render(eventNameLocation, "", LocationEvent{
		Type:      eventNameLocation,
		eventCore: st.envelope(string(st.order.Status)),
		RiderID:   flat.RiderID,
		Lat:       flat.Lat,
		Lng:       flat.Lng,
		Ts:        flat.Ts,
		Rider:     flat,
	})
	if err != nil {
		st.svc.log.Error("render location event", "order_id", st.order.ID, "error", err)
		return nil
	}
	return []Event{event}
}

// etaFields prices the current view once and renders the ETA all three
// ways — the timestamp plus the numeric pair — so the fields on one
// event can never disagree; a terminal view carries none of them.
func (st *Stream) etaFields() (at *time.Time, seconds, minutes *int64) {
	now := time.Now()
	etaAt, ok := eta(st.order, st.pickup, st.pos, st.route, now)
	if !ok {
		return nil, nil, nil
	}
	s, m := etaNumeric(etaAt, now)
	return &etaAt, &s, &m
}

// envelope renders the half of every event the stream shares: the
// order it belongs to, the order's current status and the ETA triple.
func (st *Stream) envelope(status string) eventCore {
	etaAt, seconds, minutes := st.etaFields()
	return eventCore{
		OrderID:    st.order.ID.String(),
		Status:     status,
		ETA:        etaAt,
		ETASeconds: seconds,
		ETAMinutes: minutes,
	}
}

// moved reports a position change beyond geohash jitter, so a re-read of
// an unmoved rider does not re-render the same location.
func moved(from, to *riders.PingEvent) bool {
	return math.Abs(from.Lat-to.Lat) > positionEpsilon ||
		math.Abs(from.Lng-to.Lng) > positionEpsilon
}

// render marshals a payload into an Event.
func render(name string, status orders.Status, payload any) (Event, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return Event{}, fmt.Errorf("render %s event: %w", name, err)
	}
	return Event{Name: name, Data: data, Status: status}, nil
}
