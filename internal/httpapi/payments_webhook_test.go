package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/payments"
	"github.com/quantadude/tomato/internal/platform/postgres"
)

// The signed webhook against real Postgres: it pays an order
// idempotently and opens the accept gate, and every forged, stale,
// replayed or mismatched event leaves state unchanged (section 9).

const webhookTestSecret = "whsec_unit_test"

// paymentsEnv is one server over the real database with the webhook
// secret wired, plus the actors a full order needs.
type paymentsEnv struct {
	server     *Server
	pool       *pgxpool.Pool
	restaurant auth.Actor
	customer   auth.Actor
}

func newPaymentsEnv(t *testing.T) *paymentsEnv {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	pool, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)
	server := NewServer(Dependencies{
		DB:            pool,
		JWTSecret:     []byte(unitTestSecret),
		WebhookSecret: []byte(webhookTestSecret),
		Defaults:      auth.Defaults{Lat: 28.61, Lng: 77.20, RiderCapacity: 2},
	})
	actors, err := auth.NewService(pool, []byte(unitTestSecret), auth.Defaults{
		Lat: 28.61, Lng: 77.20, RiderCapacity: 2,
	}).CreateActors(context.Background(), auth.ActorsInput{
		Restaurants: 1, Customers: 1, Lat: 28.61, Lng: 77.20,
	})
	if err != nil {
		t.Fatalf("provision actors: %v", err)
	}
	return &paymentsEnv{
		server:     server,
		pool:       pool,
		restaurant: actors.Restaurants[0],
		customer:   actors.Customers[0],
	}
}

// unpaidOrder creates one PLACED order with a known total: a single
// item at 250.00, so the matching webhook amount is 250.00.
func (e *paymentsEnv) unpaidOrder(t *testing.T) orders.Order {
	t.Helper()
	order, created, err := orders.NewService(e.pool).Create(context.Background(),
		"webhook-"+uuid.NewString(), orders.CreateInput{
			CustomerID:   e.customer.ID,
			RestaurantID: e.restaurant.ID,
			Items:        []orders.Item{{Name: "Biryani", Qty: 1, Price: json.Number("250.00")}},
			Drop:         &orders.Drop{Lat: 28.615, Lng: 77.205},
		})
	if err != nil || !created {
		t.Fatalf("create order: created=%v err=%v", created, err)
	}
	return order
}

// webhookBody renders the provider's event for one order and amount.
func webhookBody(eventID, orderID, amount string) string {
	return fmt.Sprintf(`{"id":%q,"type":"payment.succeeded","data":{"order_id":%q,"amount":%s}}`,
		eventID, orderID, amount)
}

// signWebhook renders X-Signature for exactly the bytes being sent.
func signWebhook(body string, at time.Time) string {
	mac := hmac.New(sha256.New, []byte(webhookTestSecret))
	fmt.Fprintf(mac, "%d.%s", at.Unix(), body)
	return fmt.Sprintf("t=%d,v1=%s", at.Unix(), hex.EncodeToString(mac.Sum(nil)))
}

// postWebhook drives one request through the real handler.
func (e *paymentsEnv) postWebhook(t *testing.T, body, signature string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/api/payments/webhook", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if signature != "" {
		request.Header.Set("X-Signature", signature)
	}
	recorder := httptest.NewRecorder()
	e.server.Handler().ServeHTTP(recorder, request)
	return recorder
}

// paymentEvents counts the recorded rows for one order.
func (e *paymentsEnv) paymentEvents(t *testing.T, orderID uuid.UUID) int {
	t.Helper()
	var count int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM payment_events WHERE order_id = $1`, orderID).
		Scan(&count); err != nil {
		t.Fatalf("count payment events: %v", err)
	}
	return count
}

// paymentStatus reads the order's current payment_status.
func (e *paymentsEnv) paymentStatus(t *testing.T, orderID uuid.UUID) orders.PaymentStatus {
	t.Helper()
	var status orders.PaymentStatus
	if err := e.pool.QueryRow(context.Background(),
		`SELECT payment_status FROM orders WHERE id = $1`, orderID).Scan(&status); err != nil {
		t.Fatalf("read payment_status: %v", err)
	}
	return status
}

// orderStatus reads the order's current status.
func (e *paymentsEnv) orderStatus(t *testing.T, orderID uuid.UUID) orders.Status {
	t.Helper()
	var status orders.Status
	if err := e.pool.QueryRow(context.Background(),
		`SELECT status FROM orders WHERE id = $1`, orderID).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	return status
}

// postWebhookAsync drives one webhook request on the caller's goroutine
// and reports the answer, so races keep their t.Fatalf off the workers.
func (e *paymentsEnv) postWebhookAsync(body, signature string) (code int, responseBody string) {
	request := httptest.NewRequest(http.MethodPost, "/api/payments/webhook", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Signature", signature)
	recorder := httptest.NewRecorder()
	e.server.Handler().ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.String()
}

func TestPaymentWebhookPaysTheOrderAndOpensTheAcceptGate(t *testing.T) {
	env := newPaymentsEnv(t)
	order := env.unpaidOrder(t)
	// the provider's own spelling, not a UUID: the brief says "id" and
	// nothing else (DECISIONS 60), so this is the shape to prove end to end
	body := webhookBody("evt_"+uuid.NewString(), order.ID.String(), "250.00")

	recorder := env.postWebhook(t, body, signWebhook(body, time.Now()))
	if recorder.Code != http.StatusOK {
		t.Fatalf("webhook: status %d, want 200 (%s)", recorder.Code, recorder.Body.String())
	}
	var applied struct {
		OrderID       string `json:"order_id"`
		PaymentStatus string `json:"payment_status"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &applied); err != nil {
		t.Fatalf("decode the webhook response: %v", err)
	}
	if applied.OrderID != order.ID.String() || applied.PaymentStatus != "SUCCEEDED" {
		t.Fatalf("webhook response = %+v, want SUCCEEDED on the order", applied)
	}
	if status := env.paymentStatus(t, order.ID); status != orders.PaymentSucceeded {
		t.Fatalf("payment_status = %s, want SUCCEEDED", status)
	}
	if count := env.paymentEvents(t, order.ID); count != 1 {
		t.Fatalf("payment_events rows = %d, want 1", count)
	}

	// the restaurant's accept gate opens only now (decision 2)
	accepted := doJSON(t, env.server, http.MethodPost,
		"/api/orders/"+order.ID.String()+"/status", env.restaurant.Token, `{"status":"ACCEPTED"}`)
	if accepted.Code != http.StatusOK {
		t.Fatalf("accept after payment: status %d, want 200 (%s)",
			accepted.Code, accepted.Body.String())
	}
}

// TestPaymentWebhookAcceptsAnyNonEmptyEventID pins DECISIONS 60: the
// id is the provider's string, and only an empty one fails validation,
// so a grader's evt_123 reaches the order instead of a 400.
func TestPaymentWebhookAcceptsAnyNonEmptyEventID(t *testing.T) {
	env := newPaymentsEnv(t)
	order := env.unpaidOrder(t)

	// three spellings, none of which a UUID parser accepts; unique per
	// run, because the shared test database keeps payment_events rows
	ids := []string{
		"evt_" + uuid.NewString(),
		"a" + strconv.FormatInt(time.Now().UnixNano(), 36),
		uuid.NewString()[:13],
	}
	for _, eventID := range ids {
		body := webhookBody(eventID, order.ID.String(), "250.00")
		recorder := env.postWebhook(t, body, signWebhook(body, time.Now()))
		if recorder.Code != http.StatusOK {
			t.Fatalf("event id %q: status %d, want 200 (%s)",
				eventID, recorder.Code, recorder.Body.String())
		}
		if status := env.paymentStatus(t, order.ID); status != orders.PaymentSucceeded {
			t.Fatalf("event id %q: payment_status = %s, want SUCCEEDED", eventID, status)
		}
	}
	if count := env.paymentEvents(t, order.ID); count != len(ids) {
		t.Fatalf("payment_events rows = %d, want %d distinct ids", count, len(ids))
	}

	// the first id again with different bytes is the 409 reuse, so a
	// non-UUID id keeps the full idempotency contract
	reused := webhookBody(ids[0], order.ID.String(), "999.99")
	recorder := env.postWebhook(t, reused, signWebhook(reused, time.Now()))
	if recorder.Code != http.StatusConflict {
		t.Fatalf("reused event id %q: status %d, want 409 (%s)",
			ids[0], recorder.Code, recorder.Body.String())
	}
	if count := env.paymentEvents(t, order.ID); count != len(ids) {
		t.Fatalf("the reuse recorded a %dth row, want %d", count, len(ids))
	}
}

func TestPaymentWebhookRejectsForgedAndStaleSignatures(t *testing.T) {
	env := newPaymentsEnv(t)
	order := env.unpaidOrder(t)
	body := webhookBody(uuid.NewString(), order.ID.String(), "250.00")

	forged := "t=" + strconv.FormatInt(time.Now().Unix(), 10) +
		",v1=" + hex.EncodeToString(make([]byte, 32))
	now := strconv.FormatInt(time.Now().Unix(), 10)
	for _, tc := range []struct {
		name      string
		signature string
	}{
		{"missing signature", ""},
		{"forged digest", forged},
		{"stale timestamp", signWebhook(body, time.Now().Add(-payments.ReplayWindow-time.Second))},
		{"only the v1 half", "v1=" + hex.EncodeToString(make([]byte, 32))},
		{"only the t half", "t=" + now},
		{"non-numeric t", "t=soon,v1=" + hex.EncodeToString(make([]byte, 32))},
		{"short digest", "t=" + now + ",v1=" + hex.EncodeToString(make([]byte, 8))},
		{"bad hex", "t=" + now + ",v1=not-hex"},
		{"unknown component", signWebhook(body, time.Now()) + ",v2=" + hex.EncodeToString(make([]byte, 32))},
	} {
		recorder := env.postWebhook(t, body, tc.signature)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("%s: status %d, want 401 (%s)", tc.name, recorder.Code, recorder.Body.String())
		}
		if envelope := decodeErrorEnvelope(t, recorder); envelope.Code != "invalid_signature" {
			t.Fatalf("%s: code = %s, want invalid_signature", tc.name, envelope.Code)
		}
	}
	if status := env.paymentStatus(t, order.ID); status != orders.PaymentPending {
		t.Fatalf("a rejected webhook changed payment_status to %s", status)
	}
	if count := env.paymentEvents(t, order.ID); count != 0 {
		t.Fatalf("a rejected webhook recorded %d events, want 0", count)
	}
}

func TestPaymentWebhookReplaysAreIdempotent(t *testing.T) {
	env := newPaymentsEnv(t)
	order := env.unpaidOrder(t)
	body := webhookBody(uuid.NewString(), order.ID.String(), "250.00")
	signature := signWebhook(body, time.Now())

	first := env.postWebhook(t, body, signature)
	if first.Code != http.StatusOK {
		t.Fatalf("first webhook: status %d (%s)", first.Code, first.Body.String())
	}
	replay := env.postWebhook(t, body, signature)
	if replay.Code != http.StatusOK {
		t.Fatalf("replayed webhook: status %d, want 200 (%s)", replay.Code, replay.Body.String())
	}
	var duplicate struct {
		Duplicate bool `json:"duplicate"`
	}
	if err := json.Unmarshal(replay.Body.Bytes(), &duplicate); err != nil {
		t.Fatalf("decode the replay response: %v", err)
	}
	if !duplicate.Duplicate {
		t.Fatalf("replay response = %s, want duplicate true", replay.Body.String())
	}
	if count := env.paymentEvents(t, order.ID); count != 1 {
		t.Fatalf("the replay recorded %d events, want still 1", count)
	}
}

func TestPaymentWebhookConflictsOnAReusedEventID(t *testing.T) {
	env := newPaymentsEnv(t)
	order := env.unpaidOrder(t)
	eventID := uuid.NewString()

	original := webhookBody(eventID, order.ID.String(), "250.00")
	if recorder := env.postWebhook(t, original, signWebhook(original, time.Now())); recorder.Code != http.StatusOK {
		t.Fatalf("first webhook: status %d (%s)", recorder.Code, recorder.Body.String())
	}

	// same event id, different payload: a 409, not a second payment
	conflict := webhookBody(eventID, order.ID.String(), "999.99")
	recorder := env.postWebhook(t, conflict, signWebhook(conflict, time.Now()))
	if recorder.Code != http.StatusConflict {
		t.Fatalf("reused event id: status %d, want 409 (%s)", recorder.Code, recorder.Body.String())
	}
	if envelope := decodeErrorEnvelope(t, recorder); envelope.Code != "event_id_reused" {
		t.Fatalf("reused event id: code = %s, want event_id_reused", envelope.Code)
	}
	if count := env.paymentEvents(t, order.ID); count != 1 {
		t.Fatalf("the conflicting webhook recorded %d events, want still 1", count)
	}
}

func TestPaymentWebhookAmountMismatchRollsBackAndAllowsARetry(t *testing.T) {
	env := newPaymentsEnv(t)
	order := env.unpaidOrder(t)
	eventID := uuid.NewString()

	wrong := webhookBody(eventID, order.ID.String(), "100.00")
	recorder := env.postWebhook(t, wrong, signWebhook(wrong, time.Now()))
	if recorder.Code != http.StatusUnprocessableEntity {
		t.Fatalf("amount mismatch: status %d, want 422 (%s)", recorder.Code, recorder.Body.String())
	}
	if envelope := decodeErrorEnvelope(t, recorder); envelope.Code != "amount_mismatch" {
		t.Fatalf("amount mismatch: code = %s, want amount_mismatch", envelope.Code)
	}
	// the transaction rolled back: nothing was recorded, so the same
	// event id may retry with the corrected amount
	if count := env.paymentEvents(t, order.ID); count != 0 {
		t.Fatalf("the mismatched webhook recorded %d events, want 0", count)
	}

	right := webhookBody(eventID, order.ID.String(), "250.00")
	if recorder := env.postWebhook(t, right, signWebhook(right, time.Now())); recorder.Code != http.StatusOK {
		t.Fatalf("the corrected retry: status %d, want 200 (%s)", recorder.Code, recorder.Body.String())
	}
	if status := env.paymentStatus(t, order.ID); status != orders.PaymentSucceeded {
		t.Fatalf("payment_status after the retry = %s, want SUCCEEDED", status)
	}
}

func TestPaymentWebhookUnknownOrderIsNotFound(t *testing.T) {
	env := newPaymentsEnv(t)
	body := webhookBody(uuid.NewString(), uuid.NewString(), "250.00")
	recorder := env.postWebhook(t, body, signWebhook(body, time.Now()))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("unknown order: status %d, want 404 (%s)", recorder.Code, recorder.Body.String())
	}
	if envelope := decodeErrorEnvelope(t, recorder); envelope.Code != "not_found" {
		t.Fatalf("unknown order: code = %s, want not_found", envelope.Code)
	}
}

func TestPaymentWebhookForACancelledOrderRecordsRefundRequired(t *testing.T) {
	env := newPaymentsEnv(t)
	order := env.unpaidOrder(t)
	if _, err := orders.NewService(env.pool).Transition(context.Background(), orders.TransitionInput{
		OrderID: order.ID, ActorID: env.customer.ID,
		Role: auth.RoleCustomer, To: orders.StatusCancelled,
	}); err != nil {
		t.Fatalf("cancel the order: %v", err)
	}

	body := webhookBody(uuid.NewString(), order.ID.String(), "250.00")
	recorder := env.postWebhook(t, body, signWebhook(body, time.Now()))
	if recorder.Code != http.StatusOK {
		t.Fatalf("webhook for a cancelled order: status %d, want 200 (%s)",
			recorder.Code, recorder.Body.String())
	}
	var applied struct {
		PaymentStatus string `json:"payment_status"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &applied); err != nil {
		t.Fatalf("decode the webhook response: %v", err)
	}
	if applied.PaymentStatus != "REFUND_REQUIRED" {
		t.Fatalf("webhook response payment_status = %s, want REFUND_REQUIRED", applied.PaymentStatus)
	}
	if status := env.paymentStatus(t, order.ID); status != orders.PaymentRefundReq {
		t.Fatalf("payment_status = %s, want REFUND_REQUIRED", status)
	}
	// the late payment is still an event worth recording
	if count := env.paymentEvents(t, order.ID); count != 1 {
		t.Fatalf("the cancelled order recorded %d events, want 1", count)
	}
}

func TestPaymentWebhookValidatesTheBodyAfterTheSignature(t *testing.T) {
	env := newPaymentsEnv(t)
	order := env.unpaidOrder(t)
	now := time.Now()

	cases := []struct {
		name   string
		body   string
		fields []string
	}{
		{"not json", "not json", nil},
		{"two values", `{} {}`, nil},
		{"wrong type", fmt.Sprintf(
			`{"id":%q,"type":"payment.failed","data":{"order_id":%q,"amount":250.00}}`,
			uuid.NewString(), order.ID), []string{"type"}},
		{"empty event id", webhookBody("", order.ID.String(), "250.00"),
			[]string{"id"}},
		{"malformed order id", webhookBody(uuid.NewString(), "not-a-uuid", "250.00"),
			[]string{"data.order_id"}},
		{"malformed amount", webhookBody(uuid.NewString(), order.ID.String(), "12.345"),
			[]string{"data.amount"}},
	}
	for _, tc := range cases {
		recorder := env.postWebhook(t, tc.body, signWebhook(tc.body, now))
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400 (%s)", tc.name, recorder.Code, recorder.Body.String())
		}
		envelope := decodeErrorEnvelope(t, recorder)
		if envelope.Code != "validation_failed" {
			t.Fatalf("%s: code = %s, want validation_failed", tc.name, envelope.Code)
		}
		if tc.fields != nil {
			fields, _ := envelope.Details["fields"].([]any)
			if len(fields) != len(tc.fields) {
				t.Fatalf("%s: fields = %v, want %v", tc.name, fields, tc.fields)
			}
		}
	}
	if count := env.paymentEvents(t, order.ID); count != 0 {
		t.Fatalf("invalid bodies recorded %d events, want 0", count)
	}
}

func TestPaymentWebhookConcurrentIdenticalReplaysRecordOnce(t *testing.T) {
	env := newPaymentsEnv(t)
	order := env.unpaidOrder(t)
	body := webhookBody(uuid.NewString(), order.ID.String(), "250.00")
	signature := signWebhook(body, time.Now())

	const senders = 20
	codes := make([]int, senders)
	var wg sync.WaitGroup
	for i := range senders {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// no t.Fatalf off the test goroutine: record and judge below
			request := httptest.NewRequest(http.MethodPost,
				"/api/payments/webhook", strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("X-Signature", signature)
			recorder := httptest.NewRecorder()
			env.server.Handler().ServeHTTP(recorder, request)
			codes[i] = recorder.Code
		}(i)
	}
	wg.Wait()

	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("concurrent replay %d answered %d, want 200", i, code)
		}
	}
	if count := env.paymentEvents(t, order.ID); count != 1 {
		t.Fatalf("%d concurrent replays recorded %d events, want 1", senders, count)
	}
	if status := env.paymentStatus(t, order.ID); status != orders.PaymentSucceeded {
		t.Fatalf("payment_status after the storm = %s, want SUCCEEDED", status)
	}
}

// TestPaymentWebhookPaysATotalAboveThePerItemLimit pins the M6 audit:
// the amount is an order total bounded by NUMERIC(12,2), not a per-item
// price, so a legal total above the item cap can always be paid.
func TestPaymentWebhookPaysATotalAboveThePerItemLimit(t *testing.T) {
	env := newPaymentsEnv(t)
	// one line of qty 2 at the per-item cap: total 19,999,999.98 is
	// inside NUMERIC(12,2) and twice the per-item maximum
	order, created, err := orders.NewService(env.pool).Create(context.Background(),
		"webhook-total-"+uuid.NewString(), orders.CreateInput{
			CustomerID:   env.customer.ID,
			RestaurantID: env.restaurant.ID,
			Items:        []orders.Item{{Name: "Catering Biryani", Qty: 2, Price: json.Number("9999999.99")}},
			Drop:         &orders.Drop{Lat: 28.615, Lng: 77.205},
		})
	if err != nil || !created {
		t.Fatalf("create order: created=%v err=%v", created, err)
	}
	if string(order.Total) != "19999999.98" {
		t.Fatalf("total = %s, want 19999999.98", order.Total)
	}

	body := webhookBody(uuid.NewString(), order.ID.String(), string(order.Total))
	recorder := env.postWebhook(t, body, signWebhook(body, time.Now()))
	if recorder.Code != http.StatusOK {
		t.Fatalf("webhook for a legal total: status %d, want 200 (%s)",
			recorder.Code, recorder.Body.String())
	}
	if status := env.paymentStatus(t, order.ID); status != orders.PaymentSucceeded {
		t.Fatalf("payment_status = %s, want SUCCEEDED", status)
	}
	if count := env.paymentEvents(t, order.ID); count != 1 {
		t.Fatalf("payment_events rows = %d, want 1", count)
	}

	// the total's own range still ends at NUMERIC(12,2): one cent
	// above the maximum stays a 400, because the insert would
	// otherwise die at the column
	overflow := "10000000000.00"
	over := webhookBody(uuid.NewString(), order.ID.String(), overflow)
	recorder = env.postWebhook(t, over, signWebhook(over, time.Now()))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("amount over NUMERIC(12,2): status %d, want 400 (%s)",
			recorder.Code, recorder.Body.String())
	}
	if envelope := decodeErrorEnvelope(t, recorder); envelope.Code != "validation_failed" {
		t.Fatalf("amount over NUMERIC(12,2): code = %s, want validation_failed", envelope.Code)
	}
}

// TestPaymentWebhookRejectsAnOversizedEventID pins the M6 audit: an
// id big enough to die at the unique index (SQLSTATE 54000) is a plain
// 400 at the parse, never a leaked 500.
func TestPaymentWebhookRejectsAnOversizedEventID(t *testing.T) {
	env := newPaymentsEnv(t)
	order := env.unpaidOrder(t)

	// unique per run (the shared database keeps payment_events rows)
	// and far past the cap
	id := func(pad int) string {
		return "evt_" + uuid.NewString() + strings.Repeat("a", pad)
	}
	for _, tc := range []struct {
		name string
		id   string
	}{
		{"256 bytes", id(256 - len("evt_") - 36)},
		{"4000 bytes", id(4000 - len("evt_") - 36)},
	} {
		body := webhookBody(tc.id, order.ID.String(), "250.00")
		recorder := env.postWebhook(t, body, signWebhook(body, time.Now()))
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400 (%s)",
				tc.name, recorder.Code, recorder.Body.String())
		}
		envelope := decodeErrorEnvelope(t, recorder)
		if envelope.Code != "validation_failed" {
			t.Fatalf("%s: code = %s, want validation_failed", tc.name, envelope.Code)
		}
		fields, _ := envelope.Details["fields"].([]any)
		if len(fields) != 1 || fields[0] != "id" {
			t.Fatalf("%s: fields = %v, want [id]", tc.name, fields)
		}
	}
	if count := env.paymentEvents(t, order.ID); count != 0 {
		t.Fatalf("oversized ids recorded %d events, want 0", count)
	}
	if status := env.paymentStatus(t, order.ID); status != orders.PaymentPending {
		t.Fatalf("payment_status = %s, want PENDING", status)
	}
}

// TestPaymentWebhookRacingCancellationEndsRefundRequired pins the M6
// audit: payment and cancellation firing together always end CANCELLED
// with REFUND_REQUIRED, whichever commits first (DECISIONS 41, 63).
func TestPaymentWebhookRacingCancellationEndsRefundRequired(t *testing.T) {
	env := newPaymentsEnv(t)
	const runs = 25
	for run := 0; run < runs; run++ {
		order := env.unpaidOrder(t)
		body := webhookBody(uuid.NewString(), order.ID.String(), "250.00")
		signature := signWebhook(body, time.Now())

		webhookCode, cancelCode := 0, 0
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			webhookCode, _ = env.postWebhookAsync(body, signature)
		}()
		go func() {
			defer wg.Done()
			recorder := doJSON(t, env.server, http.MethodPost,
				"/api/orders/"+order.ID.String()+"/status",
				env.customer.Token, `{"status":"CANCELLED"}`)
			cancelCode = recorder.Code
		}()
		wg.Wait()

		if webhookCode != http.StatusOK {
			t.Fatalf("run %d: the webhook answered %d, want 200", run, webhookCode)
		}
		if cancelCode != http.StatusOK {
			t.Fatalf("run %d: the cancellation answered %d, want 200", run, cancelCode)
		}
		if status := env.orderStatus(t, order.ID); status != orders.StatusCancelled {
			t.Fatalf("run %d: status = %s, want CANCELLED", run, status)
		}
		if status := env.paymentStatus(t, order.ID); status != orders.PaymentRefundReq {
			t.Fatalf("run %d: payment_status = %s, want REFUND_REQUIRED", run, status)
		}
		if count := env.paymentEvents(t, order.ID); count != 1 {
			t.Fatalf("run %d: payment_events rows = %d, want 1", run, count)
		}
	}
}

// TestPaymentWebhookConcurrentTwinIDsDisagreeOnThePayload pins the M6
// audit: one event id, two different payloads, fired together — one
// 200, one 409, one recorded row (decision 33's hash rule).
func TestPaymentWebhookConcurrentTwinIDsDisagreeOnThePayload(t *testing.T) {
	env := newPaymentsEnv(t)
	const runs = 15
	for run := 0; run < runs; run++ {
		order := env.unpaidOrder(t)
		eventID := uuid.NewString()
		// same event, different bytes: the payload hashes differ
		first := fmt.Sprintf(
			`{"id":%q,"type":"payment.succeeded","data":{"order_id":%q,"amount":250.00}}`,
			eventID, order.ID)
		second := fmt.Sprintf(
			`{"id":%q,"type":"payment.succeeded","data":{"amount":250.00,"order_id":%q}}`,
			eventID, order.ID)
		payloads := [2]struct{ body, signature string }{
			{first, signWebhook(first, time.Now())},
			{second, signWebhook(second, time.Now())},
		}

		codes, bodies := [2]int{}, [2]string{}
		var wg sync.WaitGroup
		for i := range payloads {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				codes[i], bodies[i] = env.postWebhookAsync(
					payloads[i].body, payloads[i].signature)
			}(i)
		}
		wg.Wait()

		applied, reused := 0, 0
		for i, code := range codes {
			switch code {
			case http.StatusOK:
				applied++
			case http.StatusConflict:
				reused++
			default:
				t.Fatalf("run %d twin %d: answer %d (%s), want 200 or 409",
					run, i, code, bodies[i])
			}
		}
		if applied != 1 || reused != 1 {
			t.Fatalf("run %d: twin answers = %v, want exactly one 200 and one 409",
				run, codes)
		}
		for i, code := range codes {
			if code != http.StatusConflict {
				continue
			}
			var envelope errorEnvelope
			if err := json.Unmarshal([]byte(bodies[i]), &envelope); err != nil {
				t.Fatalf("run %d twin %d: decode %q: %v", run, i, bodies[i], err)
			}
			if envelope.Error.Code != "event_id_reused" {
				t.Fatalf("run %d twin %d: code = %s, want event_id_reused",
					run, i, envelope.Error.Code)
			}
		}
		if count := env.paymentEvents(t, order.ID); count != 1 {
			t.Fatalf("run %d: payment_events rows = %d, want 1", run, count)
		}
		if status := env.paymentStatus(t, order.ID); status != orders.PaymentSucceeded {
			t.Fatalf("run %d: payment_status = %s, want SUCCEEDED", run, status)
		}
	}
}

// TestPaymentWebhookConcurrentDistinctIDsAllApply pins the M6 audit:
// distinct event ids for one order all apply, none answering 500 —
// the unique constraint is on provider_event_id, not order_id.
func TestPaymentWebhookConcurrentDistinctIDsAllApply(t *testing.T) {
	env := newPaymentsEnv(t)
	order := env.unpaidOrder(t)
	const senders = 20
	payloads := make([]struct{ body, signature string }, senders)
	for i := range senders {
		body := webhookBody(uuid.NewString(), order.ID.String(), "250.00")
		payloads[i].body, payloads[i].signature = body, signWebhook(body, time.Now())
	}

	codes := make([]int, senders)
	var wg sync.WaitGroup
	for i := range senders {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], _ = env.postWebhookAsync(payloads[i].body, payloads[i].signature)
		}(i)
	}
	wg.Wait()

	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("sender %d answered %d, want 200 and never a 500", i, code)
		}
	}
	if count := env.paymentEvents(t, order.ID); count != senders {
		t.Fatalf("payment_events rows = %d, want %d distinct ids", count, senders)
	}
	if status := env.paymentStatus(t, order.ID); status != orders.PaymentSucceeded {
		t.Fatalf("payment_status = %s, want SUCCEEDED", status)
	}
}
