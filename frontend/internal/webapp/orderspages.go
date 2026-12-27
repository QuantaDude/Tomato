package webapp

import "net/http"

// stub: replaced by the orders and tracking implementation agent.

// ordersPage renders the customer's order history.
func (s *Server) ordersPage(w http.ResponseWriter, r *http.Request) {
	s.renderError(w, r, http.StatusNotImplemented, "Order history is arriving.")
}

// orderPage renders one order with its timeline, map and events.
func (s *Server) orderPage(w http.ResponseWriter, r *http.Request) {
	s.renderError(w, r, http.StatusNotImplemented, "The order page is arriving.")
}

// orderCancel cancels a customer's PLACED order.
func (s *Server) orderCancel(w http.ResponseWriter, r *http.Request) {
	s.renderError(w, r, http.StatusNotImplemented, "Cancel is arriving.")
}

// orderStream re-serves the tracking SSE stream to the web session.
func (s *Server) orderStream(w http.ResponseWriter, r *http.Request) {
	s.renderError(w, r, http.StatusNotImplemented, "The live stream is arriving.")
}
