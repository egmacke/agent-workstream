package web

import (
	"errors"
	"net/http"

	"github.com/egmacke/agent-tracker/internal/app"
)

// GET /api/checkouts?item=<id>: saved checkouts with live state, ranked for the item.
func (s *Server) checkouts(w http.ResponseWriter, r *http.Request) {
	item := r.URL.Query().Get("item")
	if len(item) > 300 {
		fail(w, errors.New("bad item id"))
		return
	}
	writeJSON(w, 200, s.App.ListCheckouts(item))
}

// POST /api/checkouts {"checkouts": [...]}: replace the saved list.
func (s *Server) saveCheckouts(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Checkouts []app.Checkout `json:"checkouts"`
	}
	if err := decode(r, &b); err != nil {
		fail(w, errors.New("bad checkout list"))
		return
	}
	if err := s.App.SetCheckouts(b.Checkouts); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, s.App.ListCheckouts(""))
}

// POST /api/checkouts/discover {"env": id}: find checkouts under a local
// environment's roots. Nothing is saved.
func (s *Server) discoverCheckouts(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Env string `json:"env"`
	}
	if err := decode(r, &b); err != nil || b.Env == "" || len(b.Env) > 200 {
		fail(w, errors.New("bad environment"))
		return
	}
	found, err := s.App.DiscoverCheckouts(b.Env)
	if err != nil {
		fail(w, err)
		return
	}
	if found == nil {
		found = []app.Checkout{}
	}
	writeJSON(w, 200, map[string]any{"checkouts": found})
}
