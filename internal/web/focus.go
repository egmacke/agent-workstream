package web

import (
	"errors"
	"net/http"
	"time"

	"github.com/egmacke/agent-workstream/internal/app"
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

// suspendChoices are the periods the browser offers; anything else is refused.
var suspendChoices = map[string]time.Duration{"5m": 5 * time.Minute, "15m": 15 * time.Minute, "1h": time.Hour, "4h": 4 * time.Hour, "1d": 24 * time.Hour, "1w": 7 * 24 * time.Hour}

// POST /api/focus/suspend {"ids": [...], "for": "15m"} puts stories or steps
// aside; "for": "hold" until they are resumed, "for": "none" brings them back.
func (s *Server) focusSuspend(w http.ResponseWriter, r *http.Request) {
	var b struct {
		IDs []string `json:"ids"`
		For string   `json:"for"`
	}
	if err := decode(r, &b); err != nil || len(b.IDs) == 0 || len(b.IDs) > 100 {
		fail(w, errors.New("bad suspend request"))
		return
	}
	for _, id := range b.IDs {
		if id == "" || len(id) > 300 {
			fail(w, errors.New("bad id"))
			return
		}
	}
	var until time.Time
	if b.For == "hold" {
		until = app.FocusHoldUntil
	} else if b.For != "none" {
		d, ok := suspendChoices[b.For]
		if !ok {
			fail(w, errors.New("unknown period "+b.For))
			return
		}
		until = time.Now().Add(d)
	}
	if err := s.App.SuspendFocus(b.IDs, until); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"until": until})
}
