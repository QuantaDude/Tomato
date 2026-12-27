package webapp

import "net/http"

// adminDelaysPage renders the delays slice's page; the stub below is
// replaced by the late-orders table and the surge state of patch 3.
func (s *Server) adminDelaysPage(w http.ResponseWriter, r *http.Request) {
	s.renderPage(w, "admin-delays.gohtml", http.StatusOK, adminStubPage{
		Common: s.adminCommon(r, "Delays & surge", "delays"),
	})
}

// adminStubPage is the shared data of the skeleton's placeholder pages;
// every slice replaces the stubs with its own page data.
type adminStubPage struct {
	Common
}
