package web

import (
	"net"
	"net/http"
	"os"

	"github.com/egmacke/agent-workstream/internal/app"
	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/hookcfg"
)

// hookURL always targets loopback: hooks come from this machine, and the
// listen address may be a wildcard such as 0.0.0.0.
func (s *Server) hookURL() string {
	_, port, _ := net.SplitHostPort(s.Addr)
	return "http://127.0.0.1:" + port + hookcfg.Marker
}

func (s *Server) hookHandler() map[string]any {
	host, _ := os.Hostname()
	return hookcfg.Handler(s.hookURL(), s.HookToken, host)
}

func (s *Server) hookSnippet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"hooks": hookcfg.Snippet(s.hookHandler()), "events": hookcfg.Events,
		"settings_path": settingsPath(r.URL.Query().Get("profile"))})
}

func settingsPath(profile string) string { return hookcfg.SettingsPath(claude.ClaudeHome(), profile) }

type hookState struct {
	Installed bool   `json:"installed"`
	Path      string `json:"path"`
	Events    int    `json:"events"`
	LastEvent bool   `json:"events_received"`
}

func hookStatus(a *app.App) hookState {
	p := settingsPath("")
	st := hookState{Path: p, LastEvent: a.Claude.Capabilities().HooksSeen}
	st.Installed, st.Events = hookcfg.Status(p)
	return st
}

func (s *Server) hooksInstall(w http.ResponseWriter, r *http.Request) {
	var b struct{ Profile string }
	_ = decode(r, &b)
	p := settingsPath(b.Profile)
	if err := hookcfg.Install(p, s.hookHandler()); err != nil {
		fail(w, err)
		return
	}
	s.App.Store.Audit("hooks.install", p)
	writeJSON(w, 200, map[string]any{"ok": true, "path": p, "events": hookcfg.Events})
}

func (s *Server) hooksUninstall(w http.ResponseWriter, r *http.Request) {
	var b struct{ Profile string }
	_ = decode(r, &b)
	p := settingsPath(b.Profile)
	if err := hookcfg.Uninstall(p); err != nil {
		fail(w, err)
		return
	}
	s.App.Store.Audit("hooks.uninstall", p)
	writeJSON(w, 200, map[string]any{"ok": true, "path": p})
}
