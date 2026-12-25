package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/payments"
)

// The webhook's signed artefact is the raw body, so it is read whole
// before parsing and capped far below the shared 1 MiB (section 9).
const maxWebhookBodyBytes = 64 << 10

// maxWebhookEventIDBytes keeps provider_event_id short of the unique
// index's btree tuple limit, so an oversized id can only answer 400;
// past the parse it would die at the database and answer 500.
const maxWebhookEventIDBytes = 255

// webhookRequest keeps the amount a json.Number: the decimal literal
// never becomes float64 (the money rule).
type webhookRequest struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Data struct {
		OrderID string      `json:"order_id"`
		Amount  json.Number `json:"amount"`
	} `json:"data"`
}

// paymentWebhook serves POST /api/payments/webhook (section 9): the
// HMAC is the auth, the raw body is the signed artefact, and a paid
// order is what opens the restaurant's accept gate.
func (s *Server) paymentWebhook(w http.ResponseWriter, r *http.Request) {
	if s.payments == nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"the payment webhook is not configured", nil)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBodyBytes))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"the webhook body is unreadable or exceeds 64 KiB", nil)
		return
	}
	if err := s.payments.VerifySignature(r.Header.Get("X-Signature"), body, time.Now()); err != nil {
		// one code for every signature failure: the answer never
		// reveals which half was wrong
		writeError(w, r, http.StatusUnauthorized, "invalid_signature",
			"the webhook signature is missing, stale or invalid", nil)
		return
	}

	var req webhookRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body is not valid JSON", nil)
		return
	}
	// exactly one JSON value, the same rule every body follows
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body must contain exactly one JSON value", nil)
		return
	}

	event, fields := s.parseWebhookRequest(req)
	if len(fields) > 0 {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body failed validation", map[string]any{"fields": fields})
		return
	}
	result, err := s.payments.Process(r.Context(), event, body)
	switch {
	case errors.Is(err, payments.ErrUnknownOrder):
		writeError(w, r, http.StatusNotFound, "not_found",
			"the webhook names an unknown order", nil)
	case errors.Is(err, payments.ErrAmountMismatch):
		writeError(w, r, http.StatusUnprocessableEntity, "amount_mismatch",
			"the webhook amount does not equal the order total", nil)
	case errors.Is(err, payments.ErrEventIDReused):
		writeError(w, r, http.StatusConflict, "event_id_reused",
			"this webhook event id was used with a different payload", nil)
	case err != nil:
		s.log.Error("process payment webhook", "error", err, "order_id", event.OrderID)
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"processing the webhook failed", nil)
	case result.Duplicate:
		// decision 33: an identical replay is a success that changes
		// nothing, not an error
		writeJSON(w, http.StatusOK, map[string]any{"duplicate": true})
	default:
		writeJSON(w, http.StatusOK, map[string]any{
			"order_id":       event.OrderID,
			"payment_status": result.PaymentStatus,
		})
	}
}

// parseWebhookRequest validates the provider's shape and normalizes
// the amount to the canonical two-decimal string. The id is any
// non-empty string of at most 255 bytes; the amount is an order total.
func (s *Server) parseWebhookRequest(req webhookRequest) (payments.Event, []string) {
	var fields []string
	eventID := strings.TrimSpace(req.ID)
	if eventID == "" || len(eventID) > maxWebhookEventIDBytes {
		fields = append(fields, "id")
	}
	if strings.TrimSpace(req.Type) != "payment.succeeded" {
		fields = append(fields, "type")
	}
	orderID, err := uuid.Parse(strings.TrimSpace(req.Data.OrderID))
	if err != nil {
		fields = append(fields, "data.order_id")
	}
	amount, err := parseTotalAmount(req.Data.Amount)
	if err != nil {
		fields = append(fields, "data.amount")
	}
	if len(fields) > 0 {
		return payments.Event{}, fields
	}
	return payments.Event{ID: eventID, OrderID: orderID, Amount: string(amount)}, nil
}

// parseTotalAmount normalizes the webhook amount against NUMERIC(12,2)'s
// range — the column the order total lives in — instead of the per-item
// price cap, so a legal total can always be paid.
func parseTotalAmount(raw json.Number) (json.Number, error) {
	literal := raw.String()
	if literal == "" {
		return "", errors.New("empty amount")
	}
	cents, err := orders.ParseTotal(literal)
	if err != nil {
		return "", err
	}
	return json.Number(orders.FormatCents(cents)), nil
}
