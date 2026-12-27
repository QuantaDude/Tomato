package webapp

import "net/http"

// adminMapPage renders the fleet slice's live map; the stub below is
// replaced by the Leaflet fleet over the admin stream of patch 3.
func (s *Server) adminMapPage(w http.ResponseWriter, r *http.Request) {
	s.renderPage(w, "admin-map.gohtml", http.StatusOK, adminStubPage{
		Common: s.adminCommon(r, "Live map", "map"),
	})
}
