package web

import (
	"crypto/tls"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egmacke/agent-workstream/internal/app"
	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/store"
)

func TestLANListener(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := app.New(app.Config{}, st, claude.New(claude.Config{Host: "h"}, st, log), log)
	s := &Server{App: a, Log: log, Addr: "127.0.0.1:7788", HookToken: "secret-token"}
	tc, info, err := LANTLS(filepath.Join(dir, "web"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if tc.MinVersion != tls.VersionTLS13 || len(info.Fingerprint) != 64 {
		t.Fatalf("tls: %+v", info)
	}
	_ = s.Handler()
	ts := httptest.NewUnstartedServer(nil)
	ts.TLS = tc
	s.LAN = info
	s.LAN.Addr = ts.Listener.Addr().String()
	ts.Config.Handler = s.LANHandler()
	ts.StartTLS()
	t.Cleanup(ts.Close)
	base := ts.URL // https://127.0.0.1:port

	jar, _ := cookiejar.New(nil)
	cl := ts.Client()
	cl.Jar = jar
	cl.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	do := func(method, path, origin, body string, hdr map[string]string) *http.Response {
		req, _ := http.NewRequest(method, base+path, strings.NewReader(body))
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	api := map[string]string{"X-Agent-Workstream": "1", "Content-Type": "application/json"}

	if r := do("GET", "/api/bootstrap", "", "", nil); r.StatusCode != 401 {
		t.Fatalf("unauthenticated API: %d", r.StatusCode)
	}
	if r := do("GET", "/", "", "", nil); r.StatusCode != 303 || r.Header.Get("Location") != "/login" {
		t.Fatalf("unauthenticated page: %d %s", r.StatusCode, r.Header.Get("Location"))
	}
	// Notion's redirect back arrives without the SameSite=Strict cookie:
	// it is reached, and refused only for its unknown state.
	if r := do("GET", "/oauth/notion/callback?state=forged&code=c", "", "", nil); r.StatusCode != 400 {
		t.Fatalf("oauth callback without cookie: %d", r.StatusCode)
	}
	if r := do("POST", "/api/oauth/notion/start", base, `{}`, api); r.StatusCode != 401 {
		t.Fatalf("starting a sign-in needs a session: %d", r.StatusCode)
	}
	if r := do("GET", "/oauth/shortcut/callback?state=forged&code=c", "", "", nil); r.StatusCode != 400 {
		t.Fatalf("shortcut callback without cookie: %d", r.StatusCode)
	}
	if r := do("POST", "/api/oauth/shortcut/start", base, `{}`, api); r.StatusCode != 401 {
		t.Fatalf("starting a Shortcut sign-in needs a session: %d", r.StatusCode)
	}
	// No password set yet: sign-in is impossible.
	if r := do("POST", "/login", base, "password=whatever", form); r.StatusCode != 200 {
		t.Fatalf("login without password configured: %d", r.StatusCode)
	}
	if err := SetWebPassword(st, "short"); err == nil {
		t.Fatal("short password accepted")
	}
	if err := SetWebPassword(st, "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(st.Setting("web.password"), "horse") {
		t.Fatal("password stored in the clear")
	}
	if r := do("POST", "/login", "https://evil.example", "password=correct+horse+battery", form); r.StatusCode != 401 {
		t.Fatalf("cross-site login: %d", r.StatusCode)
	}
	if r := do("POST", "/login", base, "password=wrong", form); r.StatusCode != 401 {
		t.Fatalf("wrong password: %d", r.StatusCode)
	}
	// A cross-site form post, as a browser marks it.
	if r := do("POST", "/login", base, "password="+url.QueryEscape("correct horse battery"),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Sec-Fetch-Site": "cross-site"}); r.StatusCode != 401 {
		t.Fatalf("cross-site browser login: %d", r.StatusCode)
	}
	// A real browser's same-origin form post: Origin may be "null".
	r := do("POST", "/login", "null", "password="+url.QueryEscape("correct horse battery"),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Sec-Fetch-Site": "same-origin"})
	if r.StatusCode != 303 {
		t.Fatalf("login: %d", r.StatusCode)
	}
	var ck *http.Cookie
	for _, c := range r.Cookies() {
		if c.Name == cookieName {
			ck = c
		}
	}
	if ck == nil || !ck.Secure || !ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode {
		t.Fatalf("session cookie: %+v", ck)
	}
	if r := do("GET", "/api/bootstrap", "", "", nil); r.StatusCode != 200 || r.Header.Get("Strict-Transport-Security") == "" {
		t.Fatalf("signed-in API: %d", r.StatusCode)
	}
	if r := do("POST", "/api/select", "null", `{}`, map[string]string{"X-Agent-Workstream": "1", "Sec-Fetch-Site": "same-origin"}); r.StatusCode != 200 {
		t.Fatalf("browser write: %d", r.StatusCode)
	}
	if r := do("POST", "/api/select", base, `{}`, api); r.StatusCode != 200 {
		t.Fatalf("signed-in write: %d", r.StatusCode)
	}
	if r := do("POST", "/api/select", strings.Replace(base, "https", "http", 1), `{}`, api); r.StatusCode != 403 {
		t.Fatalf("write with an http origin: %d", r.StatusCode)
	}
	for _, p := range []string{"/hooks/claude", "/api/web-password", "/api/peer-grants", "/api/peer-grants/delete"} {
		if r := do("POST", p, base, `{"password":"another long password"}`, map[string]string{"X-Agent-Workstream": "1", "X-Agent-Workstream-Token": "secret-token"}); r.StatusCode != 403 {
			t.Fatalf("%s over the network: %d", p, r.StatusCode)
		}
	}
	// Host headers that are not this machine are refused (DNS rebinding).
	req, _ := http.NewRequest("GET", base+"/healthz", nil)
	req.Host = "evil.example:" + strings.Split(s.LAN.Addr, ":")[1]
	if resp, err := cl.Do(req); err != nil || resp.StatusCode != 421 {
		t.Fatalf("foreign host: %v", err)
	}
	// A password set from the CLI (straight into the database) while the
	// service runs signs browsers out, and later saves do not revive them.
	if err := SetWebPassword(st, "another long password"); err != nil {
		t.Fatal(err)
	}
	if r := do("GET", "/api/bootstrap", "", "", nil); r.StatusCode != 401 {
		t.Fatalf("session survived a CLI password change: %d", r.StatusCode)
	}
	if r := do("POST", "/login", base, "password="+url.QueryEscape("another long password"), form); r.StatusCode != 303 {
		t.Fatalf("login with the new password: %d", r.StatusCode)
	}
	if strings.Count(st.Setting("web.sessions"), "expires") != 1 {
		t.Fatalf("old sessions written back: %s", st.Setting("web.sessions"))
	}
	if r := do("GET", "/api/bootstrap", "", "", nil); r.StatusCode != 200 {
		t.Fatalf("signed in again: %d", r.StatusCode)
	}
	// Signing out ends the session.
	if r := do("POST", "/logout", base, `{}`, api); r.StatusCode != 200 {
		t.Fatalf("logout: %d", r.StatusCode)
	}
	if r := do("GET", "/api/bootstrap", "", "", nil); r.StatusCode != 401 {
		t.Fatalf("after logout: %d", r.StatusCode)
	}
	// Repeated failures are throttled, even with the right password.
	for i := 0; i < 5; i++ {
		do("POST", "/login", base, "password=nope", form)
	}
	if r := do("POST", "/login", base, "password="+url.QueryEscape("another long password"), form); r.StatusCode != 429 {
		t.Fatalf("throttled login: %d", r.StatusCode)
	}

	// Parallel attempts cannot outrun the throttle: the attempt is counted
	// before the (slow) password check.
	s.lan.fails, s.lan.allFails = map[string][]time.Time{}, nil
	var wg sync.WaitGroup
	var wrong atomic.Int32
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if do("POST", "/login", base, "password=nope", form).StatusCode == 401 {
				wrong.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := wrong.Load(); n > 5 {
		t.Fatalf("%d parallel guesses were checked; want at most 5", n)
	}
}
