// Package hookcfg reads and edits the http hook entries agent-workstream adds
// to a Claude settings.json. It is shared by the dashboard (local hooks)
// and by `agent-workstream node` (hooks on a remote host that relay events
// over the node's SSH connection).
package hookcfg

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Events forwarded to the dashboard. PreToolUse is omitted to keep
// overhead low; PostToolUse marks a prompt as resolved.
var Events = []string{"SessionStart", "UserPromptSubmit", "PermissionRequest", "PermissionDenied", "PostToolUse",
	"Notification", "Stop", "StopFailure", "SubagentStart", "SubagentStop", "SessionEnd"}

// Marker identifies handlers that belong to agent-workstream.
const Marker = "/hooks/claude"

// Handler returns the http hook handler for one event. It never blocks
// Claude: failures are non-blocking by default and the endpoint returns {}.
func Handler(url, token, host string) map[string]any {
	return map[string]any{
		"type":    "http",
		"url":     url,
		"timeout": 3,
		"headers": map[string]string{
			"X-Agent-Workstream-Token": token,
			"X-Agent-Workstream-Host":  host,
			"X-Remote-Control-Session": "$CLAUDE_CODE_BRIDGE_SESSION_ID",
		},
		"allowedEnvVars": []string{"CLAUDE_CODE_BRIDGE_SESSION_ID"},
	}
}

// Snippet is the settings.json "hooks" object for all events.
func Snippet(handler map[string]any) map[string]any {
	hooks := map[string]any{}
	for _, ev := range Events {
		hooks[ev] = []any{map[string]any{"hooks": []any{handler}}}
	}
	return hooks
}

// SettingsPath returns <profile or home>/settings.json; "~/" is expanded.
func SettingsPath(home, profile string) string {
	dir := home
	if profile != "" {
		if strings.HasPrefix(profile, "~/") {
			h, _ := os.UserHomeDir()
			profile = filepath.Join(h, profile[2:])
		}
		dir = profile
	}
	return filepath.Join(dir, "settings.json")
}

// Status reports how many agent-workstream handlers the file holds.
func Status(path string) (installed bool, handlers int) {
	b, err := os.ReadFile(path)
	if err != nil {
		return false, 0
	}
	n := strings.Count(string(b), Marker)
	return n > 0, n
}

func read(p string) (map[string]any, []byte, error) {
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

// removeOurs drops handlers that point at agent-workstream from a hooks map.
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
				if u, _ := hm["url"].(string); strings.Contains(u, Marker) {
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

func write(p string, m map[string]any, orig []byte) error {
	if orig != nil {
		bak := p + ".agent-workstream-backup-" + time.Now().Format("20060102-150405")
		if err := os.WriteFile(bak, orig, 0o600); err != nil {
			return err
		}
	}
	out, _ := json.MarshalIndent(m, "", "  ")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Install replaces any agent-workstream handlers in the file with handler,
// writing a timestamped backup of the previous file first.
func Install(path string, handler map[string]any) error {
	m, orig, err := read(path)
	if err != nil {
		return err
	}
	hooks, _ := m["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	removeOurs(hooks)
	for _, ev := range Events {
		groups, _ := hooks[ev].([]any)
		hooks[ev] = append(groups, map[string]any{"hooks": []any{handler}})
	}
	m["hooks"] = hooks
	return write(path, m, orig)
}

// Uninstall removes agent-workstream handlers and keeps everything else.
func Uninstall(path string) error {
	m, orig, err := read(path)
	if err != nil {
		return err
	}
	if orig == nil {
		return nil
	}
	if hooks, ok := m["hooks"].(map[string]any); ok {
		removeOurs(hooks)
		if len(hooks) == 0 {
			delete(m, "hooks")
		}
	}
	return write(path, m, orig)
}
