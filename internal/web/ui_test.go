package web

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egmacke/agent-workstream/internal/app"
	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/store"
)

func uiServer(t *testing.T) (*Server, string) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	cm := claude.New(claude.Config{Host: "h", AssistantDir: dir}, st, log)
	a := app.New(app.Config{}, st, cm, log)
	s := &Server{App: a, Log: log, Addr: "127.0.0.1:7788", HookToken: "h", APIToken: "api-tok"}
	s.Handler()
	return s, dir
}

func TestAPITokenAllowsWritesWithoutBrowserHeaders(t *testing.T) {
	s, _ := uiServer(t)
	h := s.Handler()
	if c := do(h, "POST", "127.0.0.1:7788", "/api/select", "", map[string]string{"Authorization": "Bearer api-tok"}, `{}`); c != 200 {
		t.Errorf("token write = %d", c)
	}
	if c := do(h, "POST", "127.0.0.1:7788", "/api/select", "", map[string]string{"Authorization": "Bearer nope", "X-Agent-Workstream": "1"}, `{}`); c != 403 {
		t.Errorf("wrong token write = %d", c)
	}
	if c := do(h, "POST", "127.0.0.1:7788", "/api/select", "", map[string]string{"Authorization": "Bearer api-tok"}, `{}`); c != 200 {
		t.Errorf("token write = %d", c)
	}
	s.APIToken = ""
	if c := do(h, "POST", "127.0.0.1:7788", "/api/select", "", map[string]string{"Authorization": "Bearer "}, `{}`); c != 403 {
		t.Errorf("empty token accepted: %d", c)
	}
}

func TestUICommandsReachOpenTabs(t *testing.T) {
	s, _ := uiServer(t)
	h := s.Handler()
	auth := map[string]string{"Authorization": "Bearer api-tok"}
	post := func(body string) (int, string) {
		r := httptest.NewRequest("POST", "http://127.0.0.1:7788/api/ui/command", strings.NewReader(body))
		r.Header.Set("Authorization", auth["Authorization"])
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if _, b := post(`{"action":"open_item","id":"x"}`); !strings.Contains(b, `"delivered":0`) {
		t.Errorf("no tab: %s", b)
	}
	ch := s.ui.subscribe()
	defer s.ui.unsubscribe(ch)
	if _, b := post(`{"action":"open_item","id":"x"}`); !strings.Contains(b, `"delivered":1`) {
		t.Errorf("one tab: %s", b)
	}
	var got map[string]any
	_ = json.Unmarshal(<-ch, &got)
	if got["action"] != "open_item" || got["id"] != "x" {
		t.Errorf("tab got %v", got)
	}
	if c, _ := post(`{"action":"eval","code":"alert(1)"}`); c != 400 {
		t.Errorf("unknown action = %d", c)
	}
}

func TestAssistantSessionHiddenFromLists(t *testing.T) {
	s, dir := uiServer(t)
	_ = s.App.Store.SaveSession(core.Session{ID: "local:h:a", Provider: "bridge", Kind: "app", Cwd: dir, Status: core.SIdle})
	_ = s.App.Store.SaveSession(core.Session{ID: "local:h:b", Provider: "bridge", Kind: "app", Cwd: "/w", Status: core.SIdle})
	list, _ := s.App.ListedSessions()
	if len(list) != 1 || list[0].ID != "local:h:b" {
		t.Fatalf("listed %v", list)
	}
	if _, err := s.App.SessionDetail("local:h:a", 0); err != nil {
		t.Fatalf("assistant detail: %v", err)
	}
}
