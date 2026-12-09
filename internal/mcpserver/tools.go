package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

type param struct {
	Name, Type, Desc string
	Required         bool
	Enum             []string
}

type tool struct {
	Name, Title, Description string
	Params                   []param
	// ReadOnly tools only read, or move the user's own dashboard view; the
	// assistant may run them without asking.
	ReadOnly    bool
	Destructive bool
	Run         func(ctx context.Context, s *Server, a args) (string, error)
}

func (t tool) schema() map[string]any {
	props := map[string]any{}
	req := []string{}
	for _, p := range t.Params {
		ps := map[string]any{"type": p.Type, "description": p.Desc}
		if p.Type == "object" {
			ps["additionalProperties"] = map[string]any{"type": "string"}
		}
		if len(p.Enum) > 0 {
			ps["enum"] = p.Enum
		}
		props[p.Name] = ps
		if p.Required {
			req = append(req, p.Name)
		}
	}
	return map[string]any{"type": "object", "properties": props, "required": req, "additionalProperties": false}
}

type args map[string]any

func (a args) str(k string) string {
	switch v := a[k].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return fmt.Sprint(v)
	}
	return ""
}

func (a args) need(k string) (string, error) {
	if v := a.str(k); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("%s is required", k)
}

func (a args) num(k string, def int) int {
	if v, ok := a[k].(float64); ok && v > 0 {
		return int(v)
	}
	return def
}

func (a args) flag(k string) bool { b, _ := a[k].(bool); return b }

var q = url.QueryEscape

// ReadOnlyTools lists the tools the dashboard's assistant may run without
// asking; the rest change work or other agents and need the user's OK.
func ReadOnlyTools() []string {
	var out []string
	for _, t := range tools {
		if t.ReadOnly {
			out = append(out, t.Name)
		}
	}
	return out
}

var toolByName = map[string]tool{}

func init() {
	for _, t := range tools {
		toolByName[t.Name] = t
	}
}

var idParam = func(desc string) param { return param{Name: "id", Type: "string", Desc: desc, Required: true} }

var tools = []tool{
	{Name: "focus", Title: "What needs doing", ReadOnly: true,
		Description: "The user's focus queue: ranked steps (what needs them, what is blocked, what is ready), epics with counts, and agent sessions working on them.",
		Params:      []param{{Name: "workspace", Type: "string", Desc: "Workspace id; omit for all workspaces"}},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			return s.getCompact(ctx, "/api/focus?ws="+q(firstOr(a.str("workspace"), "all")))
		}},
	{Name: "search", Title: "Search", ReadOnly: true,
		Description: "Find stories, epics, projects, PRs and agent sessions by reference (sc-123, repo#45) or words. Returns ids for the other tools.",
		Params:      []param{{Name: "query", Type: "string", Desc: "Reference or words", Required: true}, {Name: "workspace", Type: "string", Desc: "Workspace id; omit for all"}},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			qs, err := a.need("query")
			if err != nil {
				return "", err
			}
			return s.getCompact(ctx, "/api/search?q="+q(qs)+"&ws="+q(firstOr(a.str("workspace"), "all")))
		}},
	{Name: "get_item", Title: "Item details", ReadOnly: true,
		Description: "A story, epic, project or PR: state, owners, description, links, blockers, PRs and checks, linked agent sessions.",
		Params:      []param{idParam("Item id, e.g. shortcut:<ws>:story:123 (from search or focus)")},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			id, err := a.need("id")
			if err != nil {
				return "", err
			}
			return s.getCompact(ctx, "/api/item?id="+q(id))
		}},
	{Name: "item_actions", Title: "Possible item changes", ReadOnly: true,
		Description: "What can be changed on an item now (state, owner, labels...), with the expect token run_item_action needs.",
		Params:      []param{idParam("Item id")},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			id, err := a.need("id")
			if err != nil {
				return "", err
			}
			return s.getCompact(ctx, "/api/item/actions?id="+q(id))
		}},
	{Name: "run_item_action", Title: "Change an item", Destructive: true,
		Description: "Change an item in its provider (e.g. move a Shortcut story to another state). Get kind, choices and expect from item_actions first.",
		Params: []param{idParam("Item id"), {Name: "kind", Type: "string", Desc: "Action kind from item_actions", Required: true},
			{Name: "value", Type: "string", Desc: "Value for actions that take input"}, {Name: "expect", Type: "string", Desc: "expect token from item_actions"}},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			id, err := a.need("id")
			if err != nil {
				return "", err
			}
			return s.post(ctx, "/api/item/action", map[string]any{"id": id, "kind": a.str("kind"), "value": a.str("value"), "expect": a.str("expect")})
		}},
	{Name: "list_agents", Title: "Agent sessions", ReadOnly: true,
		Description: "Claude Code sessions the dashboard sees on every machine: status (running, waiting for approval or input, idle), where they run, linked tickets, pending requests.",
		Params:      []param{{Name: "include_ended", Type: "boolean", Desc: "Also list sessions that are no longer running"}},
		Run:         listAgents},
	{Name: "get_agent", Title: "Agent session", ReadOnly: true,
		Description: "One session: status, pending approvals and questions (with request ids), and the latest transcript lines.",
		Params:      []param{idParam("Session id from list_agents"), {Name: "lines", Type: "integer", Desc: "Transcript lines to return (default 30)"}},
		Run:         getAgent},
	{Name: "start_agent", Title: "Start an agent",
		Description: "Start a Claude Code session the dashboard controls, in a directory inside an environment's allowed roots (see checkouts and environments). Link it to a ticket with link_item.",
		Params: []param{{Name: "cwd", Type: "string", Desc: "Working directory", Required: true}, {Name: "prompt", Type: "string", Desc: "Task for the agent", Required: true},
			{Name: "env", Type: "string", Desc: "Environment id (default local)"}, {Name: "link_item", Type: "string", Desc: "Item id to link the session to"},
			{Name: "name", Type: "string", Desc: "Short session name; default: the linked ticket's ref and title, else the prompt's first line"},
			{Name: "workspace", Type: "string", Desc: "Workspace id of the linked item"},
			{Name: "permission_mode", Type: "string", Desc: "Default auto", Enum: []string{"auto", "default", "acceptEdits", "plan"}},
			{Name: "model", Type: "string", Desc: "Model alias or id; omit for the user's default"}},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			b := map[string]any{"env": firstOr(a.str("env"), "local"), "cwd": a.str("cwd"), "prompt": a.str("prompt"), "link_item": a.str("link_item"), "name": a.str("name"),
				"workspace": a.str("workspace"), "permission_mode": firstOr(a.str("permission_mode"), "auto"), "model": a.str("model")}
			return s.post(ctx, "/api/sessions/start", b)
		}},
	{Name: "rename_agent", Title: "Rename an agent",
		Description: "Rename a session in the dashboard and in Claude's own session list (as /rename does). Does not interrupt the agent.",
		Params:      []param{idParam("Session id"), {Name: "name", Type: "string", Desc: "New name", Required: true}},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			return s.post(ctx, "/api/sessions/rename", map[string]any{"id": a.str("id"), "name": a.str("name")})
		}},
	{Name: "message_agent", Title: "Message an agent",
		Description: "Send a follow-up message to a session the dashboard controls.",
		Params:      []param{idParam("Session id"), {Name: "text", Type: "string", Desc: "Message", Required: true}},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			return s.post(ctx, "/api/sessions/send", map[string]any{"id": a.str("id"), "text": a.str("text")})
		}},
	{Name: "interrupt_agent", Title: "Interrupt an agent",
		Description: "Stop the current turn of a session the dashboard controls.",
		Params:      []param{idParam("Session id")},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			return s.post(ctx, "/api/sessions/interrupt", map[string]any{"id": a.str("id")})
		}},
	{Name: "end_agent", Title: "End dashboard control", Destructive: true,
		Description: "End a dashboard-controlled session (it can be resumed later).",
		Params:      []param{idParam("Session id")},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			return s.post(ctx, "/api/sessions/close", map[string]any{"id": a.str("id")})
		}},
	{Name: "answer_request", Title: "Answer an agent's request", Destructive: true,
		Description: "Allow or deny a pending tool approval, or answer a question, for a session the dashboard controls. Request ids come from get_agent.",
		Params: []param{{Name: "request_id", Type: "string", Desc: "Request id", Required: true},
			{Name: "behavior", Type: "string", Desc: "allow, deny, or answer (questions)", Required: true, Enum: []string{"allow", "deny", "answer"}},
			{Name: "message", Type: "string", Desc: "Reason sent with deny"},
			{Name: "answers", Type: "object", Desc: "For answer: question text -> chosen option label or free text"}},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			b := map[string]any{"request_id": a.str("request_id"), "behavior": a.str("behavior"), "message": a.str("message")}
			if v, ok := a["answers"].(map[string]any); ok {
				b["answers"] = v
			}
			return s.post(ctx, "/api/sessions/decide", b)
		}},
	{Name: "checkouts", Title: "Repository checkouts", ReadOnly: true,
		Description: "Known repository checkouts and worktrees on every environment, with which agent uses each. With item_id, ranks the best places to work on that item.",
		Params:      []param{{Name: "item_id", Type: "string", Desc: "Item id to rank checkouts for"}},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			return s.getCompact(ctx, "/api/checkouts?item="+q(a.str("item_id")))
		}},
	{Name: "environments", Title: "Environments", ReadOnly: true,
		Description: "Machines agents can run on (this one, SSH hosts, peers): allowed roots, reachability and capacity.",
		Run:         environments},
	{Name: "sync", Title: "Refresh sources", ReadOnly: true,
		Description: "Fetch fresh data from Shortcut, GitHub and Notion now (runs in the background).",
		Params:      []param{{Name: "workspace", Type: "string", Desc: "Workspace id; omit for all"}},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			return s.post(ctx, "/api/sync", map[string]any{"workspace": a.str("workspace")})
		}},
	{Name: "ui_state", Title: "What the dashboard shows", ReadOnly: true,
		Description: "What the user is looking at: view, workspace, open item or session panel, search text. Use it to resolve \"this\".",
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			return s.getCompact(ctx, "/api/ui/state")
		}},
	{Name: "ui_open", Title: "Show in the dashboard", ReadOnly: true,
		Description: "Navigate the open dashboard: open an item or session panel, an epic map, the focus queue, settings, or a prefilled New session dialog the user confirms.",
		Params: []param{{Name: "target", Type: "string", Desc: "What to show", Required: true, Enum: []string{"item", "session", "epic", "focus", "settings", "new_session", "close_panel"}},
			{Name: "id", Type: "string", Desc: "Item, session or epic id"},
			{Name: "tab", Type: "string", Desc: "Settings tab", Enum: []string{"workspaces", "workstreams", "checkouts", "remote", "peers", "hooks", "keys"}},
			{Name: "cwd", Type: "string", Desc: "new_session: directory"}, {Name: "prompt", Type: "string", Desc: "new_session: prompt"},
			{Name: "link_item", Type: "string", Desc: "new_session: item to link"}},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			t := a.str("target")
			action := map[string]string{"item": "open_item", "session": "open_session", "epic": "open_epic", "focus": "show_focus",
				"settings": "open_settings", "new_session": "new_session", "close_panel": "close_panel"}[t]
			if action == "" {
				return "", errors.New("unknown target " + t)
			}
			if (t == "item" || t == "session" || t == "epic") && a.str("id") == "" {
				return "", errors.New("id is required for " + t)
			}
			return s.ui(ctx, map[string]any{"action": action, "id": a.str("id"), "tab": a.str("tab"), "cwd": a.str("cwd"), "prompt": a.str("prompt"), "link_item": a.str("link_item")})
		}},
	{Name: "ui_select_workspace", Title: "Switch workspace", ReadOnly: true,
		Description: "Switch the dashboard to a workspace (\"all\" for every workspace) and optionally a workstream.",
		Params:      []param{{Name: "workspace", Type: "string", Desc: "Workspace id or all", Required: true}, {Name: "workstream", Type: "string", Desc: "Workstream id"}},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			return s.ui(ctx, map[string]any{"action": "select_workspace", "workspace": a.str("workspace"), "workstream": a.str("workstream")})
		}},
	{Name: "ui_search", Title: "Search in the dashboard", ReadOnly: true,
		Description: "Type a query into the dashboard's search box and show the results to the user.",
		Params:      []param{{Name: "query", Type: "string", Desc: "Query", Required: true}},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			return s.ui(ctx, map[string]any{"action": "search", "q": a.str("query")})
		}},
	{Name: "ui_notify", Title: "Show a notice", ReadOnly: true,
		Description: "Show a short notice in the dashboard.",
		Params:      []param{{Name: "text", Type: "string", Desc: "Notice (one sentence)", Required: true}},
		Run: func(ctx context.Context, s *Server, a args) (string, error) {
			return s.ui(ctx, map[string]any{"action": "notify", "text": a.str("text")})
		}},
}

func firstOr(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func (s *Server) post(ctx context.Context, path string, body any) (string, error) {
	b, err := s.call(ctx, path, body)
	if err != nil {
		return "", err
	}
	return compactJSON(b), nil
}

func (s *Server) getCompact(ctx context.Context, path string) (string, error) {
	b, err := s.call(ctx, path, nil)
	if err != nil {
		return "", err
	}
	return compactJSON(b), nil
}

func (s *Server) ui(ctx context.Context, cmd map[string]any) (string, error) {
	for k, v := range cmd {
		if v == "" {
			delete(cmd, k)
		}
	}
	b, err := s.call(ctx, "/api/ui/command", cmd)
	if err != nil {
		return "", err
	}
	var r struct {
		Delivered int `json:"delivered"`
	}
	_ = json.Unmarshal(b, &r)
	if r.Delivered == 0 {
		return "", errors.New("no dashboard tab is open (or it is hidden); ask the user to open the dashboard")
	}
	return fmt.Sprintf("shown in %d dashboard tab(s)", r.Delivered), nil
}

// agentRow keeps what Claude needs from a session row.
func agentRow(m map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"id", "name", "status", "live", "waiting_for", "host", "env", "kind", "cwd", "repo", "branch", "pending", "controllable", "control_reason", "last_activity", "workspace", "last_output"} {
		if v, ok := m[k]; ok && !empty(v) {
			out[k] = v
		}
	}
	if s, ok := out["last_output"].(string); ok && len(s) > 300 {
		out["last_output"] = s[:300] + "…"
	}
	if l, ok := m["linked_to"].([]any); ok && len(l) > 0 {
		refs := []string{}
		for _, x := range l {
			if xm, ok := x.(map[string]any); ok {
				refs = append(refs, fmt.Sprintf("%v %v (%v)", xm["ref"], xm["title"], xm["id"]))
			}
		}
		out["linked_to"] = refs
	}
	return out
}

func listAgents(ctx context.Context, s *Server, a args) (string, error) {
	b, err := s.call(ctx, "/api/overview?ws=all", nil)
	if err != nil {
		return "", err
	}
	var ov struct {
		Tracked []map[string]any `json:"tracked_agents"`
		Other   []map[string]any `json:"other_agents"`
	}
	if err := json.Unmarshal(b, &ov); err != nil {
		return "", err
	}
	var out []map[string]any
	for _, x := range append(ov.Tracked, ov.Other...) {
		if live, _ := x["live"].(bool); !live && !a.flag("include_ended") {
			continue
		}
		out = append(out, agentRow(x))
	}
	if len(out) == 0 {
		return "No running agent sessions. (include_ended lists finished ones.)", nil
	}
	r, _ := json.Marshal(out)
	return string(r), nil
}

func getAgent(ctx context.Context, s *Server, a args) (string, error) {
	id, err := a.need("id")
	if err != nil {
		return "", err
	}
	b, err := s.call(ctx, "/api/session?id="+q(id), nil)
	if err != nil {
		return "", err
	}
	var d struct {
		Row        map[string]any   `json:"row"`
		Requests   []map[string]any `json:"requests"`
		Transcript []map[string]any `json:"transcript"`
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return "", err
	}
	n := a.num("lines", 30)
	tx := d.Transcript
	if len(tx) > n {
		tx = tx[len(tx)-n:]
	}
	lines := make([]string, 0, len(tx))
	for _, t := range tx {
		text := fmt.Sprint(t["text"])
		if len(text) > 1500 {
			text = text[:1500] + "…"
		}
		lines = append(lines, fmt.Sprintf("[%v] %s", t["kind"], text))
	}
	var pending []map[string]any
	for _, r := range d.Requests {
		if r["state"] == "pending" {
			pending = append(pending, map[string]any{"request_id": r["id"], "kind": r["kind"], "tool": r["tool"], "summary": r["summary"], "input": r["input"]})
		}
	}
	out, _ := json.Marshal(map[string]any{"session": agentRow(d.Row), "pending_requests": pending, "transcript": lines})
	return string(out), nil
}

func environments(ctx context.Context, s *Server, a args) (string, error) {
	b, err := s.call(ctx, "/api/bootstrap", nil)
	if err != nil {
		return "", err
	}
	var boot struct {
		Workspaces []struct {
			ID           string           `json:"id"`
			Environments []map[string]any `json:"environments"`
		} `json:"workspaces"`
		Capabilities struct {
			Remotes   any `json:"remotes"`
			LocalLoad any `json:"local_load"`
		} `json:"capabilities"`
		PeerEnvs any `json:"peer_envs"`
	}
	if err := json.Unmarshal(b, &boot); err != nil {
		return "", err
	}
	seen := map[string]bool{}
	var envs []map[string]any
	for _, w := range boot.Workspaces {
		for _, e := range w.Environments {
			id := fmt.Sprint(e["id"])
			if seen[id] {
				continue
			}
			seen[id] = true
			e["workspace"] = w.ID
			envs = append(envs, e)
		}
	}
	out, _ := json.Marshal(map[string]any{"environments": envs, "remote_status": boot.Capabilities.Remotes, "local_load": boot.Capabilities.LocalLoad, "peer_environments": boot.PeerEnvs})
	return compactJSON(out), nil
}

// dropKeys are left out of results: links and bookkeeping Claude does not need.
var dropKeys = map[string]bool{"basis": true, "generated_at": true, "version": true, "status_source": true, "raw_status": true, "confidence": true, "data": true, "matrix": true}

const maxResult = 60 << 10

// compactJSON removes empty values and bookkeeping keys and caps the size.
func compactJSON(b []byte) string {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return string(b)
	}
	out, _ := json.Marshal(prune(v))
	if len(out) > maxResult {
		return string(out[:maxResult]) + "\n… (truncated; narrow the request)"
	}
	return string(out)
}

func prune(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if dropKeys[k] {
				delete(x, k)
				continue
			}
			x[k] = prune(val)
			if empty(x[k]) {
				delete(x, k)
			}
		}
		return x
	case []any:
		for i := range x {
			x[i] = prune(x[i])
		}
		return x
	}
	return v
}

func empty(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == "" || strings.HasPrefix(x, "0001-01-01")
	case bool:
		return !x
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}
