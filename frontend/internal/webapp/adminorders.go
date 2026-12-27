package webapp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/orders"
)

// adminOrdersPerDefault is the listing's page size; the URL may ask for
// 25, 50 or 100 and anything else falls back to this default.
const (
	adminOrdersPerDefault = 25
	adminOrdersQMax       = 100
)

// adminOrdersStatuses pins the filter's lifecycle order and the only
// status values the URL accepts; anything else reads as "all".
var adminOrdersStatuses = []orders.Status{
	orders.StatusPlaced, orders.StatusAccepted, orders.StatusReady,
	orders.StatusPickedUp, orders.StatusDelivered, orders.StatusCancelled,
}

// adminOrderRow is one listing row, fully formatted: the template never
// meets a machine status, raw money or an unformatted time.
type adminOrderRow struct {
	IDShort      string
	ID           string
	Href         string
	Restaurant   string
	Customer     string
	StatusTag    string
	StatusWord   string
	Total        string
	CreatedWhen  string
	PromisedWhen string
}

// adminStatusOption is one entry of the status filter; the count rides in
// the label so one control answers "which" and "how many".
type adminStatusOption struct {
	Value    string
	Word     string
	Count    string
	Selected bool
}

// adminLink is one prebuilt pagination or page-size link; the template
// only prints these and never assembles a URL.
type adminLink struct {
	Label   string
	Href    string
	Current bool
}

// adminOrdersData feeds the orders table. Every view state (status, q,
// page, per) is mirrored in the URL so Back and middle-click work.
type adminOrdersData struct {
	Common
	Status     string
	StatusWord string
	Q          string
	Page       int
	Per        int
	Total      int
	CountText  string
	Rows       []adminOrderRow
	Options    []adminStatusOption
	Notice     string

	ClearSearchHref string

	ChipStatus      bool
	ChipStatusLabel string
	ChipStatusHref  string
	ChipSearch      bool
	ChipSearchLabel string
	ChipSearchHref  string

	ViewingText string
	Pages       []adminLink
	Prev        adminLink
	HasPrev     bool
	Next        adminLink
	HasNext     bool
	PerLinks    []adminLink
}

// adminEventRow is one dated event-log line with its actor; a NULL
// actor is the platform's own move, worded "Tomato system".
type adminEventRow struct {
	Words string
	Actor string
	When  string
}

// adminOfferRow is one offer-history line; the tag uses the bounded
// offer palette, never the order-status palette.
type adminOfferRow struct {
	Rider         string
	StatusWord    string
	StatusTag     string
	CreatedWhen   string
	RespondedWhen string
	ExpiresWhen   string
}

// adminOrderDetailData feeds one order's console page; it is strictly
// read-only, so no action form exists anywhere on it.
type adminOrderDetailData struct {
	Common
	ID           string
	IDShort      string
	StatusWord   string
	StatusTag    string
	PromisedWhen string
	LateLine     string
	Customer     string
	Restaurant   string
	Total        string
	PaymentWord  string
	ETAWhen      string
	RiderEmail   string
	Events       []adminEventRow
	Offers       []adminOfferRow
	Items        []receiptRow
}

// adminOrdersPage renders the read-only orders table; search, the status
// filter and pagination all live in the URL, so Back never loses state.
func (s *Server) adminOrdersPage(w http.ResponseWriter, r *http.Request) {
	status, q, page, per := adminOrdersParams(r)
	rows, total, err := s.adminOrderRows(r.Context(), status, q, per, (page-1)*per)
	if err != nil {
		s.log.Error("load admin orders", "error", err)
		s.renderError(w, r, http.StatusInternalServerError, "We could not load the orders. Please try again.")
		return
	}
	notice := ""
	if len(rows) == 0 && page > 1 {
		// an offset past the end hides the window count, so re-count
		total, err = s.adminOrdersTotal(r.Context(), status, q)
		if err != nil {
			s.log.Error("count admin orders", "error", err)
			s.renderError(w, r, http.StatusInternalServerError, "We could not load the orders. Please try again.")
			return
		}
		last := (total + per - 1) / per
		if last < 1 {
			last = 1
		}
		if page > last {
			// past the last page: serve the last page's data, never an error
			page = last
			notice = "You were past the last page, so this is the last one."
			if rows, _, err = s.adminOrderRows(r.Context(), status, q, per, (last-1)*per); err != nil {
				s.log.Error("load admin orders last page", "error", err)
				s.renderError(w, r, http.StatusInternalServerError, "We could not load the orders. Please try again.")
				return
			}
		}
	}
	data, err := s.adminOrdersData(r, status, q, page, per, total, rows, notice)
	if err != nil {
		s.log.Error("assemble admin orders page", "error", err)
		s.renderError(w, r, http.StatusInternalServerError, "We could not load the orders. Please try again.")
		return
	}
	s.renderPage(w, "admin-orders.gohtml", http.StatusOK, data)
}

// adminOrdersParams reads and validates the URL state: only a known
// status, a bounded search term, a positive page and a known page size.
func adminOrdersParams(r *http.Request) (status, q string, page, per int) {
	query := r.URL.Query()
	status = strings.TrimSpace(query.Get("status"))
	if status != "" {
		known := false
		for _, candidate := range adminOrdersStatuses {
			if string(candidate) == status {
				known = true
				break
			}
		}
		if !known {
			status = ""
		}
	}
	q = strings.TrimSpace(query.Get("q"))
	if runes := []rune(q); len(runes) > adminOrdersQMax {
		q = string(runes[:adminOrdersQMax])
	}
	per = adminOrdersPerDefault
	// the links only ever offer 25/50/100, but any sane size is honoured so
	// a hand-edited URL (the tests' per=1) keeps working
	if n, err := strconv.Atoi(strings.TrimSpace(query.Get("per"))); err == nil && n >= 1 && n <= 100 {
		per = n
	}
	page = 1
	if n, err := strconv.Atoi(strings.TrimSpace(query.Get("page"))); err == nil && n > 0 {
		page = n
	}
	return status, q, page, per
}

// adminOrdersURL builds the listing's canonical URL: only set state
// appears in it, so the cleanest view stays the bare path.
func adminOrdersURL(status, q string, page, per int) string {
	values := url.Values{}
	if status != "" {
		values.Set("status", status)
	}
	if q != "" {
		values.Set("q", q)
	}
	if page > 1 {
		values.Set("page", strconv.Itoa(page))
	}
	if per != adminOrdersPerDefault {
		values.Set("per", strconv.Itoa(per))
	}
	if len(values) == 0 {
		return "/admin/orders"
	}
	return "/admin/orders?" + values.Encode()
}

// adminOrdersData assembles the page around the loaded rows: filter
// labels with live counts, removable chips, pagination, viewing line.
func (s *Server) adminOrdersData(r *http.Request, status, q string,
	page, per, total int, rows []adminOrderRow, notice string) (adminOrdersData, error) {
	data := adminOrdersData{
		Common:    s.adminCommon(r, "Orders", "orders"),
		Status:    status,
		Q:         q,
		Page:      page,
		Per:       per,
		Total:     total,
		CountText: indianGroup(strconv.Itoa(total)) + " orders",
		Rows:      rows,
		Notice:    notice,
	}
	if total == 1 {
		data.CountText = "1 order"
	}
	if status != "" {
		data.StatusWord = statusAdjective(orders.Status(status))
		data.ChipStatus = true
		data.ChipStatusLabel = "Status: " + data.StatusWord
		data.ChipStatusHref = adminOrdersURL("", q, 1, per)
	}
	if q != "" {
		data.ChipSearch = true
		data.ChipSearchLabel = q
		data.ChipSearchHref = adminOrdersURL(status, "", 1, per)
		data.ClearSearchHref = adminOrdersURL(status, "", 1, per)
	}

	counts, err := s.adminStatusCounts(r.Context())
	if err != nil {
		return data, err
	}
	sum := 0
	for _, n := range counts {
		sum += n
	}
	data.Options = append(data.Options, adminStatusOption{
		Value:    "",
		Word:     "All statuses",
		Count:    indianGroup(strconv.Itoa(sum)),
		Selected: status == "",
	})
	for _, candidate := range adminOrdersStatuses {
		data.Options = append(data.Options, adminStatusOption{
			Value:    string(candidate),
			Word:     statusAdjective(candidate),
			Count:    indianGroup(strconv.Itoa(counts[candidate])),
			Selected: status == string(candidate),
		})
	}

	data.ViewingText = viewingText(page, per, total, len(rows))
	data.Pages, data.Prev, data.Next, data.HasPrev, data.HasNext =
		adminOrdersPages(status, q, page, per, total)
	for _, size := range []int{25, 50, 100} {
		data.PerLinks = append(data.PerLinks, adminLink{
			Label:   strconv.Itoa(size),
			Href:    adminOrdersURL(status, q, page, size),
			Current: size == per,
		})
	}
	return data, nil
}

// viewingText words the pagination summary; an empty view never shows a
// nonsensical range like 1–0.
func viewingText(page, per, total, shown int) string {
	if total == 0 {
		return "Viewing 0 of 0"
	}
	from := (page-1)*per + 1
	to := from + shown - 1
	return fmt.Sprintf("Viewing %s–%s of %s",
		indianGroup(strconv.Itoa(from)), indianGroup(strconv.Itoa(to)),
		indianGroup(strconv.Itoa(total)))
}

// adminOrdersPages prebuilds the windowed page links and the Prev/Next
// pair; the window is the current page ±3, clamped to the real pages.
func adminOrdersPages(status, q string, page, per, total int) (pages []adminLink, prev, next adminLink, hasPrev, hasNext bool) {
	last := (total + per - 1) / per
	if last < 1 {
		last = 1
	}
	lo, hi := page-3, page+3
	if lo < 1 {
		lo = 1
	}
	if hi > last {
		hi = last
	}
	for p := lo; p <= hi; p++ {
		pages = append(pages, adminLink{
			Label:   strconv.Itoa(p),
			Href:    adminOrdersURL(status, q, p, per),
			Current: p == page,
		})
	}
	if page > 1 {
		prev = adminLink{Href: adminOrdersURL(status, q, page-1, per)}
		hasPrev = true
	}
	if page < last {
		next = adminLink{Href: adminOrdersURL(status, q, page+1, per)}
		hasNext = true
	}
	return pages, prev, next, hasPrev, hasNext
}

// adminOrderRows reads one page of the listing; the total comes from
// the same query's window count. The search term is always a parameter,
// never concatenated into the SQL text.
func (s *Server) adminOrderRows(ctx context.Context, status, q string, per, offset int) ([]adminOrderRow, int, error) {
	rows, err := s.db.Query(ctx, `
                SELECT o.id::text, r.name, u.email, o.status::text, o.total::text,
                       o.created_at, o.promised_at, count(*) OVER ()
                  FROM orders o
                  JOIN restaurants r ON r.id = o.restaurant_id
                  JOIN customers c ON c.id = o.customer_id
                  JOIN users u ON u.id = c.id
                 WHERE ($1 = '' OR o.status = $1)
                   AND ($2 = '' OR o.id::text = $2
                        OR u.email ILIKE '%' || $2 || '%'
                        OR r.name ILIKE '%' || $2 || '%')
                 ORDER BY o.created_at DESC, o.id DESC
                 LIMIT $3 OFFSET $4`, status, q, per, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []adminOrderRow
	total := 0
	for rows.Next() {
		var id, money, machine string
		var restaurant, customer string
		var created, promised time.Time
		if err := rows.Scan(&id, &restaurant, &customer, &machine,
			&money, &created, &promised, &total); err != nil {
			return nil, 0, err
		}
		order := orders.Status(machine)
		out = append(out, adminOrderRow{
			IDShort:      id[:8],
			ID:           id,
			Href:         "/admin/orders/" + id,
			Restaurant:   restaurant,
			Customer:     customer,
			StatusTag:    statusTag(order),
			StatusWord:   statusAdjective(order),
			Total:        inrMoney(money),
			CreatedWhen:  formatWhen(created, s.zone()),
			PromisedWhen: formatWhen(promised, s.zone()),
		})
	}
	return out, total, rows.Err()
}

// adminOrdersTotal re-counts one filtered view; it only runs when the
// requested page lies past the end, where the window count is unreachable.
func (s *Server) adminOrdersTotal(ctx context.Context, status, q string) (int, error) {
	var total int
	err := s.db.QueryRow(ctx, `
                SELECT count(*)
                  FROM orders o
                  JOIN restaurants r ON r.id = o.restaurant_id
                  JOIN customers c ON c.id = o.customer_id
                  JOIN users u ON u.id = c.id
                 WHERE ($1 = '' OR o.status = $1)
                   AND ($2 = '' OR o.id::text = $2
                        OR u.email ILIKE '%' || $2 || '%'
                        OR r.name ILIKE '%' || $2 || '%')`, status, q).Scan(&total)
	return total, err
}

// adminStatusCounts counts each status across all orders in one pass;
// the filter labels carry the global picture, not the filtered one.
func (s *Server) adminStatusCounts(ctx context.Context) (map[orders.Status]int, error) {
	rows, err := s.db.Query(ctx,
		`SELECT status::text, count(*) FROM orders GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[orders.Status]int{}
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}
		counts[orders.Status(status)] = n
	}
	return counts, rows.Err()
}

// adminOrderPage renders one order's console view: the latest status
// leads, then the meta grid, the event log and the offer history. It is
// strictly read-only, so the page carries no action form at all.
func (s *Server) adminOrderPage(w http.ResponseWriter, r *http.Request) {
	orderID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		s.renderError(w, r, http.StatusNotFound, "We can't find that order.")
		return
	}
	if s.orders == nil {
		s.renderError(w, r, http.StatusInternalServerError, "Orders are unavailable right now.")
		return
	}
	order, err := s.orders.Get(r.Context(), orderID)
	switch {
	case errors.Is(err, orders.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound, "We can't find that order.")
		return
	case err != nil:
		s.log.Error("load order for admin page", "order_id", orderID, "error", err)
		s.renderError(w, r, http.StatusInternalServerError, "We could not load that order. Please try again.")
		return
	}
	viewer, _ := viewerFromContext(r.Context())
	if !orders.CanView(&order, viewer.Role, viewer.ID) {
		s.renderError(w, r, http.StatusForbidden, "That order is not yours to view.")
		return
	}
	data, err := s.adminOrderDetailData(r, order)
	if err != nil {
		s.log.Error("assemble admin order page", "order_id", orderID, "error", err)
		s.renderError(w, r, http.StatusInternalServerError, "We could not load that order. Please try again.")
		return
	}
	s.renderPage(w, "admin-order.gohtml", http.StatusOK, data)
}

// adminOrderDetailData assembles the detail page around one loaded
// order: worded status, meta grid, actors, offers and the receipt.
func (s *Server) adminOrderDetailData(r *http.Request, order orders.Order) (adminOrderDetailData, error) {
	ctx := r.Context()
	var data adminOrderDetailData
	data.Common = s.adminCommon(r, "Order", "orders")
	data.ID = order.ID.String()
	data.IDShort = order.ID.String()[:8]
	data.StatusWord = statusAdjective(order.Status)
	data.StatusTag = statusTag(order.Status)
	data.PromisedWhen = formatWhen(order.PromisedAt, s.zone())
	data.PaymentWord = adminPaymentWord(order.PaymentStatus)
	data.Total = inrMoney(string(order.Total))
	data.Items = receiptRows(order.Items)
	data.ETAWhen = "—"
	if s.tracking != nil {
		if at, ok := s.tracking.ETA(ctx, order); ok {
			data.ETAWhen = "Arriving ~" + etaClock(at, s.zone())
		}
	}
	live := order.Status != orders.StatusDelivered && order.Status != orders.StatusCancelled
	if live && order.PromisedAt.Before(time.Now()) {
		minutes := int((time.Since(order.PromisedAt) + time.Minute - 1) / time.Minute)
		noun := "minutes"
		if minutes == 1 {
			noun = "minute"
		}
		data.LateLine = fmt.Sprintf("%d %s late", minutes, noun)
	}

	customer, err := s.adminUserEmail(ctx, order.CustomerID)
	if err != nil {
		return data, err
	}
	data.Customer = customer
	spot, err := s.restaurantSpot(ctx, order.RestaurantID)
	if err != nil {
		return data, err
	}
	data.Restaurant = spot.Name
	data.RiderEmail = "Not assigned"
	if order.AssignedRiderID != nil {
		rider, err := s.adminUserEmail(ctx, *order.AssignedRiderID)
		if err != nil {
			return data, err
		}
		data.RiderEmail = rider
	}
	data.Events, err = s.adminOrderEvents(ctx, order.ID)
	if err != nil {
		return data, err
	}
	data.Offers, err = s.adminOrderOffers(ctx, order.ID)
	if err != nil {
		return data, err
	}
	return data, nil
}

// adminUserEmail reads one account's email; customers and riders both
// live in the users table, so one straight lookup answers each.
func (s *Server) adminUserEmail(ctx context.Context, id uuid.UUID) (string, error) {
	var email string
	err := s.db.QueryRow(ctx,
		`SELECT email FROM users WHERE id = $1`, id).Scan(&email)
	return email, err
}

// adminPaymentWord speaks one payment state in plain language; the meta
// grid never shows the machine token.
func adminPaymentWord(status orders.PaymentStatus) string {
	switch status {
	case orders.PaymentPending:
		return "Payment pending"
	case orders.PaymentSucceeded:
		return "Paid"
	case orders.PaymentFailed:
		return "Payment failed"
	case orders.PaymentRefundReq:
		return "Refund being arranged"
	case orders.PaymentRefunded:
		return "Refunded"
	default:
		return "Unknown"
	}
}

// adminOrderEvents reads the event log newest first, wording each row
// through the customer event vocabulary and joining the actor's email.
func (s *Server) adminOrderEvents(ctx context.Context, orderID uuid.UUID) ([]adminEventRow, error) {
	rows, err := s.db.Query(ctx, `
                SELECT e.event_type, e.payload, e.created_at, u.email
                  FROM order_events e
                  LEFT JOIN users u ON u.id = e.actor_id
                 WHERE e.order_id = $1
                 ORDER BY e.created_at, e.id`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []adminEventRow
	for rows.Next() {
		var kind string
		var payload []byte
		var at time.Time
		var actor *string
		if err := rows.Scan(&kind, &payload, &at, &actor); err != nil {
			return nil, err
		}
		who := "Tomato system"
		if actor != nil && *actor != "" {
			who = *actor
		}
		events = append(events, adminEventRow{
			Words: eventWords(kind, payload),
			Actor: who,
			When:  formatWhen(at, s.zone()),
		})
	}
	// order_events is append-only, so reversing the ascending scan is
	// exactly the newest-first history the console reads
	for i, j := 0, len(events)-1; i < j; i, j = i+1, j-1 {
		events[i], events[j] = events[j], events[i]
	}
	return events, rows.Err()
}

// adminOrderOffers reads the compact offer history for one order, the
// riders by email; the tag palette stays bounded per the console rules.
func (s *Server) adminOrderOffers(ctx context.Context, orderID uuid.UUID) ([]adminOfferRow, error) {
	rows, err := s.db.Query(ctx, `
                SELECT o.status::text, o.created_at, o.responded_at, o.expires_at, u.email
                  FROM offers o
                  JOIN riders rd ON rd.id = o.rider_id
                  JOIN users u ON u.id = rd.id
                 WHERE o.order_id = $1
                 ORDER BY o.created_at`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []adminOfferRow
	for rows.Next() {
		var status string
		var created, expires time.Time
		var responded *time.Time
		var email string
		if err := rows.Scan(&status, &created, &responded, &expires, &email); err != nil {
			return nil, err
		}
		row := adminOfferRow{
			Rider:         email,
			StatusWord:    offerWord(status),
			StatusTag:     offerTag(status),
			CreatedWhen:   formatWhen(created, s.zone()),
			RespondedWhen: "—",
			ExpiresWhen:   formatWhen(expires, s.zone()),
		}
		if responded != nil {
			row.RespondedWhen = formatWhen(*responded, s.zone())
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// offerWord words one offer state in plain language.
func offerWord(status string) string {
	switch status {
	case "PENDING":
		return "Pending"
	case "ACCEPTED":
		return "Accepted"
	case "REJECTED":
		return "Rejected"
	case "EXPIRED":
		return "Expired"
	case "CANCELLED":
		return "Cancelled"
	default:
		return "Unknown"
	}
}

// offerTag maps one offer state onto the bounded console palette:
// grey, green, amber, muted, muted.
func offerTag(status string) string {
	return "tbl-offer--" + strings.ToLower(status)
}
