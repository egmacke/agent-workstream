package web

import (
	"errors"
	"net"
	"net/http"
	"strings"

	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/mcpserver"
)

const assistantSetting = "assistant.session"

// assistantPrompt is appended to Claude Code's system prompt for the
// dashboard's own assistant.
const assistantPrompt = `You are the assistant built into agent-workstream, the user's dashboard of tickets, PRs and Claude Code agents. The user chats with you in a panel of the dashboard while looking at it.
- Use the agent-workstream MCP tools to answer from live data and to drive the dashboard: call ui_state when the user says "this" or "here", and open what you discuss with ui_open.
- Reading and navigating need no confirmation. Starting, messaging or ending agents, answering their requests and changing tickets ask the user first through the panel: say briefly what you will do and why.
- Your working directory is an empty scratch folder; work on code by starting agents in real checkouts (see checkouts), not by editing files yourself.
- Keep replies short: the panel is small. Refer to tickets by their reference (sc-123) and agents by name.`

// localURL is the loopback address of this dashboard for local clients.
func (s *Server) LocalURL() string {
	host, port, _ := net.SplitHostPort(s.Addr)
	if ip := net.ParseIP(host); ip != nil && ip.To4() == nil && ip.IsLoopback() {
		return "http://[::1]:" + port
	}
	return "http://127.0.0.1:" + port
}

// mcpEnv is what the agent-workstream MCP server needs to reach this dashboard.
func (s *Server) mcpEnv() map[string]string {
	return map[string]string{"AGENT_WORKSTREAM_URL": s.LocalURL(), "AGENT_WORKSTREAM_TOKEN": s.APIToken}
}

type assistantView struct {
	ID           string `json:"id"`
	Controllable bool   `json:"controllable"`
	Resumable    bool   `json:"resumable"`
}

func (s *Server) assistantCurrent() (assistantView, string) {
	id := s.App.Store.Setting(assistantSetting)
	if id == "" {
		return assistantView{}, ""
	}
	id = s.App.Claude.Resolve(id)
	sess, ok := s.App.Store.Session(id)
	if !ok {
		return assistantView{}, ""
	}
	return assistantView{ID: sess.ID, Controllable: sess.Controllable, Resumable: sess.SessionID != "" && !sess.Controllable}, sess.SessionID
}

// GET /api/assistant: the assistant's session, if there is one.
func (s *Server) assistantGet(w http.ResponseWriter, r *http.Request) {
	v, _ := s.assistantCurrent()
	writeJSON(w, 200, v)
}

// POST /api/assistant/start {prompt, fresh}: start the assistant, resuming
// the last conversation unless fresh. A running assistant gets the prompt
// as a message instead.
func (s *Server) assistantStart(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Prompt string `json:"prompt"`
		Fresh  bool   `json:"fresh"`
	}
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	b.Prompt = strings.TrimSpace(b.Prompt)
	if b.Prompt == "" {
		fail(w, errors.New("message required"))
		return
	}
	if s.SelfExe == "" || s.APIToken == "" {
		fail(w, errors.New("the assistant is not available in this build"))
		return
	}
	cur, uuid := s.assistantCurrent()
	if cur.Controllable && !b.Fresh {
		if err := s.App.Claude.Send(cur.ID, b.Prompt); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 200, cur)
		return
	}
	if cur.Controllable && b.Fresh {
		_ = s.App.Claude.Close(cur.ID)
	}
	o := claude.AssistantOpts{Prompt: b.Prompt, SystemPrompt: assistantPrompt,
		MCPServers: map[string]any{mcpserver.Name: map[string]any{"type": "stdio", "command": s.SelfExe, "args": []string{"mcp"}, "env": s.mcpEnv()}}}
	for _, t := range mcpserver.ReadOnlyTools() {
		o.AllowedTools = append(o.AllowedTools, "mcp__"+mcpserver.Name+"__"+t)
	}
	if !b.Fresh && cur.Resumable {
		o.Resume = uuid
	}
	sess, err := s.App.Claude.StartAssistant(o)
	if err != nil {
		fail(w, err)
		return
	}
	_ = s.App.Store.SetSetting(assistantSetting, sess.ID)
	writeJSON(w, 200, assistantView{ID: sess.ID, Controllable: true})
}

// GET /api/mcp: how to add agent-workstream's MCP server to Claude Code.
func (s *Server) mcpInfo(w http.ResponseWriter, r *http.Request) {
	exe := s.SelfExe
	if exe == "" {
		exe = "agent-workstream"
	}
	writeJSON(w, 200, map[string]any{"name": mcpserver.Name, "command": "claude mcp add --scope user " + mcpserver.Name + " -- " + exe + " mcp",
		"tools": len(mcpserver.ReadOnlyTools())})
}
