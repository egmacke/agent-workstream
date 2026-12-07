package app

import (
	"testing"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

func TestFocusMarksActiveAgents(t *testing.T) {
	a := demoApp(t)
	f, err := a.BuildFocus(AllWorkspaces, false)
	if err != nil {
		t.Fatal(err)
	}
	// Pick the first step whose first item is a story, and put a live agent on it.
	var target FocusStep
	for _, s := range f.Steps {
		if len(s.Items) == 1 && s.Code != "answer" {
			target = s
			break
		}
	}
	if target.Key == "" {
		t.Fatal("no single-item step in demo focus")
	}
	id := target.Items[0].ID
	now := time.Now()
	_ = a.Store.SaveSession(core.Session{ID: "local:busy", Provider: "demo", Kind: "app", Env: "local", Status: core.SRunning, Live: true, StartedAt: now, ObservedAt: now, Workspace: "synap-demo"})
	if err := a.Store.SetManualLink("synap-demo", core.Link{Src: id, Dst: "local:busy", Kind: core.LinkSession}, core.OriginManual); err != nil {
		t.Fatal(err)
	}
	f, _ = a.BuildFocus(AllWorkspaces, false)
	found := false
	for _, s := range f.Steps {
		if s.Key == target.Key {
			found = true
			if len(s.Agents) != 1 || s.Agents[0].SessionID != "local:busy" || s.Items[0].Agent != "working" {
				t.Fatalf("step not marked: %+v", s)
			}
		}
	}
	if !found {
		t.Fatalf("step %s gone", target.Key)
	}
}
