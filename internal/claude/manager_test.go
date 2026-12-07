package claude

import (
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/store"
)

func newTestManager(t *testing.T) *Manager {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	m := New(Config{Demo: true, Host: "h"}, st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.Environments = func() []core.Environment {
		return []core.Environment{{ID: "demo", Kind: "local", Enabled: true, Roots: []string{"/demo"}}}
	}
	m.demo.seed()
	return m
}

func pendingFor(t *testing.T, m *Manager, id string) core.Request {
	t.Helper()
	for i := 0; i < 50; i++ {
		if reqs, _ := m.st.Requests(id, true, 5); len(reqs) > 0 {
			return reqs[0]
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("no pending request")
	return core.Request{}
}

func TestDecideAllowDuplicateExpired(t *testing.T) {
	m := newTestManager(t)
	id := "demo:h:demo-a1"
	r := pendingFor(t, m, id)
	got, err := m.Decide(r.ID, Decision{Behavior: "allow"})
	if err != nil || got.State != "allowed" || got.Outcome == "" {
		t.Fatalf("allow: %v %+v", err, got)
	}
	if _, err := m.Decide(r.ID, Decision{Behavior: "deny"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate decision should conflict, got %v", err)
	}
	// An expired request is rejected and recorded as expired.
	r2 := m.demo.request(id, "Bash", map[string]any{"command": "ls"})
	r2.ExpiresAt = time.Now().Add(-time.Second)
	_ = m.st.SaveRequest(r2)
	if _, err := m.Decide(r2.ID, Decision{Behavior: "allow"}); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired decision should fail, got %v", err)
	}
	if again, _ := m.st.Request(r2.ID); again.State != "expired" {
		t.Fatalf("want expired state, got %s", again.State)
	}
	if _, err := m.Decide("nope", Decision{Behavior: "allow"}); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("unknown request: %v", err)
	}
}

func TestQuestionAnswerFlow(t *testing.T) {
	m := newTestManager(t)
	s, err := m.Start(StartOpts{Env: "demo", Cwd: "/demo/x", Prompt: "do it"})
	if err != nil {
		t.Fatal(err)
	}
	r := pendingFor(t, m, s.ID)
	if r.Kind != "question" {
		t.Fatalf("want question, got %s", r.Kind)
	}
	if _, err := m.Decide(r.ID, Decision{Behavior: "answer", Answers: map[string]string{"Which approach should I take?": "Minimal fix"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(StartOpts{Env: "demo", Cwd: "/etc", Prompt: "x"}); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("outside root must be refused: %v", err)
	}
	if _, err := m.Start(StartOpts{Env: "demo", Cwd: "/demo/x", Prompt: "x", PermissionMode: "bypassPermissions"}); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("bypass mode must be refused: %v", err)
	}
	if _, err := m.Start(StartOpts{Env: "demo", Cwd: "/demo/x", Prompt: "x", PermissionMode: "dontAsk"}); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("dontAsk mode must be refused: %v", err)
	}
}

func TestHookRequestsAreObserveOnly(t *testing.T) {
	m := newTestManager(t)
	m.HandleHook(HookEvent{SessionID: "abc", HookEventName: "PermissionRequest", ToolName: "Bash", ToolInput: []byte(`{"command":"rm -rf build"}`), Cwd: "/tmp"}, "", "rc_123")
	s, ok := m.st.Session("local:h:abc")
	if !ok || s.Status != core.SWaitingApproval || s.HandoffURL != "https://claude.ai/code/rc_123" {
		t.Fatalf("hook session: %+v", s)
	}
	r := pendingFor(t, m, s.ID)
	if _, err := m.Decide(r.ID, Decision{Behavior: "allow"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("hook-origin request must not be decidable: %v", err)
	}
	m.HandleHook(HookEvent{SessionID: "abc", HookEventName: "PostToolUse"}, "", "")
	if again, _ := m.st.Request(r.ID); again.State != "cancelled" {
		t.Fatalf("request should resolve after tool ran: %s", again.State)
	}
}

func TestStaleSessionNeverConfirmedLive(t *testing.T) {
	m := newTestManager(t)
	now := time.Now()
	s := core.Session{ID: "local:h:old", Provider: "local", Env: "local", Kind: "interactive", Status: core.SRunning, ObservedAt: now.Add(-48 * time.Hour)}
	m.Decorate(&s, now)
	if s.Live || s.Confidence != core.Stale {
		t.Fatalf("old session shown live: %+v", s)
	}
	// Seen in the latest successful poll: confirmed.
	m.lastPollOK["local"] = now
	m.seenAgents[s.ID] = now
	m.Decorate(&s, now)
	if !s.Live || s.Confidence != core.Confirmed {
		t.Fatalf("polled session: %+v", s)
	}
	// Poll succeeded later without it: stale again.
	m.lastPollOK["local"] = now.Add(30 * time.Second)
	m.Decorate(&s, now.Add(31*time.Second))
	if s.Live {
		t.Fatalf("session missing from latest poll must not be live: %+v", s)
	}
	// History records never become live.
	h := core.Session{ID: "local:h:hist", Provider: "local", Kind: "history", Status: core.SUnknown}
	m.Decorate(&h, now)
	if h.Live {
		t.Fatal("history must not be live")
	}
}
