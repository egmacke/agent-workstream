package app

import (
	"strings"
	"testing"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

func TestParseRemoteControl(t *testing.T) {
	good := map[string]string{
		"https://claude.ai/code/session_01AbcDEF":      "session_01AbcDEF",
		"https://claude.ai/code/session_01AbcDEF?x=1":  "session_01AbcDEF",
		"  https://claude.ai/code/session_01AbcDEF/  ": "session_01AbcDEF",
		"session_01AbcDEF":                             "session_01AbcDEF",
		"":                                             "",
	}
	for in, want := range good {
		got, err := ParseRemoteControl(in)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"http://claude.ai/code/session_01AbcDEF",
		"https://evil.example/code/session_01AbcDEF",
		"https://claude.ai.evil.example/code/session_01AbcDEF",
		"https://claude.ai/settings",
		"https://claude.ai/code/a/b",
		"javascript:alert(1)",
		"abc",
		"session id with spaces",
	} {
		if _, err := ParseRemoteControl(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestRemoteControlLinkAndSteps(t *testing.T) {
	a := demoApp(t)
	now := time.Now()
	sess := core.Session{ID: "local:old", SessionID: "abc-123", Name: "fix it's flaky", Provider: "sdk", Kind: "history", Env: "local",
		Cwd: "/home/me/my repo", Status: core.SCompleted, StartedAt: now, ObservedAt: now, Workspace: "synap-demo"}
	if err := a.Store.SaveSession(sess); err != nil {
		t.Fatal(err)
	}
	d, err := a.SessionDetail("local:old", 0)
	if err != nil {
		t.Fatal(err)
	}
	rc := d.RemoteControl
	if rc == nil || rc.URL != "" || !rc.CanPaste || len(rc.Steps) == 0 {
		t.Fatalf("rc = %+v", rc)
	}
	want := `cd '/home/me/my repo' && claude --resume abc-123 --remote-control 'fix it'\''s flaky'`
	if rc.Steps[0].Cmd != want {
		t.Fatalf("cmd = %s\nwant  %s", rc.Steps[0].Cmd, want)
	}

	if _, err := a.SetRemoteControl("local:old", "https://evil.example/code/x123456"); err == nil {
		t.Fatal("bad link accepted")
	}
	u, err := a.SetRemoteControl("local:old", "https://claude.ai/code/session_01XyZ789")
	if err != nil || u != "https://claude.ai/code/session_01XyZ789" {
		t.Fatalf("set: %q %v", u, err)
	}
	d, _ = a.SessionDetail("local:old", 0)
	if d.Row.HandoffURL != u || d.RemoteControl.URL != u || d.RemoteControl.Source != "pasted" || len(d.RemoteControl.Steps) != 0 {
		t.Fatalf("after paste: row %q rc %+v", d.Row.HandoffURL, d.RemoteControl)
	}
	if _, err := a.SetRemoteControl("local:old", ""); err != nil {
		t.Fatal(err)
	}
	d, _ = a.SessionDetail("local:old", 0)
	if d.RemoteControl.URL != "" {
		t.Fatalf("not removed: %+v", d.RemoteControl)
	}
	if _, err := a.SetRemoteControl("local:nope", "session_01XyZ789"); err == nil {
		t.Fatal("unknown session accepted")
	}
}

func TestRemoteControlHookLinkWins(t *testing.T) {
	a := demoApp(t)
	now := time.Now()
	_ = a.Store.SaveSession(core.Session{ID: "local:term", SessionID: "t1", Provider: "sdk", Kind: "interactive", Env: "local",
		HandoffURL: "https://claude.ai/code/session_fromHook1", StartedAt: now, ObservedAt: now, Workspace: "synap-demo"})
	if _, err := a.SetRemoteControl("local:term", "session_pasted99"); err != nil {
		t.Fatal(err)
	}
	d, _ := a.SessionDetail("local:term", 0)
	if d.RemoteControl.URL != "https://claude.ai/code/session_fromHook1" || d.RemoteControl.Source != "auto" {
		t.Fatalf("rc = %+v", d.RemoteControl)
	}
}

func TestShq(t *testing.T) {
	for in, want := range map[string]string{"abc-1.2/x": "abc-1.2/x", "": "''", "a b": "'a b'", "it's": `'it'\''s'`, "$(x)": "'$(x)'"} {
		if got := shq(in); got != want {
			t.Errorf("shq(%q) = %s, want %s", in, got, want)
		}
	}
	if !strings.Contains(shq("a;b"), "'") {
		t.Error("semicolon not quoted")
	}
}
