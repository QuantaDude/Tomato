package support

import (
	"testing"
	"time"

	"github.com/quantadude/tomato/internal/orders"
)

// The grounding checks are the "never invent a status" half of M7: an
// answer naming a status the order is not in, or a clock time that is
// neither the ETA nor the promised time, falls back to the template.

func groundingOrder(status orders.Status, promised time.Time) *orders.Order {
	return testOrder(func(o *orders.Order) {
		o.Status = status
		o.PromisedAt = promised
	})
}

func TestGroundingStatusClaims(t *testing.T) {
	t.Parallel()
	promised := testNow.Add(20 * time.Minute)
	cases := []struct {
		name   string
		answer string
		status orders.Status
		contr  bool
	}{
		{"delivered claimed on a ready order", "Your food is out for delivery — it has been delivered already!", orders.StatusReady, true},
		{"delivered claimed on a picked-up order", "It was delivered at the door.", orders.StatusPickedUp, true},
		{"picked up claimed on an accepted order", "The rider picked up your order.", orders.StatusAccepted, true},
		{"cancelled claimed on a ready order", "Your order was cancelled by the restaurant.", orders.StatusReady, true},
		{"ready claimed on an accepted order", "Your food is ready for pickup.", orders.StatusAccepted, true},
		{"ready claimed in the future tense is fine", "The restaurant is preparing it; it will be ready in about ten minutes.", orders.StatusAccepted, false},
		{"the real status named is fine", "Your order is ready and the rider is on the way.", orders.StatusReady, false},
		{"delivery as a noun is not the status", "The estimated delivery time is 18:12.", orders.StatusReady, false},
		{"no status words at all", "The kitchen is still preparing your food.", orders.StatusAccepted, false},
		{"future tense delivered is not a claim", "Everything looks fine — your order will be delivered around 7 pm.", orders.StatusPickedUp, false},
		{"expected to be delivered is not a claim", "It is expected to be delivered in about ten minutes.", orders.StatusPickedUp, false},
		{"going to be delivered is not a claim", "Your order is going to be delivered by 7:15.", orders.StatusPickedUp, false},
		{"negated with not is not a claim", "Your order has not been delivered yet.", orders.StatusPickedUp, false},
		{"negated with hasn't is not a claim", "It hasn't been delivered so far.", orders.StatusPickedUp, false},
		{"negated with never is not a claim", "Your order was never delivered, sorry.", orders.StatusPickedUp, false},
		{"future perfect is not a claim", "By then it will have been delivered.", orders.StatusPickedUp, false},
		{"progressive is not the completed status", "Your food is being delivered right now.", orders.StatusPickedUp, false},
		{"conditional once is not a claim", "Once delivered, you'll get a text.", orders.StatusPickedUp, false},
		{"not picked up is not a claim", "The rider hasn't picked up your order yet.", orders.StatusReady, false},
		{"a negation about another word keeps the claim", "It was not late; it was delivered on time.", orders.StatusPickedUp, true},
		{"a real false claim still contradicts", "Good news: your order was delivered a minute ago.", orders.StatusAccepted, true},
	}
	for _, tc := range cases {
		order := groundingOrder(tc.status, promised)
		got := wrongStatusClaimed(tc.answer, tc.status)
		if (got != nil) != tc.contr {
			t.Errorf("%s: wrongStatusClaimed = %v, want %v (answer %q)",
				tc.name, got, tc.contr, tc.answer)
		}
		if tc.contr && answerContradicts(tc.answer, order, nil, time.UTC) == nil {
			t.Errorf("%s: answerContradicts should see it too", tc.name)
		}
	}
}

func TestGroundingClockTimes(t *testing.T) {
	t.Parallel()
	promised := time.Date(2026, 12, 25, 18, 20, 0, 0, time.UTC)
	eta := time.Date(2026, 12, 25, 18, 12, 0, 0, time.UTC)
	order := groundingOrder(orders.StatusPickedUp, promised)
	cases := []struct {
		name   string
		answer string
		eta    *time.Time
		contr  bool
	}{
		{"the eta exactly", "Your rider is on the way; estimated delivery at 18:12.", &eta, false},
		{"the eta within tolerance", "Estimated delivery 18:14 at the latest.", &eta, false},
		{"the promised time", "It was promised for 18:20 and we're catching up.", &eta, false},
		{"an invented later time", "Your food will arrive at 19:00.", &eta, true},
		{"an invented earlier time", "It was ordered at 17:00.", &eta, true},
		{"no eta anchors to the promise only", "It was promised for 18:20.", nil, false},
		{"no eta, invented time", "It should have arrived at 18:00.", nil, true},
		{"durations are not clock times", "About 20 minutes left.", &eta, false},
		{"no time at all", "The rider is nearby.", &eta, false},
	}
	for _, tc := range cases {
		got := wrongTimeStated(tc.answer, order, tc.eta, time.UTC)
		if (got != nil) != tc.contr {
			t.Errorf("%s: wrongTimeStated = %v, want %v", tc.name, got, tc.contr)
		}
	}
}

// 12-hour clock mentions: the am/pm marker is how the model most
// naturally states an evening time, and the strict read must not
// misjudge it as the morning (DECISIONS 74).
func TestGroundingClockTimes12Hour(t *testing.T) {
	t.Parallel()
	promised := time.Date(2026, 12, 25, 19, 30, 0, 0, time.UTC)
	eta := time.Date(2026, 12, 25, 18, 45, 0, 0, time.UTC)
	order := groundingOrder(orders.StatusPickedUp, promised)
	cases := []struct {
		name   string
		answer string
		eta    *time.Time
		contr  bool
	}{
		{"the eta as a pm time", "Your rider is on the way; estimated delivery at 6:45 pm.", &eta, false},
		{"the eta as a dotted PM time", "Estimated delivery 6:45 p.m. at the latest.", &eta, false},
		{"uppercase PM still matches", "Estimated delivery 6:45 PM.", &eta, false},
		{"the promised time as am wording", "It was promised for 7:30 pm and we're catching up.", &eta, false},
		{"an invented morning reading", "Estimated delivery at 6:45 am.", &eta, true},
		{"an invented other evening time", "Your food will arrive at 8:00 pm.", &eta, true},
		{"a true claim alongside judged times", "It was promised for 7:30 pm and we are catching up.", &eta, false},
		{"a 24-hour pair with markers is still judged", "It will arrive 6:45 pm, not 8:15 pm.", &eta, true},
		{"hours past the 12-hour range are not judged", "Slot 13:15 pm is not a time this rule can parse.", &eta, false},
		{"a bare time still reads 24-hour", "Your food will arrive at 6:45.", &eta, true},
	}
	for _, tc := range cases {
		got := wrongTimeStated(tc.answer, order, tc.eta, time.UTC)
		if (got != nil) != tc.contr {
			t.Errorf("%s: wrongTimeStated = %v, want %v (answer %q)",
				tc.name, got, tc.contr, tc.answer)
		}
	}
}

// Noon is the flip side: 12 pm is 12:00, 12 am is 00:00. Only a
// promise at noon tells the two readings apart, so it gets its own anchors.
func TestGroundingClockNoonIsPm(t *testing.T) {
	t.Parallel()
	promised := time.Date(2026, 12, 25, 12, 2, 0, 0, time.UTC)
	order := groundingOrder(orders.StatusPickedUp, promised)
	if wrongTimeStated("It left the restaurant at 12:02 pm.", order, nil, time.UTC) != nil {
		t.Fatal("12:02 pm should read as 12:02 and agree with the promise")
	}
	if wrongTimeStated("It left the restaurant at 12:02 am.", order, nil, time.UTC) == nil {
		t.Fatal("12:02 am reads 00:02 and must not agree with a noon promise")
	}
}

func TestGroundingClockWrapsMidnight(t *testing.T) {
	t.Parallel()
	promised := time.Date(2026, 12, 25, 23, 59, 0, 0, time.UTC)
	eta := time.Date(2026, 12, 26, 0, 3, 0, 0, time.UTC)
	order := groundingOrder(orders.StatusPickedUp, promised)
	answer := "We're minutes away — expect delivery at 00:03."
	if wrongTimeStated(answer, order, &eta, time.UTC) != nil {
		t.Fatal("00:03 vs an 00:03 eta across midnight should agree")
	}
	// 12 am is midnight, not noon: only the midnight reading agrees
	if wrongTimeStated("We are minutes away, expect delivery at 12:03 am.", order, &eta, time.UTC) != nil {
		t.Fatal("12:03 am should read as 00:03 and agree with the eta")
	}
	if wrongTimeStated("We are minutes away, expect delivery at 12:03 pm.", order, &eta, time.UTC) == nil {
		t.Fatal("12:03 pm reads noon and must not agree with a 00:03 eta")
	}
}

// Anchors are judged in the display zone (DECISIONS 75): the IST clock
// agrees where the naive UTC digits of the same instant do not.
func TestGroundingTimesInDisplayZone(t *testing.T) {
	t.Parallel()
	kolkata := time.FixedZone("IST", 5*3600+30*60)
	promisedUTC := time.Date(2026, 12, 25, 13, 15, 0, 0, time.UTC)
	order := groundingOrder(orders.StatusPickedUp, promisedUTC)
	if wrongTimeStated("It was promised for 6:45 pm.", order, nil, kolkata) != nil {
		t.Fatal("6:45 pm reads 18:45 in the display zone and should agree")
	}
	if wrongTimeStated("It was promised for 13:15.", order, nil, kolkata) == nil {
		t.Fatal("13:15 is the UTC clock and must not be judged as agreeing")
	}
}
