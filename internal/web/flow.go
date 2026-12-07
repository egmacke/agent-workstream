package web

import "net/http"

// GET /api/constellation?id=<epic or project item id>
func (s *Server) constellation(w http.ResponseWriter, r *http.Request) {
	c, err := s.App.BuildConstellation(r.URL.Query().Get("id"))
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, c)
}
