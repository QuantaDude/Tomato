package webapp

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/support"
)

// maxSupportQuestionRunes caps one chat message at the API's own 2000
// characters, so both surfaces accept the same questions.
const maxSupportQuestionRunes = 2000

// supportOrderLimit caps the chat page's order picker rows.
const supportOrderLimit = 5

// supportOrderRow is one option of the chat page's order picker.
type supportOrderRow struct {
	ID        uuid.UUID
	Name      string
	Status    orders.Status
	Adjective string
	CreatedAt time.Time
}

// supportPageData carries the chat screen; the disclosure bubble and the
// suggested chips are static in the template, so only picker rows travel.
type supportPageData struct {
	Common
	Orders []supportOrderRow
}

// chatTurnData renders one question/answer exchange — or, with Error
// set, a lone error bubble — into the swapped chat log.
type chatTurnData struct {
	Question string
	Answer   string
	Error    string
	// HasOrder gates the meta chips; a no-order answer shows none.
	HasOrder    bool
	OrderShort  string
	StatusWord  string
	HasETA      bool
	ETA         time.Time
	HasDelay    bool
	DelayWord   string
	SourceLabel string
	SourceClass string
}

// supportPage renders the chat screen: customers only; the anonymous are
// sent to sign in with a return path.
func (s *Server) supportPage(w http.ResponseWriter, r *http.Request) {
	viewer, ok := viewerFromContext(r.Context())
	if !ok {
		http.Redirect(w, r, "/signin?next="+urlQueryEscape("/support"), http.StatusSeeOther)
		return
	}
	if viewer.Role != auth.RoleCustomer {
		s.renderError(w, r, http.StatusForbidden, "Support chat is for customer accounts.")
		return
	}
	recent, err := s.recentSupportOrders(r.Context(), viewer.ID)
	if err != nil {
		s.log.Error("web support recent orders", "error", err)
		s.renderError(w, r, http.StatusInternalServerError, "We could not load your recent orders. Please try again.")
		return
	}
	s.renderPage(w, "support.gohtml", http.StatusOK, supportPageData{
		Common: s.common(r, "Support"),
		Orders: recent,
	})
}

// supportAsk answers one chat turn through the support service and
// renders the exchange into the log; every failure is a small error
// bubble, so the composer stays live for the next attempt.
func (s *Server) supportAsk(w http.ResponseWriter, r *http.Request) {
	viewer, ok := viewerFromContext(r.Context())
	if !ok {
		http.Redirect(w, r, "/signin?next="+urlQueryEscape("/support"), http.StatusSeeOther)
		return
	}
	if viewer.Role != auth.RoleCustomer {
		s.renderChatError(w, http.StatusForbidden, "Support chat is for customer accounts.")
		return
	}
	if !s.allowSupport(w, r, viewer) {
		return
	}
	question := formValue(r, "question")
	if question == "" || len([]rune(question)) > maxSupportQuestionRunes {
		s.renderChatError(w, http.StatusBadRequest, "Enter a message between 1 and 2000 characters.")
		return
	}
	var orderID *uuid.UUID
	if raw := formValue(r, "order_id"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			s.renderChatError(w, http.StatusBadRequest, "We could not read that order — pick one from the list instead.")
			return
		}
		orderID = &id
	}
	if s.supportSvc == nil {
		s.renderChatError(w, http.StatusInternalServerError, "Something broke on our side — try again.")
		return
	}
	result, err := s.supportSvc.Ask(r.Context(), support.AskInput{
		Question:   question,
		CustomerID: viewer.ID,
		OrderID:    orderID,
	})
	switch {
	case errors.Is(err, orders.ErrNotFound):
		s.renderChatError(w, http.StatusNotFound, "We can't find that order.")
	case errors.Is(err, orders.ErrForbidden):
		s.renderChatError(w, http.StatusForbidden, "That order isn't yours to ask about.")
	case err != nil:
		s.log.Error("web support ask failed", "error", err)
		s.renderChatError(w, http.StatusInternalServerError, "Something broke on our side — try again.")
	default:
		s.renderFragment(w, "chat-turn.gohtml", http.StatusOK, newChatTurn(question, result))
	}
}

// allowSupport spends one chat window hit for the signed-in viewer,
// keyed by account so budgets never cross users. A nil limiter or a zero
// budget fails open, the login window's tolerance.
func (s *Server) allowSupport(w http.ResponseWriter, r *http.Request, viewer Viewer) bool {
	if s.limiter == nil || s.supportPerMin <= 0 {
		return true
	}
	key := "rl:web:support:" + viewer.ID.String()
	ok, retryAfter := s.limiter.Allow(r.Context(), key, s.supportPerMin, time.Minute)
	if ok {
		return true
	}
	seconds := int64(retryAfter/time.Second) + 1
	w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
	s.renderChatError(w, http.StatusTooManyRequests,
		"Too many messages — take a breath and try again in a minute.")
	return false
}

// recentSupportOrders loads the picker's newest orders with restaurant
// names, straight down the customer's created-at index.
func (s *Server) recentSupportOrders(ctx context.Context, customer uuid.UUID) ([]supportOrderRow, error) {
	rows, err := s.db.Query(ctx, `
		SELECT o.id, o.status, o.created_at, r.name
		FROM orders o
		JOIN restaurants r ON r.id = o.restaurant_id
		WHERE o.customer_id = $1
		ORDER BY o.created_at DESC, o.id DESC
		LIMIT $2`, customer, supportOrderLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []supportOrderRow
	for rows.Next() {
		var row supportOrderRow
		if err := rows.Scan(&row.ID, &row.Status, &row.CreatedAt, &row.Name); err != nil {
			return nil, err
		}
		row.Adjective = supportStatusWord(row.Status)
		out = append(out, row)
	}
	return out, rows.Err()
}

// newChatTurn builds the success view of one answered question: the
// user's echo, the answer, the order chips and the source badge.
func newChatTurn(question string, result support.AskResult) chatTurnData {
	data := chatTurnData{Question: question, Answer: result.Answer}
	if result.Source == support.SourceModel {
		data.SourceLabel, data.SourceClass = "AI answer", "model"
	} else {
		data.SourceLabel, data.SourceClass = "automated answer", "template"
	}
	if result.OrderID != nil {
		data.HasOrder = true
		data.OrderShort = result.OrderID.String()[:8]
	}
	if result.Status != nil {
		data.StatusWord = supportStatusWord(*result.Status)
	}
	if result.ETA != nil {
		data.HasETA = true
		data.ETA = *result.ETA
	}
	if result.DelayReason != nil {
		data.HasDelay = true
		data.DelayWord = supportDelayWord(*result.DelayReason)
	}
	return data
}

// renderChatError writes one small error bubble with the failing status
// as the swap target; every earlier turn stays in the log.
func (s *Server) renderChatError(w http.ResponseWriter, status int, message string) {
	s.renderFragment(w, "chat-turn.gohtml", status, chatTurnData{Error: message})
}

// supportStatusWord renders a status as the chip's human adjective, the
// same words the order pages use.
func supportStatusWord(status orders.Status) string {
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
	}
	return string(status)
}

// supportDelayWords shortens a delay reason to a chip label; the answer
// sentence below the chips carries the full phrasing.
var supportDelayWords = map[support.Reason]string{
	support.ReasonPaymentPending:         "Payment pending",
	support.ReasonRestaurantSlowToAccept: "Awaiting the restaurant",
	support.ReasonKitchenDelay:           "Kitchen delay",
	support.ReasonNoRiderAvailable:       "No rider yet",
	support.ReasonRiderOffline:           "Rider offline",
	support.ReasonTravelDelay:            "Ride running long",
	support.ReasonNotLate:                "Not late",
	support.ReasonUnknown:                "Reason unclear",
}

// supportDelayWord maps one reason to its chip label, unknown values verbatim.
func supportDelayWord(reason support.Reason) string {
	if word, ok := supportDelayWords[reason]; ok {
		return word
	}
	return string(reason)
}
