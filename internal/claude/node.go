package claude

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/egmacke/agent-workstream/internal/hookcfg"
	"github.com/egmacke/agent-workstream/internal/legacy"
)

// `agent-workstream node` is the helper a dashboard starts on a remote host
// over SSH. It speaks newline-delimited JSON on stdin/stdout and offers a
// fixed set of operations: no general command execution.
//
//	in : {id, op:"hello", hook_token?, since?, instance?}
//	     {id, op:"agents", profile?}              claude agents --json --all, with git info
//	     {id, op:"checkdir", cwd, roots}          directory exists and is inside roots
//	     {id, op:"hooks_install"|"hooks_uninstall"|"hooks_status", profile?}
//	     {op:"bridge", cmd, profile?, roots?}     Agent SDK bridge command (see bridge.mjs)
//	out: {id, ok, error?, result?}                reply to a request with an id
//	     {seq, bridge: <bridge event>}            events from SDK sessions on this host
//	     {seq, hook: <hook event>, rc, git}       hooks relayed from this host's loopback
//
// Events are numbered and kept in a bounded buffer. In persistent mode
// (the default) one long-lived node per user and configuration holds the
// SDK sessions and the hook relay, and each SSH connection only attaches
// to it through a private unix socket: when the connection drops, the
// sessions keep running, and the next hello with the last seq it saw gets
// the missed events replayed. A changed instance id tells the dashboard
// the node (and so its sessions) restarted, e.g. after a reboot.

// NodeConfig configures the remote helper.
type NodeConfig struct {
	ClaudePath string
	NodePath   string
	BridgeDir  string
	Version    string
	Roots      []string // optional: this host's own limit on working directories
	Client     string   // dashboard environment this node serves (persistent node key)
	HookListen string   // optional loopback address that receives Claude hooks to relay
	Log        *slog.Logger
}

// NodeHello describes a remote host and what it can do.
type NodeHello struct {
	Host          string   `json:"host"`
	Version       string   `json:"version"`
	OS            string   `json:"os"`
	Arch          string   `json:"arch"`
	ClaudePath    string   `json:"claude_path"`
	ClaudeVersion string   `json:"claude_version"`
	AgentsJSON    bool     `json:"agents_json"`
	Instance      string   `json:"instance,omitempty"`   // changes when the node restarts
	Persistent    bool     `json:"persistent,omitempty"` // sessions survive a dropped connection
	Seq           uint64   `json:"seq,omitempty"`        // last event number
	Gap           bool     `json:"gap,omitempty"`        // some events since the given seq were dropped
	Hosted        []Hosted `json:"hosted,omitempty"`     // SDK sessions this node runs now
	AgentsError   string   `json:"agents_error,omitempty"`
	Bridge        bool     `json:"bridge"`
	BridgeReason  string   `json:"bridge_reason,omitempty"`
	Roots         []string `json:"roots,omitempty"`
	HookListen    string   `json:"hook_listen,omitempty"`
	HookError     string   `json:"hook_error,omitempty"`
	// UpdatePending: a newer agent-workstream was installed on the host; this
	// node restarts into it once no sessions run.
	UpdatePending bool `json:"update_pending,omitempty"`
	// Load: the host's capacity, for choosing where to run more agents.
	Load *HostLoad `json:"load,omitempty"`
}

// Hosted is an SDK session run by a node.
type Hosted struct {
	Key       string `json:"key"`
	SessionID string `json:"session_id,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	State     string `json:"state,omitempty"`
}

type nodeReq struct {
	Since     uint64         `json:"since"`
	Instance  string         `json:"instance"`
	ID        string         `json:"id"`
	Op        string         `json:"op"`
	Profile   string         `json:"profile"`
	Cwd       string         `json:"cwd"`
	Roots     []string       `json:"roots"`
	Cmd       map[string]any `json:"cmd"`
	HookToken string         `json:"hook_token"`
}

type nodeResp struct {
	ID     string          `json:"id"`
	OK     bool            `json:"ok"`
	Error  string          `json:"error,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

type nodeMsg struct {
	nodeResp
	Seq    uint64       `json:"seq,omitempty"`
	Bridge *BridgeEvent `json:"bridge,omitempty"`
	Hook   *HookEvent   `json:"hook,omitempty"`
	RC     string       `json:"rc,omitempty"`
	Git    *GitInfo     `json:"git,omitempty"`
}

// Event buffer bounds: enough for minutes of busy sessions; a dashboard
// that was away longer gets Gap and re-reads state.
const (
	ringMax      = 20000
	ringMaxBytes = 32 << 20
)

type node struct {
	cfg        NodeConfig
	bridge     *Bridge
	instance   string
	persistent bool

	outMu     sync.Mutex // orders writes: replies, replay and live events
	seq       uint64
	ring      []ringEntry
	ringBytes int
	client    *nodeClient // attached dashboard (after its hello), or nil
	detached  time.Time   // when the last client left (zero while attached)

	exe      string      // this node's binary, to notice an update
	exeStat  os.FileInfo // as it was when the node started
	draining bool        // restarting for an update: refuse new sessions
	restart  func()      // ends a persistent node (nil otherwise)

	mu       sync.Mutex
	hosted   map[string]*Hosted
	token    string
	hookAddr string
	hookErr  string
}

type ringEntry struct {
	seq uint64
	b   []byte
}

// nodeClient is one dashboard connection.
type nodeClient struct {
	w    io.Writer
	stop func() // ends the connection (a newer dashboard took over)
	mu   sync.Mutex
	dead bool
}

// nodeWriteTimeout bounds one write to a dashboard. Writes happen under
// outMu, so a dashboard whose link went half-open must not stall the
// sessions' events or the next dashboard's attach.
const nodeWriteTimeout = 15 * time.Second

func (c *nodeClient) write(b []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dead {
		return
	}
	if d, ok := c.w.(interface{ SetWriteDeadline(time.Time) error }); ok {
		_ = d.SetWriteDeadline(time.Now().Add(nodeWriteTimeout))
	}
	if _, err := c.w.Write(b); err != nil {
		c.dead = true
		go c.stop() // the dashboard reconnects and gets a replay
	}
}

func newNode(cfg NodeConfig, persistent bool) *node {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	n := &node{cfg: cfg, persistent: persistent, instance: newID(), hosted: map[string]*Hosted{}, detached: time.Now()}
	if exe, err := os.Executable(); err == nil {
		if st, err := os.Stat(exe); err == nil {
			n.exe, n.exeStat = exe, st
		}
	}
	n.bridge = &Bridge{Dir: cfg.BridgeDir, NodePath: cfg.NodePath, OnEvent: n.onBridge, Log: cfg.Log}
	return n
}

// start runs the hook relay and the idle reaper until ctx ends.
func (n *node) start(ctx context.Context) {
	if n.cfg.HookListen != "" {
		go n.keepHookRelay(ctx)
	}
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				n.bridge.ReapIfIdle(n.hostedCount(), 2*time.Minute)
			}
		}
	}()
}

func (n *node) hostedCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.hosted)
}

// RunNode serves one dashboard connection until in reaches EOF or ctx
// ends, then stops its sessions (agent-workstream node --no-persist).
func RunNode(ctx context.Context, cfg NodeConfig, in io.Reader, out io.Writer) error {
	n := newNode(cfg, false)
	defer n.bridge.Stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	n.start(ctx)
	return n.serve(ctx, in, &nodeClient{w: out, stop: func() {}})
}

// serve reads one connection's requests until EOF.
func (n *node) serve(ctx context.Context, in io.Reader, c *nodeClient) error {
	defer n.detach(c)
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		var r nodeReq
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			continue
		}
		if r.Op == "bridge" {
			n.handleBridge(r) // in order: a start must reach the bridge before its follow-ups
			continue
		}
		go n.handle(ctx, c, r)
	}
	return sc.Err()
}

func (n *node) detach(c *nodeClient) {
	n.outMu.Lock()
	defer n.outMu.Unlock()
	if n.client == c {
		n.client, n.detached = nil, time.Now()
	}
	c.mu.Lock()
	c.dead = true
	c.mu.Unlock()
}

// attach makes c the dashboard that receives events: it writes the hello
// reply, replays what c missed and switches over in one step, so no event
// is lost or reordered. A previous dashboard connection is ended.
func (n *node) attach(c *nodeClient, id string, h NodeHello, since uint64, instance string) {
	n.outMu.Lock()
	defer n.outMu.Unlock()
	var replay []ringEntry
	if instance == n.instance {
		for _, e := range n.ring {
			if e.seq > since {
				replay = append(replay, e)
			}
		}
		h.Gap = since < n.seq && (len(n.ring) == 0 || n.ring[0].seq > since+1)
	} else {
		replay = n.ring // a new dashboard, or the node restarted: everything kept
		h.Gap = len(n.ring) > 0 && n.ring[0].seq > 1
	}
	h.Seq = n.seq
	n.mu.Lock()
	h.Hosted = h.Hosted[:0]
	for _, x := range n.hosted {
		h.Hosted = append(h.Hosted, *x)
	}
	n.mu.Unlock()
	b, _ := json.Marshal(h)
	out, _ := json.Marshal(nodeMsg{nodeResp: nodeResp{ID: id, OK: true, Result: b}})
	c.write(append(out, '\n'))
	for _, e := range replay {
		c.write(e.b)
	}
	if old := n.client; old != nil && old != c {
		old.mu.Lock()
		old.dead = true
		old.mu.Unlock()
		go old.stop()
	}
	n.client, n.detached = c, time.Time{}
}

// NodeCheck reports this host's capabilities (agent-workstream node --check).
func NodeCheck(ctx context.Context, cfg NodeConfig) NodeHello {
	n := &node{cfg: cfg, hosted: map[string]*Hosted{}}
	n.bridge = &Bridge{Dir: cfg.BridgeDir, NodePath: cfg.NodePath}
	return n.hello(ctx)
}

// send numbers an event, keeps it for replay and passes it to the
// attached dashboard, if any.
func (n *node) send(m nodeMsg) {
	n.outMu.Lock()
	defer n.outMu.Unlock()
	n.sendLocked(m)
}

func (n *node) sendLocked(m nodeMsg) {
	n.seq++
	m.Seq = n.seq
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	b = append(b, '\n')
	n.ring = append(n.ring, ringEntry{seq: n.seq, b: b})
	n.ringBytes += len(b)
	for len(n.ring) > ringMax || (n.ringBytes > ringMaxBytes && len(n.ring) > 1) {
		n.ringBytes -= len(n.ring[0].b)
		n.ring[0] = ringEntry{}
		n.ring = n.ring[1:]
	}
	if n.client != nil {
		n.client.write(b)
	}
}

func (n *node) reply(c *nodeClient, id string, v any, err error) {
	if id == "" {
		return
	}
	m := nodeMsg{nodeResp: nodeResp{ID: id, OK: err == nil}}
	if err != nil {
		m.Error = err.Error()
	} else {
		m.Result, _ = json.Marshal(v)
	}
	b, _ := json.Marshal(m)
	c.write(append(b, '\n'))
}

func (n *node) handle(ctx context.Context, c *nodeClient, r nodeReq) {
	switch r.Op {
	case "hello":
		if r.HookToken != "" {
			n.mu.Lock()
			n.token = r.HookToken
			n.mu.Unlock()
		}
		if r.ID != "" {
			n.attach(c, r.ID, n.hello(ctx), r.Since, r.Instance)
		}
	case "agents":
		v, err := n.agents(ctx, r.Profile)
		n.reply(c, r.ID, v, err)
	case "update":
		// A newer binary was installed: restart into it now if idle.
		n.reply(c, r.ID, map[string]bool{"pending": n.updatePending(), "restarting": n.restartIfUpdated()}, nil)
	case "load":
		n.reply(c, r.ID, ReadHostLoad(n.hostedCount()), nil)
	case "checkdir":
		g, err := n.checkDir(r.Cwd, r.Roots)
		n.reply(c, r.ID, map[string]any{"git": g}, err)
	case "hooks_install", "hooks_uninstall", "hooks_status":
		v, err := n.hooks(r.Op, r.Profile)
		n.reply(c, r.ID, v, err)
	default:
		n.reply(c, r.ID, nil, fmt.Errorf("unknown op %q", r.Op))
	}
}

func (n *node) run(ctx context.Context, timeout time.Duration, env []string, args ...string) ([]byte, error) {
	if n.cfg.ClaudePath == "" {
		return nil, errors.New("claude CLI not found on this host (set AGENT_WORKSTREAM_CLAUDE)")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, n.cfg.ClaudePath, args...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.Output()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("timed out after %s", timeout)
	}
	return out, err
}

func (n *node) hello(ctx context.Context) NodeHello {
	h := NodeHello{Version: n.cfg.Version, OS: runtime.GOOS, Arch: runtime.GOARCH, ClaudePath: n.cfg.ClaudePath, Roots: n.cfg.Roots}
	h.Host, _ = os.Hostname()
	if out, err := n.run(ctx, 5*time.Second, nil, "--version"); err == nil {
		h.ClaudeVersion = strings.TrimSpace(string(out))
	}
	out, err := n.run(ctx, 5*time.Second, nil, "agents", "--help")
	switch {
	case err != nil:
		h.AgentsError = "claude agents unavailable: " + err.Error()
	case !strings.Contains(string(out), "--json"):
		h.AgentsError = "this Claude Code version has no `claude agents --json`"
	default:
		h.AgentsJSON = true
	}
	h.Bridge, h.BridgeReason = n.bridge.Available()
	h.Instance, h.Persistent = n.instance, n.persistent
	h.UpdatePending = n.updatePending()
	h.Load = ReadHostLoad(n.hostedCount())
	n.mu.Lock()
	h.HookListen, h.HookError = n.hookAddr, n.hookErr
	for _, x := range n.hosted {
		h.Hosted = append(h.Hosted, *x)
	}
	n.mu.Unlock()
	return h
}

func profileEnv(profile string) []string {
	if profile == "" {
		return nil
	}
	return []string{"CLAUDE_CONFIG_DIR=" + expandHome(profile)}
}

func (n *node) agents(ctx context.Context, profile string) (any, error) {
	out, err := n.run(ctx, 8*time.Second, profileEnv(profile), "agents", "--json", "--all")
	if err != nil {
		return nil, err
	}
	var entries []agentEntry
	if err := json.Unmarshal(out, &entries); err != nil {
		return nil, fmt.Errorf("unexpected claude agents output: %w", err)
	}
	fillBridgeIDs(entries, profile)
	for i := range entries {
		g := LookupGit(entries[i].Cwd)
		entries[i].Git = &g
	}
	return map[string]any{"entries": entries, "load": ReadHostLoad(n.hostedCount())}, nil
}

// checkDir verifies a working directory against the dashboard's roots and,
// when set, this host's own roots.
func (n *node) checkDir(cwd string, roots []string) (GitInfo, error) {
	if !filepath.IsAbs(cwd) {
		return GitInfo{}, fmt.Errorf("%w: working directory must be an absolute path", ErrNotAllowed)
	}
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		return GitInfo{}, fmt.Errorf("%w: working directory does not exist on this host", ErrNotAllowed)
	}
	if !WithinRoots(cwd, roots) {
		return GitInfo{}, fmt.Errorf("%w: %s is outside the environment's approved roots", ErrNotAllowed, cwd)
	}
	if len(n.cfg.Roots) > 0 && !WithinRoots(cwd, n.cfg.Roots) {
		return GitInfo{}, fmt.Errorf("%w: %s is outside the roots this host allows (agent-workstream node --roots)", ErrNotAllowed, cwd)
	}
	return LookupGit(cwd), nil
}

var bridgeOps = map[string]bool{"start": true, "send": true, "decide": true, "interrupt": true, "close": true, "list": true, "rename": true}

func (n *node) handleBridge(r nodeReq) {
	cmd := r.Cmd
	op, _ := cmd["op"].(string)
	key, _ := cmd["key"].(string)
	failStart := func(err error) {
		n.onBridge(BridgeEvent{Ev: "exited", Key: key, Error: err.Error()})
	}
	if !bridgeOps[op] {
		return
	}
	// The dashboard never chooses binaries or environment variables here.
	delete(cmd, "claudePath")
	delete(cmd, "env")
	if op == "rename" && r.Profile != "" {
		cmd["env"] = map[string]string{"CLAUDE_CONFIG_DIR": expandHome(r.Profile)}
	}
	if op == "start" {
		n.mu.Lock()
		draining := n.draining
		n.mu.Unlock()
		if draining {
			failStart(errors.New("the host's agent-workstream is restarting to apply an update; start the session again in a few seconds"))
			return
		}
		cwd, _ := cmd["cwd"].(string)
		if _, err := n.checkDir(cwd, r.Roots); err != nil {
			failStart(err)
			return
		}
		switch pm, _ := cmd["permissionMode"].(string); pm {
		case "", "default", "acceptEdits", "plan", "auto":
		default:
			failStart(fmt.Errorf("permission mode %q is not allowed", pm))
			return
		}
		if n.cfg.ClaudePath != "" {
			cmd["claudePath"] = n.cfg.ClaudePath
		}
		if r.Profile != "" {
			cmd["env"] = map[string]string{"CLAUDE_CONFIG_DIR": expandHome(r.Profile)}
		}
		resume, _ := cmd["resume"].(string)
		n.mu.Lock()
		n.hosted[key] = &Hosted{Key: key, SessionID: resume, Cwd: cwd, State: "starting"}
		n.mu.Unlock()
	}
	if err := n.bridge.Send(cmd); err != nil {
		if op == "start" {
			failStart(err)
		} else if op == "decide" {
			reqID, _ := cmd["requestId"].(string)
			n.onBridge(BridgeEvent{Ev: "decision_ack", Key: key, RequestID: reqID, Error: err.Error()})
		}
	}
}

func (n *node) onBridge(ev BridgeEvent) {
	if ev.Ev == "list" {
		for i := range ev.Sessions {
			g := LookupGit(ev.Sessions[i].Cwd)
			ev.Sessions[i].Git = &g
		}
	}
	// The session table and the event log change together, so a dashboard
	// attaching in between sees a hosted list that matches its replay.
	n.outMu.Lock()
	defer n.outMu.Unlock()
	switch ev.Ev {
	case "exited":
		n.mu.Lock()
		delete(n.hosted, ev.Key)
		n.mu.Unlock()
	case "bridge_exited":
		n.mu.Lock()
		n.hosted = map[string]*Hosted{}
		n.mu.Unlock()
	default:
		n.mu.Lock()
		if h := n.hosted[ev.Key]; h != nil {
			if ev.SessionID != "" {
				h.SessionID = ev.SessionID
			}
			if ev.State != "" {
				h.State = ev.State
			}
		}
		n.mu.Unlock()
	case "list":
	}
	n.sendLocked(nodeMsg{Bridge: &ev})
}

// ---- hook relay ----

// keepHookRelay listens for hooks, retrying while the port is taken (an
// older node may still hold it until it exits).
func (n *node) keepHookRelay(ctx context.Context) {
	for {
		srv, err := n.listenHooks()
		if err == nil {
			n.mu.Lock()
			n.hookErr = ""
			n.mu.Unlock()
			<-ctx.Done()
			_ = srv.Close()
			return
		}
		n.mu.Lock()
		n.hookErr = err.Error()
		n.mu.Unlock()
		if strings.Contains(err.Error(), "refusing") || strings.Contains(err.Error(), "bad --hook-listen") {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func (n *node) listenHooks() (*http.Server, error) {
	host, _, err := net.SplitHostPort(n.cfg.HookListen)
	if err != nil {
		return nil, fmt.Errorf("bad --hook-listen: %w", err)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, fmt.Errorf("refusing hook relay on %s: loopback only", n.cfg.HookListen)
	}
	ln, err := net.Listen("tcp", n.cfg.HookListen)
	if err != nil {
		return nil, fmt.Errorf("hook relay: %w", err)
	}
	n.mu.Lock()
	n.hookAddr = ln.Addr().String()
	_, port, _ := net.SplitHostPort(n.hookAddr)
	n.mu.Unlock()
	allowed := map[string]bool{"127.0.0.1:" + port: true, "localhost:" + port: true, "[::1]:" + port: true}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+hookcfg.Marker, func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		tok := n.token
		n.mu.Unlock()
		if !allowed[r.Host] {
			http.Error(w, "host not allowed", http.StatusMisdirectedRequest)
			return
		}
		got := legacy.Header(r.Header, "X-Agent-Workstream-Token")
		if tok == "" || subtle.ConstantTimeCompare([]byte(got), []byte(tok)) != 1 {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		var ev HookEvent
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&ev); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		g := LookupGit(ev.Cwd)
		n.send(nodeMsg{Hook: &ev, RC: strings.TrimSpace(r.Header.Get("X-Remote-Control-Session")), Git: &g})
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{}")
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	return srv, nil
}

func (n *node) hooks(op, profile string) (any, error) {
	path := hookcfg.SettingsPath(ClaudeHome(), profile)
	if op == "hooks_status" {
		inst, cnt := hookcfg.Status(path)
		return map[string]any{"installed": inst, "handlers": cnt, "path": path}, nil
	}
	if op == "hooks_uninstall" {
		return map[string]any{"path": path}, hookcfg.Uninstall(path)
	}
	n.mu.Lock()
	addr, tok, herr := n.hookAddr, n.token, n.hookErr
	n.mu.Unlock()
	if addr == "" {
		if herr == "" {
			herr = "the node was started without --hook-listen (set a hook port for this environment)"
		}
		return nil, errors.New("hook relay not available: " + herr)
	}
	if tok == "" {
		return nil, errors.New("hook relay token not set by the dashboard")
	}
	host, _ := os.Hostname()
	_, port, _ := net.SplitHostPort(addr)
	if err := hookcfg.Install(path, hookcfg.Handler("http://127.0.0.1:"+port+hookcfg.Marker, tok, host)); err != nil {
		return nil, err
	}
	return map[string]any{"path": path, "events": hookcfg.Events}, nil
}

// updatePending reports whether the node's binary was replaced since it started.
func (n *node) updatePending() bool {
	if n.exe == "" || n.exeStat == nil {
		return false
	}
	st, err := os.Stat(n.exe)
	return err == nil && !os.SameFile(st, n.exeStat)
}

// restartIfUpdated ends a persistent node whose binary was replaced, once it
// runs no sessions. The dashboard reconnects and starts the new binary.
func (n *node) restartIfUpdated() bool {
	if n.restart == nil || !n.updatePending() {
		return false
	}
	n.mu.Lock()
	if len(n.hosted) > 0 || n.draining {
		n.mu.Unlock()
		return false
	}
	n.draining = true
	n.mu.Unlock()
	n.cfg.Log.Info("node restarting into the updated binary")
	go func() {
		time.Sleep(200 * time.Millisecond) // let the reply go out
		n.restart()
	}()
	return true
}
