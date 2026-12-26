package tracking

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/riders"
	"github.com/quantadude/tomato/internal/route"
)

// newTestService builds a service over the test Redis only: the stream
// paths under test here never touch Postgres.
func newTestService(t *testing.T) *Service {
	t.Helper()
	return NewService(nil, openTestRedis(t), nil)
}

// orderChannelMessage renders a message the way the publish side does.
func orderChannelMessage(t *testing.T, msg OrderMessage) []byte {
	t.Helper()
	payload, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("encode order message: %v", err)
	}
	return payload
}

// newTestStream opens a stream whose view is pinned by hand: order
// READY, the given rider, pickup and drop on the same meridian.
func newTestStream(t *testing.T, svc *Service, riderID uuid.UUID, lastRider bool) *Stream {
	t.Helper()
	ctx := context.Background()
	sub, err := svc.hub.Subscribe(ctx, orderChannel(testOrderID))
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(sub.Close)
	stream := &Stream{
		svc: svc,
		sub: sub,
		order: orders.Order{
			ID:              testOrderID,
			Status:          orders.StatusReady,
			AssignedRiderID: &riderID,
			DeliveryLat:     28.60 + meridianDegrees(3000),
			DeliveryLng:     77.20,
			CreatedAt:       time.Now(),
		},
		pickup:     orders.Drop{Lat: 28.60, Lng: 77.20},
		lastStatus: orders.StatusReady,
	}
	if lastRider {
		stream.lastRider = &riderID
	}
	return stream
}

var testOrderID = uuid.MustParse("00000000-0000-4000-8000-000000000aaa")

// pushOrder and pushPing feed the stream's queue the way the hub would.
func pushOrder(t *testing.T, stream *Stream, msg OrderMessage) {
	t.Helper()
	stream.sub.queue.push(message{
		channel: orderChannel(stream.order.ID), payload: orderChannelMessage(t, msg)})
}

func pushPing(t *testing.T, stream *Stream, ping riders.PingEvent) {
	t.Helper()
	payload, err := json.Marshal(ping)
	if err != nil {
		t.Fatalf("encode ping: %v", err)
	}
	stream.sub.queue.push(message{
		channel: riderChannel(*stream.order.AssignedRiderID), payload: payload})
}

// TestStreamNeverRendersAStatusOlderThanTheLast pins the monotonic
// filter (DECISIONS 62): a late older publish must never regress the
// client's view, and unknown status names never render.
func TestStreamNeverRendersAStatusOlderThanTheLast(t *testing.T) {
	svc := newTestService(t)
	stream := newTestStream(t, svc, uuid.New(), true) // READY, lastStatus READY

	// the queue holds the newer status first, then a late older copy
	pushOrder(t, stream, OrderMessage{Type: messageTypeStatus, Status: "PICKED_UP"})
	pushOrder(t, stream, OrderMessage{Type: messageTypeStatus, Status: "ACCEPTED"})
	events := stream.Drain(context.Background())
	if len(events) != 1 || events[0].Name != eventNameStatus {
		t.Fatalf("the out-of-order pair produced %v, want only PICKED_UP", events)
	}
	var payload StatusEvent
	if err := json.Unmarshal(events[0].Data, &payload); err != nil {
		t.Fatalf("decode status event: %v", err)
	}
	if payload.Status != "PICKED_UP" {
		t.Fatalf("status event = %s, want PICKED_UP", payload.Status)
	}

	// an unknown name renders nothing, whatever order it arrives in
	pushOrder(t, stream, OrderMessage{Type: messageTypeStatus, Status: "SHIPPED"})
	if events := stream.Drain(context.Background()); len(events) != 0 {
		t.Fatalf("an unknown status produced %v, want nothing", events)
	}

	// a genuinely later status still renders, and still ends the stream
	pushOrder(t, stream, OrderMessage{Type: messageTypeStatus, Status: "DELIVERED"})
	events = stream.Drain(context.Background())
	if len(events) != 1 || events[0].Name != eventNameStatus {
		t.Fatalf("DELIVERED produced %v, want one status event", events)
	}
	if !events[0].Terminal() || !stream.done {
		t.Fatal("the stream did not end on the DELIVERED status")
	}
}

func TestStreamDeduplicatesStatuses(t *testing.T) {
	svc := newTestService(t)
	rider := uuid.New()
	stream := newTestStream(t, svc, rider, true)

	pushOrder(t, stream, OrderMessage{Type: messageTypeStatus, Status: "READY"})
	if events := stream.Drain(context.Background()); len(events) != 0 {
		t.Fatalf("a duplicate READY status produced %v", events)
	}

	pushOrder(t, stream, OrderMessage{Type: messageTypeStatus, Status: "PICKED_UP"})
	events := stream.Drain(context.Background())
	if len(events) != 1 || events[0].Name != eventNameStatus {
		t.Fatalf("PICKED_UP produced %v, want one status event", events)
	}
	var payload StatusEvent
	if err := json.Unmarshal(events[0].Data, &payload); err != nil {
		t.Fatalf("decode status event: %v", err)
	}
	if payload.Status != "PICKED_UP" || payload.ETA == nil {
		t.Fatalf("status event = %+v, want PICKED_UP with an ETA", payload)
	}
	if events[0].Status != orders.StatusPickedUp {
		t.Fatalf("event status = %s, want PICKED_UP", events[0].Status)
	}
}

func TestStreamAssignmentFollowsTheRiderAndPricesTheETA(t *testing.T) {
	svc := newTestService(t)
	stream := newTestStream(t, svc, uuid.New(), true)
	rider := uuid.New()
	stream.order.AssignedRiderID = nil

	pushOrder(t, stream, OrderMessage{
		Type: messageTypeAssigned, RiderID: rider.String()})
	events := stream.Drain(context.Background())
	if len(events) != 1 || events[0].Name != eventNameAssigned {
		t.Fatalf("assignment produced %v, want one assigned event", events)
	}
	var payload AssignedEvent
	if err := json.Unmarshal(events[0].Data, &payload); err != nil {
		t.Fatalf("decode assigned event: %v", err)
	}
	if payload.RiderID != rider.String() || payload.ETA == nil {
		t.Fatalf("assigned event = %+v, want the rider and an ETA", payload)
	}

	// the stream now follows the rider's ping channel: a ping arrives
	// as a location event whose ETA shrinks as the rider approaches
	// the pickup (a READY order prices rider-to-restaurant first)
	pushPing(t, stream, riders.PingEvent{
		Lat: 28.60 - meridianDegrees(1000), Lng: 77.20, Ts: 1})
	far := stream.Drain(context.Background())
	if len(far) != 1 || far[0].Name != eventNameLocation {
		t.Fatalf("the first ping produced %v, want one location event", far)
	}
	var farPayload LocationEvent
	if err := json.Unmarshal(far[0].Data, &farPayload); err != nil {
		t.Fatalf("decode location event: %v", err)
	}

	pushPing(t, stream, riders.PingEvent{
		Lat: 28.60 - meridianDegrees(100), Lng: 77.20, Ts: 2})
	near := stream.Drain(context.Background())
	if len(near) != 1 {
		t.Fatalf("the second ping produced %v, want one location event", near)
	}
	var nearPayload LocationEvent
	if err := json.Unmarshal(near[0].Data, &nearPayload); err != nil {
		t.Fatalf("decode location event: %v", err)
	}
	if nearPayload.ETA == nil || farPayload.ETA == nil {
		t.Fatal("a location event is missing its ETA")
	}
	if !nearPayload.ETA.Before(*farPayload.ETA) {
		t.Fatalf("the ETA did not shrink as the rider moved closer: %s then %s",
			farPayload.ETA.Format(time.RFC3339), nearPayload.ETA.Format(time.RFC3339))
	}

	// a repeated assignment renders nothing
	pushOrder(t, stream, OrderMessage{
		Type: messageTypeAssigned, RiderID: rider.String()})
	if events := stream.Drain(context.Background()); len(events) != 0 {
		t.Fatalf("a repeated assignment produced %v", events)
	}
}

// TestLocationEventsETAShrinksTowardTheDrop pins the hardening rule: as
// the rider closes on the drop, every location event's eta_seconds is
// strictly smaller than the previous one, and the arrival floors at 0.
func TestLocationEventsETAShrinksTowardTheDrop(t *testing.T) {
	svc := newTestService(t)
	stream := newTestStream(t, svc, uuid.New(), true)
	// the food is with the rider: PICKED_UP prices rider-to-drop only
	stream.order.Status = orders.StatusPickedUp
	stream.lastStatus = orders.StatusPickedUp

	previous := int64(math.MaxInt64)
	for _, metres := range []float64{2000, 1000, 0} {
		pushPing(t, stream, riders.PingEvent{
			Lat: stream.order.DeliveryLat - meridianDegrees(metres), Lng: 77.20, Ts: 1})
		events := stream.Drain(context.Background())
		if len(events) != 1 || events[0].Name != eventNameLocation {
			t.Fatalf("the ping %v m from the drop produced %v, want one location event",
				metres, events)
		}
		var payload LocationEvent
		if err := json.Unmarshal(events[0].Data, &payload); err != nil {
			t.Fatalf("decode location event: %v", err)
		}
		if payload.ETASeconds == nil || payload.ETAMinutes == nil {
			t.Fatalf("the event %v m from the drop carries no numeric ETA: %s",
				metres, events[0].Data)
		}
		if *payload.ETASeconds >= previous {
			t.Fatalf("eta_seconds did not strictly decrease toward the drop: %d then %d",
				previous, *payload.ETASeconds)
		}
		previous = *payload.ETASeconds
		if want := (*payload.ETASeconds + 59) / 60; *payload.ETAMinutes != want {
			t.Fatalf("eta_minutes = %d, want ceil of %d seconds", *payload.ETAMinutes, *payload.ETASeconds)
		}
	}
	if previous != 0 {
		t.Fatalf("the arrival ping still left %d seconds of ETA", previous)
	}
}

// TestLocationEventsCountTheCarriedStops pins the second customer's
// view (section 8, DECISIONS 61): a rider carrying an earlier order
// chains that drop into the ETA, promising the detour, not the direct leg.
func TestLocationEventsCountTheCarriedStops(t *testing.T) {
	svc := newTestService(t)
	newPickedUpStream := func() *Stream {
		stream := newTestStream(t, svc, uuid.New(), true)
		stream.order.Status = orders.StatusPickedUp
		stream.lastStatus = orders.StatusPickedUp
		return stream
	}

	direct := newPickedUpStream()
	carrying := newPickedUpStream()
	// the earlier drop sits 1 km behind the rider: the detour through it
	// adds 2 km over the direct 3 km leg to this order's drop
	carrying.route = []route.Order{
		{
			ID:       uuid.New(),
			Pickup:   route.Point{Lat: 28.60, Lng: 77.20},
			Drop:     route.Point{Lat: 28.60 - meridianDegrees(1000), Lng: 77.20},
			PickedUp: true,
			Seq:      time.Now().Add(-time.Minute),
		},
		{
			ID:       testOrderID,
			Pickup:   route.Point{Lat: 28.60, Lng: 77.20},
			Drop:     route.Point{Lat: 28.60 + meridianDegrees(3000), Lng: 77.20},
			PickedUp: true,
			Seq:      time.Now(),
		},
	}

	readLocation := func(stream *Stream) LocationEvent {
		t.Helper()
		pushPing(t, stream, riders.PingEvent{Lat: 28.60, Lng: 77.20, Ts: 1})
		events := stream.Drain(context.Background())
		if len(events) != 1 || events[0].Name != eventNameLocation {
			t.Fatalf("the ping produced %v, want one location event", events)
		}
		var payload LocationEvent
		if err := json.Unmarshal(events[0].Data, &payload); err != nil {
			t.Fatalf("decode location event: %v", err)
		}
		if payload.ETA == nil {
			t.Fatalf("the location event carries no ETA: %s", events[0].Data)
		}
		return payload
	}

	directEvent := readLocation(direct)
	carryingEvent := readLocation(carrying)
	if !carryingEvent.ETA.After(*directEvent.ETA) {
		t.Fatalf("the carrying rider's ETA %s does not count the earlier stop (direct %s)",
			carryingEvent.ETA.Format(time.RFC3339), directEvent.ETA.Format(time.RFC3339))
	}
	want := time.Duration(travelSeconds(2000)) * time.Second
	if diff := carryingEvent.ETA.Sub(*directEvent.ETA); diff < want-time.Second || diff > want+time.Second {
		t.Fatalf("the detour added %s of ETA, want the 2 km detour leg %s", diff, want)
	}
}

// TestLocationEventsCountTheBatchedRouteBeforePickup: an assigned
// order not yet picked up still prices its ETA through the shared route
// (DECISIONS 82 replaces decision 61's single-order view).
func TestLocationEventsCountTheBatchedRouteBeforePickup(t *testing.T) {
	svc := newTestService(t)
	rider := uuid.New()

	solo := newTestStream(t, svc, rider, true)
	solo.route = []route.Order{{
		ID:     testOrderID,
		Pickup: route.Point{Lat: 28.60, Lng: 77.20},
		Drop:   route.Point{Lat: 28.60 + meridianDegrees(3000), Lng: 77.20},
	}}

	batched := newTestStream(t, svc, rider, true)
	batched.route = []route.Order{
		{
			ID:     uuid.New(),
			Pickup: route.Point{Lat: 28.60, Lng: 77.20},
			Drop:   route.Point{Lat: 28.60 - meridianDegrees(1000), Lng: 77.20},
			Seq:    time.Now().Add(-time.Minute),
		},
		{
			ID:     testOrderID,
			Pickup: route.Point{Lat: 28.60, Lng: 77.20},
			Drop:   route.Point{Lat: 28.60 + meridianDegrees(3000), Lng: 77.20},
			Seq:    time.Now(),
		},
	}

	readLocation := func(stream *Stream) *time.Time {
		t.Helper()
		pushPing(t, stream, riders.PingEvent{Lat: 28.60, Lng: 77.20, Ts: 1})
		events := stream.Drain(context.Background())
		if len(events) != 1 || events[0].Name != eventNameLocation {
			t.Fatalf("the ping produced %v, want one location event", events)
		}
		var payload LocationEvent
		if err := json.Unmarshal(events[0].Data, &payload); err != nil {
			t.Fatalf("decode location event: %v", err)
		}
		return payload.ETA
	}

	soloETA := readLocation(solo)
	batchedETA := readLocation(batched)
	if soloETA == nil || batchedETA == nil {
		t.Fatal("a location event carried no ETA")
	}
	// the other order's pickup sits on the route and its drop comes
	// first: the detour adds the 1 km down and the extra 1 km back up
	want := time.Duration(travelSeconds(2000)) * time.Second
	if diff := batchedETA.Sub(*soloETA); diff < want-time.Second || diff > want+time.Second {
		t.Fatalf("the batched ETA adds %s over the solo one, want the 1 km detour leg %s", diff, want)
	}
}

// TestEveryEventCarriesTheEnvelope pins the hardening contract: every
// event carries top-level order_id, status and the ETA triple, and the
// location event nests the rider the way the snapshot does.
func TestEveryEventCarriesTheEnvelope(t *testing.T) {
	svc := newTestService(t)
	rider := uuid.New()
	stream := newTestStream(t, svc, rider, true)

	// the snapshot of an assigned rider with a live position carries
	// the envelope plus the nested rider object
	stream.pos = &riders.PingEvent{Lat: 28.60, Lng: 77.20, Ts: 7}
	snapshot, err := stream.snapshotEvent()
	if err != nil {
		t.Fatalf("render snapshot: %v", err)
	}
	snapshotTop := topLevelKeys(t, snapshot.Data)
	for _, key := range []string{"order_id", "status", "eta", "eta_seconds", "eta_minutes", "order", "rider"} {
		if _, ok := snapshotTop[key]; !ok {
			t.Fatalf("the snapshot has no top-level %q: %s", key, snapshot.Data)
		}
	}
	if snapshotTop["order_id"] != testOrderID.String() {
		t.Fatalf("snapshot order_id = %v, want %s", snapshotTop["order_id"], testOrderID)
	}
	if snapshotTop["status"] != string(orders.StatusReady) {
		t.Fatalf("snapshot status = %v, want READY", snapshotTop["status"])
	}

	// the status event keeps its own fields and gains the ETA pair
	pushOrder(t, stream, OrderMessage{Type: messageTypeStatus, Status: "PICKED_UP"})
	statusEvents := stream.Drain(context.Background())
	if len(statusEvents) != 1 {
		t.Fatalf("PICKED_UP produced %v, want one status event", statusEvents)
	}
	statusTop := topLevelKeys(t, statusEvents[0].Data)
	for _, key := range []string{"order_id", "status", "eta", "eta_seconds", "eta_minutes"} {
		if _, ok := statusTop[key]; !ok {
			t.Fatalf("the status event has no top-level %q: %s", key, statusEvents[0].Data)
		}
	}
	if statusTop["order_id"] != testOrderID.String() || statusTop["status"] != "PICKED_UP" {
		t.Fatalf("status envelope = %v/%v, want the order and PICKED_UP",
			statusTop["order_id"], statusTop["status"])
	}

	// the location event keeps its flat fields and nests the rider
	pushPing(t, stream, riders.PingEvent{Lat: 28.601, Lng: 77.201, Ts: 9})
	locationEvents := stream.Drain(context.Background())
	if len(locationEvents) != 1 {
		t.Fatalf("the ping produced %v, want one location event", locationEvents)
	}
	var location LocationEvent
	if err := json.Unmarshal(locationEvents[0].Data, &location); err != nil {
		t.Fatalf("decode location event: %v", err)
	}
	if location.RiderID != rider.String() || location.OrderID != testOrderID.String() ||
		location.Status != "PICKED_UP" {
		t.Fatalf("location envelope = %+v, want the rider, the order and PICKED_UP", location)
	}
	if location.Lat != 28.601 || location.Lng != 77.201 || location.Ts != 9 {
		t.Fatalf("the flat position fields moved: %+v", location)
	}
	// the nested rider mirrors the flat fields, snapshot-shaped
	if location.Rider.RiderID != rider.String() || location.Rider.Lat != 28.601 ||
		location.Rider.Lng != 77.201 || location.Rider.Ts != 9 {
		t.Fatalf("the nested rider = %+v, want the same position flat", location.Rider)
	}

	// the assigned event names its rider beside the envelope
	other := uuid.New()
	pushOrder(t, stream, OrderMessage{Type: messageTypeAssigned, RiderID: other.String()})
	assignedEvents := stream.Drain(context.Background())
	if len(assignedEvents) != 1 {
		t.Fatalf("the assignment produced %v, want one assigned event", assignedEvents)
	}
	var assigned AssignedEvent
	if err := json.Unmarshal(assignedEvents[0].Data, &assigned); err != nil {
		t.Fatalf("decode assigned event: %v", err)
	}
	if assigned.RiderID != other.String() || assigned.OrderID != testOrderID.String() ||
		assigned.Status != "PICKED_UP" {
		t.Fatalf("assigned envelope = %+v, want the new rider and the order", assigned)
	}

	// a terminal status carries the envelope but promises no ETA
	pushOrder(t, stream, OrderMessage{Type: messageTypeStatus, Status: "DELIVERED"})
	terminalEvents := stream.Drain(context.Background())
	if len(terminalEvents) != 1 {
		t.Fatalf("DELIVERED produced %v, want one status event", terminalEvents)
	}
	terminalTop := topLevelKeys(t, terminalEvents[0].Data)
	for _, key := range []string{"order_id", "status"} {
		if _, ok := terminalTop[key]; !ok {
			t.Fatalf("the terminal event has no top-level %q: %s", key, terminalEvents[0].Data)
		}
	}
	for _, key := range []string{"eta", "eta_seconds", "eta_minutes"} {
		if _, ok := terminalTop[key]; ok {
			t.Fatalf("the terminal event still promises %q: %s", key, terminalEvents[0].Data)
		}
	}
}

// topLevelKeys decodes one event's JSON into its top-level members, so
// the tests can assert where a field sits, not just that it exists.
func topLevelKeys(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var top map[string]any
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatalf("decode event data: %v (%s)", err, data)
	}
	return top
}

// TestStreamSkipsAPingTheClientAlreadySaw pins the overlap dedup: a
// ping the re-read already rendered must not render twice, while a
// stationary rider's next ping is newer and still renders.
func TestStreamSkipsAPingTheClientAlreadySaw(t *testing.T) {
	svc := newTestService(t)
	stream := newTestStream(t, svc, uuid.New(), true)

	seen := riders.PingEvent{Lat: 28.60, Lng: 77.20, Ts: 10}
	stream.lastLocation = &seen

	pushPing(t, stream, seen)
	if events := stream.Drain(context.Background()); len(events) != 0 {
		t.Fatalf("an already-seen ping rendered %v, want nothing", events)
	}

	pushPing(t, stream, riders.PingEvent{Lat: 28.60, Lng: 77.20, Ts: 15})
	if events := stream.Drain(context.Background()); len(events) != 1 ||
		events[0].Name != eventNameLocation {
		t.Fatalf("the stationary rider's newer ping rendered %v, want one location", events)
	}

	pushPing(t, stream, riders.PingEvent{Lat: 28.61, Lng: 77.20, Ts: 15})
	if events := stream.Drain(context.Background()); len(events) != 1 ||
		events[0].Name != eventNameLocation {
		t.Fatalf("the same-second moved ping rendered %v, want one location", events)
	}
}

func TestStreamClosesOnTerminalStatus(t *testing.T) {
	svc := newTestService(t)
	stream := newTestStream(t, svc, uuid.New(), true)

	pushOrder(t, stream, OrderMessage{Type: messageTypeStatus, Status: "DELIVERED"})
	events := stream.Drain(context.Background())
	if len(events) != 1 {
		t.Fatalf("DELIVERED produced %v, want one status event", events)
	}
	if !events[0].Terminal() {
		t.Fatal("the DELIVERED status event is not terminal")
	}
	if !stream.done {
		t.Fatal("the stream was not marked done")
	}
	if events, err := stream.Refresh(context.Background()); err != nil || len(events) != 0 {
		t.Fatalf("Refresh after terminal produced %v (%v), want nothing", events, err)
	}
}

func TestStreamSkipsMalformedMessages(t *testing.T) {
	svc := newTestService(t)
	stream := newTestStream(t, svc, uuid.New(), true)

	stream.sub.queue.push(message{
		channel: orderChannel(stream.order.ID), payload: []byte("not json")})
	pushOrder(t, stream, OrderMessage{Type: "unknown-kind"})
	if events := stream.Drain(context.Background()); len(events) != 0 {
		t.Fatalf("malformed messages produced %v", events)
	}

	// the queue still works afterwards
	pushOrder(t, stream, OrderMessage{Type: messageTypeStatus, Status: "PICKED_UP"})
	if events := stream.Drain(context.Background()); len(events) != 1 {
		t.Fatalf("a good message after bad ones produced %v", events)
	}
}

// TestServicePositionReadsTheLocationStore pins the snapshot's position
// source: the geo entry for coordinates, riders:seen for the timestamp.
func TestServicePositionReadsTheLocationStore(t *testing.T) {
	svc := newTestService(t)
	rider := uuid.New()
	if err := riders.Ping(context.Background(), svc.redis,
		rider.String(), 28.61, 77.20); err != nil {
		t.Fatalf("ping rider: %v", err)
	}

	pos := svc.position(context.Background(), &rider)
	if pos == nil {
		t.Fatal("position returned nil for an online rider")
	}
	// the geo store rounds through a geohash: compare past that jitter
	if math.Abs(pos.Lat-28.61) > positionEpsilon || math.Abs(pos.Lng-77.20) > positionEpsilon {
		t.Fatalf("position = %+v, want the pinged coordinates", pos)
	}
	if pos.Ts == 0 || time.Now().Unix()-pos.Ts > 5 {
		t.Fatalf("position ts = %d, want the ping's unix time", pos.Ts)
	}

	unknown := uuid.New()
	if pos := svc.position(context.Background(), &unknown); pos != nil {
		t.Fatalf("position for a rider who never pinged = %+v, want nil", pos)
	}
	if pos := svc.position(context.Background(), nil); pos != nil {
		t.Fatalf("position without a rider = %+v, want nil", pos)
	}
}
