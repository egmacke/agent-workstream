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

	"github.com/egmacke/agent-tracker/internal/connectors"
	"github.com/egmacke/agent-tracker/internal/core"
	"github.com/egmacke/agent-tracker/internal/oauth"
	"github.com/egmacke/agent-tracker/internal/vault"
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
			_, _ = w.Write([]byte(`{"id":"u1","name":"agent-tracker","type":"bot"}`))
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
