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

// SnapshotEvent is the first event: the full order JSON, the assigned
// rider's live position and the current ETA.
type SnapshotEvent struct {
	Type       string       `json:"type"`
	Order      orders.Order `json:"order"`
	Rider      *LiveRider   `json:"rider,omitempty"`
	ETA        *time.Time   `json:"eta,omitempty"`
	ETASeconds *int64       `json:"eta_seconds,omitempty"`
	ETAMinutes *int64       `json:"eta_minutes,omitempty"`
}

// LiveRider is the assigned rider's last known position.
type LiveRider struct {
	RiderID string  `json:"rider_id"`
	Lat     float64 `json:"lat"`
	Lng     float64 `json:"lng"`
	Ts      int64   `json:"ts"`
}

// StatusEvent announces one committed transition.
type StatusEvent struct {
	Type       string     `json:"type"`
	OrderID    string     `json:"order_id"`
	Status     string     `json:"status"`
	ETA        *time.Time `json:"eta,omitempty"`
	ETASeconds *int64     `json:"eta_seconds,omitempty"`
	ETAMinutes *int64     `json:"eta_minutes,omitempty"`
}

// AssignedEvent announces the rider the order went to.
type AssignedEvent struct {
	Type       string     `json:"type"`
	OrderID    string     `json:"order_id"`
	RiderID    string     `json:"rider_id"`
	ETA        *time.Time `json:"eta,omitempty"`
	ETASeconds *int64     `json:"eta_seconds,omitempty"`
	ETAMinutes *int64     `json:"eta_minutes,omitempty"`
}

// LocationEvent carries the rider's position and the ETA it implies; the
// ETA moves as the rider moves.
type LocationEvent struct {
	Type       string     `json:"type"`
	OrderID    string     `json:"order_id"`
	RiderID    string     `json:"rider_id"`
	Lat        float64    `json:"lat"`
	Lng        float64    `json:"lng"`
	Ts         int64      `json:"ts"`
	ETA        *time.Time `json:"eta,omitempty"`
	ETASeconds *int64     `json:"eta_seconds,omitempty"`
	ETAMinutes *int64     `json:"eta_minutes,omitempty"`
}

// Stream is one open connection's state: the last known order view, the
// rider's live position, and the dedup marks of what the client saw.
// All of it belongs to the consuming goroutine; only the queue locks.
type Stream struct {
	svc          *Service
	sub          *Subscriber
	order        orders.Order
	pickup       orders.Drop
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
	etaAt, seconds, minutes := st.etaFields()
	payload := SnapshotEvent{
		Type: eventNameSnapshot, Order: st.order,
		ETA: etaAt, ETASeconds: seconds, ETAMinutes: minutes,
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
			events = append(events, st.applyPing(msg.payload)...)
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

	var events []Event
	if order.Status != st.lastStatus {
		events = append(events, st.applyStatus(string(order.Status))...)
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
		return st.applyStatus(msg.Status)
	case messageTypeAssigned:
		return st.applyAssignment(ctx, msg.RiderID)
	}
	st.svc.log.Warn("unknown order message type",
		"order_id", st.order.ID, "type", msg.Type)
	return nil
}

// applyStatus updates the view and renders a status event, skipping the
// statuses the client already saw (the snapshot may have raced a
// published event).
func (st *Stream) applyStatus(status string) []Event {
	if status == "" || orders.Status(status) == st.lastStatus {
		return nil
	}
	st.lastStatus = orders.Status(status)
	st.order.Status = orders.Status(status)
	etaAt, seconds, minutes := st.etaFields()
	event, err := render(eventNameStatus, st.order.Status, StatusEvent{
		Type:       eventNameStatus,
		OrderID:    st.order.ID.String(),
		Status:     status,
		ETA:        etaAt,
		ETASeconds: seconds,
		ETAMinutes: minutes,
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
	if err := st.sub.Add(ctx, riderChannel(id)); err != nil {
		st.svc.log.Error("follow the assigned rider", "rider_id", id, "error", err)
	}
	st.pos = st.svc.position(ctx, &id)
	st.lastLocation = st.pos
	etaAt, seconds, minutes := st.etaFields()
	event, err := render(eventNameAssigned, "", AssignedEvent{
		Type:       eventNameAssigned,
		OrderID:    st.order.ID.String(),
		RiderID:    id.String(),
		ETA:        etaAt,
		ETASeconds: seconds,
		ETAMinutes: minutes,
	})
	if err != nil {
		st.svc.log.Error("render assigned event", "order_id", st.order.ID, "error", err)
		return nil
	}
	return []Event{event}
}

// applyPing renders one rider ping as a location event.
func (st *Stream) applyPing(payload []byte) []Event {
	if st.order.AssignedRiderID == nil {
		return nil
	}
	var ping riders.PingEvent
	if err := json.Unmarshal(payload, &ping); err != nil {
		st.svc.log.Error("decode rider ping",
			"order_id", st.order.ID, "error", err)
		return nil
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
	etaAt, seconds, minutes := st.etaFields()
	event, err := render(eventNameLocation, "", LocationEvent{
		Type:       eventNameLocation,
		OrderID:    st.order.ID.String(),
		RiderID:    st.order.AssignedRiderID.String(),
		Lat:        ping.Lat,
		Lng:        ping.Lng,
		Ts:         ping.Ts,
		ETA:        etaAt,
		ETASeconds: seconds,
		ETAMinutes: minutes,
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
	etaAt, ok := eta(st.order, st.pickup, st.pos, now)
	if !ok {
		return nil, nil, nil
	}
	s, m := etaNumeric(etaAt, now)
	return &etaAt, &s, &m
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
