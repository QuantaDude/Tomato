package webapp

import "net/http"

// stub: replaced by the support implementation agent.

// supportPage renders the support chat screen.
func (s *Server) supportPage(w http.ResponseWriter, r *http.Request) {
	s.renderError(w, r, http.StatusNotImplemented, "Support chat is arriving.")
}

// supportAsk answers one chat turn through the support service.
func (s *Server) supportAsk(w http.ResponseWriter, r *http.Request) {
	s.renderFragment(w, "chat-turn.gohtml", http.StatusNotImplemented, nil)
}
