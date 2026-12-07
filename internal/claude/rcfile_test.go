package claude

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

func writeRecord(t *testing.T, dir string, pid int, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sessions", strconv.Itoa(pid)+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadBridgeID(t *testing.T) {
	dir := t.TempDir()
	writeRecord(t, dir, 100, `{"pid":100,"sessionId":"s-1","bridgeSessionId":"session_01AbcDef","messagingSocketPath":"/x"}`)
	writeRecord(t, dir, 101, `{"pid":101,"sessionId":"s-2"}`)
	writeRecord(t, dir, 102, `{"pid":102,"sessionId":"other","bridgeSessionId":"session_01AbcDef"}`)
	writeRecord(t, dir, 103, `{"pid":103,"sessionId":"s-4","bridgeSessionId":"../../evil?x"}`)
	writeRecord(t, dir, 104, `{"pid":104,"sessionId":"s-5","pad":"`+strings.Repeat("x", sessionRecordMax)+`"}`)
	writeRecord(t, dir, 105, `not json`)
	cases := []struct {
		pid      int
		sid, id  string
		readable bool
	}{
		{100, "s-1", "session_01AbcDef", true},
		{101, "s-2", "", true},  // Remote Control off
		{102, "s-3", "", false}, // pid reused by another session
		{103, "s-4", "", false}, // id that is not a plain token
		{104, "s-5", "", false}, // oversized record
		{105, "s-6", "", false}, // unknown format
		{106, "s-7", "", false}, // no record
		{0, "s-1", "", false},   // no pid
	}
	for _, c := range cases {
		id, ok := readBridgeID(dir, c.pid, c.sid)
		if id != c.id || ok != c.readable {
			t.Errorf("pid %d: got %q %v, want %q %v", c.pid, id, ok, c.id, c.readable)
		}
	}
}

func TestAgentPollSetsRemoteControlLink(t *testing.T) {
	m := newTestManager(t)
	dir := t.TempDir()
	env := core.Environment{ID: "p", Kind: "local", Enabled: true, Profile: dir}
	writeRecord(t, dir, os.Getpid(), `{"pid":`+strconv.Itoa(os.Getpid())+`,"sessionId":"rc-1","bridgeSessionId":"session_01RcLink"}`)
	poll := func() {
		entries := []agentEntry{{PID: os.Getpid(), SessionID: "rc-1", Kind: "interactive", Status: "busy", Cwd: dir}}
		fillBridgeIDs(entries, dir)
		m.observeAgent(env, entries[0], time.Now())
	}
	poll()
	s, ok := m.st.Session(m.idFor(env, "rc-1"))
	if !ok || s.HandoffURL != "https://claude.ai/code/session_01RcLink" {
		t.Fatalf("handoff = %q", s.HandoffURL)
	}
	// Remote Control turned off: the record no longer has the id.
	writeRecord(t, dir, os.Getpid(), `{"pid":`+strconv.Itoa(os.Getpid())+`,"sessionId":"rc-1"}`)
	poll()
	if s, _ = m.st.Session(m.idFor(env, "rc-1")); s.HandoffURL != "" {
		t.Fatalf("handoff kept after Remote Control off: %q", s.HandoffURL)
	}
	// An unreadable record leaves what is known alone.
	s.HandoffURL = "https://claude.ai/code/session_01FromHook"
	_ = m.st.SaveSession(s)
	_ = os.Remove(filepath.Join(dir, "sessions", strconv.Itoa(os.Getpid())+".json"))
	poll()
	if s, _ = m.st.Session(m.idFor(env, "rc-1")); s.HandoffURL != "https://claude.ai/code/session_01FromHook" {
		t.Fatalf("hook link dropped: %q", s.HandoffURL)
	}
}
