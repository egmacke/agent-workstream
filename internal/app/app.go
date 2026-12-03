// Package app wires the store, connectors and Claude manager together:
// background sync, overview computation and change notification.
package app

import (
	"context"
	"errors"
	"log/slog"
	"math/rand"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/egmacke/agent-tracker/internal/claude"
	"github.com/egmacke/agent-tracker/internal/connectors"
	"github.com/egmacke/agent-tracker/internal/core"
	"github.com/egmacke/agent-tracker/internal/store"
)

type Config struct {
	Demo       bool
	BenchScale bool
}

type App struct {
	Cfg    Config
	Store  *store.Store
	Claude *claude.Manager
	Log    *slog.Logger
	Hub    *Hub

	real map[string]connectors.Connector
	demo map[string]connectors.Connector

	mu      sync.Mutex
	running map[string]bool // ws/source
	cache   map[string]cached
	ghTok   struct {
		at  time.Time
		tok string
	}
}

type cached struct {
	version int64
	bucket  int64
	body    []byte
}

func New(cfg Config, st *store.Store, cm *claude.Manager, log *slog.Logger) *App {
	h := connectors.NewHTTP()
	a := &App{Cfg: cfg, Store: st, Claude: cm, Log: log, Hub: NewHub(), running: map[string]bool{}, cache: map[string]cached{}}
	a.real = map[string]connectors.Connector{
		"shortcut": connectors.NewShortcut(h, ""),
		"github":   connectors.NewGitHub(h, ""),
		"notion":   connectors.NewNotion(h, ""),
	}
	scale := func(ws string) connectors.DemoScale {
		if cfg.BenchScale {
			if ws == "synap-demo" {
				return connectors.BenchScale
			}
			return connectors.DemoScale{}
		}
		if ws == "synap-demo" {
			return connectors.DemoScale{Stories: 160, Epics: 12, Projects: 10, PRs: 40}
		}
		return connectors.DemoScale{Stories: 24, Epics: 3, Projects: 3, PRs: 6}
	}
	a.demo = map[string]connectors.Connector{
		"shortcut": connectors.Demo("shortcut", scale),
		"github":   connectors.Demo("github", scale),
		"notion":   connectors.Demo("notion", scale),
	}
	cm.Notify = a.Changed
	cm.Watching = a.Hub.Watching
	cm.Environments = a.Environments
	cm.Peers = st.Peers
	return a
}

// Changed invalidates caches lazily (version-based) and pushes an SSE tick.
func (a *App) Changed() { a.Hub.Broadcast("changed") }

// Environments returns all enabled environments across workspaces (deduplicated by id).
func (a *App) Environments() []core.Environment {
	wss, _ := a.Store.Workspaces()
	seen := map[string]bool{}
	var out []core.Environment
	for _, w := range wss {
		for _, e := range w.Environments {
			if e.Enabled && !seen[e.ID] {
				seen[e.ID] = true
				out = append(out, e)
			}
		}
	}
	return out
}

// ---- sync ----

func (a *App) connector(ws core.Workspace, source string) connectors.Connector {
	if ws.Demo {
		return a.demo[source]
	}
	return a.real[source]
}

func enabled(ws core.Workspace, source string) bool {
	switch source {
	case "shortcut":
		return ws.Shortcut.Enabled
	case "github":
		return ws.GitHub.Enabled
	case "notion":
		return ws.Notion.Enabled
	}
	return false
}

var Sources = []string{"shortcut", "github", "notion"}

func (a *App) token(ws core.Workspace, source string) string {
	if ws.Demo {
		return "demo"
	}
	if t := a.Store.Secret(ws.ID, source); t != "" {
		return t
	}
	if source == "github" && ws.GitHub.UseGH {
		return a.ghToken()
	}
	return ""
}

// ghToken reads a token from the GitHub CLI (cached; avoids frequent spawning).
func (a *App) ghToken() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ghTok.tok != "" && time.Since(a.ghTok.at) < 30*time.Minute {
		return a.ghTok.tok
	}
	if t := os.Getenv("GH_TOKEN"); t != "" {
		a.ghTok.tok, a.ghTok.at = t, time.Now()
		return t
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "gh", "auth", "token").Output()
	if err != nil {
		return ""
	}
	a.ghTok.tok, a.ghTok.at = strings.TrimSpace(string(out)), time.Now()
	return a.ghTok.tok
}

// SyncNow runs one source for one workspace (no-op if already running).
func (a *App) SyncNow(ctx context.Context, wsID, source string) error {
	ws, ok := a.Store.Workspace(wsID)
	if !ok {
		return errors.New("unknown workspace")
	}
	if !enabled(ws, source) {
		return errors.New(source + " is not enabled for this workspace")
	}
	key := wsID + "/" + source
	a.mu.Lock()
	if a.running[key] {
		a.mu.Unlock()
		return nil
	}
	a.running[key] = true
	a.mu.Unlock()
	a.Changed()
	defer func() {
		a.mu.Lock()
		delete(a.running, key)
		a.mu.Unlock()
		a.Changed()
	}()
	tok := a.token(ws, source)
	start := time.Now()
	if tok == "" {
		err := errors.New("no credentials configured")
		a.Store.RecordSync(wsID, source, start, err, 0, "")
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	c := a.connector(ws, source)
	cursor := a.Store.SyncCursor(wsID, source)
	// Do a full sync at least every 6th run so retired records disappear.
	if rand.Intn(6) == 0 {
		cursor = ""
	}
	snap, err := c.Sync(ctx, ws, tok, cursor)
	if err != nil {
		a.Log.Warn("sync failed", "workspace", wsID, "source", source, "err", redact(err.Error(), tok))
		a.Store.RecordSync(wsID, source, start, errors.New(redact(err.Error(), tok)), 0, "")
		return err
	}
	if err := a.Store.ApplySnapshot(wsID, source, snap); err != nil {
		a.Store.RecordSync(wsID, source, start, err, 0, "")
		return err
	}
	a.Store.RecordSync(wsID, source, start, nil, len(snap.Items), snap.Cursor)
	a.resolve(wsID)
	a.Log.Info("synced", "workspace", wsID, "source", source, "items", len(snap.Items), "ms", time.Since(start).Milliseconds())
	return nil
}

func redact(s, tok string) string {
	if tok != "" && len(tok) > 4 {
		s = strings.ReplaceAll(s, tok, "[redacted]")
	}
	return s
}

func (a *App) resolve(wsID string) {
	items, err := a.Store.Items(wsID)
	if err != nil {
		return
	}
	_ = a.Store.ReplaceDerivedLinks(wsID, core.ResolveLinks(wsID, items))
}

// RunSync schedules background syncs with bounded concurrency.
func (a *App) RunSync(ctx context.Context) {
	sem := make(chan struct{}, 2)
	last := map[string]time.Time{}
	for {
		wss, _ := a.Store.Workspaces()
		statuses, _ := a.Store.SyncStatuses()
		for _, st := range statuses {
			if st.LastAttempt != nil {
				k := st.Workspace + "/" + st.Source
				if last[k].IsZero() {
					last[k] = *st.LastAttempt
				}
			}
		}
		for _, ws := range wss {
			every := time.Duration(ws.SyncMinutes) * time.Minute
			if every <= 0 {
				every = 5 * time.Minute
			}
			if !a.Hub.Watching() {
				every *= 3 // nobody looking: refresh less often
			}
			for _, src := range Sources {
				k := ws.ID + "/" + src
				if !enabled(ws, src) || time.Since(last[k]) < every {
					continue
				}
				last[k] = time.Now()
				wsID, source := ws.ID, src
				select {
				case sem <- struct{}{}:
					go func() {
						defer func() { <-sem }()
						_ = a.SyncNow(ctx, wsID, source)
					}()
				default:
					last[k] = time.Time{} // try again next tick
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(15 * time.Second):
		}
	}
}

// SyncRunning reports whether a sync is in progress.
func (a *App) SyncRunning(ws, source string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running[ws+"/"+source]
}
