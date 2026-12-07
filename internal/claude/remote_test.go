package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/store"
)

// The test binary doubles as the remote side: as "ssh" it runs the node
// (ignoring ssh's arguments) and, started as "node bridge.mjs", it plays a
// minimal Agent SDK bridge.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && strings.HasSuffix(os.Args[len(os.Args)-1], "bridge.mjs") && os.Getenv("AT_FAKE_BRIDGE") == "1" {
		fakeBridge()
		os.Exit(0)
	}
	if os.Getenv("AT_FAKE_NODE") == "1" {
		self, _ := os.Executable()
		cfg := NodeConfig{ClaudePath: os.Getenv("AT_FAKE_CLAUDE"), NodePath: self, BridgeDir: os.Getenv("AT_FAKE_BRIDGE_DIR"), Version: "test",
			HookListen: os.Getenv("AT_FAKE_HOOKS")}
		if r := os.Getenv("AT_FAKE_NODE_ROOTS"); r != "" {
			cfg.Roots = []string{r}
		}
		_ = os.Setenv("AT_FAKE_BRIDGE", "1")
		switch {
		case os.Getenv("AT_FAKE_DAEMON") == "1":
			// The persistent node, started by the attach below.
			_ = os.WriteFile(os.Getenv("AT_FAKE_SOCKET")+".pid", []byte(strconv.Itoa(os.Getpid())), 0o600)
			_ = RunNodeDaemon(context.Background(), cfg, DaemonConfig{Socket: os.Getenv("AT_FAKE_SOCKET"), IdleExit: 2 * time.Second, DetachedLimit: 20 * time.Second})
		case os.Getenv("AT_FAKE_PERSIST") == "1":
			sock, _ := NodeSocket(cfg)
			_ = os.Setenv("AT_FAKE_SOCKET", sock)
			spawn := func() error {
				_ = os.Setenv("AT_FAKE_DAEMON", "1")
				defer os.Unsetenv("AT_FAKE_DAEMON")
				return SpawnNodeDaemon(self, []string{"-test.run=^$"}, sock)
			}
			_ = NodeAttach(context.Background(), sock, spawn, os.Stdin, os.Stdout)
		default:
			_ = RunNode(context.Background(), cfg, os.Stdin, os.Stdout)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeBridge() {
	out := json.NewEncoder(os.Stdout)
	_ = out.Encode(map[string]any{"ev": "ready", "sdkVersion": "fake"})
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var c map[string]any
		if json.Unmarshal(sc.Bytes(), &c) != nil {
			continue
		}
		key, _ := c["key"].(string)
		switch c["op"] {
		case "start":
			sid := "fake-" + key[:8]
			if r, _ := c["resume"].(string); r != "" {
				sid = r // the SDK keeps the session id when resuming
			}
			_ = out.Encode(map[string]any{"ev": "started", "key": key, "sessionId": sid, "cwd": c["cwd"], "claudeVersion": "fake"})
			_ = out.Encode(map[string]any{"ev": "state", "key": key, "state": "running"})
			_ = out.Encode(map[string]any{"ev": "request", "key": key, "requestId": "req-" + key[:8], "toolName": "Bash", "input": map[string]any{"command": "echo hi"}})
		case "decide":
			_ = out.Encode(map[string]any{"ev": "decision_ack", "key": key, "requestId": c["requestId"], "ok": true})
			_ = out.Encode(map[string]any{"ev": "output", "key": key, "kind": "assistant", "text": "done"})
			_ = out.Encode(map[string]any{"ev": "result", "key": key, "subtype": "success", "text": "done"})
		case "list":
			_ = out.Encode(map[string]any{"ev": "list", "reqId": c["reqId"], "sessions": []any{}})
		case "close":
			_ = out.Encode(map[string]any{"ev": "exited", "key": key})
		}
	}
}

type remoteFixture struct {
	m    *Manager
	env  core.Environment
	root string
}

func newRemoteFixture(t *testing.T, hookListen string) *remoteFixture {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "src")
	work := filepath.Join(root, "proj")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeClaude := filepath.Join(dir, "claude")
	script := fmt.Sprintf(`#!/bin/sh
case "$1 $2" in
  "--version "*) echo "9.9.9 (Claude Code)";;
  "agents --help") echo "usage: claude agents [--json] [--all]";;
  "agents --json") echo '[{"pid":4242,"cwd":"%s","kind":"interactive","sessionId":"remote-sess-1","name":"on the box","status":"waiting","waitingFor":"permission prompt"}]';;
esac
`, work)
	if err := os.WriteFile(fakeClaude, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	bridgeDir := filepath.Join(dir, "bridge")
	_ = os.MkdirAll(filepath.Join(bridgeDir, "node_modules", "@anthropic-ai", "claude-agent-sdk"), 0o755)
	t.Setenv("AT_FAKE_NODE", "1")
	t.Setenv("AT_FAKE_CLAUDE", fakeClaude)
	t.Setenv("AT_FAKE_BRIDGE_DIR", bridgeDir)
	t.Setenv("AT_FAKE_HOOKS", hookListen)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(dir, "claude-home"))

	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	self, _ := os.Executable()
	m := New(Config{Host: "laptop", SSHPath: self, HookToken: "tok"}, st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	env := core.Environment{ID: "box", Kind: "ssh", Enabled: true, Roots: []string{root}, SSH: &core.SSHTarget{Host: "box.example"}}
	m.Environments = func() []core.Environment { return []core.Environment{env} }
	t.Cleanup(func() {
		m.mu.Lock()
		for _, r := range m.runners {
			r.Close()
		}
		m.mu.Unlock()
	})
	return &remoteFixture{m: m, env: env, root: root}
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if f() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestSSHDiscoveryAndControl(t *testing.T) {
	f := newRemoteFixture(t, "")
	m := f.m
	m.pollOnce(context.Background())
	host, _ := os.Hostname()
	s, ok := m.st.Session("ssh:box:remote-sess-1")
	if !ok {
		t.Fatal("remote session not discovered")
	}
	if s.Provider != "ssh" || s.Env != "box" || s.Host != host || s.Status != core.SWaitingApproval || s.Controllable {
		t.Fatalf("unexpected remote session: %+v", s)
	}
	m.Decorate(&s, time.Now())
	if !s.Live || s.Confidence != core.Confirmed {
		t.Fatalf("remote session should be confirmed live, got live=%v %s", s.Live, s.Confidence)
	}
	if got := m.RemoteReach(s); !strings.HasPrefix(got, "reachable over ssh") {
		t.Fatalf("reach: %q", got)
	}

	// Outside the environment's roots: refused by the host.
	if _, err := m.Start(StartOpts{Env: "box", Cwd: t.TempDir(), Prompt: "x"}); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("start outside roots: %v", err)
	}
	// Resuming the live terminal session is refused (no competing writer).
	if _, err := m.Start(StartOpts{Env: "box", Cwd: filepath.Join(f.root, "proj"), Resume: "remote-sess-1"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("resume live remote session: %v", err)
	}

	// Start on the host, approve the tool request, reject a duplicate.
	sess, err := m.Start(StartOpts{Env: "box", Cwd: filepath.Join(f.root, "proj"), Prompt: "say hi", PermissionMode: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sess.ID, "ssh:box:starting-") {
		t.Fatalf("placeholder id: %s", sess.ID)
	}
	var req core.Request
	waitFor(t, "remote approval request", func() bool {
		reqs, _ := m.st.Requests("", true, 5)
		if len(reqs) == 1 {
			req = reqs[0]
		}
		return len(reqs) == 1
	})
	if !strings.HasPrefix(req.SessionID, "ssh:box:fake-") || req.Origin != "bridge" {
		t.Fatalf("request: %+v", req)
	}
	got, err := m.Decide(req.ID, Decision{Behavior: "allow"})
	if err != nil || got.State != "allowed" {
		t.Fatalf("decide: %v %+v", err, got)
	}
	if _, err := m.Decide(req.ID, Decision{Behavior: "deny"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate decision: %v", err)
	}
	live, _ := m.st.Session(req.SessionID)
	m.Decorate(&live, time.Now())
	if !live.Controllable || !live.Live {
		t.Fatalf("hosted remote session should be controllable and live: %+v", live)
	}
	if err := m.Send(req.SessionID, "and again"); err != nil {
		t.Fatalf("follow-up: %v", err)
	}

	// Losing the connection ends control and cancels nothing silently.
	m.runnerByID("box").Close()
	waitFor(t, "control to end after disconnect", func() bool {
		s, _ := m.st.Session(req.SessionID)
		return s.Kind == "history" && !s.Controllable
	})
}

func TestSSHHookRelay(t *testing.T) {
	f := newRemoteFixture(t, "127.0.0.1:0")
	m := f.m
	st, err := m.TestRemote(context.Background(), "box")
	if err != nil {
		t.Fatal(err)
	}
	addr := st.Hello.HookListen
	if addr == "" {
		t.Fatalf("no hook listener: %+v", st.Hello)
	}
	post := func(token, host string) int {
		body := `{"session_id":"hooked-1","hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"make"},"cwd":"/x"}`
		req, _ := http.NewRequest("POST", "http://"+addr+"/hooks/claude", strings.NewReader(body))
		req.Host = host
		req.Header.Set("X-Agent-Workstream-Token", token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := post("wrong", addr); c != 401 {
		t.Fatalf("bad relay token: %d", c)
	}
	if c := post(m.relayToken("box"), "evil.example"); c != 421 {
		t.Fatalf("bad host: %d", c)
	}
	if c := post(m.relayToken("box"), addr); c != 200 {
		t.Fatalf("relay: %d", c)
	}
	waitFor(t, "relayed hook", func() bool {
		s, ok := m.st.Session("ssh:box:hooked-1")
		return ok && s.Status == core.SWaitingApproval && s.Provider == "ssh"
	})
	reqs, _ := m.st.Requests("ssh:box:hooked-1", true, 5)
	if len(reqs) != 1 || reqs[0].Origin != "hook" {
		t.Fatalf("relayed permission request should be observe-only: %+v", reqs)
	}
	if _, err := m.Decide(reqs[0].ID, Decision{Behavior: "allow"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("hook request decided: %v", err)
	}
	res, err := m.RemoteHooks(context.Background(), "box", "install")
	if err != nil {
		t.Fatal(err)
	}
	var inst struct{ Path string }
	_ = json.Unmarshal(res, &inst)
	b, _ := os.ReadFile(inst.Path)
	if !strings.Contains(string(b), m.relayToken("box")) || !strings.Contains(string(b), "http://127.0.0.1:") {
		t.Fatalf("installed hooks: %s", b)
	}
}

func TestValidateSSH(t *testing.T) {
	bad := []core.SSHTarget{
		{Host: "-oProxyCommand=touch /tmp/x"},
		{Host: "box", User: "a b"},
		{Host: "box", ProxyJump: "-oProxyCommand=x"},
		{Host: "box", Command: "agent-workstream; rm -rf ~"},
		{Host: "box", IdentityFile: "../../etc/shadow"},
		{Host: "box", HostKeyPolicy: "no"},
		{Host: "box", HookPort: 80},
	}
	for _, b := range bad {
		b := b
		if err := ValidateSSH(&b); err == nil {
			t.Errorf("accepted %+v", b)
		}
	}
	good := core.SSHTarget{Host: "dev-box", User: "me", Port: 2222, ProxyJump: "jump@bastion:22", IdentityFile: "~/.ssh/id_agent", HookPort: 7789}
	if err := ValidateSSH(&good); err != nil {
		t.Fatal(err)
	}
	args := SSHArgs(good, NodeCommand(good, "")...)
	joined := strings.Join(args, " ")
	for _, want := range []string{"BatchMode=yes", "StrictHostKeyChecking=yes", "ClearAllForwardings=yes", "ForwardAgent=no", "-- dev-box ~/.local/bin/agent-workstream node --hook-listen 127.0.0.1:7789"} {
		if !strings.Contains(joined, want) {
			t.Errorf("ssh args missing %q: %s", want, joined)
		}
	}
}

// A persistent node keeps sessions through a dropped connection, a
// dashboard restart and reports a host restart.
func TestSSHReconnect(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AT_FAKE_PERSIST", "1")
	f := newRemoteFixture(t, "")
	m := f.m
	t.Cleanup(func() { killFakeDaemon(t) })

	sess, err := m.Start(StartOpts{Env: "box", Cwd: filepath.Join(f.root, "proj"), Prompt: "say hi"})
	if err != nil {
		t.Fatal(err)
	}
	_ = sess
	var req core.Request
	waitFor(t, "approval request", func() bool {
		reqs, _ := m.st.Requests("", true, 5)
		if len(reqs) == 1 {
			req = reqs[0]
		}
		return len(reqs) == 1
	})
	r := m.runnerByID("box")
	if st := r.Status(); !st.Persistent {
		t.Fatalf("node should be persistent: %+v", st)
	}

	// Network drop: the ssh process dies. The session stays claimed and
	// shows that the dashboard is reconnecting.
	r.mu.Lock()
	_ = r.cmd.Process.Kill()
	r.mu.Unlock()
	waitFor(t, "disconnect", func() bool { return !r.connected() })
	s, _ := m.st.Session(req.SessionID)
	m.Decorate(&s, time.Now())
	if s.Kind != "app" || s.Controllable || !strings.Contains(s.ControlReason, "keeps running on the host") {
		t.Fatalf("while disconnected: kind=%s ctl=%v reason=%q", s.Kind, s.Controllable, s.ControlReason)
	}
	// It reconnects by itself; the pending prompt can be answered.
	waitFor(t, "automatic reconnect", func() bool { return r.connected() })
	s, _ = m.st.Session(req.SessionID)
	m.Decorate(&s, time.Now())
	if !s.Controllable {
		t.Fatalf("after reconnect: %+v", s)
	}
	if got, err := m.Decide(req.ID, Decision{Behavior: "allow"}); err != nil || got.State != "allowed" {
		t.Fatalf("decide after reconnect: %v %+v", err, got)
	}
	waitFor(t, "result after reconnect", func() bool {
		s, _ := m.st.Session(req.SessionID)
		return s.Status == core.SCompleted || s.Status == core.SIdle
	})

	// Dashboard restart: a new manager on the same database re-attaches.
	m.persistNodeStates()
	r.Close()
	m2 := New(Config{Host: "laptop", SSHPath: m.cfg.SSHPath, HookToken: "tok"}, m.st, m.log)
	m2.Environments = m.Environments
	t.Cleanup(func() {
		if r := m2.runnerByID("box"); r != nil {
			r.Close()
		}
	})
	m2.cleanupOrphans()
	m2.pollOnce(context.Background())
	waitFor(t, "re-attach after dashboard restart", func() bool {
		s, _ := m2.st.Session(req.SessionID)
		m2.Decorate(&s, time.Now())
		return s.Controllable && s.Kind == "app"
	})
	if err := m2.Send(req.SessionID, "still there?"); err != nil {
		t.Fatalf("send after dashboard restart: %v", err)
	}

	// Host restart: the node dies with its sessions. With auto-resume the
	// session working at the time is resumed on reconnect.
	f.env.SSH.AutoResume = true
	env := f.env
	m2.Environments = func() []core.Environment { return []core.Environment{env} }
	m2.mu.Lock()
	m2.runners["box"].Close()
	delete(m2.runners, "box")
	m2.mu.Unlock()
	s, _ = m2.st.Session(req.SessionID)
	s.Status = core.SRunning
	_ = m2.st.SaveSession(s)
	killFakeDaemon(t)
	m2.pollOnce(context.Background())
	defer func() {
		if t.Failed() {
			s, _ := m2.st.Session(req.SessionID)
			t.Logf("session %+v autoresume=%q status=%+v", s, m2.st.Setting("autoresume."+req.SessionID), m2.runnerByID("box").Status())
		}
	}()
	waitFor(t, "interrupted and resumed after host restart", func() bool {
		s, _ := m2.st.Session(req.SessionID)
		m2.Decorate(&s, time.Now())
		return s.Controllable && s.Kind == "app" && strings.Contains(m2.st.Setting("autoresume."+req.SessionID), "T")
	})
	tr, _ := m2.st.Transcript(req.SessionID, 0, 50)
	found := false
	for _, e := range tr {
		found = found || strings.Contains(e.Text, "the host restarted")
	}
	if !found {
		t.Fatalf("transcript should note the interruption: %+v", tr)
	}
}

func killFakeDaemon(t *testing.T) {
	matches, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "agent-workstream", "run", "*.sock.pid"))
	for _, p := range matches {
		b, _ := os.ReadFile(p)
		if pid, err := strconv.Atoi(string(b)); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		_ = os.Remove(p)
	}
	time.Sleep(100 * time.Millisecond)
}
