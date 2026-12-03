package web

import (
	"net/http/httptest"
	"testing"
)

// Shortcut approves only loopback redirect URIs: a sign-in started from
// another device still registers this machine's loopback callback and is
// finished by pasting the address back.
func TestShortcutRedirectIsLoopback(t *testing.T) {
	s := &Server{Addr: "0.0.0.0:7788", allowed: map[string]bool{"127.0.0.1:7788": true, "localhost:7788": true}}
	local := httptest.NewRequest("POST", "http://localhost:7788/api/oauth/shortcut/start", nil)
	local.RemoteAddr = "127.0.0.1:5555"
	if u, paste := s.shortcutRedirect(local); paste || u != "http://localhost:7788/oauth/shortcut/callback" {
		t.Fatalf("local: %s %v", u, paste)
	}
	remote := httptest.NewRequest("POST", "https://192.168.1.60:7788/api/oauth/shortcut/start", nil)
	remote.RemoteAddr = "192.168.1.20:5555"
	if u, paste := s.shortcutRedirect(remote); !paste || u != "http://127.0.0.1:7788/oauth/shortcut/callback" {
		t.Fatalf("remote: %s %v", u, paste)
	}
	// A spoofed Host from loopback that is not an allowed name still pastes.
	odd := httptest.NewRequest("POST", "http://evil.example:7788/x", nil)
	odd.RemoteAddr = "127.0.0.1:5555"
	if _, paste := s.shortcutRedirect(odd); !paste {
		t.Fatal("unexpected host must not become the redirect")
	}
}
