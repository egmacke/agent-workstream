// Package web serves the browser UI and JSON API.
package web

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egmacke/agent-workstream/internal/app"
	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/connectors"
	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/legacy"
	"github.com/egmacke/agent-workstream/internal/peer"
	"github.com/egmacke/agent-workstream/internal/update"
)

//go:embed static
var staticFS embed.FS

type Server struct {
	gh        ghLogin // GitHub CLI login for this host
	App       *app.App
	Log       *slog.Logger
	Addr      string // listen address actually bound
	HookToken string
	// APIToken lets the agent-workstream MCP server (a local process, not a
	// browser) call the API; see apiTokenOK.
	APIToken string
	// SelfExe is this program, started as the assistant's MCP server.
	SelfExe string
	Version string
	// Updates watches for newer releases; nil turns the feature off.
	Updates *update.Checker
	Paths   map[string]string
	Started time.Time
	// Peer is this instance's TLS identity for other agent-workstream instances.
	Peer       *peer.Identity
	PeerError  string          // why there is no identity
	PeerListen string          // address of the peer listener, "" when off
	allowed    map[string]bool // allowed Host / Origin host:port values
	// LAN serves the UI on a network address over HTTPS with a login.
	LAN      *LANConfig
	lan      *lanAuth
	muxOnce  sync.Once
	mux      *http.ServeMux
	stopOnce sync.Once
	stop     chan struct{}
	ui       uiBus
	pairOnce sync.Once
	pairing  pairState
}

// Stop ends long-lived event streams so a graceful shutdown is quick.
func (s *Server) Stop() {
	s.stopOnce.Do(func() {
		if s.stop != nil {
			close(s.stop)
		}
	})
}

func (s *Server) Handler() http.Handler {
	if s.stop == nil {
		s.stop = make(chan struct{})
	}
	s.allowed = map[string]bool{}
	_, port, _ := net.SplitHostPort(s.Addr)
	host, _, _ := net.SplitHostPort(s.Addr)
	for _, h := range []string{"127.0.0.1", "localhost", "[::1]", host} {
		if h != "" && h != "0.0.0.0" && h != "::" {
			s.allowed[h+":"+port] = true
		}
	}
	if extra := os.Getenv("AGENT_WORKSTREAM_ALLOWED_HOSTS"); extra != "" {
		for _, h := range strings.Split(extra, ",") {
			s.allowed[strings.TrimSpace(h)] = true
		}
	}
	return s.guard(s.routes())
}

// routes builds the API and UI mux, shared by the loopback and LAN listeners.
func (s *Server) routes() *http.ServeMux {
	s.muxOnce.Do(func() { s.mux = s.buildMux() })
	return s.mux
}

func (s *Server) buildMux() *http.ServeMux {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(staticFS, "static")
	files := http.FileServer(http.FS(sub))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFileFS(w, r, sub, "index.html")
	})
	mux.Handle("GET /static/", http.StripPrefix("/static/", cacheStatic(files)))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok\n") })

	get := func(p string, h func(http.ResponseWriter, *http.Request)) { mux.HandleFunc("GET "+p, h) }
	post := func(p string, h func(http.ResponseWriter, *http.Request)) { mux.HandleFunc("POST "+p, s.write(h)) }

	get("/api/bootstrap", s.bootstrap)
	get("/api/overview", s.overview)
	get("/api/focus", s.focus)
	get("/api/checkouts", s.checkouts)
	get("/api/workenvs", s.workEnvs)
	get("/api/constellation", s.constellation)
	get("/api/item", s.item)
	get("/api/session", s.session)
	get("/api/search", s.search)
	get("/api/events", s.events)
	get("/api/diagnostics", s.diagnostics)
	get("/api/hooks/snippet", s.hookSnippet)
	get("/api/peers", s.peersInfo)
	get("/api/peers/nearby", s.nearby)
	get("/api/peers/pairing", s.pairingInfo)
	get("/api/update", s.updateStatus)
	get("/api/item/actions", s.itemActions)
	get("/api/oauth/github/status", s.githubLoginStatus)
	get("/api/oauth/notion/redirect-uri", s.notionRedirectURI)
	get("/oauth/notion/callback", s.notionCallback)
	get("/oauth/shortcut/callback", s.shortcutCallback)

	post("/api/select", s.selectWS)
	post("/api/update/check", s.updateCheck)
	post("/api/update/install", s.updateInstall)
	post("/api/settings", s.settings)
	post("/api/workspaces", s.saveWorkspace)
	post("/api/workspaces/delete", s.deleteWorkspace)
	post("/api/secrets", s.setSecret)
	post("/api/setup", s.setup)
	post("/api/item/action", s.itemAction)
	post("/api/oauth/github/start", s.githubLoginStart)
	post("/api/oauth/notion/start", s.notionLoginStart)
	post("/api/oauth/shortcut/start", s.shortcutLoginStart)
	post("/api/oauth/shortcut/finish", s.shortcutLoginFinish)
	post("/api/workstreams", s.saveWorkstream)
	post("/api/workstreams/delete", s.deleteWorkstream)
	post("/api/sync", s.sync)
	post("/api/focus/priority", s.focusPriority)
	post("/api/focus/limits", s.focusLimits)
	post("/api/focus/suspend", s.focusSuspend)
	post("/api/checkouts", s.saveCheckouts)
	post("/api/checkouts/discover", s.discoverCheckouts)
	post("/api/workenvs", s.decideWorkEnv)
	post("/api/queue/order", s.queueOrder)
	post("/api/queue/flags", s.queueFlags)
	post("/api/links", s.link)
	post("/api/claude/refresh", s.claudeRefresh)
	post("/api/sessions/start", s.sessionStart)
	post("/api/sessions/send", s.sessionSend)
	post("/api/sessions/rename", s.sessionRename)
	get("/api/gh/status", s.ghStatusGet)
	post("/api/gh/login", s.ghLoginStart)
	post("/api/gh/login/cancel", s.ghLoginCancel)
	post("/api/sessions/interrupt", s.sessionInterrupt)
	post("/api/sessions/close", s.sessionClose)
	post("/api/sessions/remote-control", s.sessionRemoteControl)
	post("/api/sessions/decide", s.sessionDecide)
	post("/api/sessions/clear-content", s.clearContent)
	post("/api/sessions/resume-pending", s.sessionResumePending)
	post("/api/environments", s.saveEnvironment)
	post("/api/environments/delete", s.deleteEnvironment)
	post("/api/environments/test", s.testEnvironment)
	post("/api/environments/hooks", s.environmentHooks)
	post("/api/environments/install", s.installEnvironment)
	post("/api/peers", s.savePeer)
	post("/api/peers/delete", s.deletePeer)
	post("/api/peers/test", s.testPeer)
	post("/api/peer-grants", s.saveGrant)
	post("/api/peer-grants/delete", s.deleteGrant)
	post("/api/peers/pairing", s.setPairing)
	post("/api/peers/pair", s.pairWith)
	post("/api/hooks/install", s.hooksInstall)
	post("/api/hooks/uninstall", s.hooksUninstall)
	post("/api/demo/fail", s.demoFail)
	mux.HandleFunc("POST /hooks/claude", s.hook)
	get("/api/ui/state", s.uiStateGet)
	post("/api/ui/state", s.uiStatePost)
	post("/api/ui/command", s.uiCommand)
	get("/api/assistant", s.assistantGet)
	post("/api/assistant/start", s.assistantStart)
	get("/api/mcp", s.mcpInfo)
	post("/api/web-password", s.setWebPassword)
	post("/logout", s.logout)
	return mux
}

func cacheStatic(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		h.ServeHTTP(w, r)
	})
}

// guard rejects requests whose Host is not an expected loopback name
// (DNS-rebinding protection) and sets security headers.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.allowed[r.Host] {
			http.Error(w, "host not allowed", http.StatusMisdirectedRequest)
			return
		}
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		next.ServeHTTP(w, r)
	})
}

// sameOrigin reports whether a request was sent by a page of this
// dashboard. Browsers mark that with Sec-Fetch-Site; without it (older
// browsers, scripts) the Origin header must name this host. Origin alone
// is not enough in browsers: some send "null" on same-origin posts.
func (s *Server) sameOrigin(r *http.Request) bool {
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" {
		return sfs == "same-origin"
	}
	o := r.Header.Get("Origin")
	u, err := url.Parse(o)
	if o == "" || err != nil || u.Host != r.Host || !s.hostOK(r, u.Host) {
		return false
	}
	return !isLAN(r) || u.Scheme == "https"
}

// write protects browser writes: same-origin Origin header plus a custom
// header (forces a CORS preflight that is never granted cross-origin).
func (s *Server) write(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.apiTokenOK(r) {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			h(w, r)
			return
		}
		if !s.sameOrigin(r) {
			http.Error(w, "cross-origin write refused", http.StatusForbidden)
			return
		}
		if legacy.Header(r.Header, "X-Agent-Workstream") != "1" {
			http.Error(w, "missing X-Agent-Workstream header", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		h(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, claude.ErrConflict), errors.Is(err, connectors.ErrConflict):
		status = http.StatusConflict
	case errors.Is(err, claude.ErrExpired):
		status = http.StatusGone
	case errors.Is(err, claude.ErrNotAllowed), errors.Is(err, connectors.ErrForbidden), errors.Is(err, app.ErrWritesOff):
		status = http.StatusForbidden
	case errors.Is(err, claude.ErrUnsupported):
		status = http.StatusNotImplemented
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	return dec.Decode(v)
}

// ---- reads ----

type wsView struct {
	core.Workspace
	Secrets     map[string]bool          `json:"secrets"`
	Credentials map[string]app.OAuthInfo `json:"credentials"`
}

func (s *Server) bootstrap(w http.ResponseWriter, r *http.Request) {
	st := s.App.Store
	wss, _ := st.Workspaces()
	views := make([]wsView, 0, len(wss))
	for _, x := range wss {
		views = append(views, wsView{Workspace: x, Secrets: st.SecretSet(x.ID), Credentials: s.App.CredentialInfo(x)})
	}
	streams, _ := st.Workstreams("")
	writeJSON(w, 200, map[string]any{
		"workspaces": views, "workstreams": streams,
		"selected": map[string]string{"workspace": st.Setting("sel.workspace"), "workstream": st.Setting("sel.workstream")},
		"theme":    st.Setting("theme"), "capabilities": s.App.Claude.Capabilities(), "host": s.App.Claude.Host(),
		"demo": s.App.Cfg.Demo, "version": s.Version, "setup_needed": s.App.SetupNeeded(), "lan": s.lanInfo(r), "secret_backend": st.SecretBackend(), "hooks": hookStatus(s.App), "peer_envs": s.App.Claude.PeerEnvironments(),
	})
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws == "" {
		ws = app.AllWorkspaces
	}
	b, err := s.App.OverviewJSON(ws, r.URL.Query().Get("stream"))
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

func (s *Server) item(w http.ResponseWriter, r *http.Request) {
	d, err := s.App.ItemDetail(r.URL.Query().Get("id"))
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, d)
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	d, err := s.App.SessionDetail(r.URL.Query().Get("id"), after)
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, d)
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.App.Search(r.URL.Query().Get("q"), r.URL.Query().Get("ws"), 40))
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	ch := s.App.Hub.Subscribe()
	defer s.App.Hub.Unsubscribe(ch)
	uc := s.ui.subscribe()
	defer s.ui.unsubscribe(uc)
	fmt.Fprintf(w, "retry: 3000\nevent: hello\ndata: %d\n\n", s.App.Store.Version())
	fl.Flush()
	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.stop:
			return
		case ev := <-ch:
			fmt.Fprintf(w, "event: %s\ndata: %d\n\n", ev, s.App.Store.Version())
			fl.Flush()
		case b := <-uc:
			fmt.Fprintf(w, "event: ui\ndata: %s\n\n", b)
			fl.Flush()
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		}
	}
}

func (s *Server) diagnostics(w http.ResponseWriter, r *http.Request) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	statuses, _ := s.App.Store.SyncStatuses()
	writeJSON(w, 200, map[string]any{
		"version": s.Version, "uptime_s": int(time.Since(s.Started).Seconds()), "rss_mib": float64(selfRSSKB()) / 1024,
		"go_heap_mib": float64(ms.HeapAlloc) / (1 << 20), "goroutines": runtime.NumGoroutine(),
		"paths": s.Paths, "listen": s.Addr, "claude": s.App.Claude.Capabilities(), "integration_overhead": s.App.Claude.Overhead(),
		"sync": statuses, "hooks": hookStatus(s.App),
	})
}

// ---- writes ----

func (s *Server) selectWS(w http.ResponseWriter, r *http.Request) {
	var b struct{ Workspace, Workstream string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	_ = s.App.Store.SetSetting("sel.workspace", b.Workspace)
	_ = s.App.Store.SetSetting("sel.workstream", b.Workstream)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) settings(w http.ResponseWriter, r *http.Request) {
	var b struct{ Theme string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	if b.Theme == "dark" || b.Theme == "light" || b.Theme == "system" {
		_ = s.App.Store.SetSetting("theme", b.Theme)
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func validID(id string) bool {
	if id == "" || len(id) > 64 || id == app.AllWorkspaces {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (s *Server) saveWorkspace(w http.ResponseWriter, r *http.Request) {
	var ws core.Workspace
	if err := decode(r, &ws); err != nil {
		fail(w, err)
		return
	}
	if !validID(ws.ID) {
		fail(w, errors.New("workspace id must be lowercase letters, digits, - or _"))
		return
	}
	if err := s.validateEnvs(ws); err != nil {
		fail(w, err)
		return
	}
	if err := s.App.Store.SaveWorkspace(ws); err != nil {
		fail(w, err)
		return
	}
	s.App.Store.Audit("workspace.save", ws.ID)
	s.App.Changed()
	writeJSON(w, 200, ws)
}

// validateEnvs checks environment kinds, ids and SSH targets, and that an
// environment id is not used by another workspace.
func (s *Server) validateEnvs(ws core.Workspace) error {
	owner := map[string]string{}
	wss, _ := s.App.Store.Workspaces()
	for _, o := range wss {
		if o.ID == ws.ID {
			continue
		}
		for _, e := range o.Environments {
			owner[e.ID] = o.ID
		}
	}
	seen := map[string]bool{}
	for i := range ws.Environments {
		e := &ws.Environments[i]
		if e.Kind == "" {
			e.Kind = "local"
		}
		if !validID(e.ID) {
			return fmt.Errorf("environment id %q: lowercase letters, digits, - or _", e.ID)
		}
		if seen[e.ID] {
			return fmt.Errorf("environment id %q is used twice", e.ID)
		}
		seen[e.ID] = true
		switch e.Kind {
		case "local":
			e.SSH = nil
		case "ssh":
			if o := owner[e.ID]; o != "" {
				return fmt.Errorf("environment id %q already belongs to workspace %q", e.ID, o)
			}
			if err := claude.ValidateSSH(e.SSH); err != nil {
				return err
			}
			if e.Enabled && len(e.Roots) == 0 {
				return fmt.Errorf("environment %q: list at least one allowed root on the host", e.ID)
			}
			if e.Host == "" || e.Host == "local" {
				e.Host = e.SSH.Host
			}
		default:
			return fmt.Errorf("environment kind %q is not supported", e.Kind)
		}
	}
	return nil
}

// saveEnvironment adds or replaces one environment in a workspace.
func (s *Server) saveEnvironment(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Workspace   string           `json:"workspace"`
		Environment core.Environment `json:"environment"`
	}
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	ws, ok := s.App.Store.Workspace(b.Workspace)
	if !ok {
		fail(w, errors.New("unknown workspace"))
		return
	}
	replaced := false
	for i, e := range ws.Environments {
		if e.ID == b.Environment.ID {
			ws.Environments[i], replaced = b.Environment, true
		}
	}
	if !replaced {
		ws.Environments = append(ws.Environments, b.Environment)
	}
	if err := s.validateEnvs(ws); err != nil {
		fail(w, err)
		return
	}
	if err := s.App.Store.SaveWorkspace(ws); err != nil {
		fail(w, err)
		return
	}
	s.App.Store.Audit("environment.save", ws.ID+"/"+b.Environment.ID)
	s.App.Changed()
	go s.App.Claude.Refresh(context.Background())
	for _, e := range ws.Environments {
		if e.ID == b.Environment.ID {
			writeJSON(w, 200, e)
			return
		}
	}
}

func (s *Server) deleteEnvironment(w http.ResponseWriter, r *http.Request) {
	var b struct{ Workspace, ID string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	ws, ok := s.App.Store.Workspace(b.Workspace)
	if !ok {
		fail(w, errors.New("unknown workspace"))
		return
	}
	var keep []core.Environment
	for _, e := range ws.Environments {
		if e.ID != b.ID {
			keep = append(keep, e)
		}
	}
	ws.Environments = keep
	if err := s.App.Store.SaveWorkspace(ws); err != nil {
		fail(w, err)
		return
	}
	s.App.Store.Audit("environment.delete", ws.ID+"/"+b.ID)
	s.App.Changed()
	go s.App.Claude.Refresh(context.Background())
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) testEnvironment(w http.ResponseWriter, r *http.Request) {
	var b struct{ ID string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	st, err := s.App.Claude.TestRemote(ctx, b.ID)
	if err != nil {
		writeJSON(w, 502, map[string]any{"error": err.Error(), "status": st})
		return
	}
	writeJSON(w, 200, map[string]any{"status": st})
}

// installEnvironment installs or updates agent-workstream on an SSH host.
func (s *Server) installEnvironment(w http.ResponseWriter, r *http.Request) {
	var b struct{ ID string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Minute)
	defer cancel()
	s.App.Store.Audit("environment.install", b.ID)
	res, err := s.App.Claude.InstallRemote(ctx, b.ID)
	if err != nil {
		writeJSON(w, 502, map[string]any{"error": err.Error(), "result": res})
		return
	}
	writeJSON(w, 200, map[string]any{"result": res})
}

func (s *Server) environmentHooks(w http.ResponseWriter, r *http.Request) {
	var b struct{ ID, Op string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	res, err := s.App.Claude.RemoteHooks(ctx, b.ID, b.Op)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(res)
}

func (s *Server) deleteWorkspace(w http.ResponseWriter, r *http.Request) {
	var b struct{ ID string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	if err := s.App.Store.DeleteWorkspace(b.ID); err != nil {
		fail(w, err)
		return
	}
	s.App.Changed()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) setSecret(w http.ResponseWriter, r *http.Request) {
	var b struct{ Workspace, Provider, Value string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	if b.Provider != "shortcut" && b.Provider != "github" && b.Provider != "notion" {
		fail(w, errors.New("unknown provider"))
		return
	}
	if _, ok := s.App.Store.Workspace(b.Workspace); !ok {
		fail(w, errors.New("unknown workspace"))
		return
	}
	if err := s.App.Store.SetSecret(b.Workspace, b.Provider, strings.TrimSpace(b.Value)); err != nil {
		fail(w, err)
		return
	}
	s.App.Store.Audit("secret.set", b.Workspace+"/"+b.Provider)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) saveWorkstream(w http.ResponseWriter, r *http.Request) {
	var ws core.Workstream
	if err := decode(r, &ws); err != nil {
		fail(w, err)
		return
	}
	if !validID(ws.ID) || !validID(ws.Workspace) {
		fail(w, errors.New("invalid workstream or workspace id"))
		return
	}
	if err := s.App.Store.SaveWorkstream(ws); err != nil {
		fail(w, err)
		return
	}
	s.App.Changed()
	writeJSON(w, 200, ws)
}

func (s *Server) deleteWorkstream(w http.ResponseWriter, r *http.Request) {
	var b struct{ ID string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	_ = s.App.Store.DeleteWorkstream(b.ID)
	s.App.Changed()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) sync(w http.ResponseWriter, r *http.Request) {
	var b struct{ Workspace, Source string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	var targets [][2]string
	wss, _ := s.App.Store.Workspaces()
	for _, ws := range wss {
		if b.Workspace != "" && b.Workspace != app.AllWorkspaces && ws.ID != b.Workspace {
			continue
		}
		for _, src := range app.Sources {
			if b.Source == "" || b.Source == src {
				targets = append(targets, [2]string{ws.ID, src})
			}
		}
	}
	for _, t := range targets {
		t := t
		go func() { _ = s.App.SyncNow(context.Background(), t[0], t[1]) }()
	}
	writeJSON(w, 202, map[string]int{"started": len(targets)})
}

func (s *Server) queueOrder(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Queue string   `json:"queue"`
		IDs   []string `json:"ids"`
	}
	if err := decode(r, &b); err != nil || (b.Queue != "tickets" && b.Queue != "projects") || len(b.IDs) > 2000 {
		fail(w, errors.New("bad queue order"))
		return
	}
	if err := s.App.Store.SetQueueOrder(b.Queue, "", b.IDs); err != nil {
		fail(w, err)
		return
	}
	s.App.Changed()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) queueFlags(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Queue      string `json:"queue"`
		ID         string `json:"id"`
		Pinned     *bool  `json:"pinned"`
		DeferUntil string `json:"defer_until"` // RFC3339, "" = no change, "none" = clear
		Reset      bool   `json:"reset_rank"`
	}
	if err := decode(r, &b); err != nil || (b.Queue != "tickets" && b.Queue != "projects") || b.ID == "" {
		fail(w, errors.New("bad queue flags"))
		return
	}
	var until *time.Time
	switch b.DeferUntil {
	case "":
	case "none":
		t := time.Time{}
		until = &t
	default:
		t, err := time.Parse(time.RFC3339, b.DeferUntil)
		if err != nil {
			fail(w, err)
			return
		}
		until = &t
	}
	if err := s.App.Store.SetQueueFlags(b.Queue, b.ID, b.Pinned, until, b.Reset); err != nil {
		fail(w, err)
		return
	}
	s.App.Changed()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) link(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Workspace string `json:"workspace"`
		Src       string `json:"src"`
		Dst       string `json:"dst"`
		Kind      string `json:"kind"`
		Origin    string `json:"origin"` // manual | rejected | "" (remove)
		Evidence  string `json:"evidence"`
	}
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	switch b.Kind {
	case core.LinkSession, core.LinkPR, core.LinkProject, core.LinkNote, core.LinkRelates, core.LinkEpic:
	default:
		fail(w, errors.New("unsupported link kind"))
		return
	}
	if b.Origin != core.OriginManual && b.Origin != core.OriginRejected && b.Origin != "" {
		fail(w, errors.New("origin must be manual, rejected or empty"))
		return
	}
	if b.Src == "" || b.Dst == "" {
		fail(w, errors.New("src and dst required"))
		return
	}
	if b.Workspace == "" {
		if it, ok := s.App.Store.Item(b.Src); ok {
			b.Workspace = it.Workspace
		}
	}
	if b.Evidence == "" {
		b.Evidence = "linked in dashboard"
	}
	if err := s.App.Store.SetManualLink(b.Workspace, core.Link{Src: b.Src, Dst: b.Dst, Kind: b.Kind, Evidence: b.Evidence}, b.Origin); err != nil {
		fail(w, err)
		return
	}
	s.App.Store.Audit("link."+firstNonEmpty(b.Origin, "remove"), b.Src+" -> "+b.Dst)
	s.App.Changed()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func (s *Server) claudeRefresh(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	s.App.Claude.Refresh(ctx)
	writeJSON(w, 200, s.App.Claude.Capabilities())
}

func (s *Server) sessionStart(w http.ResponseWriter, r *http.Request) {
	var o claude.StartOpts
	if err := decode(r, &o); err != nil {
		fail(w, err)
		return
	}
	sess, err := s.App.Claude.Start(o)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, sess)
}

func (s *Server) sessionRename(w http.ResponseWriter, r *http.Request) {
	var b struct{ ID, Name string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	sess, err := s.App.Claude.Rename(b.ID, b.Name)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, sess)
}

func (s *Server) sessionSend(w http.ResponseWriter, r *http.Request) {
	var b struct{ ID, Text string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	if err := s.App.Claude.Send(b.ID, b.Text); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) sessionInterrupt(w http.ResponseWriter, r *http.Request) {
	var b struct{ ID string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	if err := s.App.Claude.Interrupt(b.ID); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) sessionClose(w http.ResponseWriter, r *http.Request) {
	var b struct{ ID string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	if err := s.App.Claude.Close(b.ID); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// sessionRemoteControl attaches a pasted Remote Control link to a session
// (an empty link removes it).
func (s *Server) sessionRemoteControl(w http.ResponseWriter, r *http.Request) {
	var b struct{ ID, Link string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	u, err := s.App.SetRemoteControl(b.ID, b.Link)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]string{"url": u})
}

func (s *Server) sessionDecide(w http.ResponseWriter, r *http.Request) {
	var b struct {
		RequestID string `json:"request_id"`
		claude.Decision
	}
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	req, err := s.App.Claude.Decide(b.RequestID, b.Decision)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		status := 400
		switch {
		case errors.Is(err, claude.ErrConflict):
			status = 409
		case errors.Is(err, claude.ErrExpired):
			status = 410
		case errors.Is(err, claude.ErrUnsupported):
			status = 501
		case errors.Is(err, claude.ErrNotAllowed):
			status = 403
		}
		writeJSON(w, status, map[string]any{"error": err.Error(), "request": req})
		return
	}
	writeJSON(w, 200, map[string]any{"request": req})
}

func (s *Server) clearContent(w http.ResponseWriter, r *http.Request) {
	if err := s.App.Store.ClearSessionContent(); err != nil {
		fail(w, err)
		return
	}
	s.App.Store.Audit("sessions.clear-content", "")
	s.App.Changed()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) demoFail(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Workspace, Provider string
		Fail                bool
	}
	if err := decode(r, &b); err != nil || !s.App.Cfg.Demo {
		fail(w, errors.New("demo mode only"))
		return
	}
	connectors.DemoFailures.Lock()
	connectors.DemoFailures.M[b.Workspace+"/"+b.Provider] = b.Fail
	connectors.DemoFailures.Unlock()
	go func() { _ = s.App.SyncNow(context.Background(), b.Workspace, b.Provider) }()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// ---- hooks ----

func (s *Server) hook(w http.ResponseWriter, r *http.Request) {
	tok := legacy.Header(r.Header, "X-Agent-Workstream-Token")
	if s.HookToken == "" || subtle.ConstantTimeCompare([]byte(tok), []byte(s.HookToken)) != 1 {
		http.Error(w, "bad token", http.StatusUnauthorized)
		return
	}
	var ev claude.HookEvent
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&ev); err != nil {
		http.Error(w, "bad body", 400)
		return
	}
	host := legacy.Header(r.Header, "X-Agent-Workstream-Host")
	if !validHost(host) {
		host = ""
	}
	s.App.Claude.HandleHook(ev, host, strings.TrimSpace(r.Header.Get("X-Remote-Control-Session")))
	// Empty JSON object: no decision, Claude's normal permission flow continues.
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, "{}")
}

func validHost(h string) bool {
	if h == "" || len(h) > 100 {
		return false
	}
	for _, c := range h {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_') {
			return false
		}
	}
	return true
}

func selfRSSKB() int64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			f := strings.Fields(line)
			if len(f) >= 2 {
				n, _ := strconv.ParseInt(f[1], 10, 64)
				return n
			}
		}
	}
	return 0
}

// POST /api/sessions/resume-pending: resume sessions a restart cut off
// mid-task. The browser calls it when the dashboard loads.
func (s *Server) sessionResumePending(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.App.Claude.ResumePending())
}
