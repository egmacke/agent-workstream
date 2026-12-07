package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egmacke/agent-workstream/internal/connectors"
	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/oauth"
	"github.com/egmacke/agent-workstream/internal/vault"
)

// oauthApp is an app with a sealed vault, a real (non-demo) workspace and
// a fake provider serving both the OAuth endpoints and the API.
func oauthApp(t *testing.T, h http.HandlerFunc) (*App, *httptest.Server) {
	a := demoApp(t)
	v, err := vault.Open("file", filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	a.Store.Vault = v
	_ = a.Store.SaveWorkspace(core.Workspace{ID: "real", Name: "Real", GitHub: core.GitHubCfg{Repos: []string{"a/b"}}})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	a.OAuth.GitHubBase, a.OAuth.NotionBase = srv.URL, srv.URL
	a.real["github"] = connectors.NewGitHub(connectors.NewHTTP(), srv.URL)
	a.real["notion"] = connectors.NewNotion(connectors.NewHTTP(), srv.URL)
	return a, srv
}

func TestGitHubDeviceLogin(t *testing.T) {
	a, _ := oauthApp(t, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/login/device/code":
			_, _ = w.Write([]byte(`{"device_code":"dc","user_code":"WXYZ-0000","verification_uri":"https://github.com/login/device","expires_in":60,"interval":1}`))
		case "/login/oauth/access_token":
			_, _ = w.Write([]byte(`{"access_token":"ghu_ok","expires_in":28800,"refresh_token":"ghr_ok"}`))
		case "/user":
			if r.Header.Get("Authorization") != "Bearer ghu_ok" {
				w.WriteHeader(401)
				return
			}
			_, _ = w.Write([]byte(`{"id":7,"login":"octo"}`))
		default:
			w.WriteHeader(404)
		}
	})
	if _, err := a.StartGitHubLogin(context.Background(), "real", "bad id!", "github-app", false); err == nil {
		t.Fatal("client id must be validated")
	}
	dl, err := a.StartGitHubLogin(context.Background(), "real", "Iv1.abc", "github-app", true)
	if err != nil || dl.UserCode != "WXYZ-0000" || dl.Status != "pending" {
		t.Fatalf("start: %v %+v", err, dl)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		cur, _ := a.GitHubLogin("real")
		if cur.Status == "done" {
			if cur.Login != "octo" {
				t.Fatalf("login: %+v", cur)
			}
			break
		}
		if cur.Status == "failed" || time.Now().After(deadline) {
			t.Fatalf("device login: %+v", cur)
		}
		time.Sleep(50 * time.Millisecond)
	}
	tok, ok := oauth.Parse(a.Store.Secret("real", "github"))
	if !ok || tok.Access != "ghu_ok" || tok.Account != "octo" || tok.ClientID != "Iv1.abc" {
		t.Fatalf("stored grant: %v %+v", ok, tok)
	}
	var raw string
	_ = a.Store.DB.QueryRow(`SELECT value FROM secrets WHERE workspace='real' AND provider='github'`).Scan(&raw)
	if strings.Contains(raw, "ghu_ok") || !vault.IsSealed(raw) {
		t.Fatal("grant stored in the clear")
	}
	ws, _ := a.Store.Workspace("real")
	if !ws.GitHub.Enabled || !ws.GitHub.AllowWrites || ws.GitHub.Login != "octo" || ws.GitHub.OAuthClientID != "Iv1.abc" {
		t.Fatalf("workspace: %+v", ws.GitHub)
	}
	if info := a.CredentialInfo(ws)["github"]; info.Kind != "oauth" || info.Account != "octo" {
		t.Fatalf("info: %+v", info)
	}
}

func TestOAuthRefresh(t *testing.T) {
	var refreshes atomic.Int32
	a, _ := oauthApp(t, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.URL.Path == "/login/oauth/access_token" && r.Form.Get("grant_type") == "refresh_token" {
			refreshes.Add(1)
			if r.Form.Get("refresh_token") != "r1" {
				_, _ = w.Write([]byte(`{"error":"bad_refresh_token"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"new","expires_in":28800,"refresh_token":"r2"}`))
			return
		}
		w.WriteHeader(404)
	})
	ws, _ := a.Store.Workspace("real")
	save := func(tok oauth.Token) {
		tok.Provider, tok.ClientID = "github", "Iv1.abc"
		if err := a.Store.SetSecret("real", "github", tok.Encode()); err != nil {
			t.Fatal(err)
		}
	}

	// Still valid: used as is.
	save(oauth.Token{Access: "old", Refresh: "r1", Expiry: time.Now().Add(time.Hour)})
	if tok, err := a.credential(context.Background(), ws, "github", false); err != nil || tok != "old" || refreshes.Load() != 0 {
		t.Fatalf("valid token: %v %q", err, tok)
	}
	// Refused by the provider: refreshed once and retried; the rotated
	// refresh token is stored.
	var used []string
	_, err := a.withCredential(context.Background(), ws, "github", func(tok string) error {
		used = append(used, tok)
		if tok == "old" {
			return connectors.ErrUnauthorized
		}
		return nil
	})
	if err != nil || strings.Join(used, ",") != "old,new" {
		t.Fatalf("retry after 401: %v %v", err, used)
	}
	if tok, _ := oauth.Parse(a.Store.Secret("real", "github")); tok.Refresh != "r2" || tok.Access != "new" {
		t.Fatalf("rotated grant not stored: %+v", tok)
	}
	// About to expire with a spent refresh token: sign in again.
	save(oauth.Token{Access: "old", Refresh: "spent", Expiry: time.Now().Add(time.Minute)})
	if _, err := a.credential(context.Background(), ws, "github", false); !errors.Is(err, oauth.ErrReauth) {
		t.Fatalf("spent refresh token: %v", err)
	}
	// A plain token is never refreshed.
	_ = a.Store.SetSecret("real", "github", "ghp_plain")
	n := refreshes.Load()
	if _, err := a.withCredential(context.Background(), ws, "github", func(string) error { return connectors.ErrUnauthorized }); !errors.Is(err, connectors.ErrUnauthorized) || refreshes.Load() != n {
		t.Fatalf("plain token: %v", err)
	}
}

func TestNotionLogin(t *testing.T) {
	a, _ := oauthApp(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			if id, sec, _ := r.BasicAuth(); id != "cid" || sec != "shh" {
				w.WriteHeader(401)
				return
			}
			var b map[string]string
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b["code"] != "c1" || b["redirect_uri"] != "https://box:7788/oauth/notion/callback" {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"ntn_a","refresh_token":"ntn_r","workspace_name":"Team"}`))
		case "/users/me":
			if r.Header.Get("Authorization") != "Bearer ntn_a" {
				w.WriteHeader(401)
				return
			}
			_, _ = w.Write([]byte(`{"id":"u1","name":"agent-workstream","type":"bot"}`))
		default:
			w.WriteHeader(404)
		}
	})
	if _, err := a.StartNotionLogin("real", "cid", "", "https://box:7788/oauth/notion/callback", false); err == nil {
		t.Fatal("a client secret is required the first time")
	}
	u, err := a.StartNotionLogin("real", "cid", "shh", "https://box:7788/oauth/notion/callback", true)
	if err != nil {
		t.Fatal(err)
	}
	pu, _ := url.Parse(u)
	state := pu.Query().Get("state")
	if len(state) < 40 {
		t.Fatalf("state: %q", state)
	}
	if _, err := a.FinishNotionLogin(context.Background(), "forged", "c1", ""); err == nil {
		t.Fatal("unknown state accepted")
	}
	ws, err := a.FinishNotionLogin(context.Background(), state, "c1", "")
	if err != nil || ws != "real" {
		t.Fatalf("finish: %v %q", err, ws)
	}
	if _, err := a.FinishNotionLogin(context.Background(), state, "c1", ""); err == nil {
		t.Fatal("state must be single use")
	}
	tok, ok := oauth.Parse(a.Store.Secret("real", "notion"))
	if !ok || tok.Access != "ntn_a" || tok.Account != "Team" {
		t.Fatalf("stored: %+v", tok)
	}
	if a.Store.Secret("real", NotionSecretKey) != "shh" {
		t.Fatal("client secret not kept for refresh")
	}
	w, _ := a.Store.Workspace("real")
	if !w.Notion.Enabled || !w.Notion.AllowWrites || w.Notion.OAuthClientID != "cid" {
		t.Fatalf("workspace: %+v", w.Notion)
	}
	// Declined in Notion.
	u, _ = a.StartNotionLogin("real", "", "", "https://box:7788/oauth/notion/callback", false)
	pu, _ = url.Parse(u)
	if _, err := a.FinishNotionLogin(context.Background(), pu.Query().Get("state"), "", "access_denied"); err == nil || !strings.Contains(err.Error(), "not granted") {
		t.Fatalf("declined: %v", err)
	}
}

func TestShortcutLogin(t *testing.T) {
	var registered, refreshed atomic.Int32
	var verifier atomic.Value
	a, srv := oauthApp(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth-client-registration-flow/register":
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b["token_endpoint_auth_method"] != "none" || !strings.Contains(b["scope"].(string), "story-write") || strings.Contains(b["scope"].(string), "admin") {
				w.WriteHeader(400)
				return
			}
			registered.Add(1)
			_, _ = w.Write([]byte(`{"client_id":"sc-client-1"}`))
		case "/oauth-authorization-code-flow/token":
			_ = r.ParseForm()
			switch r.Form.Get("grant_type") {
			case "authorization_code":
				v := r.Form.Get("code_verifier")
				if r.Form.Get("code") != "c1" || r.Form.Get("client_id") != "sc-client-1" || v == "" || r.Form.Get("redirect_uri") != "http://127.0.0.1:7788/oauth/shortcut/callback" {
					w.WriteHeader(400)
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
					return
				}
				verifier.Store(v)
				_, _ = w.Write([]byte(`{"access_token":"sca_1","refresh_token":"scr_1","expires_in":60,"scope":"read"}`))
			case "refresh_token":
				if r.Form.Get("refresh_token") != "scr_1" {
					w.WriteHeader(400)
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
					return
				}
				refreshed.Add(1)
				_, _ = w.Write([]byte(`{"access_token":"sca_2","expires_in":3600}`))
			}
		case "/api/v3/member":
			if a := r.Header.Get("Authorization"); a != "Bearer sca_1" && a != "Bearer sca_2" || r.Header.Get("Shortcut-Token") != "" {
				w.WriteHeader(401)
				return
			}
			_, _ = w.Write([]byte(`{"id":"u1","mention_name":"me","name":"Me"}`))
		default:
			w.WriteHeader(404)
		}
	})
	a.OAuth.ShortcutBase = srv.URL
	a.real["shortcut"] = connectors.NewShortcut(connectors.NewHTTP(), srv.URL+"/api/v3")
	const redirect = "http://127.0.0.1:7788/oauth/shortcut/callback"

	u, err := a.StartShortcutLogin(context.Background(), "real", redirect, false)
	if err != nil {
		t.Fatal(err)
	}
	pu, _ := url.Parse(u)
	q := pu.Query()
	if pu.Path != "/oauth-authorization-code-flow/code" || q.Get("client_id") != "sc-client-1" || q.Get("scope") != "read" ||
		q.Get("code_challenge_method") != "S256" || len(q.Get("code_challenge")) < 40 || q.Get("redirect_uri") != redirect {
		t.Fatalf("auth url: %s", u)
	}
	if _, err := a.FinishNotionLogin(context.Background(), q.Get("state"), "c1", ""); err == nil {
		t.Fatal("a Shortcut state must not finish a Notion sign-in")
	}
	// The failed Notion attempt must not have consumed it.
	ws, err := a.FinishShortcutLogin(context.Background(), q.Get("state"), "c1", "")
	if err != nil || ws != "real" {
		t.Fatalf("finish: %v %q", err, ws)
	}
	if v, _ := verifier.Load().(string); v == "" || v == q.Get("code_challenge") {
		t.Fatal("the verifier, not the challenge, goes to the token endpoint")
	}
	tok, ok := oauth.Parse(a.Store.Secret("real", "shortcut"))
	if !ok || tok.Access != "sca_1" || tok.Account != "Me" {
		t.Fatalf("stored: %+v", tok)
	}
	w, _ := a.Store.Workspace("real")
	if !w.Shortcut.Enabled || w.Shortcut.AllowWrites || w.Shortcut.OAuthClientID != "sc-client-1" || w.Shortcut.Owner != "me" {
		t.Fatalf("workspace: %+v", w.Shortcut)
	}

	// A second sign-in from the same address reuses the registration and
	// asks for write scopes when changes are allowed.
	u, _ = a.StartShortcutLogin(context.Background(), "real", redirect, true)
	pu, _ = url.Parse(u)
	if registered.Load() != 1 || pu.Query().Get("scope") != "read story-write comment-write" {
		t.Fatalf("registered %d times; scope %q", registered.Load(), pu.Query().Get("scope"))
	}
	// A different address registers again.
	if _, err := a.StartShortcutLogin(context.Background(), "real", "https://box:7788/oauth/shortcut/callback", false); err != nil || registered.Load() != 2 {
		t.Fatalf("re-register: %v %d", err, registered.Load())
	}

	// The token is sent as a bearer token and refreshed before it expires;
	// the refresh token is kept when Shortcut does not rotate it.
	ws0, _ := a.Store.Workspace("real")
	got, err := a.credential(context.Background(), ws0, "shortcut", false)
	if err != nil || got != "Bearer sca_2" || refreshed.Load() != 1 {
		t.Fatalf("credential: %q %v (refreshed %d)", got, err, refreshed.Load())
	}
	if n, _ := oauth.Parse(a.Store.Secret("real", "shortcut")); n.Refresh != "scr_1" || n.Account != "Me" {
		t.Fatalf("after refresh: %+v", n)
	}
	// Declined in Shortcut.
	u, _ = a.StartShortcutLogin(context.Background(), "real", redirect, false)
	pu, _ = url.Parse(u)
	if _, err := a.FinishShortcutLogin(context.Background(), pu.Query().Get("state"), "", "access_denied"); err == nil || !strings.Contains(err.Error(), "not granted") {
		t.Fatalf("declined: %v", err)
	}
}
