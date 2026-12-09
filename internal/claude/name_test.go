package claude

import (
	"testing"

	"github.com/egmacke/agent-workstream/internal/core"
)

func TestSessionNameDefaults(t *testing.T) {
	m := newTestManager(t)
	_ = m.st.ApplySnapshot("w", "shortcut", core.Snapshot{Full: true, Items: []core.Item{{ID: "sc:1", Workspace: "w", Provider: "shortcut", Kind: "story", Ref: "sc-1", Title: "Fix login"}}})
	for _, c := range []struct {
		o    StartOpts
		want string
	}{
		{StartOpts{Name: "  My   task \n more"}, "My task"},
		{StartOpts{LinkItem: "sc:1", Prompt: "Work on sc-1: Fix login"}, "sc-1 Fix login"},
		{StartOpts{Prompt: "\n  Refactor the parser\nthen tests"}, "Refactor the parser"},
		{StartOpts{Resume: "u", Prompt: "carry on"}, ""},
	} {
		if got := m.sessionName(c.o); got != c.want {
			t.Errorf("sessionName(%+v) = %q, want %q", c.o, got, c.want)
		}
	}
}

func TestRenamePinsName(t *testing.T) {
	m := newTestManager(t)
	s, err := m.Start(StartOpts{Env: "demo", Cwd: "/demo/x", Prompt: "do a thing"})
	if err != nil || s.Name != "do a thing" || !s.NamePinned {
		t.Fatalf("start: %v %+v", err, s)
	}
	if _, err := m.Rename(s.ID, "  "); err == nil {
		t.Fatal("blank name accepted")
	}
	if _, err := m.Rename(s.ID, "Better name"); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.st.Session(s.ID); got.Name != "Better name" || !got.NamePinned {
		t.Fatalf("after rename: %+v", got)
	}
	// A title Claude reports later replaces an unpinned name, never a pinned one.
	hook := func(title string) string {
		m.HandleHook(HookEvent{SessionID: "u1", HookEventName: "UserPromptSubmit", SessionTitle: title}, "h", "")
		got, _ := m.st.Session("local:h:u1")
		return got.Name
	}
	if n := hook("first"); n != "first" {
		t.Fatalf("unpinned hook title = %q", n)
	}
	if _, err := m.Rename("local:h:u1", "Mine"); err != nil {
		t.Fatal(err)
	}
	if n := hook("auto title"); n != "Mine" {
		t.Fatalf("pinned name replaced: %q", n)
	}
}
