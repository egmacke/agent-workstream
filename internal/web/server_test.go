package web

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egmacke/agent-workstream/internal/app"
	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/store"
)

func testServer(t *testing.T) http.Handler {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cm := claude.New(claude.Config{Host: "h"}, st, log)
	a := app.New(app.Config{}, st, cm, log)
	s := &Server{App: a, Log: log, Addr: "127.0.0.1:7788", HookToken: "secret-token"}
	return s.Handler()
}

func do(h http.Handler, method, host, path, origin string, hdr map[string]string, body string) int {
	r := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(body))
	r.Host = host
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

func TestGuards(t *testing.T) {
	h := testServer(t)
	ok := map[string]string{"X-Agent-Workstream": "1"}
	cases := []struct {
		name, method, host, path, origin string
		hdr                              map[string]string
		want                             int
	}{
		{"read ok", "GET", "127.0.0.1:7788", "/api/bootstrap", "", nil, 200},
		{"rebinding host", "GET", "evil.example:7788", "/api/bootstrap", "", nil, 421},
		{"write ok", "POST", "127.0.0.1:7788", "/api/select", "http://127.0.0.1:7788", ok, 200},
		{"write no origin", "POST", "127.0.0.1:7788", "/api/select", "", ok, 403},
		{"write cross origin", "POST", "127.0.0.1:7788", "/api/select", "http://evil.example", ok, 403},
		{"write no header", "POST", "127.0.0.1:7788", "/api/select", "http://127.0.0.1:7788", nil, 403},
		{"browser write, Origin null", "POST", "127.0.0.1:7788", "/api/select", "null", map[string]string{"X-Agent-Workstream": "1", "Sec-Fetch-Site": "same-origin"}, 200},
		{"browser write cross-site", "POST", "127.0.0.1:7788", "/api/select", "http://127.0.0.1:7788", map[string]string{"X-Agent-Workstream": "1", "Sec-Fetch-Site": "cross-site"}, 403},
		{"provider write cross origin", "POST", "127.0.0.1:7788", "/api/item/action", "http://evil.example", ok, 403},
		{"provider write no header", "POST", "127.0.0.1:7788", "/api/item/action", "http://127.0.0.1:7788", nil, 403},
		{"setup cross origin", "POST", "127.0.0.1:7788", "/api/setup", "http://evil.example", ok, 403},
		{"hook bad token", "POST", "127.0.0.1:7788", "/hooks/claude", "", map[string]string{"X-Agent-Workstream-Token": "nope"}, 401},
		{"hook ok", "POST", "127.0.0.1:7788", "/hooks/claude", "", map[string]string{"X-Agent-Workstream-Token": "secret-token"}, 200},
	}
	for _, c := range cases {
		body := `{}`
		if c.path == "/hooks/claude" {
			body = `{"session_id":"s1","hook_event_name":"SessionStart","cwd":"/tmp"}`
		}
		if got := do(h, c.method, c.host, c.path, c.origin, c.hdr, body); got != c.want {
			t.Errorf("%s: got %d want %d", c.name, got, c.want)
		}
	}
}

func TestSecretsNeverReturned(t *testing.T) {
	h := testServer(t)
	hdr := map[string]string{"X-Agent-Workstream": "1", "Content-Type": "application/json"}
	o := "http://127.0.0.1:7788"
	if c := do(h, "POST", "127.0.0.1:7788", "/api/workspaces", o, hdr, `{"id":"w","name":"W"}`); c != 200 {
		t.Fatalf("save ws: %d", c)
	}
	if c := do(h, "POST", "127.0.0.1:7788", "/api/secrets", o, hdr, `{"workspace":"w","provider":"github","value":"ghp_supersecret"}`); c != 200 {
		t.Fatalf("set secret: %d", c)
	}
	for _, p := range []string{"/api/bootstrap", "/api/diagnostics", "/api/overview?ws=all"} {
		r := httptest.NewRequest("GET", "http://127.0.0.1:7788"+p, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if strings.Contains(w.Body.String(), "ghp_supersecret") {
			t.Fatalf("%s leaks the token", p)
		}
	}
}
