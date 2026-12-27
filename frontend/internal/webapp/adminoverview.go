package webapp

import "net/http"

// adminOverview renders the shell the overview slice fills: the KPI
// band, the alert strip and the dispatch pulse land here with patch 3.
func (s *Server) adminOverview(w http.ResponseWriter, r *http.Request) {
	s.renderPage(w, "admin-home.gohtml", http.StatusOK, adminHomePage{
		Common: s.adminCommon(r, "Operations", "overview"),
	})
}

// adminStream feeds the console's live updates; the overview slice
// replaces this stub with the real event stream.
func (s *Server) adminStream(w http.ResponseWriter, r *http.Request) {
	s.renderError(w, r, http.StatusServiceUnavailable,
		"The live stream arrives with the admin patch.")
}
