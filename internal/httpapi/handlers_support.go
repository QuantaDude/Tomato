package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/support"
)

// maxQuestionRunes caps the question (DECISIONS 72): 2000 characters.
const maxQuestionRunes = 2000

// askRequest is POST /api/support/ask's body (section 10): the question
// and an optional order_id.
type askRequest struct {
	Question string `json:"question"`
	OrderID  string `json:"order_id"`
}

// askResponse is the section 10 body: the server fills every field
// except answer; order_id, status, eta and delay_reason are null when
// the customer has no order.
type askResponse struct {
	Answer      string          `json:"answer"`
	OrderID     *uuid.UUID      `json:"order_id"`
	Status      *orders.Status  `json:"status"`
	ETA         *time.Time      `json:"eta"`
	DelayReason *support.Reason `json:"delay_reason"`
	Source      string          `json:"source"`
}

// supportAsk answers a customer's order question, grounded in the
// caller's own orders (section 10). Fallbacks answer 200; only an
// unknown order_id (404) or another customer's (403) is an error.
func (s *Server) supportAsk(w http.ResponseWriter, r *http.Request) {
	claims, ok := auth.ClaimsFromContext(r.Context())
	if !ok {
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"authentication is misconfigured", nil)
		return
	}
	actorID, err := uuid.Parse(claims.Subject)
	if err != nil {
		writeError(w, r, http.StatusUnauthorized, "unauthenticated",
			"token subject is not a UUID", nil)
		return
	}

	var req askRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	question := strings.TrimSpace(req.Question)
	var fields []string
	if question == "" || len([]rune(question)) > maxQuestionRunes {
		fields = append(fields, "question")
	}
	var orderID *uuid.UUID
	if raw := strings.TrimSpace(req.OrderID); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			fields = append(fields, "order_id")
		} else {
			orderID = &id
		}
	}
	if len(fields) > 0 {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body failed validation", map[string]any{"fields": fields})
		return
	}
	if s.support == nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"support is not configured", nil)
		return
	}

	result, err := s.support.Ask(r.Context(), support.AskInput{
		Question: question, CustomerID: actorID, OrderID: orderID,
	})
	switch {
	case errors.Is(err, orders.ErrNotFound):
		writeError(w, r, http.StatusNotFound, "not_found", "order not found", nil)
	case errors.Is(err, orders.ErrForbidden):
		// the same 403 GET /api/orders/:id answers a foreign order
		writeError(w, r, http.StatusForbidden, "forbidden",
			"this order is not yours to ask about", nil)
	case err != nil:
		s.log.Error("answer support question", "error", err)
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"answering the question failed", nil)
	default:
		writeJSON(w, http.StatusOK, askResponse(result))
	}
}

// adminDelaysLimit bounds GET /api/admin/delays (section 10): the most
// late orders one response lists.
const adminDelaysLimit = 100

// delayRow is one late order of the ops listing.
type delayRow struct {
	OrderID     uuid.UUID      `json:"order_id"`
	CustomerID  uuid.UUID      `json:"customer_id"`
	Status      orders.Status  `json:"status"`
	PromisedAt  time.Time      `json:"promised_at"`
	MinutesLate int            `json:"minutes_late"`
	Reason      support.Reason `json:"reason"`
}

// delaysResponse lists the currently late orders for ops.
type delaysResponse struct {
	Delays    []delayRow `json:"delays"`
	Count     int        `json:"count"`
	Truncated bool       `json:"truncated"`
}

// adminDelays lists the currently late orders with status and reason,
// most overdue first, bounded by adminDelaysLimit.
func (s *Server) adminDelays(w http.ResponseWriter, r *http.Request) {
	if s.support == nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"support is not configured", nil)
		return
	}
	late, more, err := s.support.LateOrders(r.Context(), adminDelaysLimit)
	if err != nil {
		s.log.Error("list late orders", "error", err)
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"listing the late orders failed", nil)
		return
	}
	rows := make([]delayRow, 0, len(late))
	for _, item := range late {
		rows = append(rows, delayRow{
			OrderID:     item.Order.ID,
			CustomerID:  item.Order.CustomerID,
			Status:      item.Order.Status,
			PromisedAt:  item.Order.PromisedAt,
			MinutesLate: int(item.Report.Lateness.Minutes()),
			Reason:      item.Report.Reason,
		})
	}
	writeJSON(w, http.StatusOK, delaysResponse{
		Delays: rows, Count: len(rows), Truncated: more,
	})
}
