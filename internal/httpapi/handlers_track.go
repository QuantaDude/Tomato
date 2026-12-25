package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/tracking"
)

// sseHeartbeatInterval is the stream's keepalive and refresh tick
// (section 8); tests tighten the server's heartbeatInterval field.
const sseHeartbeatInterval = 15 * time.Second

// accessTokenFromQuery lifts ?access_token= into the Authorization header
// for the SSE route only: browser EventSource cannot set headers
// (decision 37). The parameter is stripped from the request URL.
func accessTokenFromQuery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := r.URL.Query().Get("access_token")
		if token != "" {
			if r.Header.Get("Authorization") == "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			query := r.URL.Query()
			query.Del("access_token")
			r.URL.RawQuery = query.Encode()
		}
		next.ServeHTTP(w, r)
	})
}

// trackOrder serves the SSE stream: snapshot, then assigned, location
// and status events with a heartbeat, closing after DELIVERED or
// CANCELLED (section 8). No timeout middleware may wrap the route.
func (s *Server) trackOrder(w http.ResponseWriter, r *http.Request) {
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
	orderID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"path parameter is not a UUID", nil)
		return
	}
	order, err := s.orderService.Get(r.Context(), orderID)
	switch {
	case errors.Is(err, orders.ErrNotFound):
		writeError(w, r, http.StatusNotFound, "not_found", "order not found", nil)
		return
	case err != nil:
		s.log.Error("load order for tracking", "order_id", orderID, "error", err)
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"loading the order failed", nil)
		return
	}
	// the stream is the owner customer's or an admin's (section 4)
	if !orders.CanView(&order, claims.Role, actorID) {
		writeError(w, r, http.StatusForbidden, "forbidden",
			"this order is not yours to track", nil)
		return
	}
	if s.tracking == nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"order tracking is not configured", nil)
		return
	}
	flusher, canFlush := w.(http.Flusher)
	if !canFlush {
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"streaming responses are not supported", nil)
		return
	}

	// errors before the first byte keep the standard envelope
	stream, snapshot, err := s.tracking.Open(r.Context(), orderID)
	if err != nil {
		s.log.Error("open tracking stream", "order_id", orderID, "error", err)
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"opening the tracking stream failed", nil)
		return
	}
	defer stream.Close()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if endStreamEvent(w, flusher, *snapshot) {
		return
	}

	heartbeat := s.heartbeatInterval
	if heartbeat <= 0 {
		heartbeat = sseHeartbeatInterval
	}
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.sseShutdown:
			// the server is draining: end now, so Shutdown returns
			// promptly instead of waiting out the stream
			return
		case <-ticker.C:
			// the queue is the truth and the re-read fills gaps, so the
			// tick drains first: a diff rendered ahead of queued events
			// would skip them and jump the client to the final state
			for _, event := range stream.Drain(r.Context()) {
				if endStreamEvent(w, flusher, event) {
					return
				}
			}
			// the periodic re-read is the safety net for lost pub/sub;
			// a failed read logs (unless the client is already gone)
			// and retries on the next tick
			events, err := stream.Refresh(r.Context())
			if err != nil && r.Context().Err() == nil {
				s.log.Error("refresh tracking stream",
					"order_id", orderID, "error", err)
			}
			for _, event := range events {
				if endStreamEvent(w, flusher, event) {
					return
				}
			}
			if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-stream.Ready():
			for _, event := range stream.Drain(r.Context()) {
				if endStreamEvent(w, flusher, event) {
					return
				}
			}
		}
	}
}

// endStreamEvent writes one event, flushes it, and reports whether it
// ends the stream (the DELIVERED or CANCELLED status, section 8).
func endStreamEvent(w io.Writer, flusher http.Flusher, event tracking.Event) bool {
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Name, event.Data); err != nil {
		return true
	}
	flusher.Flush()
	return event.Terminal()
}

// publishOrderStatus announces a committed transition on the order
// channel. A failed publish is logged only: each stream re-reads its
// order periodically, so the event is delayed, never lost.
func (s *Server) publishOrderStatus(ctx context.Context, order orders.Order) {
	if s.deps.Redis == nil {
		return
	}
	if err := tracking.PublishStatus(ctx, s.deps.Redis, order.ID, order.Status); err != nil {
		s.log.Error("publish order status event", "order_id", order.ID, "error", err)
	}
}

// publishOrderAssigned announces a committed assignment the same way.
func (s *Server) publishOrderAssigned(ctx context.Context, orderID, riderID uuid.UUID) {
	if s.deps.Redis == nil {
		return
	}
	if err := tracking.PublishAssigned(ctx, s.deps.Redis, orderID, riderID); err != nil {
		s.log.Error("publish order assigned event", "order_id", orderID, "error", err)
	}
}
