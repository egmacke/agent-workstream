package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func run(t *testing.T, s *Server, lines ...string) []map[string]any {
	t.Helper()
	var out bytes.Buffer
	if err := s.Serve(context.Background(), strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	var res []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("bad line %q", l)
		}
		res = append(res, m)
	}
	return res
}

func TestInitializeAndList(t *testing.T) {
	res := run(t, &Server{Version: "x"},
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"nope"}`)
	if len(res) != 3 {
		t.Fatalf("want 3 replies (notification unanswered), got %d", len(res))
	}
	by := map[float64]map[string]any{}
	for _, r := range res {
		by[r["id"].(float64)] = r
	}
	if v := by[1]["result"].(map[string]any)["protocolVersion"]; v != "2025-03-26" {
		t.Errorf("protocolVersion = %v", v)
	}
	tl := by[2]["result"].(map[string]any)["tools"].([]any)
	if len(tl) != len(tools) {
		t.Errorf("tools = %d", len(tl))
	}
	for _, x := range tl {
		sch := x.(map[string]any)["inputSchema"].(map[string]any)
		if sch["type"] != "object" {
			t.Errorf("schema %v", sch)
		}
	}
	if by[3]["error"].(map[string]any)["code"].(float64) != -32601 {
		t.Error("unknown method not refused")
	}
}

func TestToolCallsUseTokenAndReportErrors(t *testing.T) {
	var got []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "no", 403)
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.RequestURI()+" "+string(b))
		mu.Unlock()
		switch r.URL.Path {
		case "/api/ui/command":
			_, _ = io.WriteString(w, `{"delivered":0}`)
		case "/api/sessions/send":
			w.WriteHeader(409)
			_, _ = io.WriteString(w, `{"error":"conflict: answer the pending request first"}`)
		default:
			_, _ = io.WriteString(w, `[{"id":"a","url":"u","basis":"stale","empty":""}]`)
		}
	}))
	defer srv.Close()
	res := run(t, &Server{URL: srv.URL, Token: "tok"},
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search","arguments":{"query":"sc-1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ui_open","arguments":{"target":"item","id":"x"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"message_agent","arguments":{"id":"s","text":"hi"}}}`)
	text := map[float64]string{}
	isErr := map[float64]bool{}
	for _, r := range res {
		c := r["result"].(map[string]any)
		text[r["id"].(float64)] = c["content"].([]any)[0].(map[string]any)["text"].(string)
		isErr[r["id"].(float64)], _ = c["isError"].(bool)
	}
	if text[1] != `[{"id":"a","url":"u"}]` || isErr[1] {
		t.Errorf("search = %q", text[1])
	}
	if !isErr[2] || !strings.Contains(text[2], "no dashboard tab") {
		t.Errorf("ui_open with no tab = %q", text[2])
	}
	if !isErr[3] || !strings.Contains(text[3], "answer the pending request") {
		t.Errorf("send error = %q", text[3])
	}
	if len(got) != 3 || !strings.Contains(strings.Join(got, "\n"), "GET /api/search?q=sc-1&ws=all") {
		t.Errorf("requests %v", got)
	}
}

func TestReadOnlyToolsExcludeActions(t *testing.T) {
	ro := strings.Join(ReadOnlyTools(), ",")
	for _, w := range []string{"start_agent", "message_agent", "answer_request", "run_item_action", "end_agent", "interrupt_agent"} {
		if strings.Contains(","+ro+",", ","+w+",") {
			t.Errorf("%s runs without asking", w)
		}
	}
	if !strings.Contains(ro, "ui_open") || !strings.Contains(ro, "focus") {
		t.Error("read tools missing")
	}
}
