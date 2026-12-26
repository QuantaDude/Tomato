package sim

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxTransportRetries is the extra attempts for idempotent reads
// (offers, orders, pings) after a transport error with no response:
// a network flake is not an API invariant, statuses never retry.
const maxTransportRetries = 2

// Actor is one provisioned eval account.
type Actor struct {
	ID       string `json:"id"`
	Token    string `json:"token"`
	Capacity int    `json:"capacity,omitempty"`
}

type actorsRequest struct {
	Riders        int       `json:"riders"`
	Restaurants   int       `json:"restaurants"`
	Customers     int       `json:"customers"`
	Near          *pointArg `json:"near"`
	RiderCapacity int       `json:"rider_capacity"`
}

type pointArg struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

type actorsResponse struct {
	Riders      []Actor `json:"riders"`
	Restaurants []Actor `json:"restaurants"`
	Customers   []Actor `json:"customers"`
}

// OrderView is the slice of the order JSON the simulator acts on. The
// total stays a json.Number: money never becomes float64.
type OrderView struct {
	ID            string      `json:"id"`
	Status        string      `json:"status"`
	PaymentStatus string      `json:"payment_status"`
	Total         json.Number `json:"total"`
	DeliveryLat   float64     `json:"delivery_lat"`
	DeliveryLng   float64     `json:"delivery_lng"`
	AssignedRider *string     `json:"assigned_rider_id"`
}

// OfferView is one pending offer as the rider sees it.
type OfferView struct {
	OfferID   string    `json:"offer_id"`
	OrderID   string    `json:"order_id"`
	ExpiresAt time.Time `json:"expires_at"`
	Pickup    struct {
		Lat float64 `json:"lat"`
		Lng float64 `json:"lng"`
	} `json:"pickup"`
}

// Client talks to the API over one shared *http.Client. Concurrency is
// high (100 riders poll per second), so the transport keeps at least
// 200 idle conns per host, per the step's own instruction.
type Client struct {
	base  string
	http  *http.Client
	stats *Stats
}

func NewClient(baseURL string) *Client {
	transport := &http.Transport{
		MaxIdleConns:        400,
		MaxIdleConnsPerHost: 256,
		IdleConnTimeout:     90 * time.Second,
	}
	return &Client{
		base:  strings.TrimRight(baseURL, "/"),
		http:  &http.Client{Transport: transport},
		stats: newStats(),
	}
}

// Stats counts every response, splitting the non-2xx into the ones the
// injected behaviours expect and everything else.
type Stats struct {
	mu        sync.Mutex
	requests  int64
	transport int
	byStatus  map[int]*statusSplit
}

type statusSplit struct {
	expected   int
	unexpected int
}

func newStats() *Stats {
	return &Stats{byStatus: map[int]*statusSplit{}}
}

func (s *Stats) transportFailure() {
	s.mu.Lock()
	s.transport++
	s.mu.Unlock()
}

// snapshot copies the tallies; observe happens under the lock already.
func (s *Stats) snapshot() (requests, transportFailures int64, byStatus map[int]statusSplit) {
	s.mu.Lock()
	defer s.mu.Unlock()
	byStatus = make(map[int]statusSplit, len(s.byStatus))
	for code, split := range s.byStatus {
		byStatus[code] = *split
	}
	return s.requests, int64(s.transport), byStatus
}

func (s *Stats) observe(status int, expected bool) {
	s.mu.Lock()
	s.requests++
	if status >= 400 {
		split, ok := s.byStatus[status]
		if !ok {
			split = &statusSplit{}
			s.byStatus[status] = split
		}
		if expected {
			split.expected++
		} else {
			split.unexpected++
		}
	}
	s.mu.Unlock()
}

// do performs one JSON request and records the response. An expected
// non-2xx is one the injected behaviours deliberately provoke.
func (c *Client) do(ctx context.Context, method, path, token string, body []byte, expected bool) (int, []byte, http.Header, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(request)
	if err != nil {
		return 0, nil, nil, err
	}
	payload, err := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	if err != nil {
		return response.StatusCode, nil, response.Header, err
	}
	if closeErr != nil {
		return response.StatusCode, payload, response.Header, closeErr
	}
	c.stats.observe(response.StatusCode, expected)
	return response.StatusCode, payload, response.Header, nil
}

// doRetry wraps do with transport-only retries for idempotent calls.
func (c *Client) doRetry(ctx context.Context, method, path, token string, body []byte, expected bool) (int, []byte, http.Header, error) {
	var status int
	var payload []byte
	var header http.Header
	var err error
	for attempt := 0; ; attempt++ {
		status, payload, header, err = c.do(ctx, method, path, token, body, expected)
		// retry only a request that never produced a response; a real
		// status was already counted and is never retried
		if err == nil || status != 0 || attempt == maxTransportRetries || ctx.Err() != nil {
			if err != nil {
				c.stats.transportFailure()
			}
			return status, payload, header, err
		}
	}
}

// CreateActors provisions the fleet around the near point. The 404 case
// means eval endpoints are off, which the caller reports as such.
func (c *Client) CreateActors(ctx context.Context, riders, restaurants, customers, capacity int, near pointArg) (*actorsResponse, int, error) {
	body, err := json.Marshal(actorsRequest{
		Riders: riders, Restaurants: restaurants, Customers: customers,
		Near: &near, RiderCapacity: capacity,
	})
	if err != nil {
		return nil, 0, err
	}
	status, payload, _, err := c.do(ctx, http.MethodPost, "/api/eval/actors", "", body, false)
	if err != nil {
		return nil, status, err
	}
	var result actorsResponse
	if err := json.Unmarshal(payload, &result); err != nil {
		return nil, status, fmt.Errorf("decode actors: %w", err)
	}
	return &result, status, nil
}

// CreateOrder posts one order under an idempotency key. The second
// return says whether the response carried the replay marker.
func (c *Client) CreateOrder(ctx context.Context, token, key string, body []byte) (*OrderView, bool, int, error) {
	path := "/api/orders"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, false, 0, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", key)
	response, err := c.http.Do(request)
	if err != nil {
		return nil, false, 0, err
	}
	payload, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	c.stats.observe(response.StatusCode, false)
	if readErr != nil {
		return nil, false, response.StatusCode, readErr
	}
	if closeErr != nil {
		return nil, false, response.StatusCode, closeErr
	}
	var order OrderView
	if err := json.Unmarshal(payload, &order); err != nil {
		return nil, false, response.StatusCode, fmt.Errorf("decode order: %w", err)
	}
	return &order, response.Header.Get("Idempotent-Replayed") == "true", response.StatusCode, nil
}

// SignWebhook produces the brief's X-Signature header over the exact
// body bytes: t=<unix>,v1=<hex HMAC-SHA256(secret, "<t>.<body>")>.
func SignWebhook(secret string, body []byte) string {
	rawT := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(rawT))
	mac.Write([]byte("."))
	mac.Write(body)
	return "t=" + rawT + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

// Webhook posts one signed payment event. The signature is computed by
// the caller so a replay can resend it byte for byte.
func (c *Client) Webhook(ctx context.Context, signature string, body []byte, expected bool) (int, []byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.base+"/api/payments/webhook", bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Signature", signature)
	response, err := c.http.Do(request)
	if err != nil {
		return 0, nil, err
	}
	payload, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	c.stats.observe(response.StatusCode, expected)
	if readErr != nil {
		return response.StatusCode, nil, readErr
	}
	if closeErr != nil {
		return response.StatusCode, payload, closeErr
	}
	return response.StatusCode, payload, nil
}

// SetStatus drives one order transition (ACCEPTED, READY, PICKED_UP,
// DELIVERED) as the actor the token belongs to.
func (c *Client) SetStatus(ctx context.Context, token, orderID, status string) (int, error) {
	body, err := json.Marshal(map[string]string{"status": status})
	if err != nil {
		return 0, err
	}
	code, _, _, err := c.do(ctx, http.MethodPost, "/api/orders/"+orderID+"/status", token, body, false)
	return code, err
}

// GetOrder reads one order as its owner.
func (c *Client) GetOrder(ctx context.Context, token, orderID string) (*OrderView, int, error) {
	code, payload, _, err := c.doRetry(ctx, http.MethodGet, "/api/orders/"+orderID, token, nil, false)
	if err != nil {
		return nil, code, err
	}
	var order OrderView
	if err := json.Unmarshal(payload, &order); err != nil {
		return nil, code, fmt.Errorf("decode order: %w", err)
	}
	return &order, code, nil
}

// PingLocation records the rider's position; a repeat is harmless, so
// transport errors retry.
func (c *Client) PingLocation(ctx context.Context, token, riderID string, lat, lng float64) error {
	body, err := json.Marshal(map[string]float64{"lat": lat, "lng": lng})
	if err != nil {
		return err
	}
	code, _, _, err := c.doRetry(ctx, http.MethodPost,
		"/api/riders/"+riderID+"/location", token, body, false)
	if err != nil {
		return err
	}
	if code != http.StatusNoContent {
		return fmt.Errorf("rider location: status %d", code)
	}
	return nil
}

// ListOffers reads the rider's live offers; transport errors retry.
func (c *Client) ListOffers(ctx context.Context, token, riderID string) ([]OfferView, int, error) {
	code, payload, _, err := c.doRetry(ctx, http.MethodGet,
		"/api/riders/"+riderID+"/offers", token, nil, false)
	if err != nil {
		return nil, code, err
	}
	var parsed struct {
		Offers []OfferView `json:"offers"`
	}
	if err := json.Unmarshal(payload, &parsed); err != nil {
		return nil, code, fmt.Errorf("decode offers: %w", err)
	}
	return parsed.Offers, code, nil
}

// AcceptOffer answers the offer accept route and returns the status.
func (c *Client) AcceptOffer(ctx context.Context, token, riderID, offerID string, expected bool) (int, []byte, error) {
	code, payload, _, err := c.do(ctx, http.MethodPost,
		"/api/riders/"+riderID+"/offers/"+offerID+"/accept", token, nil, expected)
	return code, payload, err
}

// Track opens the SSE stream with a plain bearer header. The response
// body belongs to the caller; the request lives as long as the ctx.
func (c *Client) Track(ctx context.Context, token, orderID string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.base+"/api/orders/"+orderID+"/track", nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "text/event-stream")
	response, err := c.http.Do(request)
	if err != nil {
		return nil, err
	}
	c.stats.observe(response.StatusCode, false)
	return response, nil
}

// CloseIdleConnections drops the transport's idle conns, whose
// readLoop/writeLoop goroutines otherwise read as a leak.
func (c *Client) CloseIdleConnections() {
	c.http.CloseIdleConnections()
}

// StatsSnapshot exposes the tallies for the report.
func (c *Client) StatsSnapshot() (int64, int64, map[int]statusSplit) {
	requests, failures, byStatus := c.stats.snapshot()
	return requests, failures, byStatus
}
