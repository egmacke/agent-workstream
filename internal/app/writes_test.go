package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egmacke/agent-workstream/internal/connectors"
	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/vault"
)

func TestDemoWritesApplyOnSync(t *testing.T) {
	a := demoApp(t)
	items, _ := a.Store.Items("personal-demo")
	var story core.Item
	for _, it := range items {
		if it.Kind == core.KindStory && it.State != "Done" {
			story = it
			break
		}
	}
	if story.ID == "" {
		t.Fatal("the demo fixture has no open story")
	}
	specs, off, err := a.ItemActions(context.Background(), story.ID)
	if err != nil || off != "" || specs[0].Kind != "set_state" {
		t.Fatalf("actions: %v %q %+v", err, off, specs)
	}
	res, err := a.ItemAction(context.Background(), story.ID, connectors.Action{Kind: "set_state", Value: "Done", Expect: specs[0].Expect})
	if err != nil || res.Message == "" {
		t.Fatalf("write: %v", err)
	}
	if _, err := a.ItemAction(context.Background(), story.ID, connectors.Action{Kind: "set_state", Value: "Done", Expect: specs[0].Expect}); !errors.Is(err, connectors.ErrConflict) {
		t.Fatalf("second write with the old state must conflict: %v", err)
	}
	// The write starts a sync of its own; while that runs, SyncNow returns at
	// once without syncing. Sync until the edit shows, with a deadline.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if err := a.SyncNow(context.Background(), "personal-demo", "shortcut"); err != nil {
			t.Fatalf("sync: %v", err)
		}
		got, _ := a.Store.Item(story.ID)
		if got.State == "Done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("state after sync: %q (story %s, was %q)", got.State, story.Ref, story.State)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestWritesNeedOptIn(t *testing.T) {
	a := demoApp(t)
	ws, _ := a.Store.Workspace("personal-demo")
	ws.Demo = false
	_ = a.Store.SaveWorkspace(ws)
	_ = a.Store.SetSecret(ws.ID, "shortcut", "tok")
	items, _ := a.Store.Items(ws.ID)
	id := ""
	for _, it := range items {
		if it.Provider == "shortcut" {
			id = it.ID
		}
	}
	specs, off, err := a.ItemActions(context.Background(), id)
	if err != nil || len(specs) != 0 || off == "" {
		t.Fatalf("writes off should list no actions: %v %+v", err, specs)
	}
	if _, err := a.ItemAction(context.Background(), id, connectors.Action{Kind: "comment", Value: "x"}); !errors.Is(err, ErrWritesOff) {
		t.Fatalf("write with writes off: %v", err)
	}
}

func TestSetupValidatesAndSeals(t *testing.T) {
	a := demoApp(t)
	v, err := vault.Open("file", filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	a.Store.Vault = v
	_ = a.Store.SaveWorkspace(core.Workspace{ID: "real", Name: "Real", Shortcut: core.ShortcutCfg{Enabled: true}, GitHub: core.GitHubCfg{Enabled: true, Repos: []string{"a/b"}}})
	if !a.SetupNeeded() {
		t.Fatal("setup should be needed with no credentials")
	}
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("X-OAuth-Scopes", "repo")
		_, _ = w.Write([]byte(`{"id":9,"login":"octo"}`))
	}))
	defer gh.Close()
	a.real["github"] = connectors.NewGitHub(connectors.NewHTTP(), gh.URL)
	a.real["shortcut"] = connectors.NewShortcut(connectors.NewHTTP(), gh.URL) // refuses every token

	res, err := a.Setup(context.Background(), "real", map[string]SetupInput{
		"github":   {Token: "good", AllowWrites: true},
		"shortcut": {Token: "bad"},
	})
	if err != nil || len(res) != 2 {
		t.Fatalf("setup: %v %+v", err, res)
	}
	byP := map[string]SetupResult{}
	for _, r := range res {
		byP[r.Provider] = r
	}
	if byP["github"].Error != "" || byP["github"].Who.Login != "octo" || byP["shortcut"].Error == "" {
		t.Fatalf("results: %+v", res)
	}
	if got := a.Store.Secret("real", "github"); got != "good" {
		t.Fatalf("stored github token: %q", got)
	}
	if a.Store.SecretSet("real")["shortcut"] {
		t.Fatal("refused token was stored")
	}
	var raw string
	_ = a.Store.DB.QueryRow(`SELECT value FROM secrets WHERE workspace='real' AND provider='github'`).Scan(&raw)
	if strings.Contains(raw, "good") || !vault.IsSealed(raw) {
		t.Fatalf("token stored in the clear: %q", raw)
	}
	ws, _ := a.Store.Workspace("real")
	if !ws.GitHub.AllowWrites || ws.GitHub.Login != "octo" || ws.Shortcut.AllowWrites {
		t.Fatalf("workspace after setup: %+v %+v", ws.GitHub, ws.Shortcut)
	}
	if a.SetupNeeded() {
		t.Fatal("setup should not be offered again once done")
	}
}
