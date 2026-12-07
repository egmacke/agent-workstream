package web

import (
	"net/http"

	"github.com/egmacke/agent-workstream/internal/app"
)

// GET /api/flow?ws=  work by stage and workstream, for the overview.
func (s *Server) flow(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws == "" {
		ws = app.AllWorkspaces
	}
	f, err := s.App.BuildFlow(ws)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, f)
}

// GET /api/constellation?id=<epic or project item id>
func (s *Server) constellation(w http.ResponseWriter, r *http.Request) {
	c, err := s.App.BuildConstellation(r.URL.Query().Get("id"))
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, c)
}
