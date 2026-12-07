// Package mcpserver is agent-workstream's Model Context Protocol server. It
// speaks MCP over stdio (newline-delimited JSON-RPC 2.0) and calls the
// running dashboard's HTTP API, so Claude can read the work queue, run
// agents and drive the open dashboard tabs.
package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Name is the server name Claude Code uses in tool names:
// mcp__agent-workstream__<tool>.
const Name = "agent-workstream"

// Instructions are sent to the client on initialize.
const Instructions = `agent-workstream is the user's dashboard of work (Shortcut stories and epics, GitHub PRs, Notion projects) and Claude Code agent sessions across machines.
- Start with "focus" for what needs doing, "list_agents" for running agents and "ui_state" for what the user is looking at in the dashboard ("this ticket" means the open item).
- Item ids look like shortcut:<ws>:story:123 and session ids like local:<host>:<uuid>; use "search" to find them from a reference such as sc-123.
- When you talk about an item or agent, open it in the dashboard with "ui_open" so the user sees it.
- Before "start_agent", pick a directory with "checkouts" (or "environments" for allowed roots).`

var protocolVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// Server answers MCP requests by calling the dashboard API.
type Server struct {
	URL     string // dashboard base URL, e.g. http://127.0.0.1:7788
	Token   string // local API token (Authorization: Bearer)
	Version string
	HTTP    *http.Client
	outMu   sync.Mutex
}

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Serve reads requests from in until EOF and writes responses to out.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	if s.HTTP == nil {
		s.HTTP = &http.Client{Timeout: 2 * time.Minute}
	}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	var wg sync.WaitGroup
	defer wg.Wait()
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req rpcReq
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			s.reply(out, json.RawMessage("null"), nil, &rpcErr{-32700, "parse error"})
			continue
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue // notification: nothing to answer
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, e := s.handle(ctx, req)
			s.reply(out, req.ID, res, e)
		}()
	}
	return sc.Err()
}

func (s *Server) reply(out io.Writer, id json.RawMessage, res any, e *rpcErr) {
	m := map[string]any{"jsonrpc": "2.0", "id": id}
	if e != nil {
		m["error"] = e
	} else {
		m["result"] = res
	}
	b, _ := json.Marshal(m)
	s.outMu.Lock()
	defer s.outMu.Unlock()
	_, _ = out.Write(append(b, '\n'))
}

func (s *Server) handle(ctx context.Context, req rpcReq) (any, *rpcErr) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		v := protocolVersions[0]
		for _, x := range protocolVersions {
			if x == p.ProtocolVersion {
				v = x
			}
		}
		return map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": Name, "version": s.Version},
			"instructions":    Instructions,
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		list := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			list = append(list, map[string]any{"name": t.Name, "title": t.Title, "description": t.Description, "inputSchema": t.schema(),
				"annotations": map[string]any{"title": t.Title, "readOnlyHint": t.ReadOnly, "destructiveHint": t.Destructive, "openWorldHint": false}})
		}
		return map[string]any{"tools": list}, nil
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcErr{-32602, "bad params"}
		}
		t, ok := toolByName[p.Name]
		if !ok {
			return nil, &rpcErr{-32602, "unknown tool " + p.Name}
		}
		if p.Arguments == nil {
			p.Arguments = map[string]any{}
		}
		text, err := t.Run(ctx, s, args(p.Arguments))
		if err != nil {
			return map[string]any{"content": []map[string]any{{"type": "text", "text": err.Error()}}, "isError": true}, nil
		}
		return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}, nil
	}
	return nil, &rpcErr{-32601, "method not found: " + req.Method}
}

// call sends one API request; body nil means GET.
func (s *Server) call(ctx context.Context, path string, body any) (json.RawMessage, error) {
	method, var_ := http.MethodGet, io.Reader(nil)
	if body != nil {
		b, _ := json.Marshal(body)
		method, var_ = http.MethodPost, strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(s.URL, "/")+path, var_)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	req.Header.Set("X-Agent-Workstream", "1")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := s.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("agent-workstream dashboard not reachable at %s: %w", s.URL, err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if res.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			return nil, fmt.Errorf("%s (HTTP %d)", e.Error, res.StatusCode)
		}
		return nil, fmt.Errorf("HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(b)))
	}
	return b, nil
}
