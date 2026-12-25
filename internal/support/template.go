package support

import (
	"fmt"
	"strings"
	"time"

	"github.com/quantadude/tomato/internal/orders"
)

// lateQuestionWords routes a question to the "why is it late" phrasing
// (DECISIONS 67): any of these words in the question makes lateness the
// topic; everything else gets the "where is my order" phrasing.
var lateQuestionWords = []string{
	"late", "delay", "delayed", "delayed?", "slow", "slower",
	"stuck", "waiting so long", "taking so long", "taking long",
	"not arrived", "hasn't arrived", "has not arrived",
}

// asksWhyLate reports whether the question is about lateness.
func asksWhyLate(question string) bool {
	lower := " " + strings.ToLower(question) + " "
	for _, word := range lateQuestionWords {
		if strings.Contains(lower, word) {
			return true
		}
	}
	return false
}

// answerView is everything a template sentence is built from: only
// server-known fields, never model output. Loc is the display zone
// (DECISIONS 75); a nil Loc renders UTC.
type answerView struct {
	Order  *orders.Order
	ETA    *time.Time
	Report DelayReport
	Now    time.Time
	Loc    *time.Location
}

// templateAnswer renders the deterministic fallback (section 10): real
// status, ETA and delay reason in plain sentences, one phrasing per
// status, differing for the two intents.
func templateAnswer(question string, view answerView) string {
	if view.Order == nil {
		return "You have no orders yet. " +
			"Once you place one, ask again and we'll tell you where it is."
	}
	if asksWhyLate(question) {
		return lateTemplate(*view.Order, view)
	}
	return whereTemplate(*view.Order, view.ETA, view.Loc)
}

// whereTemplate answers "where is my order?": status-led, one plain
// sentence per status, plus the ETA when one exists.
func whereTemplate(order orders.Order, eta *time.Time, loc *time.Location) string {
	var body string
	switch order.Status {
	case orders.StatusPlaced:
		switch order.PaymentStatus {
		case orders.PaymentSucceeded, orders.PaymentRefunded:
			body = "Your order is placed and paid, and is waiting for the restaurant to accept it."
		default:
			body = "Your order is placed and we're waiting for the payment to be confirmed. " +
				"Once it clears, the restaurant can accept it and start preparing."
		}
	case orders.StatusAccepted:
		body = "The restaurant has accepted your order and is preparing your food."
	case orders.StatusReady:
		if order.AssignedRiderID == nil {
			body = "Your food is ready at the restaurant and is waiting for a rider to be assigned."
		} else {
			body = "Your food is ready and a rider is assigned; they're on the way to the restaurant to pick it up."
		}
	case orders.StatusPickedUp:
		body = "Your rider has picked up your order and is on the way to you."
	case orders.StatusDelivered:
		return "Your order has been delivered. We hope you enjoyed it!"
	case orders.StatusCancelled:
		return "This order was cancelled." + refundNote(order)
	default:
		body = "Your order is currently " + string(order.Status) + "."
	}
	return body + etaClause(eta, loc)
}

// lateTemplate answers "why is it late?": lateness-led. An order that is
// not late yet says so — including the honest warning when the current
// estimate already sits past the promise.
func lateTemplate(order orders.Order, view answerView) string {
	switch order.Status {
	case orders.StatusDelivered:
		if order.UpdatedAt.After(order.PromisedAt) {
			return "Your order was delivered, later than the promised time of " +
				clock(order.PromisedAt, view.Loc) + " — we're sorry about that."
		}
		return "Your order was delivered within the promised time."
	case orders.StatusCancelled:
		return "This order was cancelled, so there is no delivery time left to be late for." +
			refundNote(order)
	}
	if !view.Report.Late {
		text := "Your order isn't late. The promised delivery time is " +
			clock(order.PromisedAt, view.Loc) + ", and the current status is " + string(order.Status) + "."
		if view.ETA != nil && view.ETA.After(order.PromisedAt.Add(LateGrace)) {
			text += fmt.Sprintf(
				" The current estimate is past the promise, though: we expect it about %d minutes late.",
				int(view.ETA.Sub(order.PromisedAt).Minutes()))
		}
		return text
	}
	minutes := int(view.Report.Lateness.Minutes())
	text := fmt.Sprintf(
		"Your order is running about %d minutes past the promised time of %s. Current status: %s.",
		minutes, clock(order.PromisedAt, view.Loc), order.Status)
	text += " Reason: " + string(view.Report.Reason) + " — " +
		reasonPhrase(view.Report.Reason) + "."
	if view.ETA != nil {
		text += fmt.Sprintf(" Current estimate: %s (about %d minutes from now).",
			clock(*view.ETA, view.Loc), int(view.ETA.Sub(view.Now).Minutes()+0.5))
	} else {
		text += " We don't have a new estimate right now."
	}
	return text
}

// refundNote appends the cancelled-order payment state, in plain words.
func refundNote(order orders.Order) string {
	switch order.PaymentStatus {
	case orders.PaymentRefundReq:
		return " The payment is on its way back to you as a refund."
	case orders.PaymentRefunded:
		return " The payment was refunded."
	default:
		return ""
	}
}

// etaClause appends the estimated delivery time to a status sentence.
func etaClause(eta *time.Time, loc *time.Location) string {
	if eta == nil {
		return " An estimated delivery time isn't available right now."
	}
	return fmt.Sprintf(" Estimated delivery: %s.", clock(*eta, loc))
}

// reasonPhrase explains one reason in one plain clause (DECISIONS 65).
func reasonPhrase(reason Reason) string {
	switch reason {
	case ReasonPaymentPending:
		return "the payment hasn't been confirmed yet, so the restaurant can't accept the order"
	case ReasonRestaurantSlowToAccept:
		return "the restaurant hasn't accepted the order yet"
	case ReasonKitchenDelay:
		return "the restaurant's kitchen is taking longer than planned to prepare the food"
	case ReasonNoRiderAvailable:
		return "no rider has taken the order yet, and we're still looking for one"
	case ReasonRiderOffline:
		return "the assigned rider has gone offline; the order stays with them and we're watching it"
	case ReasonTravelDelay:
		return "the ride is taking longer than planned"
	case ReasonUnknown:
		return "we couldn't pin down a specific cause yet"
	}
	return "the reason is " + string(reason)
}

// clock renders a timestamp as HH:MM in the display zone, the way
// support sentences quote times (DECISIONS 68, 75); nil renders UTC.
func clock(at time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	return at.In(loc).Format("15:04")
}
