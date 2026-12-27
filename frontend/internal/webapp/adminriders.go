package webapp

import "net/http"

// adminRidersPage renders the fleet slice's riders table; the stub below
// is replaced by the online, load and last-seen work of patch 3.
func (s *Server) adminRidersPage(w http.ResponseWriter, r *http.Request) {
	s.renderPage(w, "admin-riders.gohtml", http.StatusOK, adminStubPage{
		Common: s.adminCommon(r, "Riders", "riders"),
	})
}
