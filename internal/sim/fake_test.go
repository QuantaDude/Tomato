package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPI is an in-memory Tomato that misbehaves on purpose: the tests
// drive a whole engine against it and prove the exit code is 1.
type fakeAPI struct {
	server *httptest.Server

	mu    sync.Mutex
	near  pointArg
	seq   int
	byID  map[string]*fakeOrder
	byKey map[string]string
	offer map[string]*fakeOffer

	webhooksSeen int

	// behaviours under test
	hangFirstWebhook bool
	lostDispatchSeq  int    // this order's READY creates no offer
	neverTerminal    bool   // SSE streams never send DELIVERED, never close
	hangReadOrderID  string // this order's GET reads never answer
	hangTrack        bool   // the track endpoint never answers at all
}

type fakeOrder struct {
	id       string
	seq      int
	status   string
	assigned string
}

type fakeOffer struct {
	id      string
	orderID string
	riderID string
	taken   bool
}

func newFakeAPI() *fakeAPI {
	f := &fakeAPI{
		byID:            map[string]*fakeOrder{},
		byKey:           map[string]string{},
		offer:           map[string]*fakeOffer{},
		lostDispatchSeq: -1,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/eval/actors", f.handleActors)
	mux.HandleFunc("POST /api/orders", f.handleCreate)
	mux.HandleFunc("POST /api/payments/webhook", f.handleWebhook)
	mux.HandleFunc("POST /api/orders/{id}/status", f.handleStatus)
	mux.HandleFunc("GET /api/orders/{id}", f.handleGet)
	mux.HandleFunc("GET /api/orders/{id}/track", f.handleTrack)
	mux.HandleFunc("POST /api/riders/{id}/location", f.handlePing)
	mux.HandleFunc("GET /api/riders/{id}/offers", f.handleOffers)
	mux.HandleFunc("POST /api/riders/{id}/offers/{offerID}/accept", f.handleAccept)
	f.server = httptest.NewServer(mux)
	return f
}

// drain keeps the connection reusable; the bodies are not read.
func drain(r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
}

func (f *fakeAPI) handleActors(w http.ResponseWriter, r *http.Request) {
	var req actorsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(400)
		return
	}
	f.mu.Lock()
	f.near = *req.Near
	f.mu.Unlock()
	respond(w, map[string]any{
		"riders":      actorsOf("rider", req.Riders),
		"restaurants": actorsOf("restaurant", req.Restaurants),
		"customers":   actorsOf("customer", req.Customers),
	})
}

func actorsOf(kind string, n int) []Actor {
	out := make([]Actor, n)
	for i := range n {
		out[i] = Actor{ID: fmt.Sprintf("%s-%d", kind, i), Token: fmt.Sprintf("tok-%s-%d", kind, i)}
	}
	return out
}

func (f *fakeAPI) handleCreate(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	f.mu.Lock()
	defer f.mu.Unlock()
	if id, ok := f.byKey[key]; ok {
		w.WriteHeader(201) // the idempotent replay answers the same order id
		respond(w, f.orderBody(f.byID[id]))
		return
	}
	id := fmt.Sprintf("order-%d", f.seq)
	order := &fakeOrder{id: id, seq: f.seq, status: "PLACED"}
	f.seq++
	f.byID[id] = order
	f.byKey[key] = id
	w.WriteHeader(201)
	respond(w, f.orderBody(order))
}

// orderBody is the OrderView slice the simulator decodes.
func (f *fakeAPI) orderBody(order *fakeOrder) map[string]any {
	var assigned any
	if order.assigned != "" {
		assigned = order.assigned
	}
	return map[string]any{
		"id": order.id, "status": order.status, "payment_status": "PAID",
		"total":        "18.50",
		"delivery_lat": f.near.Lat, "delivery_lng": f.near.Lng,
		"assigned_rider_id": assigned,
	}
}

func (f *fakeAPI) handleWebhook(w http.ResponseWriter, r *http.Request) {
	drain(r)
	f.mu.Lock()
	first := f.webhooksSeen == 0
	f.webhooksSeen++
	f.mu.Unlock()
	if f.hangFirstWebhook && first {
		// no response ever: only the client's own deadline can end it
		<-r.Context().Done()
		return
	}
	respond(w, map[string]string{"status": "ok"})
}

func (f *fakeAPI) handleStatus(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(400)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	order := f.byID[r.PathValue("id")]
	if order == nil {
		w.WriteHeader(404)
		return
	}
	order.status = body.Status
	if body.Status == "READY" && order.seq != f.lostDispatchSeq {
		// the dispatch: rider-0 is the only rider, so it gets the offer
		f.offer[fmt.Sprintf("offer-%d", order.seq)] = &fakeOffer{
			id: fmt.Sprintf("offer-%d", order.seq), orderID: order.id, riderID: "rider-0"}
	}
	respond(w, map[string]string{"status": order.status})
}

func (f *fakeAPI) handleGet(w http.ResponseWriter, r *http.Request) {
	drain(r)
	if r.PathValue("id") == f.hangReadOrderID {
		// no response ever: the sweep's read must time out and fail
		<-r.Context().Done()
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	order := f.byID[r.PathValue("id")]
	if order == nil {
		w.WriteHeader(404)
		return
	}
	respond(w, f.orderBody(order))
}

func (f *fakeAPI) handleTrack(w http.ResponseWriter, r *http.Request) {
	if f.hangTrack {
		// not one byte comes back: only the client's own cancel ends it
		<-r.Context().Done()
		return
	}
	id := r.PathValue("id")
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	writeEvent(w, flusher, "snapshot", f.statusOf(id))
	for {
		if r.Context().Err() != nil {
			return
		}
		if f.neverTerminal {
			// heartbeats forever: no DELIVERED, no close
			time.Sleep(50 * time.Millisecond)
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
			continue
		}
		time.Sleep(10 * time.Millisecond)
		if status := f.statusOf(id); status == "DELIVERED" || status == "CANCELLED" {
			writeEvent(w, flusher, "status", status)
			return
		}
	}
}

func (f *fakeAPI) statusOf(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if order := f.byID[id]; order != nil {
		return order.status
	}
	return "PLACED"
}

func writeEvent(w http.ResponseWriter, flusher http.Flusher, event, status string) {
	fmt.Fprintf(w, "event: %s\ndata: {\"status\":\"%s\"}\n\n", event, status)
	flusher.Flush()
}

func (f *fakeAPI) handlePing(w http.ResponseWriter, r *http.Request) {
	drain(r)
	w.WriteHeader(204)
}

func (f *fakeAPI) handleOffers(w http.ResponseWriter, r *http.Request) {
	drain(r)
	f.mu.Lock()
	defer f.mu.Unlock()
	riderID := r.PathValue("id")
	offers := make([]map[string]any, 0)
	for _, offer := range f.offer {
		if offer.riderID == riderID && !offer.taken {
			offers = append(offers, map[string]any{
				"offer_id":   offer.id,
				"order_id":   offer.orderID,
				"expires_at": time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
				"pickup":     map[string]float64{"lat": f.near.Lat, "lng": f.near.Lng},
			})
		}
	}
	respond(w, map[string]any{"offers": offers})
}

func (f *fakeAPI) handleAccept(w http.ResponseWriter, r *http.Request) {
	drain(r)
	f.mu.Lock()
	defer f.mu.Unlock()
	offer := f.offer[r.PathValue("offerID")]
	if offer == nil || offer.taken || offer.riderID != r.PathValue("id") {
		w.WriteHeader(404)
		return
	}
	offer.taken = true
	if order := f.byID[offer.orderID]; order != nil {
		order.assigned = offer.riderID
	}
	respond(w, map[string]string{"status": "accepted"})
}

func respond(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

// driveFake runs one whole engine against the fake with the production
// knobs shrunk and every injection off, so the behaviour under test is
// the only thing that can fail the run.
func driveFake(t *testing.T, fake *fakeAPI, sse int, mutate func(*engine)) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var out bytes.Buffer
	e := newEngine(Config{
		BaseURL: fake.server.URL, Riders: 1, Orders: 2,
		Duration: 200 * time.Millisecond, Capacity: 2,
		Restaurants: 1, Customers: 1,
		IgnoreRate: 0, LateRate: 0, SSE: sse,
		WebhookSecret: "test-secret",
	}, &out, 42)
	e.pingFloor, e.pingSpread = 15*time.Millisecond, 10*time.Millisecond
	e.offerPoll = 50 * time.Millisecond
	e.followGrace = 1 * time.Second
	e.settleDelay = 200 * time.Millisecond
	e.sweepWindow = 5 * time.Second
	e.client.timeout = 250 * time.Millisecond
	e.doubleCreateShare, e.doubleAcceptShare = 0, 0
	e.replayWebhookShare, e.badSignatureShare = 0, 0
	// the goroutine count is process-wide: engines share the test
	// binary's goroutines here, so the leak check cannot run in-process
	e.goroutineSlack = 1 << 30
	if mutate != nil {
		mutate(e)
	}
	exit := e.run(ctx)
	return exit, out.String()
}

// The control: a well-behaved fake answers the whole flow, so the run
// must PASS — otherwise the FAIL proofs below prove nothing.
func TestEnginePassesAgainstBehavedFake(t *testing.T) {
	t.Parallel()
	fake := newFakeAPI()
	defer fake.server.Close()

	exit, output := driveFake(t, fake, 1, nil)
	if exit != 0 {
		t.Fatalf("exit = %d, want 0 against the behaved fake\n%s", exit, output)
	}
	if !strings.Contains(output, "PASS") {
		t.Fatalf("report has no PASS line:\n%s", output)
	}
	if !strings.Contains(output, "sse: followed 1, closed on DELIVERED 1") {
		t.Fatalf("report sse line is wrong:\n%s", output)
	}
}

// Fix 1: one order never delivers (its READY never gets an offer), so
// the counts miss --orders and the run must FAIL, truncated run or not.
func TestEngineFailsWhenOrdersIncomplete(t *testing.T) {
	t.Parallel()
	fake := newFakeAPI()
	fake.lostDispatchSeq = 1 // order-1 is paid, READY, never offered
	defer fake.server.Close()

	exit, output := driveFake(t, fake, 0, nil)
	if exit != 1 {
		t.Fatalf("exit = %d, want 1 on incomplete orders\n%s", exit, output)
	}
	for _, want := range []string{"orders_incomplete", "not_delivered", "FAIL"} {
		if !strings.Contains(output, want) {
			t.Fatalf("report missing %q:\n%s", want, output)
		}
	}
}

// Fix 2: the first webhook never gets a response; the run must count it
// and FAIL instead of silently dropping the order.
func TestEngineFailsWhenRequestNeverAnswered(t *testing.T) {
	t.Parallel()
	fake := newFakeAPI()
	fake.hangFirstWebhook = true
	defer fake.server.Close()

	exit, output := driveFake(t, fake, 0, nil)
	if exit != 1 {
		t.Fatalf("exit = %d, want 1 on an unanswered request\n%s", exit, output)
	}
	if !strings.Contains(output, "transport_failure") {
		t.Fatalf("report has no transport_failure violation:\n%s", output)
	}
	if !strings.Contains(output, "transport failures 1") {
		t.Fatalf("report does not count the hung request:\n%s", output)
	}
	if !strings.Contains(output, "POST /api/payments/webhook: ") {
		t.Fatalf("transport failure detail does not name the request:\n%s", output)
	}
}

// Fix 5: the followed stream never sends DELIVERED and never closes, so
// the run must FAIL even though the order itself delivered fine.
func TestEngineFailsWhenSSEStreamNeverEnds(t *testing.T) {
	t.Parallel()
	fake := newFakeAPI()
	fake.neverTerminal = true
	defer fake.server.Close()

	exit, output := driveFake(t, fake, 1, nil)
	if exit != 1 {
		t.Fatalf("exit = %d, want 1 on a stream with no terminal status\n%s", exit, output)
	}
	if !strings.Contains(output, "sse_no_terminal") {
		t.Fatalf("report has no sse_no_terminal violation:\n%s", output)
	}
}

// Fix 4: one order's final read never answers; the sweep must flag that
// order instead of quietly skipping it.
func TestEngineFailsWhenSweepCannotCheckOrder(t *testing.T) {
	t.Parallel()
	fake := newFakeAPI()
	fake.hangReadOrderID = "order-1"
	defer fake.server.Close()

	exit, output := driveFake(t, fake, 0, nil)
	if exit != 1 {
		t.Fatalf("exit = %d, want 1 when the sweep cannot check an order\n%s", exit, output)
	}
	if !strings.Contains(output, "sweep_failed") {
		t.Fatalf("report has no sweep_failed violation:\n%s", output)
	}
}

// A followed stream cancelled before any response is a violation:
// nothing about that order's stream could be verified at all.
func TestEngineFailsWhenSSEStreamCancelledBeforeResponse(t *testing.T) {
	t.Parallel()
	fake := newFakeAPI()
	fake.hangTrack = true
	defer fake.server.Close()

	exit, output := driveFake(t, fake, 1, nil)
	if exit != 1 {
		t.Fatalf("exit = %d, want 1 on a stream cancelled before any response\n%s", exit, output)
	}
	if !strings.Contains(output, "sse_cancelled") {
		t.Fatalf("report has no sse_cancelled violation:\n%s", output)
	}
}
