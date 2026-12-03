// Package claude discovers Claude Code sessions, tracks their status from
// documented interfaces (claude agents --json, hooks, Agent SDK) and
// exposes the control paths that are actually supported.
package claude

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/egmacke/agent-tracker/internal/core"
	"github.com/egmacke/agent-tracker/internal/store"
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
}

// Manager owns session discovery, liveness and control.
type Manager struct {
	cfg    Config
	st     *store.Store
	log    *slog.Logger
	Notify func()
	// Watching reports whether a browser tab is visible (adapts poll rate).
	Watching func() bool
	// Environments returns enabled execution environments.
	Environments func() []core.Environment

	bridge *Bridge
	demo   *demoDriver

	mu          sync.Mutex
	caps        Capabilities
	lastPollOK  map[string]time.Time // env -> last successful agents poll
	seenAgents  map[string]time.Time // session id -> last seen in agents poll
	seenHook    map[string]time.Time // session id -> last hook event
	ended       map[string]bool      // SessionEnd observed
	controlled  map[string]string    // session id -> bridge key ("demo:" prefix for demo)
	keyToSess   map[string]string    // bridge key -> session id
	alias       map[string]string    // placeholder id -> real session id
	acks        map[string]chan BridgeEvent
	decideMu    sync.Mutex
	spawns      int
	spawnCPU    time.Duration
	spawnWall   time.Duration
	lastHistory time.Time
	historyReq  string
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
		ended: map[string]bool{}, controlled: map[string]string{}, keyToSess: map[string]string{}, alias: map[string]string{}, acks: map[string]chan BridgeEvent{},
	}
	m.bridge = &Bridge{Dir: cfg.BridgeDir, NodePath: cfg.NodePath, OnEvent: m.onBridgeEvent, Log: log}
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
	CheckedAt     time.Time    `json:"checked_at"`
	ClaudePath    string       `json:"claude_path"`
	ClaudeVersion string       `json:"claude_version"`
	AgentsJSON    bool         `json:"agents_json"`
	AgentsError   string       `json:"agents_error,omitempty"`
	Bridge        bool         `json:"bridge"`
	BridgeReason  string       `json:"bridge_reason,omitempty"`
	HooksSeen     bool         `json:"hooks_seen"`
	Matrix        []Capability `json:"matrix"`
	AccountWide   string       `json:"account_wide"`
}

// Detect feature-detects the installed Claude Code CLI and bridge.
func (m *Manager) Detect(ctx context.Context) Capabilities {
	c := Capabilities{CheckedAt: time.Now(), ClaudePath: m.cfg.ClaudePath}
	if m.cfg.ClaudePath == "" {
		c.AgentsError = "claude CLI not found on PATH (set AGENT_TRACKER_CLAUDE)"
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
			Handoff: "Remote Control URL when the session enabled /remote-control (via hook header)", Via: "claude agents --json, hooks",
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
		{Type: "Other machines", Discovery: "only hosts that are explicitly enrolled (send hooks to this dashboard)", Status: "via hooks", Read: "hooks",
			Control: "no", Handoff: "Remote Control URL", Via: "enrolled hooks", Notes: "Disabled by default; the dashboard binds to loopback."},
		{Type: "Claude Managed Agents", Discovery: "unconfigured", Status: "unconfigured", Read: "unconfigured", Control: "unconfigured", Handoff: "n/a",
			Via: "Managed Agents API (separate capability)", Notes: "Not enabled: no Managed Agents API key configured."},
	}
}

func (m *Manager) Capabilities() Capabilities {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.caps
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
			m.pollOnce(ctx)
			m.expireRequests()
			m.bridge.ReapIfIdle(m.hostedCount(), 2*time.Minute)
			if time.Since(m.lastHistory) > m.cfg.HistoryEvery {
				m.lastHistory = time.Now()
				m.requestHistory()
			}
			next = time.Now().Add(every)
		}
		select {
		case <-ctx.Done():
			m.bridge.Stop()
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
		if strings.Contains(s.ID, ":starting-") {
			m.st.DeleteSession(s.ID)
			continue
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
	m.Detect(ctx)
	m.pollOnce(ctx)
	m.requestHistory()
}

type agentEntry struct {
	PID        int    `json:"pid"`
	Cwd        string `json:"cwd"`
	Kind       string `json:"kind"`
	StartedAt  int64  `json:"startedAt"`
	SessionID  string `json:"sessionId"`
	ID         string `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	State      string `json:"state"`
	WaitingFor string `json:"waitingFor"`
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
	if !ok {
		return
	}
	envs := m.Environments()
	if len(envs) == 0 {
		envs = []core.Environment{{ID: "local", Host: "local", Enabled: true, Kind: "local"}}
	}
	seenProfiles := map[string]bool{}
	for _, env := range envs {
		if !env.Enabled || (env.Kind != "" && env.Kind != "local") || seenProfiles[env.Profile] {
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
		now := time.Now()
		m.mu.Lock()
		m.lastPollOK[env.ID] = now
		m.caps.AgentsError = ""
		m.mu.Unlock()
		for _, e := range entries {
			m.observeAgent(env, e, now)
		}
	}
	m.Notify()
}

func (m *Manager) observeAgent(env core.Environment, e agentEntry, now time.Time) {
	native := e.SessionID
	if native == "" {
		native = e.ID
	}
	if native == "" {
		native = fmt.Sprintf("pid-%d", e.PID)
	}
	id := m.sessionKey(native)
	s, exists := m.st.Session(id)
	if !exists {
		// A background session may later report its sessionId; reuse the id-keyed record.
		if e.ID != "" && e.SessionID != "" {
			if old, ok := m.st.Session(m.sessionKey(e.ID)); ok {
				m.st.DeleteSession(old.ID)
				s, exists = old, true
				s.ID = id
			}
		}
	}
	prev := s
	s.ID, s.Provider, s.Host, s.Env, s.Profile = id, "local", m.cfg.Host, env.ID, env.Profile
	if s.Kind != "app" {
		s.Kind = e.Kind
	}
	s.SessionID = e.SessionID
	if e.Name != "" {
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
	g := LookupGit(e.Cwd)
	s.Repo, s.Branch, s.Worktree = g.Repo, g.Branch, g.Worktree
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
		s.HandoffCmd = "claude attach " + firstNonEmpty(s.Name, s.SessionID)
	case s.Kind == "interactive":
		s.Controllable = false
		s.ControlReason = "Owned by an interactive terminal; answer there or via Remote Control."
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
	if ok, _ := m.bridge.Available(); !ok {
		return
	}
	m.mu.Lock()
	m.historyReq = newID()
	req := m.historyReq
	m.mu.Unlock()
	go func() {
		if err := m.bridge.Send(map[string]any{"op": "list", "reqId": req, "limit": 60}); err != nil {
			m.log.Warn("history list", "err", err)
		}
	}()
}

func (m *Manager) ingestHistory(entries []HistoryEntry) {
	for _, h := range entries {
		id := m.sessionKey(h.SessionID)
		s, exists := m.st.Session(id)
		if exists && s.Kind != "history" {
			continue // live record wins; history never upgrades liveness
		}
		prev := s
		s.ID, s.Provider, s.Host, s.Kind, s.SessionID = id, "local", m.cfg.Host, "history", h.SessionID
		s.Name = Truncate(firstNonEmpty(h.CustomTitle, h.Summary), 120)
		s.Cwd, s.Branch = h.Cwd, h.GitBranch
		s.LastActivity = time.UnixMilli(h.LastModified)
		if !exists {
			// History proves the session existed, not its current state.
			s.Status, s.RawStatus, s.StatusSource = core.SUnknown, "", "SDK listSessions (history)"
			s.ObservedAt = time.Now()
		}
		g := LookupGit(h.Cwd)
		s.Repo, s.Worktree = g.Repo, g.Worktree
		if s.Branch == "" || s.Branch == "HEAD" {
			s.Branch = g.Branch
		}
		m.applyControlInfo(&s, core.Environment{})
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
	if _, ok := m.controlled[s.ID]; ok && m.bridgeAliveLocked(s.ID) {
		s.Live, s.Confidence, s.Controllable = true, core.Confirmed, true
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
	return m.bridge.Running()
}

func (m *Manager) hostedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, k := range m.controlled {
		if !strings.HasPrefix(k, "demo:") {
			n++
		}
	}
	return n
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

// HandleHook records a hook event. It never makes a permission decision.
func (m *Manager) HandleHook(ev HookEvent, host, remoteControlID string) {
	if ev.SessionID == "" {
		return
	}
	now := time.Now()
	if host == "" {
		host = m.cfg.Host
	}
	id := "local:" + host + ":" + ev.SessionID
	m.mu.Lock()
	m.seenHook[id] = now
	m.caps.HooksSeen = true
	m.mu.Unlock()

	if ev.AgentID != "" && (ev.HookEventName == "SubagentStart" || ev.HookEventName == "SubagentStop") {
		m.hookSubagent(id, host, ev, now)
		m.Notify()
		return
	}
	s, exists := m.st.Session(id)
	prev := s
	if !exists {
		s = core.Session{ID: id, Provider: "local", Host: host, Kind: "interactive", SessionID: ev.SessionID, StartedAt: now}
		if host != m.cfg.Host {
			s.Kind, s.Provider = "remote", "hook"
		}
	}
	if ev.Cwd != "" {
		s.Cwd = ev.Cwd
		if host == m.cfg.Host {
			g := LookupGit(ev.Cwd)
			s.Repo, s.Branch, s.Worktree = g.Repo, g.Branch, g.Worktree
		}
	}
	if ev.SessionTitle != "" {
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

func (m *Manager) hookSubagent(parent, host string, ev HookEvent, now time.Time) {
	id := parent + "/sub:" + ev.AgentID
	s, exists := m.st.Session(id)
	if !exists {
		s = core.Session{ID: id, Provider: "local", Host: host, Kind: "subagent", ParentID: parent, SessionID: ev.SessionID, StartedAt: now, Cwd: ev.Cwd}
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
}

var (
	ErrNotAllowed  = errors.New("not allowed")
	ErrConflict    = errors.New("conflict")
	ErrExpired     = errors.New("expired")
	ErrUnsupported = errors.New("unsupported")
)

// Start launches or resumes a session from an approved root.
func (m *Manager) Start(o StartOpts) (core.Session, error) {
	var env core.Environment
	found := false
	for _, e := range m.Environments() {
		if e.ID == o.Env && e.Enabled {
			env, found = e, true
		}
	}
	if !found {
		return core.Session{}, fmt.Errorf("%w: unknown or disabled environment %q", ErrNotAllowed, o.Env)
	}
	if env.Kind != "" && env.Kind != "local" {
		return core.Session{}, fmt.Errorf("%w: launching on %s environments is not supported", ErrUnsupported, env.Kind)
	}
	switch o.PermissionMode {
	case "", "default", "acceptEdits", "plan":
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
	if st, err := os.Stat(o.Cwd); err != nil || !st.IsDir() {
		return core.Session{}, fmt.Errorf("%w: working directory does not exist", ErrNotAllowed)
	}
	if !WithinRoots(o.Cwd, env.Roots) {
		return core.Session{}, fmt.Errorf("%w: %s is outside the environment's approved roots", ErrNotAllowed, o.Cwd)
	}
	if o.Resume == "" && strings.TrimSpace(o.Prompt) == "" {
		return core.Session{}, fmt.Errorf("%w: prompt required", ErrNotAllowed)
	}
	if o.Resume != "" {
		id := m.sessionKey(o.Resume)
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
	placeholder := m.sessionKey("starting-" + key)
	if o.Resume != "" {
		placeholder = m.sessionKey(o.Resume)
	}
	prev, _ := m.st.Session(placeholder)
	g := LookupGit(o.Cwd)
	s := core.Session{ID: placeholder, Provider: "bridge", Host: m.cfg.Host, Env: env.ID, Profile: env.Profile, Kind: "app",
		SessionID: o.Resume, Name: firstNonEmpty(prev.Name, Truncate(o.Prompt, 80)), Cwd: o.Cwd, Repo: g.Repo, Branch: g.Branch, Worktree: g.Worktree,
		Status: core.SRunning, RawStatus: "starting", StatusSource: "agent-sdk", ObservedAt: time.Now(), StartedAt: time.Now(), LastActivity: time.Now(),
		Controllable: true, Workspace: o.Workspace}
	m.mu.Lock()
	m.controlled[placeholder] = key
	m.keyToSess[key] = placeholder
	m.mu.Unlock()
	_ = m.st.SaveSession(s)
	if o.Prompt != "" {
		m.st.AppendTranscript(placeholder, "user", o.Prompt)
	}
	cmd := map[string]any{"op": "start", "key": key, "cwd": o.Cwd, "prompt": o.Prompt, "claudePath": m.cfg.ClaudePath}
	if o.Resume != "" {
		cmd["resume"] = o.Resume
	}
	if o.PermissionMode != "" {
		cmd["permissionMode"] = o.PermissionMode
	}
	if o.Model != "" {
		cmd["model"] = o.Model
	}
	if env.Profile != "" {
		cmd["env"] = map[string]string{"CLAUDE_CONFIG_DIR": expandHome(env.Profile)}
	}
	if err := m.bridge.Send(cmd); err != nil {
		m.release(placeholder, key)
		s.Status, s.RawStatus, s.Controllable, s.ControlReason = core.SFailed, "bridge error", false, err.Error()
		_ = m.st.SaveSession(s)
		return s, err
	}
	m.st.Audit("session.start", fmt.Sprintf("%s cwd=%s resume=%s", placeholder, o.Cwd, o.Resume))
	if o.LinkItem != "" {
		_ = m.st.SetManualLink(o.Workspace, core.Link{Src: o.LinkItem, Dst: placeholder, Kind: core.LinkSession, Evidence: "started from dashboard"}, core.OriginManual)
	}
	m.Notify()
	return s, nil
}

func (m *Manager) release(id, key string) {
	m.mu.Lock()
	delete(m.controlled, id)
	delete(m.keyToSess, key)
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
	return m.bridge.Send(map[string]any{"op": "send", "key": key, "text": text})
}

// Interrupt stops the current turn.
func (m *Manager) Interrupt(id string) error {
	key, err := m.controlKey(id)
	if err != nil {
		return err
	}
	m.st.Audit("session.interrupt", id)
	if strings.HasPrefix(key, "demo:") {
		return m.demo.interrupt(id)
	}
	return m.bridge.Send(map[string]any{"op": "interrupt", "key": key})
}

// Close ends dashboard control (the conversation is kept and can be resumed).
func (m *Manager) Close(id string) error {
	key, err := m.controlKey(id)
	if err != nil {
		return err
	}
	if strings.HasPrefix(key, "demo:") {
		return m.demo.close(id)
	}
	return m.bridge.Send(map[string]any{"op": "close", "key": key})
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
		if err := m.bridge.Send(cmd); err != nil {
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
			_ = m.bridge.Send(map[string]any{"op": "decide", "key": key, "requestId": r.ID, "behavior": "deny", "message": "Request expired in dashboard without a decision"})
		}
	}
	m.Notify()
}

func (m *Manager) expireRequests() {
	reqs, _ := m.st.Requests("", true, 500)
	now := time.Now()
	for _, r := range reqs {
		if now.After(r.ExpiresAt) {
			m.expire(r, "Expired without a decision")
		}
	}
}

// ---------------------------------------------------------------------------
// Bridge events

func (m *Manager) onBridgeEvent(ev BridgeEvent) {
	switch ev.Ev {
	case "list":
		m.mu.Lock()
		cur := m.historyReq
		m.mu.Unlock()
		if ev.ReqID == cur && ev.Error == "" {
			m.ingestHistory(ev.Sessions)
		}
		return
	case "bridge_exited":
		m.mu.Lock()
		var ids []string
		for id, key := range m.controlled {
			if !strings.HasPrefix(key, "demo:") {
				ids = append(ids, id)
				delete(m.controlled, id)
				delete(m.keyToSess, key)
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
		real := m.sessionKey(ev.SessionID)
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
