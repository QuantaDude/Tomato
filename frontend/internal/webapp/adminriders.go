package webapp

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/quantadude/tomato/internal/riders"
)

// fleetRiderLimit bounds the riders listing: the console shows the fleet
// it dispatches, not an unbounded directory scan.
const fleetRiderLimit = 500

// riderRecord is one riders-table row straight off the scan.
type riderRecord struct {
	ID       string
	Email    string
	Capacity int
	Active   int
	Reserved int
}

// adminRiderRow is one rendered row: the template never sees a raw load
// number or an unformatted timestamp.
type adminRiderRow struct {
	Email      string
	EmailShort string
	LoadText   string
	FillPct    int
	Online     bool
	LastSeen   string
}

// adminRidersData feeds the riders table page.
type adminRidersData struct {
	Common
	OnlineFilter bool
	Rows         []adminRiderRow
	// the summary strip's three phrases, prebuilt so the numbers stay
	// tabular in one string each
	SummaryOnline string
	SummaryBusy   string
	SummaryLoad   string
	ResultCount   string
	Notice        string
}

// adminRidersPage renders the fleet table: load versus capacity, presence
// from the Redis seen index and last-seen words, all read-only.
func (s *Server) adminRidersPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	onlineOnly := r.URL.Query().Get("online") == "1"
	records, err := s.adminRiderRows(ctx)
	if err != nil {
		s.log.Error("load riders for console", "error", err)
		s.renderError(w, r, http.StatusInternalServerError,
			"We could not load the riders. Please try again.")
		return
	}
	seen, presence := s.riderSeenScores(ctx)
	now := time.Now()

	data := adminRidersData{
		Common:       s.adminCommon(r, "Riders", "riders"),
		OnlineFilter: onlineOnly,
	}
	online, busy, loadSum, capSum := 0, 0, 0, 0
	for _, rec := range records {
		load := rec.Active + rec.Reserved
		on := seenOnline(seen, rec.ID, now)
		if on {
			online++
		}
		if rec.Active > 0 {
			busy++
		}
		loadSum += load
		capSum += rec.Capacity
		if onlineOnly && !on {
			continue
		}
		data.Rows = append(data.Rows, adminRiderRow{
			Email:      rec.Email,
			EmailShort: emailLocal(rec.Email),
			LoadText:   strconv.Itoa(load) + "/" + strconv.Itoa(rec.Capacity),
			FillPct:    loadPercent(load, rec.Capacity),
			Online:     on,
			LastSeen:   seenWords(int64(seen[rec.ID]), now),
		})
	}
	data.SummaryOnline = fmt.Sprintf("%d online of %d riders",
		online, len(records))
	data.SummaryBusy = fmt.Sprintf("%d busy", busy)
	data.SummaryLoad = fmt.Sprintf("load %d of capacity %d", loadSum, capSum)
	data.ResultCount = riderCount(len(data.Rows))
	if !presence {
		data.Notice = "Presence is unavailable (Redis is down)."
	}
	s.renderPage(w, "admin-riders.gohtml", http.StatusOK, data)
}

// adminRiderRows reads the fleet's emails and load columns in one query,
// bounded and ordered by email for a stable table.
func (s *Server) adminRiderRows(ctx context.Context) ([]riderRecord, error) {
	rows, err := s.db.Query(ctx, `
                SELECT rd.id::text, u.email, rd.capacity, rd.active_orders, rd.reserved_orders
                  FROM riders rd JOIN users u ON u.id = rd.id
                 ORDER BY u.email
                 LIMIT $1`, fleetRiderLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := make([]riderRecord, 0, 32)
	for rows.Next() {
		var rec riderRecord
		if err := rows.Scan(&rec.ID, &rec.Email, &rec.Capacity,
			&rec.Active, &rec.Reserved); err != nil {
			return nil, err
		}
		records = append(records, rec)
	}
	return records, rows.Err()
}

// riderSeenScores reads every rider's last ping in one ZRANGE call; the
// bool reports whether presence was readable at all (nil or failing Redis
// both mean "everyone offline, say so calmly").
func (s *Server) riderSeenScores(ctx context.Context) (map[string]float64, bool) {
	if s.redis == nil {
		return nil, false
	}
	scores, err := s.redis.ZRangeWithScores(ctx, riders.SeenKey, 0, -1).Result()
	if err != nil {
		s.log.Error("load rider last-seen", "error", err)
		return nil, false
	}
	seen := make(map[string]float64, len(scores))
	for _, z := range scores {
		if member, ok := z.Member.(string); ok {
			seen[member] = z.Score
		}
	}
	return seen, true
}

// seenOnline answers whether the rider pinged inside the online window.
func seenOnline(seen map[string]float64, id string, now time.Time) bool {
	score, ok := seen[id]
	if !ok {
		return false
	}
	return now.Sub(time.Unix(int64(score), 0)) <= riders.OnlineWindow
}

// seenWords renders a last-seen score in plain language; zero or a
// missing score reads blank, the contract's "never seen" cell.
func seenWords(ts int64, now time.Time) string {
	if ts <= 0 {
		return ""
	}
	secs := int(now.Sub(time.Unix(ts, 0)).Seconds())
	switch {
	case secs < 60:
		// a future timestamp is clock skew; reading "just now" is calm
		return "just now"
	case secs < 3600:
		return strconv.Itoa(secs/60) + " min ago"
	case secs%3600 == 0:
		return strconv.Itoa(secs/3600) + " h ago"
	default:
		return strconv.Itoa(secs/3600) + " h " +
			strconv.Itoa((secs%3600)/60) + " min ago"
	}
}

// emailLocal is the short display of a rider's email: the part before
// the @, with the full address kept in the row's title attribute.
func emailLocal(email string) string {
	for i := 0; i < len(email); i++ {
		if email[i] == '@' {
			return email[:i]
		}
	}
	return email
}

// loadPercent is the capacity bar's fill, capped at a full bar.
func loadPercent(load, capacity int) int {
	if capacity <= 0 || load <= 0 {
		return 0
	}
	pct := load * 100 / capacity
	if pct > 100 {
		return 100
	}
	return pct
}

// riderCount words the result-count line, singular when one.
func riderCount(n int) string {
	if n == 1 {
		return "1 rider"
	}
	return strconv.Itoa(n) + " riders"
}
