package webapp

import "net/http"

// adminOrdersPage renders the orders slice's table; the stub below is
// replaced by the search, filter and pagination work of patch 3.
func (s *Server) adminOrdersPage(w http.ResponseWriter, r *http.Request) {
	s.renderPage(w, "admin-orders.gohtml", http.StatusOK, adminStubPage{
		Common: s.adminCommon(r, "Orders", "orders"),
	})
}

// adminOrderPage renders one order's admin detail page: the status
// events and the offer history arrive with the orders slice.
func (s *Server) adminOrderPage(w http.ResponseWriter, r *http.Request) {
	s.renderPage(w, "admin-order.gohtml", http.StatusOK, adminStubPage{
		Common: s.adminCommon(r, "Order", "orders"),
	})
}
