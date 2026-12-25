package support

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/quantadude/tomato/internal/orders"
)

// AnswerTimeTolerance is how far a clock time the model states may sit
// from the ETA (or promised time) before it counts as invented: the
// estimate moves with the rider (DECISIONS 69).
const AnswerTimeTolerance = 2 * time.Minute

// statusClaims maps an unambiguous claim of one order status in prose
// to the status it claims. PLACED and ACCEPTED are deliberately absent:
// everyday use ("payment accepted") makes word matching lie (DECISIONS 69).
var statusClaims = []struct {
	pattern *regexp.Regexp
	status  orders.Status
}{
	{regexp.MustCompile(`\bdelivered\b`), orders.StatusDelivered},
	{regexp.MustCompile(`\bpicked[ -]up\b`), orders.StatusPickedUp},
	{regexp.MustCompile(`\bcancel(l)?ed\b`), orders.StatusCancelled},
	// current-tense "ready" claims the status; "will be ready" does not
	{regexp.MustCompile(`\b(?:is|are|was|were)\s+ready\b|\border'?s\s+ready\b`),
		orders.StatusReady},
}

// clockPattern finds an HH:MM mention in the answer.
var clockPattern = regexp.MustCompile(`\b(\d{1,2}):(\d{2})\b`)

// answerContradicts reports whether the model's answer disagrees with
// the server's own reads: a status the order is not in, or a clock time
// that is neither the ETA nor the promised time.
func answerContradicts(answer string, order *orders.Order, eta *time.Time, now time.Time) bool {
	return wrongStatusClaimed(answer, order.Status) ||
		wrongTimeStated(answer, order, eta)
}

// wrongStatusClaimed scans the answer for status claims that disagree
// with the real status.
func wrongStatusClaimed(answer string, real orders.Status) bool {
	lower := strings.ToLower(answer)
	for _, claim := range statusClaims {
		if claim.pattern.MatchString(lower) && claim.status != real {
			return true
		}
	}
	return false
}

// wrongTimeStated checks every HH:MM in the answer against the anchors
// the server knows: the ETA and the promised time. With no ETA the
// promised time is the only anchor.
func wrongTimeStated(answer string, order *orders.Order, eta *time.Time) bool {
	matches := clockPattern.FindAllStringSubmatch(answer, -1)
	if len(matches) == 0 {
		return false
	}
	var anchors []int
	if eta != nil {
		anchors = append(anchors, minutesOfDay(eta.Hour(), eta.Minute()))
	}
	anchors = append(anchors, minutesOfDay(order.PromisedAt.Hour(), order.PromisedAt.Minute()))
	for _, match := range matches {
		hour, _ := strconv.Atoi(match[1])
		minute, _ := strconv.Atoi(match[2])
		if hour > 23 || minute > 59 {
			continue // not a time this rule can judge
		}
		mentioned := minutesOfDay(hour, minute)
		agrees := false
		for _, anchor := range anchors {
			if clockDistance(mentioned, anchor) <= int(AnswerTimeTolerance/time.Minute) {
				agrees = true
				break
			}
		}
		if !agrees {
			return true
		}
	}
	return false
}

// minutesOfDay collapses a clock reading for comparison.
func minutesOfDay(hour, minute int) int { return hour*60 + minute }

// clockDistance is the minute distance between two times of day,
// wrapping midnight so 23:58 and 00:02 sit four minutes apart.
func clockDistance(a, b int) int {
	d := a - b
	if d < 0 {
		d = -d
	}
	if d > 720 {
		d = 1440 - d
	}
	return d
}
