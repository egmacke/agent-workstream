package claude

import (
	"errors"
	"os"

	"github.com/egmacke/agent-workstream/internal/core"
)

// AssistantOpts starts the dashboard's own Claude session: a chat panel in
// the browser whose Claude reads and drives the dashboard through the
// agent-workstream MCP server.
type AssistantOpts struct {
	Prompt string
	Resume string // Claude session UUID of an earlier assistant conversation
	// MCPServers, SystemPrompt and AllowedTools are passed to the Agent SDK.
	MCPServers   map[string]any
	SystemPrompt string
	AllowedTools []string
}

// IsAssistant reports whether a session is the dashboard's assistant. Such
// sessions run in their own directory and are kept out of agent lists.
func (m *Manager) IsAssistant(s core.Session) bool {
	return m.cfg.AssistantDir != "" && s.Cwd == m.cfg.AssistantDir
}

// StartAssistant starts (or resumes) the assistant on this machine.
func (m *Manager) StartAssistant(o AssistantOpts) (core.Session, error) {
	if m.cfg.AssistantDir == "" {
		return core.Session{}, errors.New("assistant directory not configured")
	}
	if err := os.MkdirAll(m.cfg.AssistantDir, 0o700); err != nil {
		return core.Session{}, err
	}
	extra := map[string]any{}
	if len(o.MCPServers) > 0 {
		extra["mcpServers"] = o.MCPServers
	}
	if o.SystemPrompt != "" {
		extra["appendSystemPrompt"] = o.SystemPrompt
	}
	if o.AllowedTools != nil {
		extra["allowedTools"] = o.AllowedTools
	}
	return m.Start(StartOpts{Env: "local", Cwd: m.cfg.AssistantDir, Prompt: o.Prompt, Resume: o.Resume, assistant: true, extra: extra})
}

// assistantEnv is the environment the assistant runs in: the local one
// (for its Claude profile) without its root limits.
func (m *Manager) assistantEnv() core.Environment {
	for _, e := range m.Environments() {
		if e.Enabled && (e.Kind == "" || e.Kind == "local") {
			return e
		}
	}
	return core.Environment{ID: "local", Host: "local", Kind: "local", Enabled: true}
}
