package web

import (
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/egmacke/agent-workstream/internal/app"
	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/store"
)

// One port: loopback clients get the dashboard (HTTP or HTTPS) without a
// login; other clients only over HTTPS with a login.
func TestDualListener(t *testing.T) {
	var lanIP string
	if as, err := net.InterfaceAddrs(); err == nil {
		for _, a := range as {
			if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
				lanIP = n.IP.String()
				break
			}
		}
	}
	if lanIP == "" {
		t.Skip("no non-loopback IPv4 address")
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := app.New(app.Config{}, st, claude.New(claude.Config{Host: "h"}, st, log), log)
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	s := &Server{App: a, Log: log, Addr: "0.0.0.0:" + port}
	tc, info, err := LANTLS(filepath.Join(dir, "web"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	info.Addr = s.Addr
	s.LAN = info
	plain, secure := s.DualServers(tc, nil)
	go func() { _ = ServeDual(ln, plain, secure) }()
	t.Cleanup(func() { _ = ln.Close() })

	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(u string) *http.Response {
		r, err := cl.Get(u)
		if err != nil {
			t.Fatalf("%s: %v", u, err)
		}
		r.Body.Close()
		return r
	}
	if r := get("http://127.0.0.1:" + port + "/api/bootstrap"); r.StatusCode != 200 {
		t.Fatalf("loopback http: %d", r.StatusCode)
	}
	if r := get("https://localhost:" + port + "/api/bootstrap"); r.StatusCode != 200 || r.TLS == nil {
		t.Fatalf("loopback https: %d", r.StatusCode)
	}
	r := get("http://" + lanIP + ":" + port + "/api/bootstrap")
	if r.StatusCode != http.StatusPermanentRedirect || r.Header.Get("Location") != "https://"+lanIP+":"+port+"/api/bootstrap" {
		t.Fatalf("network http must redirect to https: %d %s", r.StatusCode, r.Header.Get("Location"))
	}
	if r := get("https://" + lanIP + ":" + port + "/api/bootstrap"); r.StatusCode != 401 || r.TLS.Version != tls.VersionTLS13 {
		t.Fatalf("network https without sign-in: %d", r.StatusCode)
	}
	if r := get("https://" + lanIP + ":" + port + "/login"); r.StatusCode != 200 {
		t.Fatalf("network sign-in page: %d", r.StatusCode)
	}
}
