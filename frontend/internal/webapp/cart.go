package webapp

import "net/http"

// stub: replaced by the cart and checkout implementation agent.

// cartSummaryFragment prices a posted basket server-side.
func (s *Server) cartSummaryFragment(w http.ResponseWriter, r *http.Request) {
	s.renderFragment(w, "cart-summary.gohtml", http.StatusNotImplemented, nil)
}

// checkoutPage renders the one-page checkout shell.
func (s *Server) checkoutPage(w http.ResponseWriter, r *http.Request) {
	s.renderError(w, r, http.StatusNotImplemented, "Checkout is arriving.")
}

// checkoutSubmit places the order and runs the mock pay step.
func (s *Server) checkoutSubmit(w http.ResponseWriter, r *http.Request) {
	s.renderError(w, r, http.StatusNotImplemented, "Checkout is arriving.")
}
