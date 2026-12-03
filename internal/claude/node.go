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

	"github.com/egmacke/agent-tracker/internal/hookcfg"
)

// `agent-tracker node` is the helper a dashboard starts on a remote host
// over SSH. It speaks newline-delimited JSON on stdin/stdout and offers a
// fixed set of operations: no general command execution.
//
//	in : {id, op:"hello", hook_token?}
//	     {id, op:"agents", profile?}              claude agents --json --all, with git info
//	     {id, op:"checkdir", cwd, roots}          directory exists and is inside roots
//	     {id, op:"hooks_install"|"hooks_uninstall"|"hooks_status", profile?}
//	     {op:"bridge", cmd, profile?, roots?}     Agent SDK bridge command (see bridge.mjs)
//	out: {id, ok, error?, result?}                reply to a request with an id
//	     {bridge: <bridge event>}                 events from SDK sessions on this host
//	     {hook: <hook event>, rc, git}            hooks relayed from this host's loopback

// NodeConfig configures the remote helper.
type NodeConfig struct {
	ClaudePath string
	NodePath   string
	BridgeDir  string
	Version    string
	Roots      []string // optional: this host's own limit on working directories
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
	AgentsError   string   `json:"agents_error,omitempty"`
	Bridge        bool     `json:"bridge"`
	BridgeReason  string   `json:"bridge_reason,omitempty"`
	Roots         []string `json:"roots,omitempty"`
	HookListen    string   `json:"hook_listen,omitempty"`
	HookError     string   `json:"hook_error,omitempty"`
}

type nodeReq struct {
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
	Bridge *BridgeEvent `json:"bridge,omitempty"`
	Hook   *HookEvent   `json:"hook,omitempty"`
	RC     string       `json:"rc,omitempty"`
	Git    *GitInfo     `json:"git,omitempty"`
}

type node struct {
	cfg    NodeConfig
	bridge *Bridge
	outMu  sync.Mutex
	out    io.Writer

	mu       sync.Mutex
	hosted   map[string]bool
	token    string
	hookAddr string
	hookErr  string
}

// RunNode serves one dashboard connection until in reaches EOF or ctx ends.
func RunNode(ctx context.Context, cfg NodeConfig, in io.Reader, out io.Writer) error {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	n := &node{cfg: cfg, out: out, hosted: map[string]bool{}}
	n.bridge = &Bridge{Dir: cfg.BridgeDir, NodePath: cfg.NodePath, OnEvent: n.onBridge, Log: cfg.Log}
	defer n.bridge.Stop()
	if cfg.HookListen != "" {
		srv, err := n.listenHooks()
		if err != nil {
			n.hookErr = err.Error()
		} else {
			defer srv.Close()
		}
	}
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				n.mu.Lock()
				hosted := len(n.hosted)
				n.mu.Unlock()
				n.bridge.ReapIfIdle(hosted, 2*time.Minute)
			}
		}
	}()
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
		go n.handle(ctx, r)
	}
	return sc.Err()
}

// NodeCheck reports this host's capabilities (agent-tracker node --check).
func NodeCheck(ctx context.Context, cfg NodeConfig) NodeHello {
	n := &node{cfg: cfg, out: io.Discard, hosted: map[string]bool{}}
	n.bridge = &Bridge{Dir: cfg.BridgeDir, NodePath: cfg.NodePath}
	return n.hello(ctx)
}

func (n *node) send(m nodeMsg) {
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	n.outMu.Lock()
	defer n.outMu.Unlock()
	_, _ = n.out.Write(append(b, '\n'))
}

func (n *node) reply(id string, v any, err error) {
	if id == "" {
		return
	}
	if err != nil {
		n.send(nodeMsg{nodeResp: nodeResp{ID: id, Error: err.Error()}})
		return
	}
	b, _ := json.Marshal(v)
	n.send(nodeMsg{nodeResp: nodeResp{ID: id, OK: true, Result: b}})
}

func (n *node) handle(ctx context.Context, r nodeReq) {
	switch r.Op {
	case "hello":
		if r.HookToken != "" {
			n.mu.Lock()
			n.token = r.HookToken
			n.mu.Unlock()
		}
		n.reply(r.ID, n.hello(ctx), nil)
	case "agents":
		v, err := n.agents(ctx, r.Profile)
		n.reply(r.ID, v, err)
	case "checkdir":
		g, err := n.checkDir(r.Cwd, r.Roots)
		n.reply(r.ID, map[string]any{"git": g}, err)
	case "hooks_install", "hooks_uninstall", "hooks_status":
		v, err := n.hooks(r.Op, r.Profile)
		n.reply(r.ID, v, err)
	default:
		n.reply(r.ID, nil, fmt.Errorf("unknown op %q", r.Op))
	}
}

func (n *node) run(ctx context.Context, timeout time.Duration, env []string, args ...string) ([]byte, error) {
	if n.cfg.ClaudePath == "" {
		return nil, errors.New("claude CLI not found on this host (set AGENT_TRACKER_CLAUDE)")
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
	n.mu.Lock()
	h.HookListen, h.HookError = n.hookAddr, n.hookErr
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
	for i := range entries {
		g := LookupGit(entries[i].Cwd)
		entries[i].Git = &g
	}
	return map[string]any{"entries": entries}, nil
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
		return GitInfo{}, fmt.Errorf("%w: %s is outside the roots this host allows (agent-tracker node --roots)", ErrNotAllowed, cwd)
	}
	return LookupGit(cwd), nil
}

var bridgeOps = map[string]bool{"start": true, "send": true, "decide": true, "interrupt": true, "close": true, "list": true}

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
	if op == "start" {
		cwd, _ := cmd["cwd"].(string)
		if _, err := n.checkDir(cwd, r.Roots); err != nil {
			failStart(err)
			return
		}
		switch pm, _ := cmd["permissionMode"].(string); pm {
		case "", "default", "acceptEdits", "plan":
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
		n.mu.Lock()
		n.hosted[key] = true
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
	switch ev.Ev {
	case "exited":
		n.mu.Lock()
		delete(n.hosted, ev.Key)
		n.mu.Unlock()
	case "bridge_exited":
		n.mu.Lock()
		n.hosted = map[string]bool{}
		n.mu.Unlock()
	case "list":
		for i := range ev.Sessions {
			g := LookupGit(ev.Sessions[i].Cwd)
			ev.Sessions[i].Git = &g
		}
	}
	n.send(nodeMsg{Bridge: &ev})
}

// ---- hook relay ----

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
	n.hookAddr = ln.Addr().String()
	_, port, _ := net.SplitHostPort(n.hookAddr)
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
		got := r.Header.Get("X-Agent-Tracker-Token")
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
