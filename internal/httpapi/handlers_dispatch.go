package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/dispatch"
	"github.com/quantadude/tomato/internal/orders"
)

// listRiderOffers answers the rider's live offers: pending, unexpired,
// with the keys the brief requires plus the decision data (decision 36).
func (s *Server) listRiderOffers(w http.ResponseWriter, r *http.Request) {
	if s.dispatch == nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"offer listing is not configured", nil)
		return
	}
	riderID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"path parameter is not a UUID", nil)
		return
	}
	offers, err := s.dispatch.ListOffers(r.Context(), riderID)
	if err != nil {
		s.log.Error("list rider offers", "rider_id", riderID, "error", err)
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"loading offers failed", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"offers": offers})
}

// acceptRiderOffer assigns the order to the accepting rider. Repeating
// a successful accept answers 200 again; a late one answers 410.
func (s *Server) acceptRiderOffer(w http.ResponseWriter, r *http.Request) {
	if s.dispatch == nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"offer acceptance is not configured", nil)
		return
	}
	riderID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"path parameter is not a UUID", nil)
		return
	}
	offerID, err := uuid.Parse(chi.URLParam(r, "offerId"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"path parameter is not a UUID", nil)
		return
	}

	orderID, err := s.dispatch.Accept(r.Context(), offerID, riderID)
	switch {
	case errors.Is(err, dispatch.ErrOfferGone):
		writeError(w, r, http.StatusNotFound, "not_found", "offer not found", nil)
	case errors.Is(err, dispatch.ErrOfferExpired):
		writeError(w, r, http.StatusGone, "offer_expired",
			"the offer expired before it was accepted", nil)
	case errors.Is(err, dispatch.ErrOrderUnavailable):
		writeError(w, r, http.StatusConflict, "order_unavailable",
			"the order can no longer be assigned", nil)
	case err != nil:
		s.log.Error("accept offer", "offer_id", offerID, "rider_id", riderID, "error", err)
		writeError(w, r, http.StatusInternalServerError, "internal_error",
			"accepting the offer failed", nil)
	default:
		// the stream side learns the assignment through pub/sub; the
		// publish goes out before the response, so a client that sees
		// the accept also sees the assigned event
		s.publishOrderAssigned(r.Context(), orderID, riderID)
		order, err := s.orderService.Get(r.Context(), orderID)
		if err != nil {
			// the assignment succeeded; only the echo failed. The status
			// is not knowable here, so echo the assignment, not a guess
			writeJSON(w, http.StatusOK, map[string]any{
				"order_id": orderID.String(), "assigned_rider_id": riderID.String(),
			})
			return
		}
		// the accepting rider reads the full sequence they now carry
		s.writeOrderView(w, r, order, auth.RoleRider)
	}
}

// enqueueDispatch is the fast path after READY: one task per order, sent
// only once the transition has committed. The reconciler covers a lost
// enqueue, so a failure here is logged, not failed to the client.
func (s *Server) enqueueDispatch(ctx context.Context, order orders.Order) {
	if s.enqueue == nil || order.Status != orders.StatusReady {
		return
	}
	if err := s.enqueue.EnqueueDispatch(ctx, order.ID.String()); err != nil {
		s.log.Error("enqueue dispatch after READY", "order_id", order.ID, "error", err)
	}
}

// dispatchAfterDelivery is the freed-slot fast path: delivering frees a
// rider's slot, so the oldest waiting READY order gets its dispatch
// task in the same request instead of at the next reconciler tick.
func (s *Server) dispatchAfterDelivery(ctx context.Context) {
	if s.dispatch == nil || s.enqueue == nil {
		return
	}
	orderID, waiting, err := s.dispatch.OldestWaiting(ctx)
	if err != nil {
		s.log.Error("find the oldest waiting order", "error", err)
		return
	}
	if !waiting {
		return
	}
	if err := s.enqueue.EnqueueDispatch(ctx, orderID.String()); err != nil {
		s.log.Error("enqueue dispatch after delivery", "order_id", orderID, "error", err)
	}
}
