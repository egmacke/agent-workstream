package claude

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// BridgeEvent is one line emitted by bridge.mjs.
type BridgeEvent struct {
	Ev            string          `json:"ev"`
	Key           string          `json:"key"`
	ReqID         string          `json:"reqId"`
	SessionID     string          `json:"sessionId"`
	Cwd           string          `json:"cwd"`
	Model         string          `json:"model"`
	ClaudeVersion string          `json:"claudeVersion"`
	SDKVersion    string          `json:"sdkVersion"`
	State         string          `json:"state"`
	Kind          string          `json:"kind"`
	Text          string          `json:"text"`
	RequestID     string          `json:"requestId"`
	ToolName      string          `json:"toolName"`
	Input         json.RawMessage `json:"input"`
	Reason        string          `json:"reason"`
	OK            bool            `json:"ok"`
	Error         string          `json:"error"`
	Subtype       string          `json:"subtype"`
	IsError       bool            `json:"isError"`
	CostUSD       float64         `json:"costUsd"`
	Sessions      []HistoryEntry  `json:"sessions"`
}

type HistoryEntry struct {
	SessionID    string `json:"sessionId"`
	Summary      string `json:"summary"`
	LastModified int64  `json:"lastModified"`
	Cwd          string `json:"cwd"`
	GitBranch    string `json:"gitBranch"`
	CustomTitle  string `json:"customTitle"`
	// Git is filled in by `agent-workstream node` for sessions on a remote host.
	Git *GitInfo `json:"git,omitempty"`
}

// Bridge manages the on-demand Node child process that hosts SDK sessions.
type Bridge struct {
	Dir      string // directory containing bridge.mjs and node_modules
	NodePath string
	OnEvent  func(BridgeEvent)
	Log      *slog.Logger

	mu       sync.Mutex
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	ready    chan struct{}
	version  string
	lastUse  time.Time
	launches int
	cpu      time.Duration
}

var ErrBridgeUnavailable = errors.New("Claude Agent SDK bridge not installed")

// Available reports whether the bridge can be started, and why not.
func (b *Bridge) Available() (bool, string) {
	if b.NodePath == "" {
		return false, "node not found (set AGENT_WORKSTREAM_NODE)"
	}
	if _, err := os.Stat(filepath.Join(b.Dir, "node_modules", "@anthropic-ai", "claude-agent-sdk")); err != nil {
		return false, "Agent SDK not installed in " + b.Dir + " (run install.sh)"
	}
	return true, ""
}

func (b *Bridge) ensure() error {
	b.mu.Lock()
	// A reaped bridge (stdin closed) is still exiting: wait for it, then
	// start a new one, rather than sending to it.
	for deadline := time.Now().Add(5 * time.Second); b.cmd != nil && b.stdin == nil && time.Now().Before(deadline); {
		b.mu.Unlock()
		time.Sleep(25 * time.Millisecond)
		b.mu.Lock()
	}
	b.lastUse = time.Now()
	if b.cmd != nil {
		ready := b.ready
		b.mu.Unlock()
		return b.wait(ready)
	}
	if ok, why := b.Available(); !ok {
		b.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrBridgeUnavailable, why)
	}
	cmd := exec.Command(b.NodePath, filepath.Join(b.Dir, "bridge.mjs"))
	cmd.Dir = b.Dir
	cmd.Env = os.Environ()
	in, err1 := cmd.StdinPipe()
	outp, err2 := cmd.StdoutPipe()
	if err := errors.Join(err1, err2); err != nil {
		b.mu.Unlock()
		return err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		b.mu.Unlock()
		return err
	}
	b.launches++
	b.cmd, b.stdin = cmd, in
	ready := make(chan struct{})
	b.ready = ready
	b.mu.Unlock()
	go b.read(cmd, outp, ready)
	return b.wait(ready)
}

func (b *Bridge) wait(ready chan struct{}) error {
	select {
	case <-ready:
	case <-time.After(20 * time.Second):
		return errors.New("bridge did not become ready")
	}
	if !b.Running() {
		return errors.New("bridge exited during startup")
	}
	return nil
}

func (b *Bridge) read(cmd *exec.Cmd, outp io.Reader, ready chan struct{}) {
	sc := bufio.NewScanner(outp)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	once := sync.Once{}
	for sc.Scan() {
		var ev BridgeEvent
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		if ev.Ev == "ready" {
			b.mu.Lock()
			b.version = ev.SDKVersion
			b.mu.Unlock()
			once.Do(func() { close(ready) })
			continue
		}
		if b.OnEvent != nil {
			b.OnEvent(ev)
		}
	}
	_ = cmd.Wait()
	b.mu.Lock()
	if cmd.ProcessState != nil {
		b.cpu += cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	}
	if b.cmd == cmd {
		b.cmd, b.stdin = nil, nil
	}
	b.mu.Unlock()
	once.Do(func() { close(ready) })
	if b.OnEvent != nil {
		b.OnEvent(BridgeEvent{Ev: "bridge_exited"})
	}
}

// Send writes one command to the bridge, starting it if needed.
func (b *Bridge) Send(cmd map[string]any) error {
	if err := b.ensure(); err != nil {
		return err
	}
	line, _ := json.Marshal(cmd)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stdin == nil {
		return errors.New("bridge not running")
	}
	b.lastUse = time.Now()
	_, err := b.stdin.Write(append(line, '\n'))
	return err
}

func (b *Bridge) Running() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cmd != nil
}

// Stats reports process-launch overhead for the performance report.
func (b *Bridge) Stats() (launches int, cpu time.Duration, rssKB int64, version string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cmd != nil && b.cmd.Process != nil {
		rssKB = procRSSKB(b.cmd.Process.Pid)
	}
	return b.launches, b.cpu, rssKB, b.version
}

// ReapIfIdle stops the bridge after idle when it hosts no sessions.
func (b *Bridge) ReapIfIdle(hosted int, idle time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cmd != nil && hosted == 0 && time.Since(b.lastUse) > idle {
		_ = b.stdin.Close() // bridge exits on stdin close
		b.stdin = nil
	}
}

// Stop terminates the bridge (used on shutdown).
func (b *Bridge) Stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stdin != nil {
		_ = b.stdin.Close()
	}
}

func procRSSKB(pid int) int64 {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	var kb int64
	for _, line := range splitLines(string(b)) {
		if n, _ := fmt.Sscanf(line, "VmRSS: %d kB", &kb); n == 1 {
			return kb
		}
	}
	return 0
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}
