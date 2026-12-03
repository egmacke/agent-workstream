package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egmacke/agent-tracker/internal/app"
	"github.com/egmacke/agent-tracker/internal/claude"
)

// Hook events forwarded to the dashboard. PreToolUse is omitted to keep
// overhead low; PostToolUse marks a prompt as resolved.
var hookEvents = []string{"SessionStart", "UserPromptSubmit", "PermissionRequest", "PermissionDenied", "PostToolUse",
	"Notification", "Stop", "StopFailure", "SubagentStart", "SubagentStop", "SessionEnd"}

const hookMarker = "/hooks/claude"

func (s *Server) hookURL() string { return "http://" + s.Addr + hookMarker }

// hookConfig returns the http hook handler for one event. It never blocks
// Claude: failures are non-blocking by default and the endpoint returns {}.
func (s *Server) hookConfig() map[string]any {
	host, _ := os.Hostname()
	return map[string]any{
		"type":    "http",
		"url":     s.hookURL(),
		"timeout": 3,
		"headers": map[string]string{
			"X-Agent-Tracker-Token":    s.HookToken,
			"X-Agent-Tracker-Host":     host,
			"X-Remote-Control-Session": "$CLAUDE_CODE_BRIDGE_SESSION_ID",
		},
		"allowedEnvVars": []string{"CLAUDE_CODE_BRIDGE_SESSION_ID"},
	}
}

func (s *Server) hookSnippet(w http.ResponseWriter, r *http.Request) {
	hooks := map[string]any{}
	for _, ev := range hookEvents {
		hooks[ev] = []any{map[string]any{"hooks": []any{s.hookConfig()}}}
	}
	writeJSON(w, 200, map[string]any{"hooks": hooks, "events": hookEvents, "settings_path": settingsPath(r.URL.Query().Get("profile"))})
}

func settingsPath(profile string) string {
	dir := claude.ClaudeHome()
	if profile != "" {
		if strings.HasPrefix(profile, "~/") {
			h, _ := os.UserHomeDir()
			profile = filepath.Join(h, profile[2:])
		}
		dir = profile
	}
	return filepath.Join(dir, "settings.json")
}

type hookState struct {
	Installed bool   `json:"installed"`
	Path      string `json:"path"`
	Events    int    `json:"events"`
	LastEvent bool   `json:"events_received"`
}

func hookStatus(a *app.App) hookState {
	p := settingsPath("")
	st := hookState{Path: p, LastEvent: a.Claude.Capabilities().HooksSeen}
	b, err := os.ReadFile(p)
	if err != nil {
		return st
	}
	st.Events = strings.Count(string(b), hookMarker)
	st.Installed = st.Events > 0
	return st
}

func readSettings(p string) (map[string]any, []byte, error) {
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	m := map[string]any{}
	if len(strings.TrimSpace(string(b))) > 0 {
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, nil, fmt.Errorf("%s is not valid JSON; not modifying it: %w", p, err)
		}
	}
	return m, b, nil
}

// removeOurs drops handlers that point at this dashboard from a hooks map.
func removeOurs(hooks map[string]any) {
	for ev, v := range hooks {
		groups, _ := v.([]any)
		var keep []any
		for _, g := range groups {
			gm, _ := g.(map[string]any)
			hs, _ := gm["hooks"].([]any)
			var hk []any
			for _, h := range hs {
				hm, _ := h.(map[string]any)
				if u, _ := hm["url"].(string); strings.Contains(u, hookMarker) {
					continue
				}
				hk = append(hk, h)
			}
			if len(hk) > 0 {
				gm["hooks"] = hk
				keep = append(keep, gm)
			}
		}
		if len(keep) == 0 {
			delete(hooks, ev)
		} else {
			hooks[ev] = keep
		}
	}
}

func writeSettings(p string, m map[string]any, orig []byte) error {
	if orig != nil {
		bak := p + ".agent-tracker-backup-" + time.Now().Format("20060102-150405")
		if err := os.WriteFile(bak, orig, 0o600); err != nil {
			return err
		}
	}
	out, _ := json.MarshalIndent(m, "", "  ")
	tmp := p + ".tmp"
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(tmp, append(out, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (s *Server) hooksInstall(w http.ResponseWriter, r *http.Request) {
	var b struct{ Profile string }
	_ = decode(r, &b)
	p := settingsPath(b.Profile)
	m, orig, err := readSettings(p)
	if err != nil {
		fail(w, err)
		return
	}
	hooks, _ := m["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	removeOurs(hooks)
	for _, ev := range hookEvents {
		groups, _ := hooks[ev].([]any)
		hooks[ev] = append(groups, map[string]any{"hooks": []any{s.hookConfig()}})
	}
	m["hooks"] = hooks
	if err := writeSettings(p, m, orig); err != nil {
		fail(w, err)
		return
	}
	s.App.Store.Audit("hooks.install", p)
	writeJSON(w, 200, map[string]any{"ok": true, "path": p, "events": hookEvents})
}

func (s *Server) hooksUninstall(w http.ResponseWriter, r *http.Request) {
	var b struct{ Profile string }
	_ = decode(r, &b)
	p := settingsPath(b.Profile)
	m, orig, err := readSettings(p)
	if err != nil {
		fail(w, err)
		return
	}
	if hooks, ok := m["hooks"].(map[string]any); ok {
		removeOurs(hooks)
		if len(hooks) == 0 {
			delete(m, "hooks")
		}
	}
	if orig == nil {
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	if err := writeSettings(p, m, orig); err != nil {
		fail(w, err)
		return
	}
	s.App.Store.Audit("hooks.uninstall", p)
	writeJSON(w, 200, map[string]any{"ok": true, "path": p})
}
