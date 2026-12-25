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

// clockPattern finds an HH:MM mention with an optional am/pm marker
// (DECISIONS 74): "7:30 pm" reads 12-hour, a bare "19:30" reads 24.
var clockPattern = regexp.MustCompile(`\b(\d{1,2}):(\d{2})(?:\s*(a\.?m\.?|p\.?m\.?))?\b`)

// groundingFinding is one rejected answer's evidence: which check
// failed, what the answer stated, and the server's own value. The log
// carries it; the question and the API key never ride along.
type groundingFinding struct {
	Check  string
	Stated string
	Real   string
}

// answerContradicts reports the first way the answer disagrees with the
// server's own reads: a status the order is not in, or a clock time that
// is neither the ETA nor the promised time, judged in the display zone.
func answerContradicts(answer string, order *orders.Order, eta *time.Time,
	loc *time.Location) *groundingFinding {
	if finding := wrongStatusClaimed(answer, order.Status); finding != nil {
		return finding
	}
	return wrongTimeStated(answer, order, eta, loc)
}

// guardWords is how many words before a status word the cue scan walks.
const guardWords = 6

// claimCues turn a status mention into a prediction or a denial: a cue
// anywhere in the auxiliary chain before the word ("will be delivered",
// "hasn't been picked up") guards the match (DECISIONS 73).
var claimCues = map[string]bool{
	"not": true, "no": true, "never": true,
	"will": true, "would": true, "shall": true, "should": true,
	"can": true, "cannot": true, "could": true, "may": true,
	"might": true, "must": true,
	"being": true, "get": true, "gets": true, "getting": true,
	"going": true, "gonna": true, "about": true, "due": true,
	"set": true, "slated": true, "scheduled": true, "supposed": true,
	"expect": true, "expects": true, "expected": true, "expecting": true,
	"yet": true, "once": true, "when": true, "until": true,
	"if": true, "unless": true, "ll": true, "d": true,
}

// claimChain is the auxiliary and filler words the scan walks through
// on its way back from a status word; the claim's subject word ends it.
var claimChain = map[string]bool{
	"be": true, "been": true, "am": true, "is": true, "are": true,
	"was": true, "were": true, "have": true, "has": true,
	"had": true, "got": true,
	"s": true, "re": true, "ve": true,
	"to": true, "soon": true, "just": true, "still": true,
	"already": true, "again": true, "only": true, "even": true,
	"ever": true, "also": true,
}

// wrongStatusClaimed scans the answer for status claims that disagree
// with the real status. A mention guarded as future or negated is not
// a claim (DECISIONS 73).
func wrongStatusClaimed(answer string, real orders.Status) *groundingFinding {
	lower := strings.ToLower(answer)
	for _, claim := range statusClaims {
		for _, at := range claim.pattern.FindAllStringIndex(lower, -1) {
			if guardedStatusWord(lower[:at[0]]) {
				continue
			}
			if claim.status != real {
				return &groundingFinding{
					Check:  "status_claim",
					Stated: string(claim.status),
					Real:   string(real),
				}
			}
		}
	}
	return nil
}

// guardedStatusWord reports whether the words right before a status-word
// match turn it into a prediction or a denial instead of a claim: the
// scan walks back through the auxiliary chain and stops at the subject.
func guardedStatusWord(pre string) bool {
	words := strings.Fields(pre)
	if len(words) > guardWords {
		words = words[len(words)-guardWords:]
	}
	for i := len(words) - 1; i >= 0; i-- {
		word := strings.Trim(words[i], ",.!?;:\"()[]")
		if word == "" {
			continue
		}
		if claimCues[word] || strings.HasSuffix(word, "n't") {
			return true
		}
		if tail, ok := clitic(word); ok {
			if claimCues[tail] {
				return true
			}
			if !claimChain[tail] {
				return false
			}
			continue
		}
		if !claimChain[word] {
			return false // the claim's subject ends the scan
		}
	}
	return false
}

// clitic splits a contraction like "it's" or "it'll" at its last
// apostrophe; the tail ("s", "ll") is the word the scan judges.
func clitic(word string) (string, bool) {
	at := strings.LastIndex(word, "'")
	if at < 0 || at+1 >= len(word) {
		return "", false
	}
	return word[at+1:], true
}

// wrongTimeStated checks every clock time in the answer against the
// anchors the server knows: the ETA and the promised time. With no ETA
// the promised time is the only anchor.
func wrongTimeStated(answer string, order *orders.Order, eta *time.Time,
	loc *time.Location) *groundingFinding {
	if loc == nil {
		loc = time.UTC
	}
	lower := strings.ToLower(answer)
	matches := clockPattern.FindAllStringSubmatch(lower, -1)
	if len(matches) == 0 {
		return nil
	}
	var anchors []int
	var real []string
	if eta != nil {
		at := eta.In(loc)
		anchors = append(anchors, minutesOfDay(at.Hour(), at.Minute()))
		real = append(real, at.Format("15:04"))
	}
	promised := order.PromisedAt.In(loc)
	anchors = append(anchors, minutesOfDay(promised.Hour(), promised.Minute()))
	real = append(real, promised.Format("15:04"))
	for _, match := range matches {
		hour, _ := strconv.Atoi(match[1])
		minute, _ := strconv.Atoi(match[2])
		mentioned, ok := clockMinutes(hour, minute, match[3])
		if !ok {
			continue // not a time this rule can judge
		}
		agrees := false
		for _, anchor := range anchors {
			if clockDistance(mentioned, anchor) <= int(AnswerTimeTolerance/time.Minute) {
				agrees = true
				break
			}
		}
		if !agrees {
			return &groundingFinding{
				Check:  "time_mismatch",
				Stated: strings.TrimSpace(match[0]),
				Real:   strings.Join(real, " or "),
			}
		}
	}
	return nil
}

// clockMinutes reads one clock mention: an am/pm marker makes it
// 12-hour (12 am is 00, 12 pm is 12); no marker is a 24-hour reading.
// Hours the reading cannot judge answer false.
func clockMinutes(hour, minute int, marker string) (int, bool) {
	if minute > 59 {
		return 0, false
	}
	if marker == "" {
		if hour > 23 {
			return 0, false
		}
		return minutesOfDay(hour, minute), true
	}
	if hour < 1 || hour > 12 {
		return 0, false // an out-of-range 12-hour reading
	}
	if strings.HasPrefix(marker, "a") { // am, a.m., a.m
		hour %= 12
	} else { // pm, p.m., p.m
		hour = hour%12 + 12
	}
	return minutesOfDay(hour, minute), true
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
