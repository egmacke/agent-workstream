package web

import (
	"errors"
	"net/http"

	"github.com/egmacke/agent-tracker/internal/app"
)

// GET /api/focus?ws=<id>&unassigned=1
func (s *Server) focus(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws == "" {
		ws = app.AllWorkspaces
	}
	f, err := s.App.BuildFocus(ws, r.URL.Query().Get("unassigned") == "1")
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, f)
}

// POST /api/focus/priority {"ids": [epic ids, first = primary focus]}
func (s *Server) focusPriority(w http.ResponseWriter, r *http.Request) {
	var b struct {
		IDs []string `json:"ids"`
	}
	if err := decode(r, &b); err != nil || len(b.IDs) > 500 {
		fail(w, errors.New("bad epic order"))
		return
	}
	for _, id := range b.IDs {
		if id == "" || len(id) > 200 {
			fail(w, errors.New("bad epic id"))
			return
		}
	}
	if err := s.App.SetEpicPriority(b.IDs); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// POST /api/focus/limits {"wip": n, "agents": n}
func (s *Server) focusLimits(w http.ResponseWriter, r *http.Request) {
	var b struct{ WIP, Agents int }
	if err := decode(r, &b); err != nil || b.WIP < 0 || b.WIP > 200 || b.Agents < 0 || b.Agents > 50 {
		fail(w, errors.New("bad limits"))
		return
	}
	if err := s.App.SetFocusLimits(b.WIP, b.Agents); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}
