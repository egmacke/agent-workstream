package app

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/connectors"
	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/store"
)

func demoApp(t *testing.T) *App {
	connectors.ResetDemoEdits()
	t.Cleanup(connectors.ResetDemoEdits)
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for _, w := range []core.Workspace{
		{ID: "synap-demo", Name: "A", Demo: true, Shortcut: core.ShortcutCfg{Enabled: true, Owner: "egmacke"}, GitHub: core.GitHubCfg{Enabled: true, Login: "egmacke", Repos: []string{"SynapLearning/synap"}}, Notion: core.NotionCfg{Enabled: true}},
		{ID: "personal-demo", Name: "B", Demo: true, Shortcut: core.ShortcutCfg{Enabled: true, Owner: "egmacke"}, GitHub: core.GitHubCfg{Enabled: true, Login: "egmacke", Repos: []string{"egmacke/dotfiles"}}, Notion: core.NotionCfg{Enabled: true}},
	} {
		_ = st.SaveWorkspace(w)
	}
	_ = st.SaveWorkstream(core.Workstream{ID: "fe", Workspace: "synap-demo", Name: "Frontend", Labels: []string{"frontend"}})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cm := claude.New(claude.Config{Host: "h"}, st, log)
	a := New(Config{Demo: true}, st, cm, log)
	for _, ws := range []string{"synap-demo", "personal-demo"} {
		for _, src := range Sources {
			if err := a.SyncNow(context.Background(), ws, src); err != nil {
				t.Fatal(err)
			}
		}
	}
	return a
}

func TestOverviewAcceptance(t *testing.T) {
	a := demoApp(t)
	ov, err := a.BuildOverview("synap-demo", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(ov.ActiveTickets) == 0 || len(ov.NextTickets.Items) == 0 || len(ov.NextProjects.Items) == 0 || len(ov.ActiveProjects) == 0 {
		t.Fatalf("empty sections: active=%d next=%d nextp=%d activep=%d", len(ov.ActiveTickets), len(ov.NextTickets.Items), len(ov.NextProjects.Items), len(ov.ActiveProjects))
	}
	// Blocked story with multiple PRs: blocker, CI and review issues, responsible people.
	det, err := a.ItemDetail("shortcut:synap-demo:story:1042")
	if err != nil {
		t.Fatal(err)
	}
	if det.Row.Next.Code != "blocked" || det.Row.Next.Actor.Who != "other" || det.Row.Next.Actor.Names[0] != "priya" {
		t.Fatalf("next action: %+v", det.Row.Next)
	}
	codes := map[string]string{}
	for _, p := range det.Row.PRs {
		codes[p.Action.Code] = p.Action.Actor.Who
	}
	if codes["fix_ci"] != "me" || codes["respond_changes"] != "me" || len(det.Row.PRs) < 2 {
		t.Fatalf("PR actions: %v", codes)
	}
	stacked := false
	for _, p := range det.Row.PRs {
		stacked = stacked || p.Stack != ""
	}
	if !stacked {
		t.Fatal("stacked PR not detected")
	}
	// Workspace switch shows the other workspace's data only.
	ov2, _ := a.BuildOverview("personal-demo", "")
	for _, r := range ov2.ActiveTickets {
		if r.Workspace != "personal-demo" {
			t.Fatalf("leak from %s", r.Workspace)
		}
	}
	all, _ := a.BuildOverview(AllWorkspaces, "")
	if len(all.ActiveTickets) < len(ov.ActiveTickets)+len(ov2.ActiveTickets) {
		t.Fatalf("all view too small: %d", len(all.ActiveTickets))
	}
	// Workstream filter narrows results.
	fe, _ := a.BuildOverview("synap-demo", "fe")
	if len(fe.ActiveTickets) == 0 || len(fe.ActiveTickets) >= len(ov.ActiveTickets) {
		t.Fatalf("workstream filter: %d of %d", len(fe.ActiveTickets), len(ov.ActiveTickets))
	}
}

func TestFailedConnectorKeepsCachedData(t *testing.T) {
	a := demoApp(t)
	before, _ := a.BuildOverview("synap-demo", "")
	connectors.DemoFailures.Lock()
	connectors.DemoFailures.M["synap-demo/github"] = true
	connectors.DemoFailures.Unlock()
	defer func() {
		connectors.DemoFailures.Lock()
		delete(connectors.DemoFailures.M, "synap-demo/github")
		connectors.DemoFailures.Unlock()
	}()
	if err := a.SyncNow(context.Background(), "synap-demo", "github"); err == nil {
		t.Fatal("expected failure")
	}
	after, _ := a.BuildOverview("synap-demo", "")
	prs := func(o *Overview) int {
		n := 0
		for _, r := range o.ActiveTickets {
			n += len(r.PRs)
		}
		return n
	}
	if prs(after) != prs(before) || prs(after) == 0 {
		t.Fatalf("cached PRs lost: %d -> %d", prs(before), prs(after))
	}
	var gh SyncRow
	for _, s := range after.Sync {
		if s.Workspace == "synap-demo" && s.Source == "github" {
			gh = s
		}
	}
	if gh.Error == "" || !gh.Stale || gh.LastSuccess == nil {
		t.Fatalf("sync row should show error, stale and last success: %+v", gh)
	}
}

func TestQueueReorderAffectsOnlyDashboard(t *testing.T) {
	a := demoApp(t)
	ov, _ := a.BuildOverview("synap-demo", "")
	items := ov.NextTickets.Items
	if len(items) < 3 {
		t.Skip("not enough items")
	}
	ids := []string{items[2].ID, items[0].ID, items[1].ID}
	_ = a.Store.SetQueueOrder("tickets", "", ids)
	ov, _ = a.BuildOverview("synap-demo", "")
	for i, id := range ids {
		if ov.NextTickets.Items[i].ID != id {
			t.Fatalf("order not applied at %d", i)
		}
	}
	// The provider record is unchanged (read-only integrations).
	it, _ := a.Store.Item(ids[0])
	if it.Priority != items[2].Priority {
		t.Fatal("provider data modified")
	}
}
