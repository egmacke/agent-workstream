package web

import (
	"context"
	"errors"
	"net/http"

	"github.com/egmacke/agent-workstream/internal/app"
	"github.com/egmacke/agent-workstream/internal/connectors"
)

// GET /api/item/actions?id=  what the user may change on an item now.
func (s *Server) itemActions(w http.ResponseWriter, r *http.Request) {
	specs, off, err := s.App.ItemActions(r.Context(), r.URL.Query().Get("id"))
	if err != nil {
		fail(w, err)
		return
	}
	if specs == nil {
		specs = []connectors.ActionSpec{}
	}
	writeJSON(w, 200, map[string]any{"actions": specs, "disabled": off})
}

// POST /api/item/action {id, kind, value, expect}
func (s *Server) itemAction(w http.ResponseWriter, r *http.Request) {
	var b struct {
		ID string `json:"id"`
		connectors.Action
	}
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	if b.ID == "" || b.Kind == "" {
		fail(w, errors.New("id and kind are required"))
		return
	}
	res, err := s.App.ItemAction(r.Context(), b.ID, b.Action)
	if err != nil {
		fail(w, err)
		return
	}
	s.App.Changed()
	writeJSON(w, 200, res)
}

// POST /api/setup {workspace, providers: {shortcut: {token, allow_writes}, ...}}
// Tokens are validated with the provider, then sealed; they are never
// sent back.
func (s *Server) setup(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Workspace string                    `json:"workspace"`
		Providers map[string]app.SetupInput `json:"providers"`
	}
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	for p := range b.Providers {
		if p != "shortcut" && p != "github" && p != "notion" {
			fail(w, errors.New("unknown provider "+p))
			return
		}
	}
	res, err := s.App.Setup(r.Context(), b.Workspace, b.Providers)
	if err != nil {
		fail(w, err)
		return
	}
	for _, x := range res {
		if x.Error == "" {
			go func(p string) { _ = s.App.SyncNow(context.Background(), b.Workspace, p) }(x.Provider)
		}
	}
	writeJSON(w, 200, map[string]any{"results": res, "secret_backend": s.App.Store.SecretBackend()})
}
