// Package claude discovers Claude Code sessions, tracks their status from
// documented interfaces (claude agents --json, hooks, Agent SDK) and
// exposes the control paths that are actually supported.
package claude

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/peer"
	"github.com/egmacke/agent-workstream/internal/store"
)

// Config for the manager.
type Config struct {
	ClaudePath   string
	BridgeDir    string
	NodePath     string
	Host         string
	RequestTTL   time.Duration
	PollActive   time.Duration // poll interval while a browser is watching
	PollIdle     time.Duration // poll interval otherwise
	HistoryEvery time.Duration
	Demo         bool
	SSHPath      string // ssh client for remote environments
	// Version is this build's version; SSH hosts with another are updated.
	Version string
	// DistDir holds agent-workstream builds for other platforms, copied to
	// SSH hosts that need them (agent-workstream-<os>-<arch>).
	DistDir string
	// HookToken seeds per-environment tokens for hooks relayed by remote nodes.
	HookToken string
	// PeerIdentity is this instance's TLS identity for peers (nil disables peers).
	PeerIdentity *peer.Identity
	// AssistantDir is the working directory of the dashboard's assistant.
	AssistantDir string
}

// Manager owns session discovery, liveness and control.
type Manager struct {
	cfg      Config
	st       *store.Store
	log      *slog.Logger
	resumeMu sync.Mutex // guards the resume_pending setting
	Notify   func()
	// Watching reports whether a browser tab is visible (adapts poll rate).
	Watching func() bool
	// Environments returns enabled execution environments.
	Environments func() []core.Environment
	// Peers returns the configured peer instances.
	Peers func() []core.Peer

	bridge  *Bridge
	demo    *demoDriver
	runners map[string]*sshRunner  // ssh environment id -> connection
	peers   map[string]*peerClient // peer id -> mirror
	runCtx  context.Context

	mu          sync.Mutex
	caps        Capabilities
	lastPollOK  map[string]time.Time // env -> last successful agents poll
	seenAgents  map[string]time.Time // session id -> last seen in agents poll
	seenHook    map[string]time.Time // session id -> last hook event
	ended       map[string]bool      // SessionEnd observed
	controlled  map[string]string    // session id -> bridge key ("demo:" prefix for demo)
	keyToSess   map[string]string    // bridge key -> session id
	keyEnv      map[string]string    // bridge key -> ssh environment id ("" = local bridge)
	alias       map[string]string    // placeholder id -> real session id
	acks        map[string]chan BridgeEvent
	decideMu    sync.Mutex
	spawns      int
	spawnCPU    time.Duration
	spawnWall   time.Duration
	lastHistory time.Time
	historyReq  map[string]string // environment ("" = local) -> pending list request
}

func New(cfg Config, st *store.Store, log *slog.Logger) *Manager {
	if cfg.RequestTTL == 0 {
		cfg.RequestTTL = 30 * time.Minute
	}
	if cfg.PollActive == 0 {
		cfg.PollActive = 15 * time.Second
	}
	if cfg.PollIdle == 0 {
		cfg.PollIdle = 60 * time.Second
	}
	if cfg.HistoryEvery == 0 {
		cfg.HistoryEvery = 15 * time.Minute
	}
	if cfg.Host == "" {
		cfg.Host, _ = os.Hostname()
	}
	m := &Manager{
		cfg: cfg, st: st, log: log,
		Notify:     func() {},
		Watching:   func() bool { return true },
		lastPollOK: map[string]time.Time{}, seenAgents: map[string]time.Time{}, seenHook: map[string]time.Time{},
		ended: map[string]bool{}, controlled: map[string]string{}, keyToSess: map[string]string{}, keyEnv: map[string]string{}, alias: map[string]string{},
		acks: map[string]chan BridgeEvent{}, runners: map[string]*sshRunner{}, historyReq: map[string]string{},
		peers: map[string]*peerClient{}, runCtx: context.Background(),
		Peers: func() []core.Peer { return nil },
	}
	m.bridge = &Bridge{Dir: cfg.BridgeDir, NodePath: cfg.NodePath, OnEvent: func(ev BridgeEvent) { m.onBridgeEvent("", ev) }, Log: log}
	if cfg.Demo {
		m.demo = newDemoDriver(m)
	}
	return m
}

func (m *Manager) Host() string { return m.cfg.Host }

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (m *Manager) sessionKey(native string) string { return "local:" + m.cfg.Host + ":" + native }

// idFor is the session record id for a Claude session in an environment.
func (m *Manager) idFor(env core.Environment, native string) string {
	if env.Kind == "ssh" {
		return "ssh:" + env.ID + ":" + native
	}
	return m.sessionKey(native)
}

// envByID returns an enabled environment.
func (m *Manager) envByID(id string) (core.Environment, bool) {
	for _, e := range m.Environments() {
		if e.ID == id && e.Enabled {
			return e, true
		}
	}
	return core.Environment{}, false
}

// ---------------------------------------------------------------------------
// Capability detection

// Capability describes what one session type exposes.
type Capability struct {
	Type      string `json:"type"`
	Discovery string `json:"discovery"` // yes | partial | no | unconfigured
	Status    string `json:"status"`
	Read      string `json:"read"`
	Control   string `json:"control"`
	Handoff   string `json:"handoff"`
	Via       string `json:"via"`
	Notes     string `json:"notes"`
}

type Capabilities struct {
	CheckedAt     time.Time      `json:"checked_at"`
	ClaudePath    string         `json:"claude_path"`
	ClaudeVersion string         `json:"claude_version"`
	AgentsJSON    bool           `json:"agents_json"`
	AgentsError   string         `json:"agents_error,omitempty"`
	Bridge        bool           `json:"bridge"`
	BridgeReason  string         `json:"bridge_reason,omitempty"`
	HooksSeen     bool           `json:"hooks_seen"`
	Matrix        []Capability   `json:"matrix"`
	AccountWide   string         `json:"account_wide"`
	SSHPath       string         `json:"ssh_path"`
	Remotes       []RemoteStatus `json:"remotes"`
	// LocalLoad is this machine's capacity, beside each remote's Load.
	LocalLoad *HostLoad `json:"local_load,omitempty"`
}

// Detect feature-detects the installed Claude Code CLI and bridge.
func (m *Manager) Detect(ctx context.Context) Capabilities {
	c := Capabilities{CheckedAt: time.Now(), ClaudePath: m.cfg.ClaudePath}
	if m.cfg.ClaudePath == "" {
		c.AgentsError = "claude CLI not found on PATH (set AGENT_WORKSTREAM_CLAUDE)"
	} else {
		if out, err := m.run(ctx, 5*time.Second, nil, "--version"); err == nil {
			c.ClaudeVersion = strings.TrimSpace(string(out))
		}
		out, err := m.run(ctx, 5*time.Second, nil, "agents", "--help")
		switch {
		case err != nil:
			c.AgentsError = "claude agents unavailable: " + err.Error()
		case !strings.Contains(string(out), "--json"):
			c.AgentsError = "this Claude Code version has no `claude agents --json`"
		default:
			c.AgentsJSON = true
		}
	}
	c.Bridge, c.BridgeReason = m.bridge.Available()
	m.mu.Lock()
	c.HooksSeen = len(m.seenHook) > 0 || m.caps.HooksSeen
	m.mu.Unlock()
	c.Matrix = m.matrix(c)
	c.AccountWide = "Not available: Claude Code exposes no documented account-wide session list. Coverage is limited to configured hosts/profiles, hook-enrolled sessions and app-started sessions."
	m.mu.Lock()
	m.caps = c
	m.mu.Unlock()
	return c
}

func yn(b bool, yes, no string) string {
	if b {
		return yes
	}
	return no
}

func (m *Manager) matrix(c Capabilities) []Capability {
	hooks := yn(c.HooksSeen, "yes", "opt-in")
	return []Capability{
		{Type: "Local interactive (terminal)", Discovery: yn(c.AgentsJSON, "yes", "no"), Status: yn(c.AgentsJSON, "busy/waiting/idle", "no") + " · hooks: " + hooks,
			Read: "hooks: last message (opt-in); SDK history", Control: "no — owned by its terminal; no supported second writer",
			Handoff: "Remote Control URL when the session has Remote Control on (from its session record or the hook header)", Via: "claude agents --json, hooks",
			Notes: "Approvals must be answered in the terminal or the Remote Control page."},
		{Type: "Local background (claude --bg)", Discovery: yn(c.AgentsJSON, "yes", "no"), Status: yn(c.AgentsJSON, "state + status/waitingFor", "no"),
			Read: "claude logs <id> (terminal output)", Control: "stop only via CLI; prompts need attach",
			Handoff: "`claude attach <id>` (terminal) or Remote Control", Via: "claude agents --json"},
		{Type: "Dashboard-started / resumed (Agent SDK)", Discovery: yn(c.Bridge, "yes", "no"), Status: yn(c.Bridge, "yes (SDK stream)", "no"),
			Read: yn(c.Bridge, "yes (streamed, bounded)", "no"), Control: yn(c.Bridge, "follow-up, answer question, allow/deny, interrupt, resume", "no: "+c.BridgeReason),
			Handoff: "n/a", Via: "@anthropic-ai/claude-agent-sdk canUseTool + streaming input"},
		{Type: "Subagents", Discovery: "via hooks (SubagentStart/Stop) and SDK stream", Status: "start/stop only", Read: "last message (SubagentStop)",
			Control: "no (controlled through parent)", Handoff: "parent session", Via: "hooks"},
		{Type: "App-started (Desktop/IDE)", Discovery: yn(c.AgentsJSON, "if the local CLI process is listed", "no") + " · hooks if enrolled", Status: "as local interactive",
			Read: "hooks only", Control: "no", Handoff: "the app itself", Via: "claude agents --json, hooks"},
		{Type: "Cloud / web sessions (claude.ai/code)", Discovery: "no — no documented list API", Status: "no", Read: "no",
			Control: "no", Handoff: "open claude.ai/code or a pasted session URL", Via: "browser handoff only", Notes: "Not claimed. Cloud sessions are not discovered; open claude.ai/code to view them."},
		{Type: "Remote hosts over SSH (agent-workstream node)", Discovery: "yes: claude agents --json on the host, plus relayed hooks (opt-in)", Status: "as local",
			Read:    "hooks (relayed), SDK history, SDK stream for dashboard-started sessions",
			Control: "dashboard-started or resumed sessions: follow-up, answer, allow/deny, interrupt, resume. Terminal sessions: no (same rule as local)",
			Handoff: "ssh -t <host> claude attach <id>, or Remote Control", Via: "system ssh client (encrypted, host key checked) running `agent-workstream node`",
			Notes: "Opt-in per environment. Use a key restricted with a forced command for least privilege."},
		{Type: "Other agent-workstream instances (peers)", Discovery: "everything the peer discovers (its local and SSH hosts)", Status: "the peer's, marked stale if it is unreachable",
			Read: "the peer's, including transcripts it holds", Control: "what the peer can control, if it granted this dashboard control",
			Handoff: "the peer's handoff", Via: "mutual TLS 1.3 with both certificates pinned (agent-workstream --peer-listen)",
			Notes: "Opt-in on both sides: the peer allows this dashboard's fingerprint; this dashboard pins the peer's."},
		{Type: "Other machines (hooks only)", Discovery: "only hosts that are explicitly enrolled (send hooks to this dashboard)", Status: "via hooks", Read: "hooks",
			Control: "no", Handoff: "Remote Control URL", Via: "enrolled hooks over an SSH tunnel", Notes: "Prefer an SSH environment, which also relays hooks."},
		{Type: "Claude Managed Agents", Discovery: "unconfigured", Status: "unconfigured", Read: "unconfigured", Control: "unconfigured", Handoff: "n/a",
			Via: "Managed Agents API (separate capability)", Notes: "Not enabled: no Managed Agents API key configured."},
	}
}

func (m *Manager) Capabilities() Capabilities {
	m.mu.Lock()
	c := m.caps
	runners := make([]*sshRunner, 0, len(m.runners))
	for _, r := range m.runners {
		runners = append(runners, r)
	}
	m.mu.Unlock()
	c.SSHPath = m.cfg.SSHPath
	c.LocalLoad = ReadHostLoad(m.hostedCount())
	c.Remotes = []RemoteStatus{}
	for _, r := range runners {
		c.Remotes = append(c.Remotes, r.Status())
	}
	c.Remotes = append(c.Remotes, m.peerStatuses()...)
	sort.Slice(c.Remotes, func(i, j int) bool { return c.Remotes[i].Env < c.Remotes[j].Env })
	return c
}

// run executes the claude CLI with a bounded time and records overhead.
func (m *Manager) run(ctx context.Context, timeout time.Duration, env []string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, m.cfg.ClaudePath, args...)
	cmd.Env = append(os.Environ(), env...)
	start := time.Now()
	out, err := cmd.Output()
	m.mu.Lock()
	m.spawns++
	m.spawnWall += time.Since(start)
	if cmd.ProcessState != nil {
		m.spawnCPU += cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	}
	m.mu.Unlock()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("timed out after %s", timeout)
	}
	return out, err
}

// Overhead is reported separately from the server's own budget.
type Overhead struct {
	Spawns         int     `json:"spawns"`
	SpawnCPUms     int64   `json:"spawn_cpu_ms"`
	SpawnWallms    int64   `json:"spawn_wall_ms"`
	BridgeLaunches int     `json:"bridge_launches"`
	BridgeCPUms    int64   `json:"bridge_cpu_ms"`
	BridgeRSSMiB   float64 `json:"bridge_rss_mib"`
	BridgeRunning  bool    `json:"bridge_running"`
	SDKVersion     string  `json:"sdk_version"`
}

func (m *Manager) Overhead() Overhead {
	m.mu.Lock()
	o := Overhead{Spawns: m.spawns, SpawnCPUms: m.spawnCPU.Milliseconds(), SpawnWallms: m.spawnWall.Milliseconds()}
	m.mu.Unlock()
	l, cpu, rss, v := m.bridge.Stats()
	o.BridgeLaunches, o.BridgeCPUms, o.BridgeRSSMiB, o.SDKVersion = l, cpu.Milliseconds(), float64(rss)/1024, v
	o.BridgeRunning = m.bridge.Running()
	return o
}

// ---------------------------------------------------------------------------
// Discovery loop

// Run polls discovery sources until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	m.mu.Lock()
	m.runCtx = ctx
	m.mu.Unlock()
	m.cleanupOrphans()
	m.Detect(ctx)
	if m.demo != nil {
		m.demo.seed()
	}
	next := time.Now()
	for {
		every := m.cfg.PollIdle
		if m.Watching() {
			every = m.cfg.PollActive
		}
		if time.Now().After(next) {
			m.reconcilePeers()
			m.pollOnce(ctx)
			m.expireRequests()
			m.bridge.ReapIfIdle(m.hostedCount(), 2*time.Minute)
			if time.Since(m.lastHistory) > m.cfg.HistoryEvery {
				m.lastHistory = time.Now()
				m.requestHistory()
			}
			next = time.Now().Add(every)
		}
		m.persistNodeStates()
		select {
		case <-ctx.Done():
			m.bridge.Stop()
			m.persistNodeStates()
			m.mu.Lock()
			for id, r := range m.runners {
				r.Close()
				delete(m.runners, id)
			}
			m.mu.Unlock()
			return
		case <-time.After(time.Second):
		}
	}
}

// cleanupOrphans ends dashboard control left over from a previous process:
// the SDK child died with it, so its prompts can no longer be answered.
func (m *Manager) cleanupOrphans() {
	sessions, _ := m.st.Sessions()
	now := time.Now()
	for _, s := range sessions {
		if s.Provider != "bridge" || !s.Controllable && s.Kind != "app" {
			continue
		}
		if strings.HasPrefix(s.ID, "ssh:") {
			// A persistent node may still run it: re-attached (or ended)
			// when the host is reached.
			continue
		}
		if strings.Contains(s.ID, ":starting-") {
			m.st.DeleteSession(s.ID)
			continue
		}
		if wasWorking(s) {
			m.notePendingResume(s, "a dashboard restart")
		}
		s.Kind, s.Controllable = "history", false
		s.ControlReason = "Dashboard restarted; the controlled process ended. Resume to continue."
		s.RawStatus = "control ended: dashboard restart (last: " + s.Status + ")"
		s.ObservedAt = now
		_ = m.st.SaveSession(s)
		m.resolveBridgeRequestsWith(s.ID, "Dashboard restarted before a decision; the request can no longer be answered")
	}
}

// Refresh forces a discovery poll (browser refresh control).
func (m *Manager) Refresh(ctx context.Context) {
	m.reconcilePeers()
	m.mu.Lock()
	for _, pc := range m.peers {
		pc.poke()
	}
	m.mu.Unlock()
	m.Detect(ctx)
	m.pollOnce(ctx)
	m.requestHistory()
}

type agentEntry struct {
	PID        int      `json:"pid"`
	Cwd        string   `json:"cwd"`
	Kind       string   `json:"kind"`
	StartedAt  int64    `json:"startedAt"`
	SessionID  string   `json:"sessionId"`
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Status     string   `json:"status"`
	State      string   `json:"state"`
	WaitingFor string   `json:"waitingFor"`
	Git        *GitInfo `json:"git,omitempty"` // set by agent-workstream node on remote hosts
	// BridgeSessionID is the Remote Control session id, from the process's
	// session record (see rcfile.go). BridgeChecked is true when that record
	// was read, so an empty id means Remote Control is off.
	BridgeSessionID string `json:"bridgeSessionId,omitempty"`
	BridgeChecked   bool   `json:"bridgeChecked,omitempty"`
}

func mapAgentStatus(e agentEntry) string {
	switch e.State {
	case "done":
		return core.SCompleted
	case "failed":
		return core.SFailed
	case "stopped":
		return core.SStopped
	}
	switch e.Status {
	case "busy":
		return core.SRunning
	case "idle":
		return core.SIdle
	case "waiting":
		if strings.Contains(e.WaitingFor, "permission") || strings.Contains(e.WaitingFor, "sandbox") {
			return core.SWaitingApproval
		}
		return core.SWaitingInput
	}
	if e.State == "blocked" {
		return core.SWaitingInput
	}
	if e.State == "working" {
		return core.SRunning
	}
	return core.SUnknown
}

func (m *Manager) pollOnce(ctx context.Context) {
	m.mu.Lock()
	ok := m.caps.AgentsJSON
	m.mu.Unlock()
	envs := m.Environments()
	if len(envs) == 0 {
		envs = []core.Environment{{ID: "local", Host: "local", Enabled: true, Kind: "local"}}
	}
	m.reconcileRunners(envs)
	var wg sync.WaitGroup
	seenProfiles := map[string]bool{}
	for _, env := range envs {
		if !env.Enabled {
			continue
		}
		if env.Kind == "ssh" {
			if r := m.runner(env); r != nil {
				wg.Add(1)
				go func(env core.Environment, r *sshRunner) {
					defer wg.Done()
					m.pollRemote(ctx, env, r)
				}(env, r)
			}
			continue
		}
		if !ok || (env.Kind != "" && env.Kind != "local") || seenProfiles[env.Profile] {
			continue
		}
		seenProfiles[env.Profile] = true
		var extra []string
		if env.Profile != "" {
			extra = append(extra, "CLAUDE_CONFIG_DIR="+expandHome(env.Profile))
		}
		out, err := m.run(ctx, 8*time.Second, extra, "agents", "--json", "--all")
		if err != nil {
			m.mu.Lock()
			m.caps.AgentsError = "last poll failed: " + err.Error()
			m.mu.Unlock()
			continue
		}
		var entries []agentEntry
		if err := json.Unmarshal(out, &entries); err != nil {
			continue
		}
		fillBridgeIDs(entries, env.Profile)
		now := time.Now()
		m.mu.Lock()
		m.lastPollOK[env.ID] = now
		m.caps.AgentsError = ""
		m.mu.Unlock()
		for _, e := range entries {
			m.observeAgent(env, e, now)
		}
	}
	wg.Wait()
	m.Notify()
}

// pollRemote lists Claude sessions on an SSH host through its node.
func (m *Manager) pollRemote(ctx context.Context, env core.Environment, r *sshRunner) {
	res, err := r.Call(ctx, map[string]any{"op": "agents", "profile": env.Profile}, 20*time.Second)
	if err != nil {
		r.mu.Lock()
		if r.hello != nil {
			r.err = "last poll failed: " + err.Error()
		}
		r.mu.Unlock()
		return
	}
	var out struct {
		Entries []agentEntry `json:"entries"`
		Load    *HostLoad    `json:"load"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return
	}
	now := time.Now()
	r.mu.Lock()
	r.lastOK, r.err = now, ""
	if out.Load != nil {
		r.load = out.Load
	}
	needHistory := r.historyAt.IsZero()
	r.mu.Unlock()
	m.mu.Lock()
	m.lastPollOK[env.ID] = now
	m.mu.Unlock()
	for _, e := range out.Entries {
		m.observeAgent(env, e, now)
	}
	if needHistory {
		m.requestHistoryOn(env.ID, r)
	}
}

// runner returns the SSH connection for an environment, replacing it when
// the target changed.
func (m *Manager) runner(env core.Environment) *sshRunner {
	if env.SSH == nil {
		return nil
	}
	sig := sshSig(*env.SSH)
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.runners[env.ID]; r != nil {
		if r.sig == sig {
			return r
		}
		go r.Close()
	}
	id := env.ID
	ns := m.loadNodeState(id)
	r := &sshRunner{envID: id, target: *env.SSH, sig: sig, sshPath: m.cfg.SSHPath, token: m.relayToken(id), log: m.log,
		instance: ns.Instance, lastSeq: ns.Seq,
		onEvent: func(ev BridgeEvent) { m.onBridgeEvent(id, ev) },
		onHook:  func(ev HookEvent, rc string, g *GitInfo) { m.relayHook(id, ev, rc, g) }}
	r.onUp = func(prev string, h NodeHello) { m.remoteUp(id, r, prev, h) }
	r.onDown = func() { m.Notify() }
	r.onFail = func(err error) { m.remoteConnectFailed(id, r, err) }
	r.onHello = func(prev string, h NodeHello) { m.remoteHello(id, prev, h) }
	m.runners[id] = r
	return r
}

func (m *Manager) runnerByID(id string) *sshRunner {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runners[id]
}

// reconcileRunners disconnects environments that were removed or disabled.
func (m *Manager) reconcileRunners(envs []core.Environment) {
	want := map[string]bool{}
	for _, e := range envs {
		if e.Enabled && e.Kind == "ssh" {
			want[e.ID] = true
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, r := range m.runners {
		if !want[id] {
			go r.Close()
			delete(m.runners, id)
		}
	}
}

// relayToken authenticates hooks relayed by one environment's node. It is
// derived from the dashboard's hook token, so it is stable and distinct
// per environment.
func (m *Manager) relayToken(envID string) string {
	mac := hmac.New(sha256.New, []byte(m.cfg.HookToken))
	mac.Write([]byte("relay:" + envID))
	return hex.EncodeToString(mac.Sum(nil))[:48]
}

func (m *Manager) hostFor(env core.Environment) string {
	if env.Kind != "ssh" {
		return m.cfg.Host
	}
	if r := m.runnerByID(env.ID); r != nil {
		return r.Host()
	}
	if env.SSH != nil {
		return env.SSH.Host
	}
	return env.ID
}

// TestRemote connects (ignoring back-off) and returns the host's status.
func (m *Manager) TestRemote(ctx context.Context, envID string) (RemoteStatus, error) {
	env, ok := m.envByID(envID)
	if !ok || env.Kind != "ssh" {
		return RemoteStatus{}, fmt.Errorf("%w: no enabled ssh environment %q", ErrNotAllowed, envID)
	}
	r := m.runner(env)
	if err := r.ensure(ctx, true); err != nil {
		return r.Status(), err
	}
	go m.pollRemote(context.Background(), env, r)
	return r.Status(), nil
}

// RemoteHooks installs, removes or reports Claude hooks on an SSH host; the
// node relays them over its connection.
func (m *Manager) RemoteHooks(ctx context.Context, envID, op string) (json.RawMessage, error) {
	env, ok := m.envByID(envID)
	if !ok || env.Kind != "ssh" {
		return nil, fmt.Errorf("%w: no enabled ssh environment %q", ErrNotAllowed, envID)
	}
	switch op {
	case "install", "uninstall", "status":
	default:
		return nil, fmt.Errorf("%w: unknown hooks operation", ErrNotAllowed)
	}
	r := m.runner(env)
	if err := r.ensure(ctx, true); err != nil {
		return nil, err
	}
	res, err := r.call(ctx, map[string]any{"op": "hooks_" + op, "profile": env.Profile}, 20*time.Second)
	if err == nil && op != "status" {
		m.st.Audit("hooks."+op, "ssh:"+envID)
	}
	return res, err
}

// RemoteReach describes reachability for sessions on remote environments.
func (m *Manager) RemoteReach(s core.Session) string {
	if IsPeerID(s.ID) {
		return m.peerReach(s)
	}
	if !strings.HasPrefix(s.ID, "ssh:") {
		return ""
	}
	r := m.runnerByID(s.Env)
	if r == nil {
		return "unreachable: environment removed or disabled"
	}
	st := r.Status()
	if st.Connected {
		return "reachable over ssh (" + st.Target + ")"
	}
	return "unreachable: " + firstNonEmpty(st.Error, "not connected")
}

func (m *Manager) observeAgent(env core.Environment, e agentEntry, now time.Time) {
	native := e.SessionID
	if native == "" {
		native = e.ID
	}
	if native == "" {
		native = fmt.Sprintf("pid-%d", e.PID)
	}
	id := m.idFor(env, native)
	s, exists := m.st.Session(id)
	if !exists {
		// A background session may later report its sessionId; reuse the id-keyed record.
		if e.ID != "" && e.SessionID != "" {
			if old, ok := m.st.Session(m.idFor(env, e.ID)); ok {
				m.st.DeleteSession(old.ID)
				s, exists = old, true
				s.ID = id
			}
		}
	}
	prev := s
	provider := "local"
	if env.Kind == "ssh" {
		provider = "ssh"
	}
	s.ID, s.Provider, s.Host, s.Env, s.Profile = id, provider, m.hostFor(env), env.ID, env.Profile
	if s.Kind != "app" {
		s.Kind = e.Kind
	}
	s.SessionID = e.SessionID
	if e.Name != "" && !s.NamePinned {
		s.Name = e.Name
	}
	s.Cwd, s.PID = e.Cwd, e.PID
	if e.StartedAt > 0 {
		s.StartedAt = time.UnixMilli(e.StartedAt)
	}
	alive := e.PID > 0 && e.State != "done" && e.State != "failed" && e.State != "stopped"
	m.mu.Lock()
	if alive {
		m.seenAgents[id] = now
		delete(m.ended, id)
	}
	_, isControlled := m.controlled[id]
	m.mu.Unlock()
	// The SDK stream is more precise for dashboard-controlled sessions.
	if !isControlled {
		raw := e.Status
		if e.State != "" {
			raw = strings.TrimSpace(e.State + " " + e.Status)
		}
		st := mapAgentStatus(e)
		if st != s.Status || raw != s.RawStatus || e.WaitingFor != s.WaitingFor {
			s.Status, s.RawStatus, s.WaitingFor = st, raw, e.WaitingFor
			s.StatusSource, s.ObservedAt = "claude agents --json", now
			s.LastActivity = now
		}
	}
	g := e.Git
	if env.Kind != "ssh" {
		lg := LookupGit(e.Cwd)
		g = &lg
	}
	if g != nil {
		s.Repo, s.Branch, s.Worktree = g.Repo, g.Branch, g.Worktree
	}
	if alive && e.BridgeChecked {
		if e.BridgeSessionID != "" && rcIDRe.MatchString(e.BridgeSessionID) {
			s.HandoffURL = RCBase + e.BridgeSessionID
		} else if strings.HasPrefix(s.HandoffURL, RCBase) {
			s.HandoffURL = "" // Remote Control was turned off.
		}
	}
	m.applyControlInfo(&s, env)
	if !exists || sessionChanged(prev, s) {
		_ = m.st.SaveSession(s)
	}
}

func sessionChanged(a, b core.Session) bool {
	return a.Status != b.Status || a.RawStatus != b.RawStatus || a.WaitingFor != b.WaitingFor || a.Cwd != b.Cwd || a.Branch != b.Branch ||
		a.Name != b.Name || a.Controllable != b.Controllable || a.HandoffCmd != b.HandoffCmd || a.HandoffURL != b.HandoffURL ||
		a.LastOutput != b.LastOutput || a.Kind != b.Kind || a.PID != b.PID || a.SessionID != b.SessionID
}

// applyControlInfo sets whether the dashboard can control the session and why not.
func (m *Manager) applyControlInfo(s *core.Session, env core.Environment) {
	m.mu.Lock()
	_, controlled := m.controlled[s.ID]
	m.mu.Unlock()
	switch {
	case controlled:
		s.Controllable, s.ControlReason = true, ""
	case s.Kind == "background":
		s.Controllable = false
		s.ControlReason = "Owned by a Claude background process; the dashboard does not open a second writer."
		s.HandoffCmd = SSHPrefix(env) + "claude attach " + firstNonEmpty(s.Name, s.SessionID)
	case s.Kind == "interactive":
		s.Controllable = false
		s.ControlReason = "Owned by an interactive terminal; answer there or via Remote Control."
		if env.Kind == "ssh" {
			s.ControlReason = "Owned by an interactive terminal on " + s.Host + "; answer there or via Remote Control."
		}
		s.HandoffCmd = ""
	case s.Kind == "history":
		s.Controllable = false
		s.ControlReason = "Not running. Resume it from the dashboard (inside an approved root) to control it."
	default:
		s.Controllable = false
		if s.ControlReason == "" {
			s.ControlReason = "No supported control path."
		}
	}
}

// SSHPrefix is the terminal command prefix that reaches an SSH environment.
func SSHPrefix(env core.Environment) string {
	if env.Kind != "ssh" || env.SSH == nil {
		return ""
	}
	p := "ssh -t "
	if env.SSH.Port > 0 {
		p += fmt.Sprintf("-p %d ", env.SSH.Port)
	}
	if env.SSH.ProxyJump != "" {
		p += "-J " + env.SSH.ProxyJump + " "
	}
	if env.SSH.User != "" {
		p += env.SSH.User + "@"
	}
	return p + env.SSH.Host + " "
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// History (SDK session enumeration)

func (m *Manager) requestHistory() {
	if ok, _ := m.bridge.Available(); ok {
		m.requestHistoryOn("", nil)
	}
	m.mu.Lock()
	var rs []*sshRunner
	for _, r := range m.runners {
		rs = append(rs, r)
	}
	m.mu.Unlock()
	for _, r := range rs {
		if r.connected() {
			m.requestHistoryOn(r.envID, r)
		}
	}
}

// requestHistoryOn asks one bridge (local, or a remote node's) for SDK history.
func (m *Manager) requestHistoryOn(envID string, r *sshRunner) {
	m.mu.Lock()
	req := newID()
	m.historyReq[envID] = req
	m.mu.Unlock()
	if r != nil {
		r.mu.Lock()
		r.historyAt = time.Now()
		r.mu.Unlock()
	}
	go func() {
		cmd := map[string]any{"op": "list", "reqId": req, "limit": 60}
		var err error
		if r == nil {
			err = m.bridge.Send(cmd)
		} else {
			err = r.Send(cmd, "", nil)
		}
		if err != nil {
			m.log.Warn("history list", "env", envID, "err", err)
		}
	}()
}

// envForEvent returns the environment a bridge belongs to ("" = local).
func (m *Manager) envForEvent(envID string) core.Environment {
	if envID == "" {
		return core.Environment{Kind: "local"}
	}
	if e, ok := m.envByID(envID); ok {
		return e
	}
	return core.Environment{ID: envID, Kind: "ssh"}
}

func (m *Manager) ingestHistory(env core.Environment, entries []HistoryEntry) {
	provider := "local"
	if env.Kind == "ssh" {
		provider = "ssh"
	}
	host := m.hostFor(env)
	for _, h := range entries {
		id := m.idFor(env, h.SessionID)
		s, exists := m.st.Session(id)
		if exists && s.Kind != "history" {
			continue // live record wins; history never upgrades liveness
		}
		prev := s
		s.ID, s.Provider, s.Host, s.Kind, s.SessionID = id, provider, host, "history", h.SessionID
		if env.Kind == "ssh" {
			s.Env = env.ID
		}
		if !s.NamePinned || s.Name == "" {
			s.Name = Truncate(firstNonEmpty(h.CustomTitle, h.Summary), 120)
		}
		s.Cwd, s.Branch = h.Cwd, h.GitBranch
		s.LastActivity = time.UnixMilli(h.LastModified)
		if !exists {
			// History proves the session existed, not its current state.
			s.Status, s.RawStatus, s.StatusSource = core.SUnknown, "", "SDK listSessions (history)"
			s.ObservedAt = time.Now()
		}
		g := h.Git
		if env.Kind != "ssh" {
			lg := LookupGit(h.Cwd)
			g = &lg
		}
		if g != nil {
			s.Repo, s.Worktree = g.Repo, g.Worktree
			if s.Branch == "" || s.Branch == "HEAD" {
				s.Branch = g.Branch
			}
		}
		m.applyControlInfo(&s, env)
		if !exists || sessionChanged(prev, s) || prev.LastActivity != s.LastActivity {
			_ = m.st.SaveSession(s)
		}
	}
	m.Notify()
}

// Truncate shortens s to n runes.
func Truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// ---------------------------------------------------------------------------
// Liveness and confidence

// LiveWindow is how long positive evidence counts as live.
func (m *Manager) liveWindow() time.Duration {
	return 3*m.cfg.PollIdle + 10*time.Second
}

// Decorate fills Live and Confidence from in-memory evidence. A session is
// only confirmed live with positive evidence inside the live window.
func (m *Manager) Decorate(s *core.Session, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if pid, _, ok := splitPeerID(s.ID); ok {
		if pc := m.peers[pid]; pc != nil {
			pc.decorate(s)
		} else {
			s.Live, s.Confidence, s.Controllable = false, core.Stale, false
			s.ControlReason = "Peer removed or disabled."
		}
		return
	}
	if key, ok := m.controlled[s.ID]; ok {
		if m.bridgeAliveLocked(s.ID) {
			s.Live, s.Confidence, s.Controllable = true, core.Confirmed, true
			return
		}
		if why := m.remoteControlReasonLocked(key); why != "" {
			s.Live, s.Confidence, s.Controllable, s.ControlReason = false, core.Stale, false, why
			return
		}
	}
	if strings.HasPrefix(s.ID, "ssh:") && s.Provider == "bridge" && s.Kind == "app" {
		s.Live, s.Confidence, s.Controllable = false, core.Stale, false
		s.ControlReason = "Waiting to reach the host to re-attach to this session."
		return
	}
	if s.Controllable && s.Provider != "demo" {
		s.Controllable = false
		s.ControlReason = "Dashboard control ended (bridge or session exited)."
	}
	agentSeen := m.seenAgents[s.ID]
	pollOK := m.lastPollOK[s.Env]
	hook := m.seenHook[s.ID]
	switch {
	case s.Provider == "demo":
		s.Live = s.Kind != "history" && s.Status != core.SCompleted && s.Status != core.SStopped && s.Status != core.SFailed
		s.Confidence = core.Confirmed
		if !s.Live {
			s.Confidence = core.Stale
		}
	case m.ended[s.ID]:
		s.Live, s.Confidence = false, core.Confirmed
	case !agentSeen.IsZero() && now.Sub(agentSeen) < m.liveWindow() && !pollOK.IsZero() && !agentSeen.Before(pollOK.Add(-time.Second)):
		s.Live, s.Confidence = true, core.Confirmed
		if !hook.IsZero() && s.StatusSource == "hook" && now.Sub(hook) > 10*time.Minute {
			s.Confidence = core.Inferred
		}
	case !hook.IsZero() && now.Sub(hook) < 2*time.Minute:
		s.Live, s.Confidence = true, core.Inferred
	default:
		s.Live, s.Confidence = false, core.Stale
	}
}

func (m *Manager) bridgeAliveLocked(id string) bool {
	key := m.controlled[id]
	if strings.HasPrefix(key, "demo:") {
		return true
	}
	if env := m.keyEnv[key]; env != "" {
		r := m.runners[env]
		return r != nil && r.Running()
	}
	return m.bridge.Running()
}

// hostedCount counts sessions hosted by the local bridge.
func (m *Manager) hostedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, k := range m.controlled {
		if !strings.HasPrefix(k, "demo:") && m.keyEnv[k] == "" {
			n++
		}
	}
	return n
}

// sendBridge routes a command to the bridge that hosts the key's session.
func (m *Manager) sendBridge(key string, cmd map[string]any) error {
	m.mu.Lock()
	env := m.keyEnv[key]
	r := m.runners[env]
	m.mu.Unlock()
	if env == "" {
		return m.bridge.Send(cmd)
	}
	if r == nil {
		return fmt.Errorf("%w: remote environment %s is not connected", ErrUnsupported, env)
	}
	return r.Send(cmd, "", nil)
}

// ---------------------------------------------------------------------------
// Hooks

// HookEvent is the documented common hook input plus event-specific fields.
type HookEvent struct {
	SessionID        string          `json:"session_id"`
	TranscriptPath   string          `json:"transcript_path"`
	Cwd              string          `json:"cwd"`
	HookEventName    string          `json:"hook_event_name"`
	PermissionMode   string          `json:"permission_mode"`
	AgentID          string          `json:"agent_id"`
	AgentType        string          `json:"agent_type"`
	Message          string          `json:"message"`
	Title            string          `json:"title"`
	NotificationType string          `json:"notification_type"`
	ToolName         string          `json:"tool_name"`
	ToolInput        json.RawMessage `json:"tool_input"`
	LastAssistant    string          `json:"last_assistant_message"`
	Source           string          `json:"source"`
	Reason           string          `json:"reason"`
	SessionTitle     string          `json:"session_title"`
	Prompt           string          `json:"prompt"`
}

// hookSource says where a hook event came from.
type hookSource struct {
	prefix   string // session id prefix
	host     string
	env      string // ssh environment that relayed it
	provider string
	git      *GitInfo // git info computed on the remote host
}

// HandleHook records a hook event posted to this dashboard. It never makes
// a permission decision.
func (m *Manager) HandleHook(ev HookEvent, host, remoteControlID string) {
	if host == "" {
		host = m.cfg.Host
	}
	m.recordHook(hookSource{prefix: "local:" + host + ":", host: host}, ev, remoteControlID)
}

// relayHook records a hook event relayed by an SSH environment's node.
func (m *Manager) relayHook(envID string, ev HookEvent, remoteControlID string, g *GitInfo) {
	env := m.envForEvent(envID)
	m.recordHook(hookSource{prefix: "ssh:" + envID + ":", host: m.hostFor(env), env: envID, provider: "ssh", git: g}, ev, remoteControlID)
}

func (m *Manager) recordHook(src hookSource, ev HookEvent, remoteControlID string) {
	if ev.SessionID == "" {
		return
	}
	now := time.Now()
	host := src.host
	id := src.prefix + ev.SessionID
	m.mu.Lock()
	m.seenHook[id] = now
	m.caps.HooksSeen = true
	m.mu.Unlock()

	if ev.AgentID != "" && (ev.HookEventName == "SubagentStart" || ev.HookEventName == "SubagentStop") {
		m.hookSubagent(id, src, ev, now)
		m.Notify()
		return
	}
	s, exists := m.st.Session(id)
	prev := s
	if !exists {
		s = core.Session{ID: id, Provider: "local", Host: host, Kind: "interactive", SessionID: ev.SessionID, StartedAt: now, Env: src.env}
		switch {
		case src.provider != "":
			s.Provider = src.provider
		case host != m.cfg.Host:
			s.Kind, s.Provider = "remote", "hook"
		}
	}
	if ev.Cwd != "" {
		s.Cwd = ev.Cwd
		switch {
		case src.git != nil:
			s.Repo, s.Branch, s.Worktree = src.git.Repo, src.git.Branch, src.git.Worktree
		case src.env == "" && host == m.cfg.Host:
			g := LookupGit(ev.Cwd)
			s.Repo, s.Branch, s.Worktree = g.Repo, g.Branch, g.Worktree
		}
	}
	if ev.SessionTitle != "" && !s.NamePinned {
		s.Name = ev.SessionTitle
	}
	if remoteControlID != "" && !strings.ContainsAny(remoteControlID, "/?#") {
		s.HandoffURL = "https://claude.ai/code/" + remoteControlID
	}
	m.mu.Lock()
	_, controlled := m.controlled[id]
	m.mu.Unlock()
	set := func(st, raw string) {
		if controlled {
			return
		}
		s.Status, s.RawStatus, s.StatusSource, s.ObservedAt = st, raw, "hook", now
	}
	switch ev.HookEventName {
	case "SessionStart":
		set(core.SIdle, "SessionStart:"+ev.Source)
	case "UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure":
		set(core.SRunning, ev.HookEventName)
		if ev.HookEventName != "PreToolUse" {
			m.resolveHookRequests(id, "Resolved in Claude (tool ran or prompt submitted)")
		}
	case "PermissionRequest":
		set(core.SWaitingApproval, "PermissionRequest:"+ev.ToolName)
		if !controlled {
			r := core.Request{ID: newID(), SessionID: id, Kind: "approval", Tool: ev.ToolName, Input: ev.ToolInput,
				Summary: summarizeTool(ev.ToolName, ev.ToolInput), Origin: "hook", CreatedAt: now, ExpiresAt: now.Add(m.cfg.RequestTTL), State: "pending"}
			_ = m.st.SaveRequest(r)
		}
	case "Notification":
		switch ev.NotificationType {
		case "permission_prompt":
			set(core.SWaitingApproval, "Notification:permission_prompt")
		case "idle_prompt", "agent_needs_input", "elicitation_dialog":
			set(core.SWaitingInput, "Notification:"+ev.NotificationType)
		case "agent_completed":
			set(core.SIdle, "Notification:agent_completed")
		}
		if ev.Message != "" {
			s.WaitingFor = Truncate(ev.Message, 200)
		}
	case "PermissionDenied":
		m.resolveHookRequests(id, "Denied in Claude")
		set(core.SRunning, "PermissionDenied")
	case "Stop":
		set(core.SIdle, "Stop")
		m.resolveHookRequests(id, "Turn ended")
		if ev.LastAssistant != "" {
			s.LastOutput = Truncate(ev.LastAssistant, 2000)
		}
	case "StopFailure":
		set(core.SFailed, "StopFailure")
	case "SessionEnd":
		set(core.SStopped, "SessionEnd:"+ev.Reason)
		m.resolveHookRequests(id, "Session ended")
		m.mu.Lock()
		m.ended[id] = true
		m.mu.Unlock()
	}
	if ev.HookEventName != "Notification" && s.Status != core.SWaitingInput && s.Status != core.SWaitingApproval {
		s.WaitingFor = ""
	}
	s.LastActivity = now
	if !exists || sessionChanged(prev, s) || s.ObservedAt != prev.ObservedAt {
		_ = m.st.SaveSession(s)
	}
	m.Notify()
}

func (m *Manager) hookSubagent(parent string, src hookSource, ev HookEvent, now time.Time) {
	id := parent + "/sub:" + ev.AgentID
	s, exists := m.st.Session(id)
	if !exists {
		s = core.Session{ID: id, Provider: firstNonEmpty(src.provider, "local"), Host: src.host, Env: src.env, Kind: "subagent", ParentID: parent, SessionID: ev.SessionID, StartedAt: now, Cwd: ev.Cwd}
	}
	s.Name = firstNonEmpty(ev.AgentType, "subagent")
	s.StatusSource, s.ObservedAt, s.LastActivity = "hook", now, now
	s.ControlReason = "Subagents are controlled through their parent session."
	if ev.HookEventName == "SubagentStart" {
		s.Status, s.RawStatus = core.SRunning, "SubagentStart"
	} else {
		s.Status, s.RawStatus = core.SCompleted, "SubagentStop"
		s.LastOutput = Truncate(ev.LastAssistant, 2000)
		m.mu.Lock()
		m.ended[id] = true
		m.mu.Unlock()
	}
	m.mu.Lock()
	m.seenHook[id] = now
	m.mu.Unlock()
	_ = m.st.SaveSession(s)
}

func (m *Manager) resolveHookRequests(session, outcome string) {
	reqs, _ := m.st.Requests(session, true, 50)
	now := time.Now()
	for _, r := range reqs {
		if r.Origin == "hook" {
			r.State, r.DecidedAt, r.Outcome = "cancelled", &now, outcome
			_ = m.st.SaveRequest(r)
		}
	}
}

func summarizeTool(tool string, input json.RawMessage) string {
	var in map[string]any
	_ = json.Unmarshal(input, &in)
	for _, k := range []string{"command", "file_path", "path", "url", "pattern", "description"} {
		if v, ok := in[k].(string); ok && v != "" {
			return tool + ": " + Truncate(v, 160)
		}
	}
	if tool == "AskUserQuestion" {
		if qs, ok := in["questions"].([]any); ok && len(qs) > 0 {
			if q, ok := qs[0].(map[string]any); ok {
				return fmt.Sprint(q["question"])
			}
		}
	}
	return tool
}

// ---------------------------------------------------------------------------
// Control (dashboard-started or resumed sessions via the Agent SDK)

type StartOpts struct {
	Env            string `json:"env"`
	Cwd            string `json:"cwd"`
	Prompt         string `json:"prompt"`
	Resume         string `json:"resume"` // Claude session UUID to resume
	PermissionMode string `json:"permission_mode"`
	Model          string `json:"model"`
	Workspace      string `json:"workspace"`
	LinkItem       string `json:"link_item"`
	// Name titles the session. Empty: taken from the linked ticket, else the
	// prompt's first line; a resume keeps the session's current name.
	Name string `json:"name"`
	// Set only by StartAssistant (never from a request body): the dashboard's
	// own assistant runs in its own directory with extra bridge options.
	assistant bool
	extra     map[string]any
}

var (
	ErrNotAllowed  = errors.New("not allowed")
	ErrConflict    = errors.New("conflict")
	ErrExpired     = errors.New("expired")
	ErrUnsupported = errors.New("unsupported")
)

// Start launches or resumes a session from an approved root.
func (m *Manager) Start(o StartOpts) (core.Session, error) {
	if IsPeerID(o.Env) {
		return m.peerStart(o)
	}
	var env core.Environment
	found := false
	for _, e := range m.Environments() {
		if e.ID == o.Env && e.Enabled {
			env, found = e, true
		}
	}
	if o.assistant {
		env, found = m.assistantEnv(), true
	}
	if !found {
		return core.Session{}, fmt.Errorf("%w: unknown or disabled environment %q", ErrNotAllowed, o.Env)
	}
	if env.Kind != "" && env.Kind != "local" && env.Kind != "ssh" {
		return core.Session{}, fmt.Errorf("%w: launching on %s environments is not supported", ErrUnsupported, env.Kind)
	}
	switch o.PermissionMode {
	case "", "default", "acceptEdits", "plan", "auto":
	default:
		return core.Session{}, fmt.Errorf("%w: permission mode %q cannot be set from the browser", ErrNotAllowed, o.PermissionMode)
	}
	if m.demo != nil && env.ID == demoEnv {
		if !strings.HasPrefix(o.Cwd, "/demo/") || strings.Contains(o.Cwd, "..") {
			return core.Session{}, fmt.Errorf("%w: demo sessions run under /demo/", ErrNotAllowed)
		}
		if strings.TrimSpace(o.Prompt) == "" {
			return core.Session{}, fmt.Errorf("%w: prompt required", ErrNotAllowed)
		}
		return m.demo.start(o)
	}
	if o.Resume == "" && strings.TrimSpace(o.Prompt) == "" {
		return core.Session{}, fmt.Errorf("%w: prompt required", ErrNotAllowed)
	}
	var g GitInfo
	var remote *sshRunner
	if env.Kind == "ssh" {
		if remote = m.runner(env); remote == nil {
			return core.Session{}, fmt.Errorf("%w: environment %s has no ssh target", ErrNotAllowed, env.ID)
		}
		// The host checks the directory itself (symlinks resolved there).
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		res, err := remote.Call(ctx, map[string]any{"op": "checkdir", "cwd": o.Cwd, "roots": env.Roots}, 20*time.Second)
		cancel()
		if err != nil {
			return core.Session{}, err
		}
		var cd struct {
			Git GitInfo `json:"git"`
		}
		_ = json.Unmarshal(res, &cd)
		g = cd.Git
	} else {
		if st, err := os.Stat(o.Cwd); err != nil || !st.IsDir() {
			return core.Session{}, fmt.Errorf("%w: working directory does not exist", ErrNotAllowed)
		}
		if !o.assistant && !WithinRoots(o.Cwd, env.Roots) {
			return core.Session{}, fmt.Errorf("%w: %s is outside the environment's approved roots", ErrNotAllowed, o.Cwd)
		}
		g = LookupGit(o.Cwd)
	}
	if o.Resume != "" {
		id := m.idFor(env, o.Resume)
		now := time.Now()
		m.mu.Lock()
		_, ctl := m.controlled[id]
		seen := m.seenAgents[id]
		hook := m.seenHook[id]
		ended := m.ended[id]
		m.mu.Unlock()
		if ctl {
			return core.Session{}, fmt.Errorf("%w: session is already controlled by the dashboard", ErrConflict)
		}
		if (!seen.IsZero() && now.Sub(seen) < m.liveWindow()) || (!ended && !hook.IsZero() && now.Sub(hook) < 2*time.Minute) {
			return core.Session{}, fmt.Errorf("%w: session is live in another process; use its terminal or Remote Control instead of opening a competing writer", ErrConflict)
		}
	}
	key := newID()
	placeholder := m.idFor(env, "starting-"+key)
	if o.Resume != "" {
		placeholder = m.idFor(env, o.Resume)
	}
	prev, _ := m.st.Session(placeholder)
	name := m.sessionName(o)
	pinned := name != "" || prev.NamePinned
	if name == "" {
		name = prev.Name
	}
	s := core.Session{ID: placeholder, Provider: "bridge", Host: m.hostFor(env), Env: env.ID, Profile: env.Profile, Kind: "app",
		SessionID: o.Resume, Name: name, NamePinned: pinned, Cwd: o.Cwd, Repo: g.Repo, Branch: g.Branch, Worktree: g.Worktree,
		Status: core.SRunning, RawStatus: "starting", StatusSource: "agent-sdk", ObservedAt: time.Now(), StartedAt: time.Now(), LastActivity: time.Now(),
		Controllable: true, Workspace: o.Workspace}
	m.mu.Lock()
	m.controlled[placeholder] = key
	m.keyToSess[key] = placeholder
	if remote != nil {
		m.keyEnv[key] = env.ID
	}
	m.mu.Unlock()
	_ = m.st.SaveSession(s)
	if o.Prompt != "" {
		m.st.AppendTranscript(placeholder, "user", o.Prompt)
	}
	cmd := map[string]any{"op": "start", "key": key, "cwd": o.Cwd, "prompt": o.Prompt}
	if o.Resume != "" {
		cmd["resume"] = o.Resume
	}
	if name != "" && (o.Resume == "" || name != prev.Name) {
		// New sessions take it as their title; a resume renames the session.
		cmd["title"] = name
	}
	if o.PermissionMode != "" {
		cmd["permissionMode"] = o.PermissionMode
	}
	if o.Model != "" {
		cmd["model"] = o.Model
	}
	for k, v := range o.extra {
		cmd[k] = v
	}
	var err error
	if remote != nil {
		// The node picks its own claude binary and expands the profile path.
		err = remote.Send(cmd, env.Profile, env.Roots)
	} else {
		cmd["claudePath"] = m.cfg.ClaudePath
		if env.Profile != "" {
			cmd["env"] = map[string]string{"CLAUDE_CONFIG_DIR": expandHome(env.Profile)}
		}
		err = m.bridge.Send(cmd)
	}
	if err != nil {
		m.release(placeholder, key)
		s.Status, s.RawStatus, s.Controllable, s.ControlReason = core.SFailed, "bridge error", false, err.Error()
		_ = m.st.SaveSession(s)
		return s, err
	}
	m.st.Audit("session.start", fmt.Sprintf("%s env=%s cwd=%s resume=%s", placeholder, env.ID, o.Cwd, o.Resume))
	if o.LinkItem != "" {
		_ = m.st.SetManualLink(o.Workspace, core.Link{Src: o.LinkItem, Dst: placeholder, Kind: core.LinkSession, Evidence: "started from dashboard"}, core.OriginManual)
	}
	m.Notify()
	return s, nil
}

// sessionName is the name a session starts with: the one asked for, else
// the linked ticket's ref and title, else the prompt's first line. A resume
// without a name asked for keeps its current name (empty here).
func (m *Manager) sessionName(o StartOpts) string {
	if n := cleanName(o.Name); n != "" {
		return n
	}
	if o.Resume != "" {
		return ""
	}
	if o.LinkItem != "" {
		if it, ok := m.st.Item(o.LinkItem); ok && it.Title != "" {
			return cleanName(strings.TrimSpace(it.Ref + " " + it.Title))
		}
	}
	return cleanName(o.Prompt)
}

// cleanName keeps a name's first non-blank line, trimmed to 80 characters.
func cleanName(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.Join(strings.Fields(l), " "); l != "" {
			return Truncate(l, 80)
		}
	}
	return ""
}

// Rename names a session in the dashboard and in Claude's own session file
// (as /rename does), without touching the conversation. The name sticks:
// titles Claude reports later do not replace it.
func (m *Manager) Rename(id, name string) (core.Session, error) {
	name = cleanName(name)
	if name == "" {
		return core.Session{}, fmt.Errorf("%w: name required", ErrNotAllowed)
	}
	id = m.Resolve(id)
	if IsPeerID(id) {
		return core.Session{}, fmt.Errorf("%w: rename a peer's session on that peer's dashboard", ErrUnsupported)
	}
	s, ok := m.st.Session(id)
	if !ok {
		return core.Session{}, fmt.Errorf("%w: no such session", ErrNotAllowed)
	}
	s.Name, s.NamePinned = name, true
	if err := m.st.SaveSession(s); err != nil {
		return s, err
	}
	m.st.Audit("session.rename", id)
	if s.SessionID != "" && s.Provider != "demo" && s.Kind != "subagent" && s.Kind != "cloud" {
		cmd := map[string]any{"op": "rename", "sessionId": s.SessionID, "title": name, "cwd": s.Cwd}
		var err error
		if env, ok := m.envByID(s.Env); ok && env.Kind == "ssh" {
			if r := m.runner(env); r != nil {
				err = r.Send(cmd, env.Profile, env.Roots)
			}
		} else {
			if env.Profile != "" {
				cmd["env"] = map[string]string{"CLAUDE_CONFIG_DIR": expandHome(env.Profile)}
			}
			err = m.bridge.Send(cmd)
		}
		if err != nil {
			// The dashboard name is saved; only Claude's own copy is behind.
			m.st.Audit("session.rename.claude", fmt.Sprintf("%s: %v", id, err))
		}
	}
	m.Notify()
	return s, nil
}

func (m *Manager) release(id, key string) {
	m.mu.Lock()
	delete(m.controlled, id)
	delete(m.keyToSess, key)
	delete(m.keyEnv, key)
	m.mu.Unlock()
}

// Resolve maps a placeholder id (before Claude reported its session id) to the real one.
func (m *Manager) Resolve(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.alias[id]; ok {
		return r
	}
	return id
}

func (m *Manager) controlKey(id string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.alias[id]; ok {
		id = r
	}
	key, ok := m.controlled[id]
	if !ok {
		return "", fmt.Errorf("%w: session is not controlled by the dashboard", ErrUnsupported)
	}
	return key, nil
}

// Send posts a follow-up message.
func (m *Manager) Send(id, text string) error {
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%w: empty message", ErrNotAllowed)
	}
	id = m.Resolve(id)
	if IsPeerID(id) {
		return m.peerControl(id, "send", text)
	}
	key, err := m.controlKey(id)
	if err != nil {
		return err
	}
	if pend, _ := m.st.Requests(id, true, 1); len(pend) > 0 {
		return fmt.Errorf("%w: answer the pending request first", ErrConflict)
	}
	m.st.AppendTranscript(id, "user", text)
	if strings.HasPrefix(key, "demo:") {
		return m.demo.send(id, text)
	}
	return m.sendBridge(key, map[string]any{"op": "send", "key": key, "text": text})
}

// Interrupt stops the current turn.
func (m *Manager) Interrupt(id string) error {
	if id = m.Resolve(id); IsPeerID(id) {
		return m.peerControl(id, "interrupt", "")
	}
	key, err := m.controlKey(id)
	if err != nil {
		return err
	}
	m.st.Audit("session.interrupt", id)
	if strings.HasPrefix(key, "demo:") {
		return m.demo.interrupt(id)
	}
	return m.sendBridge(key, map[string]any{"op": "interrupt", "key": key})
}

// Close ends dashboard control (the conversation is kept and can be resumed).
func (m *Manager) Close(id string) error {
	if id = m.Resolve(id); IsPeerID(id) {
		return m.peerControl(id, "close", "")
	}
	key, err := m.controlKey(id)
	if err != nil {
		return err
	}
	if strings.HasPrefix(key, "demo:") {
		return m.demo.close(id)
	}
	return m.sendBridge(key, map[string]any{"op": "close", "key": key})
}

// Decision is an explicit user decision for one pending request.
type Decision struct {
	Behavior string            `json:"behavior"` // allow | deny | answer
	Message  string            `json:"message"`
	Answers  map[string]string `json:"answers"` // question text -> chosen label(s)
}

// Decide validates and forwards a decision. Duplicate and expired
// decisions are rejected; the outcome is recorded once Claude confirms.
func (m *Manager) Decide(reqID string, d Decision) (core.Request, error) {
	if IsPeerID(reqID) {
		// The peer owns the request and applies its own duplicate and expiry checks.
		return m.peerDecide(reqID, d)
	}
	m.decideMu.Lock()
	defer m.decideMu.Unlock()
	r, ok := m.st.Request(reqID)
	if !ok {
		return r, fmt.Errorf("%w: unknown request", ErrNotAllowed)
	}
	if r.State != "pending" {
		return r, fmt.Errorf("%w: request already %s", ErrConflict, r.State)
	}
	now := time.Now()
	if now.After(r.ExpiresAt) {
		m.expire(r, "Expired before a decision was made")
		r, _ = m.st.Request(reqID)
		return r, fmt.Errorf("%w: request expired at %s", ErrExpired, r.ExpiresAt.Format(time.RFC3339))
	}
	if r.Origin == "hook" {
		return r, fmt.Errorf("%w: this prompt belongs to a session the dashboard does not control; answer it in Claude", ErrUnsupported)
	}
	key, err := m.controlKey(r.SessionID)
	if err != nil {
		return r, err
	}
	var updated json.RawMessage
	behavior := d.Behavior
	switch d.Behavior {
	case "allow", "deny":
	case "answer":
		if r.Tool != "AskUserQuestion" || len(d.Answers) == 0 {
			return r, fmt.Errorf("%w: answers only apply to questions", ErrNotAllowed)
		}
		var in map[string]any
		_ = json.Unmarshal(r.Input, &in)
		in["answers"] = d.Answers
		updated, _ = json.Marshal(in)
		behavior = "allow"
	default:
		return r, fmt.Errorf("%w: behavior must be allow, deny or answer", ErrNotAllowed)
	}
	ack := make(chan BridgeEvent, 1)
	m.mu.Lock()
	m.acks[reqID] = ack
	m.mu.Unlock()
	defer func() { m.mu.Lock(); delete(m.acks, reqID); m.mu.Unlock() }()

	if strings.HasPrefix(key, "demo:") {
		go m.demo.decide(r, behavior, d.Message)
	} else {
		cmd := map[string]any{"op": "decide", "key": key, "requestId": reqID, "behavior": behavior, "message": d.Message}
		if updated != nil {
			cmd["updatedInput"] = updated
		}
		if err := m.sendBridge(key, cmd); err != nil {
			return r, err
		}
	}
	select {
	case ev := <-ack:
		t := time.Now()
		r.DecidedAt = &t
		if !ev.OK {
			r.State, r.Outcome = "expired", "Rejected by session: "+ev.Error
			_ = m.st.SaveRequest(r)
			return r, fmt.Errorf("%w: %s", ErrExpired, ev.Error)
		}
		switch {
		case d.Behavior == "answer":
			r.State, r.Outcome = "answered", "Answer delivered to Claude"
		case behavior == "allow":
			r.State, r.Outcome = "allowed", "Approved; Claude confirmed receipt"
		default:
			r.State, r.Outcome = "denied", "Denied; Claude confirmed receipt"
		}
		_ = m.st.SaveRequest(r)
		m.st.Audit("request."+r.State, r.ID+" "+r.Summary)
		m.Notify()
		return r, nil
	case <-time.After(10 * time.Second):
		return r, errors.New("no confirmation from the session within 10s; status unknown")
	}
}

func (m *Manager) expire(r core.Request, why string) {
	now := time.Now()
	r.State, r.DecidedAt, r.Outcome = "expired", &now, why
	_ = m.st.SaveRequest(r)
	if r.Origin == "bridge" {
		if key, err := m.controlKey(r.SessionID); err == nil {
			// Deny so Claude does not wait forever; approval always needs an explicit decision.
			_ = m.sendBridge(key, map[string]any{"op": "decide", "key": key, "requestId": r.ID, "behavior": "deny", "message": "Request expired in dashboard without a decision"})
		}
	}
	m.Notify()
}

func (m *Manager) expireRequests() {
	reqs, _ := m.st.Requests("", true, 500)
	now := time.Now()
	for _, r := range reqs {
		if now.After(r.ExpiresAt) && !IsPeerID(r.ID) {
			m.expire(r, "Expired without a decision")
		}
	}
}

// ---------------------------------------------------------------------------
// Bridge events

func (m *Manager) onBridgeEvent(envID string, ev BridgeEvent) {
	switch ev.Ev {
	case "list":
		m.mu.Lock()
		cur := m.historyReq[envID]
		m.mu.Unlock()
		if ev.ReqID == cur && ev.Error == "" {
			m.ingestHistory(m.envForEvent(envID), ev.Sessions)
		}
		return
	case "bridge_exited":
		m.mu.Lock()
		var ids []string
		for id, key := range m.controlled {
			if !strings.HasPrefix(key, "demo:") && m.keyEnv[key] == envID {
				ids = append(ids, id)
				delete(m.controlled, id)
				delete(m.keyToSess, key)
				delete(m.keyEnv, key)
			}
		}
		m.mu.Unlock()
		for _, id := range ids {
			m.markExited(id, "bridge exited")
		}
		m.Notify()
		return
	case "decision_ack":
		m.mu.Lock()
		ch := m.acks[ev.RequestID]
		m.mu.Unlock()
		if ch != nil {
			ch <- ev
		}
		return
	}
	m.mu.Lock()
	id := m.keyToSess[ev.Key]
	m.mu.Unlock()
	if id == "" {
		return
	}
	s, _ := m.st.Session(id)
	now := time.Now()
	switch ev.Ev {
	case "started":
		real := m.idFor(m.envForEvent(envID), ev.SessionID)
		if real != id {
			// Move placeholder to the real session identity.
			m.mu.Lock()
			delete(m.controlled, id)
			m.controlled[real] = ev.Key
			m.keyToSess[ev.Key] = real
			m.alias[id] = real
			m.mu.Unlock()
			_, _ = m.st.DB.Exec(`UPDATE transcript SET session=? WHERE session=?`, real, id)
			_, _ = m.st.DB.Exec(`UPDATE links SET dst=? WHERE dst=?`, real, id)
			m.st.DeleteSession(id)
			s.ID = real
			id = real
		}
		s.SessionID = ev.SessionID
		s.StatusSource = "agent-sdk " + ev.ClaudeVersion
		s.RawStatus = "started"
	case "state":
		switch ev.State {
		case "running":
			s.Status = core.SRunning
		case "idle":
			s.Status = core.SIdle
		case "requires_action":
			s.Status = core.SWaitingApproval
		}
		s.RawStatus, s.ObservedAt = "sdk:"+ev.State, now
	case "output":
		m.st.AppendTranscript(id, ev.Kind, ev.Text)
		if ev.Kind == "assistant" {
			s.LastOutput = Truncate(ev.Text, 2000)
		}
	case "request":
		kind := "approval"
		if ev.ToolName == "AskUserQuestion" {
			kind = "question"
		}
		r := core.Request{ID: ev.RequestID, SessionID: id, Kind: kind, Tool: ev.ToolName, Input: ev.Input, Summary: summarizeTool(ev.ToolName, ev.Input),
			Origin: "bridge", CreatedAt: now, ExpiresAt: now.Add(m.cfg.RequestTTL), State: "pending"}
		_ = m.st.SaveRequest(r)
		m.st.AppendTranscript(id, "request", kind+": "+r.Summary)
		if kind == "question" {
			s.Status = core.SWaitingInput
		} else {
			s.Status = core.SWaitingApproval
		}
		s.WaitingFor, s.ObservedAt = r.Summary, now
	case "request_cancelled":
		if r, ok := m.st.Request(ev.RequestID); ok && r.State == "pending" {
			r.State, r.DecidedAt, r.Outcome = "cancelled", &now, ev.Reason
			_ = m.st.SaveRequest(r)
		}
	case "result":
		m.st.AppendTranscript(id, "result", fmt.Sprintf("%s%s", ev.Subtype, map[bool]string{true: " (error)", false: ""}[ev.IsError]))
		if ev.Text != "" {
			s.LastOutput = Truncate(ev.Text, 2000)
		}
		s.Status, s.WaitingFor = core.SIdle, ""
	case "exited":
		m.release(id, ev.Key)
		m.markExited(id, ev.Error)
		m.Notify()
		return
	}
	if ev.Ev != "request" && s.Status != core.SWaitingApproval && s.Status != core.SWaitingInput {
		s.WaitingFor = ""
	}
	s.LastActivity = now
	_ = m.st.SaveSession(s)
	m.Notify()
}

func (m *Manager) markExited(id, errText string) {
	s, ok := m.st.Session(id)
	if !ok {
		return
	}
	if errText != "" {
		s.Status, s.RawStatus = core.SFailed, "exited: "+Truncate(errText, 200)
		m.st.AppendTranscript(id, "error", errText)
	} else {
		s.Status, s.RawStatus = core.SStopped, "exited"
	}
	s.Controllable, s.ControlReason, s.ObservedAt = false, "Dashboard control ended. Resume to continue.", time.Now()
	s.Kind = "history"
	m.mu.Lock()
	m.ended[id] = true
	m.mu.Unlock()
	_ = m.st.SaveSession(s)
	m.resolveBridgeRequests(id)
}

func (m *Manager) resolveBridgeRequests(id string) {
	m.resolveBridgeRequestsWith(id, "Session ended before a decision")
}

func (m *Manager) resolveBridgeRequestsWith(id, why string) {
	reqs, _ := m.st.Requests(id, true, 50)
	now := time.Now()
	for _, r := range reqs {
		if r.Origin == "hook" {
			continue
		}
		r.State, r.DecidedAt, r.Outcome = "cancelled", &now, why
		_ = m.st.SaveRequest(r)
	}
}

// ClaudeHome returns the default Claude profile directory.
func ClaudeHome() string {
	if v := os.Getenv("CLAUDE_CONFIG_DIR"); v != "" {
		return v
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".claude")
}
