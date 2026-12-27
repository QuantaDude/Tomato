package webapp

import "net/http"

// adminCommon fills the shared page data with the admin section name
// the sidebar highlights on that page.
func (s *Server) adminCommon(r *http.Request, title, nav string) Common {
	c := s.common(r, title)
	c.Nav = nav
	return c
}
