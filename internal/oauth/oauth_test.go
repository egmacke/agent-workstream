package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func noSleep(ctx context.Context, d time.Duration) error { return ctx.Err() }

func TestGitHubDeviceFlow(t *testing.T) {
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("client_id") != "Iv1.abc" {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":"Not Found"}`))
			return
		}
		switch r.URL.Path {
		case "/login/device/code":
			if r.Form.Get("scope") != "" {
				t.Errorf("a GitHub App must not ask for scopes: %q", r.Form.Get("scope"))
			}
			_, _ = w.Write([]byte(`{"device_code":"dc","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","expires_in":900,"interval":5}`))
		case "/login/oauth/access_token":
			switch r.Form.Get("grant_type") {
			case "urn:ietf:params:oauth:grant-type:device_code":
				switch polls.Add(1) {
				case 1:
					_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
				case 2:
					_, _ = w.Write([]byte(`{"error":"slow_down","interval":10}`))
				default:
					_, _ = w.Write([]byte(`{"access_token":"ghu_1","expires_in":28800,"refresh_token":"ghr_1","refresh_token_expires_in":15897600}`))
				}
			case "refresh_token":
				if r.Form.Get("refresh_token") != "ghr_1" {
					_, _ = w.Write([]byte(`{"error":"bad_refresh_token"}`))
					return
				}
				_, _ = w.Write([]byte(`{"access_token":"ghu_2","expires_in":28800,"refresh_token":"ghr_2","refresh_token_expires_in":15897600}`))
			}
		}
	}))
	defer srv.Close()
	c := NewClient()
	c.GitHubBase = srv.URL
	if _, err := c.StartGitHub(context.Background(), "nope", "github-app"); err == nil || !strings.Contains(err.Error(), "client ID") {
		t.Fatalf("unknown client: %v", err)
	}
	d, err := c.StartGitHub(context.Background(), "Iv1.abc", "github-app")
	if err != nil || d.UserCode != "ABCD-1234" {
		t.Fatalf("start: %v %+v", err, d)
	}
	var waits []time.Duration
	tok, err := c.PollGitHub(context.Background(), "Iv1.abc", "github-app", d, func(_ context.Context, w time.Duration) error {
		waits = append(waits, w)
		return nil
	})
	if err != nil || tok.Access != "ghu_1" || tok.Refresh != "ghr_1" || tok.Expiry.IsZero() {
		t.Fatalf("poll: %v %+v", err, tok)
	}
	if len(waits) != 3 || waits[0] != 5*time.Second || waits[2] != 10*time.Second {
		t.Fatalf("poll intervals must follow GitHub: %v", waits)
	}
	tok.Account = "octo"
	n, err := c.RefreshGitHub(context.Background(), tok)
	if err != nil || n.Access != "ghu_2" || n.Refresh != "ghr_2" || n.Account != "octo" {
		t.Fatalf("refresh: %v %+v", err, n)
	}
	if _, err := c.RefreshGitHub(context.Background(), tok.withRefresh("used")); !errors.Is(err, ErrReauth) {
		t.Fatalf("a spent refresh token must ask for sign-in: %v", err)
	}
}

func (t Token) withRefresh(r string) Token { t.Refresh = r; return t }

func TestGitHubDeviceFlowDenied(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"error":"access_denied"}`))
	}))
	defer srv.Close()
	c := NewClient()
	c.GitHubBase = srv.URL
	_, err := c.PollGitHub(context.Background(), "x", "oauth-app", Device{DeviceCode: "d", Interval: 1, ExpiresIn: 900}, func(context.Context, time.Duration) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "declined") {
		t.Fatalf("denied: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.PollGitHub(ctx, "x", "oauth-app", Device{DeviceCode: "d", Interval: 1}, noSleep); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}

func TestNotionCodeFlow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, secret, ok := r.BasicAuth()
		if !ok || id != "cid" || secret != "shh" {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
			return
		}
		if r.Header.Get("Notion-Version") == "" || r.URL.Path != "/oauth/token" {
			t.Errorf("request: %s %v", r.URL.Path, r.Header)
		}
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		switch {
		case b["grant_type"] == "authorization_code" && b["code"] == "c1" && b["redirect_uri"] == "https://h:7788/oauth/notion/callback":
			_, _ = w.Write([]byte(`{"access_token":"ntn_a","refresh_token":"ntn_r","workspace_name":"Team","expires_in":3600}`))
		case b["grant_type"] == "refresh_token" && b["refresh_token"] == "ntn_r":
			_, _ = w.Write([]byte(`{"access_token":"ntn_b","refresh_token":"ntn_r2"}`))
		default:
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"bad"}`))
		}
	}))
	defer srv.Close()
	c := NewClient()
	c.NotionBase = srv.URL
	u, _ := url.Parse(c.NotionAuthURL("cid", "https://h:7788/oauth/notion/callback", "st"))
	if q := u.Query(); q.Get("owner") != "user" || q.Get("state") != "st" || q.Get("response_type") != "code" {
		t.Fatalf("authorize url: %s", u)
	}
	if _, err := c.ExchangeNotion(context.Background(), "cid", "wrong", "c1", "https://h:7788/oauth/notion/callback"); err == nil || !strings.Contains(err.Error(), "secret") {
		t.Fatalf("wrong secret: %v", err)
	}
	tok, err := c.ExchangeNotion(context.Background(), "cid", "shh", "c1", "https://h:7788/oauth/notion/callback")
	if err != nil || tok.Access != "ntn_a" || tok.Account != "Team" {
		t.Fatalf("exchange: %v %+v", err, tok)
	}
	got, ok := Parse(tok.Encode())
	if !ok || got.Access != "ntn_a" || got.Provider != "notion" {
		t.Fatalf("round trip: %v %+v", ok, got)
	}
	if _, ok := Parse("secret_plain_token"); ok {
		t.Fatal("a plain token is not a bundle")
	}
	n, err := c.RefreshNotion(context.Background(), tok, "shh")
	if err != nil || n.Access != "ntn_b" || n.Refresh != "ntn_r2" || n.Account != "Team" {
		t.Fatalf("refresh: %v %+v", err, n)
	}
	if _, err := c.RefreshNotion(context.Background(), n.withRefresh("old"), "shh"); !errors.Is(err, ErrReauth) {
		t.Fatalf("rejected refresh must ask for sign-in: %v", err)
	}
}

func TestNeedsRefresh(t *testing.T) {
	now := time.Now()
	if (Token{Refresh: "r", Expiry: now.Add(time.Hour)}).NeedsRefresh(now) {
		t.Fatal("fresh")
	}
	if !(Token{Refresh: "r", Expiry: now.Add(time.Minute)}).NeedsRefresh(now) {
		t.Fatal("about to expire")
	}
	if (Token{Expiry: now.Add(-time.Minute)}).NeedsRefresh(now) {
		t.Fatal("nothing to refresh with")
	}
}

func TestVerifier(t *testing.T) {
	v, c := Verifier()
	sum := sha256.Sum256([]byte(v))
	if len(v) < 43 || c != base64.RawURLEncoding.EncodeToString(sum[:]) {
		t.Fatalf("verifier %q challenge %q", v, c)
	}
	if v2, _ := Verifier(); v2 == v {
		t.Fatal("verifiers must differ")
	}
}

func TestShortcutRefreshReauth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer srv.Close()
	c := NewClient()
	c.ShortcutBase = srv.URL
	if _, err := c.RefreshShortcut(context.Background(), Token{ClientID: "x", Access: "a", Refresh: "r"}); !errors.Is(err, ErrReauth) {
		t.Fatalf("want ErrReauth, got %v", err)
	}
}

// A provider outage is not a revoked grant: the tokens are kept.
func TestRefreshOutageIsTransient(t *testing.T) {
	for _, h := range []http.HandlerFunc{
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
		func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>maintenance</html>")) },
	} {
		srv := httptest.NewServer(h)
		c := NewClient()
		c.GitHubBase, c.ShortcutBase = srv.URL, srv.URL
		tok := Token{ClientID: "x", Access: "a", Refresh: "r"}
		if _, err := c.RefreshGitHub(context.Background(), tok); err == nil || errors.Is(err, ErrReauth) {
			t.Errorf("github: want a transient error, got %v", err)
		}
		if _, err := c.RefreshShortcut(context.Background(), tok); err == nil || errors.Is(err, ErrReauth) {
			t.Errorf("shortcut: want a transient error, got %v", err)
		}
		srv.Close()
	}
}
