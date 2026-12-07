package claude

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

// Remote hosts over SSH. The dashboard runs `agent-workstream node` on the
// host through the system ssh client, so authentication, host-key checking
// and encryption are SSH's, and ~/.ssh/config (aliases, ProxyJump, keys)
// applies. The node only offers fixed operations; it is not a shell.

var (
	reSSHHost  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._:%-]{0,252}$`)
	reSSHUser  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,63}$`)
	reSSHPath  = regexp.MustCompile(`^(~/|/)[A-Za-z0-9._/@+-]{1,250}$`)
	reSSHJump  = regexp.MustCompile(`^([A-Za-z0-9_][A-Za-z0-9._-]{0,63}@)?[A-Za-z0-9_][A-Za-z0-9._%-]{0,252}(:[0-9]{1,5})?$`)
	reSSHCmd   = regexp.MustCompile(`^(~/|/)?[A-Za-z0-9._/-]{1,200}$`)
	errClosed  = errors.New("remote environment removed")
	defaultCmd = "~/.local/bin/agent-workstream"
)

// ValidateSSH checks an SSH target supplied from the browser. Values become
// ssh arguments and part of the remote command line, so only plain
// characters are accepted; richer setups belong in ~/.ssh/config.
func ValidateSSH(t *core.SSHTarget) error {
	if t == nil {
		return errors.New("ssh environment needs an ssh target")
	}
	t.Host, t.User, t.IdentityFile = strings.TrimSpace(t.Host), strings.TrimSpace(t.User), strings.TrimSpace(t.IdentityFile)
	t.ProxyJump, t.Command = strings.TrimSpace(t.ProxyJump), strings.TrimSpace(t.Command)
	if !reSSHHost.MatchString(t.Host) {
		return errors.New("ssh host: use a hostname, IP address or ~/.ssh/config alias")
	}
	if t.User != "" && !reSSHUser.MatchString(t.User) {
		return errors.New("ssh user: letters, digits, '.', '_' or '-' only")
	}
	if t.Port < 0 || t.Port > 65535 {
		return errors.New("ssh port out of range")
	}
	if t.IdentityFile != "" && (!reSSHPath.MatchString(t.IdentityFile) || strings.Contains(t.IdentityFile, "..")) {
		return errors.New("identity file: an absolute or ~/ path")
	}
	if t.ProxyJump != "" {
		for _, j := range strings.Split(t.ProxyJump, ",") {
			if !reSSHJump.MatchString(strings.TrimSpace(j)) {
				return errors.New("proxy jump: [user@]host[:port], comma-separated")
			}
		}
	}
	switch t.HostKeyPolicy {
	case "", "strict", "accept-new":
	default:
		return errors.New("host key policy must be strict or accept-new")
	}
	if t.Command != "" && (!reSSHCmd.MatchString(t.Command) || strings.Contains(t.Command, "..")) {
		return errors.New("remote command: path to agent-workstream on the host")
	}
	if t.HookPort != 0 && (t.HookPort < 1024 || t.HookPort > 65535) {
		return errors.New("hook port must be 1024-65535 (or 0 to disable the relay)")
	}
	return nil
}

// SSHArgs builds the ssh argument list. Options given here take precedence
// over ~/.ssh/config, so forwarding stays off whatever the config says.
func SSHArgs(t core.SSHTarget, remote ...string) []string {
	policy := "yes"
	if t.HostKeyPolicy == "accept-new" {
		policy = "accept-new"
	}
	a := []string{"-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=" + policy, "-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=3", "-o", "ClearAllForwardings=yes",
		"-o", "ForwardAgent=no", "-o", "ForwardX11=no", "-o", "PermitLocalCommand=no", "-o", "RequestTTY=no"}
	if t.Port > 0 {
		a = append(a, "-p", strconv.Itoa(t.Port))
	}
	if t.User != "" {
		a = append(a, "-l", t.User)
	}
	if t.IdentityFile != "" {
		a = append(a, "-i", expandHome(t.IdentityFile), "-o", "IdentitiesOnly=yes")
	}
	if t.ProxyJump != "" {
		a = append(a, "-J", t.ProxyJump)
	}
	a = append(a, "--", t.Host)
	return append(a, remote...)
}

// NodeCommand is the remote command line for the node helper. client
// names the dashboard environment, so two environments (or dashboards)
// reaching one host get separate nodes instead of taking turns.
func NodeCommand(t core.SSHTarget, client string) []string {
	c := []string{firstNonEmpty(t.Command, defaultCmd), "node"}
	if client != "" {
		c = append(c, "--client", client)
	}
	if t.NoPersist {
		c = append(c, "--no-persist")
	}
	if t.HookPort > 0 {
		c = append(c, "--hook-listen", "127.0.0.1:"+strconv.Itoa(t.HookPort))
	}
	return c
}

// SSHDest is a display form of the target.
func SSHDest(t core.SSHTarget) string {
	d := t.Host
	if t.User != "" {
		d = t.User + "@" + d
	}
	if t.Port > 0 {
		d += ":" + strconv.Itoa(t.Port)
	}
	if t.ProxyJump != "" {
		d += " via " + t.ProxyJump
	}
	return d
}

// RemoteStatus is shown in settings and diagnostics.
type RemoteStatus struct {
	Env         string     `json:"env"`
	Kind        string     `json:"kind"` // ssh | peer
	Name        string     `json:"name"`
	Target      string     `json:"target"`
	Connected   bool       `json:"connected"`
	Host        string     `json:"host,omitempty"`
	Error       string     `json:"error,omitempty"`
	LastOK      *time.Time `json:"last_ok,omitempty"`
	RetryAt     *time.Time `json:"retry_at,omitempty"`
	Hello       *NodeHello `json:"hello,omitempty"`
	Control     bool       `json:"control"`
	Fingerprint string     `json:"fingerprint,omitempty"`
	// SSH: sessions keep running on the host while the connection is down.
	Persistent   bool       `json:"persistent,omitempty"`
	Reconnecting bool       `json:"reconnecting,omitempty"`
	DownSince    *time.Time `json:"down_since,omitempty"`
	// Install is the latest install or update of agent-workstream on the host.
	Install *InstallStatus `json:"install,omitempty"`
	// Load is the host's capacity, refreshed with each poll.
	Load *HostLoad `json:"load,omitempty"`
	// AutoInstall: the dashboard installs and updates agent-workstream itself.
	AutoInstall bool `json:"auto_install,omitempty"`
}

type sshRunner struct {
	envID   string
	target  core.SSHTarget
	sig     string
	sshPath string
	token   string
	log     *slog.Logger
	onEvent func(BridgeEvent)
	onHook  func(HookEvent, string, *GitInfo)
	// onUp runs after every (re)connect, with the node instance seen
	// before (empty the first time).
	onUp   func(prevInstance string, h NodeHello)
	onDown func()
	onFail func(error) // a connection attempt failed
	// onHello runs on the reader before the replay that follows the hello
	// is applied, so sessions are re-adopted before their events arrive.
	onHello func(prevInstance string, h NodeHello)

	mu         sync.Mutex
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	pending    map[string]chan nodeResp
	hello      *NodeHello
	err        string
	stderr     []string
	connecting chan struct{}
	nextTry    time.Time
	backoff    time.Duration
	lastOK     time.Time
	historyAt  time.Time
	closed     bool
	seq        int

	instance   string    // node instance of the current/last connection
	lastSeq    uint64    // last event applied from that instance
	helloID    string    // request id of the hello on the current connection
	persistent bool      // the node keeps sessions across connections
	downSince  time.Time // when the connection was lost (zero while up)
	retrying   bool      // a reconnect timer is pending

	load         *HostLoad     // from the latest poll
	install      InstallStatus // latest install or update of the host
	installTried time.Time     // when the last one started
}

// Reconnect back-off: quick at first (a blip), at most every 30s.
const (
	retryFirst = time.Second
	retryMax   = 30 * time.Second
)

func jitter(d time.Duration) time.Duration {
	return d - d/5 + time.Duration(rand.Int64N(int64(d)/5*2+1))
}

func sshSig(t core.SSHTarget) string { b, _ := json.Marshal(t); return string(b) }

// client identifies this dashboard environment to the host, without
// revealing the relay token it is derived from.
func (r *sshRunner) client() string {
	if r.token == "" {
		return ""
	}
	h := sha256.Sum256([]byte("client:" + r.token))
	return hex.EncodeToString(h[:6])
}

func (r *sshRunner) connected() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cmd != nil && r.hello != nil
}

// Running reports whether SDK sessions hosted on this host can be reached.
func (r *sshRunner) Running() bool { return r.connected() }

func (r *sshRunner) Host() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hello != nil && r.hello.Host != "" {
		return r.hello.Host
	}
	return r.target.Host
}

func (r *sshRunner) Status() RemoteStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := RemoteStatus{Env: r.envID, Kind: "ssh", Name: r.envID, Target: SSHDest(r.target), Connected: r.cmd != nil && r.hello != nil, Error: r.err, Hello: r.hello, Control: true,
		Persistent: r.persistent, Reconnecting: r.retrying, Load: r.load, AutoInstall: !r.target.NoAutoInstall}
	if r.install.At != nil {
		in := r.install
		in.Steps = append([]string(nil), in.Steps...)
		st.Install = &in
	}
	if !r.downSince.IsZero() {
		t := r.downSince
		st.DownSince = &t
	}
	if r.hello != nil {
		st.Host = r.hello.Host
	}
	if !r.lastOK.IsZero() {
		t := r.lastOK
		st.LastOK = &t
	}
	if !st.Connected && r.nextTry.After(time.Now()) {
		t := r.nextTry
		st.RetryAt = &t
	}
	return st
}

// ensure connects if needed. Failed attempts back off from 1s to 30s and
// are retried in the background; force skips the wait (an explicit "Test
// connection").
func (r *sshRunner) ensure(ctx context.Context, force bool) error {
	for {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return errClosed
		}
		if r.cmd != nil && r.hello != nil {
			r.mu.Unlock()
			return nil
		}
		if ch := r.connecting; ch != nil {
			r.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if !force && time.Now().Before(r.nextTry) {
			err := fmt.Errorf("%s unreachable (next attempt %s): %s", SSHDest(r.target), r.nextTry.Format("15:04:05"), r.err)
			r.mu.Unlock()
			r.scheduleRetry()
			return err
		}
		ch := make(chan struct{})
		r.connecting = ch
		r.mu.Unlock()
		err := r.connect()
		r.mu.Lock()
		r.connecting = nil
		close(ch)
		if err != nil {
			r.err = err.Error()
			if r.backoff == 0 {
				r.backoff = retryFirst
			} else if r.backoff < retryMax {
				r.backoff = min(r.backoff*2, retryMax)
			}
			r.nextTry = time.Now().Add(jitter(r.backoff))
		} else {
			r.err, r.backoff, r.nextTry, r.downSince = "", 0, time.Time{}, time.Time{}
		}
		r.mu.Unlock()
		if err != nil {
			if r.onFail != nil {
				go r.onFail(err)
			}
			r.scheduleRetry()
		}
		return err
	}
}

func (r *sshRunner) connect() error {
	if r.sshPath == "" {
		return errors.New("ssh client not found (set AGENT_WORKSTREAM_SSH)")
	}
	cmd := exec.Command(r.sshPath, SSHArgs(r.target, NodeCommand(r.target, r.client())...)...)
	cmd.SysProcAttr = childAttr()
	in, err1 := cmd.StdinPipe()
	out, err2 := cmd.StdoutPipe()
	errp, err3 := cmd.StderrPipe()
	if err := errors.Join(err1, err2, err3); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	r.mu.Lock()
	r.cmd, r.stdin, r.pending, r.hello, r.stderr = cmd, in, map[string]chan nodeResp{}, nil, nil
	prevInstance, since := r.instance, r.lastSeq
	r.mu.Unlock()
	errDone := make(chan struct{})
	go r.readStderr(errp, errDone)
	go r.read(cmd, out, errDone)

	// since/instance ask a persistent node to replay what we missed.
	res, err := r.call(context.Background(), map[string]any{"op": "hello", "hook_token": r.token, "since": since, "instance": prevInstance}, 30*time.Second)
	if err == nil {
		var h NodeHello
		if err = json.Unmarshal(res, &h); err == nil {
			r.mu.Lock()
			closed := r.closed
			if r.cmd == cmd && !closed {
				r.hello, r.lastOK, r.persistent = &h, time.Now(), h.Persistent
			}
			r.mu.Unlock()
			if closed {
				// Removed while connecting: Close saw no connection to end.
				_ = in.Close()
				_ = cmd.Process.Kill()
				return errClosed
			}
			r.log.Info("remote host connected", "env", r.envID, "host", h.Host, "claude", h.ClaudeVersion, "persistent", h.Persistent,
				"restarted", prevInstance != "" && h.Instance != prevInstance, "replay_gap", h.Gap)
			if r.onUp != nil {
				go r.onUp(prevInstance, h)
			}
			return nil
		}
	}
	_ = in.Close()
	_ = cmd.Process.Kill()
	<-errDone
	if tail := r.stderrTail(); tail != "" {
		return fmt.Errorf("ssh %s: %s", SSHDest(r.target), tail)
	}
	return fmt.Errorf("ssh %s: %w", SSHDest(r.target), err)
}

func (r *sshRunner) readStderr(rd io.Reader, done chan struct{}) {
	defer close(done)
	sc := bufio.NewScanner(rd)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "" {
			continue
		}
		r.mu.Lock()
		r.stderr = append(r.stderr, Truncate(l, 300))
		if len(r.stderr) > 8 {
			r.stderr = r.stderr[len(r.stderr)-8:]
		}
		r.mu.Unlock()
	}
}

func (r *sshRunner) stderrTail() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.stderr) == 0 {
		return ""
	}
	return strings.Join(r.stderr[max(0, len(r.stderr)-3):], " · ")
}

func (r *sshRunner) read(cmd *exec.Cmd, out io.Reader, errDone chan struct{}) {
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		var m nodeMsg
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if m.Seq > 0 {
			// Replayed events overlap what was applied before a drop.
			r.mu.Lock()
			dup := m.Seq <= r.lastSeq
			if !dup {
				r.lastSeq = m.Seq
			}
			r.mu.Unlock()
			if dup {
				continue
			}
		}
		switch {
		case m.ID != "":
			r.mu.Lock()
			var hello *NodeHello
			prev := r.instance
			if m.ID == r.helloID && m.OK {
				// Switch instance before the replay that follows is read:
				// a restarted node numbers its events from 1 again.
				var h NodeHello
				if json.Unmarshal(m.Result, &h) == nil {
					hello = &h
					if h.Instance != r.instance {
						r.instance, r.lastSeq = h.Instance, 0
					}
				}
			}
			ch := r.pending[m.ID]
			delete(r.pending, m.ID)
			r.mu.Unlock()
			if hello != nil && r.onHello != nil {
				r.onHello(prev, *hello)
			}
			if ch != nil {
				ch <- m.nodeResp
			}
		case m.Bridge != nil:
			r.onEvent(*m.Bridge)
		case m.Hook != nil:
			r.onHook(*m.Hook, m.RC, m.Git)
		}
	}
	_ = cmd.Wait()
	<-errDone
	tail := r.stderrTail()
	r.mu.Lock()
	wasUp := r.hello != nil
	persistent := r.persistent
	if r.cmd == cmd {
		for _, ch := range r.pending {
			ch <- nodeResp{Error: "connection closed"}
		}
		r.cmd, r.stdin, r.pending, r.hello = nil, nil, nil, nil
		if wasUp {
			r.err = "connection lost"
			if tail != "" {
				r.err += ": " + tail
			}
			r.backoff, r.downSince = retryFirst, time.Now()
			r.nextTry = time.Now().Add(jitter(r.backoff))
		}
	} else {
		wasUp = false
	}
	closed := r.closed
	r.mu.Unlock()
	if !wasUp {
		return
	}
	r.log.Warn("remote host disconnected", "env", r.envID, "err", tail, "sessions_kept", persistent)
	if !persistent {
		// The node ended with the connection, and its sessions with it.
		r.onEvent(BridgeEvent{Ev: "bridge_exited"})
	}
	if r.onDown != nil {
		r.onDown()
	}
	if !closed {
		r.scheduleRetry()
	}
}

// scheduleRetry reconnects in the background until it succeeds or the
// environment is removed.
func (r *sshRunner) scheduleRetry() {
	r.mu.Lock()
	if r.retrying || r.closed || (r.cmd != nil && r.hello != nil) {
		r.mu.Unlock()
		return
	}
	r.retrying = true
	wait := time.Until(r.nextTry)
	r.mu.Unlock()
	time.AfterFunc(max(wait, 10*time.Millisecond), func() {
		r.mu.Lock()
		r.retrying = false
		r.mu.Unlock()
		_ = r.ensure(context.Background(), false) // schedules the next try on failure
	})
}

func (r *sshRunner) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stdin == nil {
		return errors.New("not connected")
	}
	_, err = r.stdin.Write(append(b, '\n'))
	return err
}

// call sends one request and waits for its reply.
func (r *sshRunner) call(ctx context.Context, req map[string]any, timeout time.Duration) (json.RawMessage, error) {
	ch := make(chan nodeResp, 1)
	r.mu.Lock()
	if r.pending == nil {
		r.mu.Unlock()
		return nil, errors.New("not connected")
	}
	r.seq++
	id := "r" + strconv.Itoa(r.seq)
	r.pending[id] = ch
	if req["op"] == "hello" {
		r.helloID = id
	}
	r.mu.Unlock()
	req["id"] = id
	if err := r.write(req); err != nil {
		return nil, err
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case resp := <-ch:
		if !resp.OK {
			return nil, remoteErr(resp.Error)
		}
		return resp.Result, nil
	case <-t.C:
	case <-ctx.Done():
	}
	r.mu.Lock()
	delete(r.pending, id)
	r.mu.Unlock()
	return nil, fmt.Errorf("no reply from %s within %s", SSHDest(r.target), timeout)
}

// remoteErr keeps error classes (not allowed, conflict, ...) across the connection.
func remoteErr(msg string) error {
	for _, e := range []error{ErrNotAllowed, ErrConflict, ErrExpired, ErrUnsupported} {
		if strings.HasPrefix(msg, e.Error()+": ") {
			return fmt.Errorf("%w: %s", e, strings.TrimPrefix(msg, e.Error()+": "))
		}
	}
	return errors.New(msg)
}

// Call connects if needed and runs one request.
func (r *sshRunner) Call(ctx context.Context, req map[string]any, timeout time.Duration) (json.RawMessage, error) {
	if err := r.ensure(ctx, false); err != nil {
		return nil, err
	}
	return r.call(ctx, req, timeout)
}

// Send forwards an Agent SDK bridge command to the host.
func (r *sshRunner) Send(cmd map[string]any, profile string, roots []string) error {
	if err := r.ensure(context.Background(), false); err != nil {
		return err
	}
	return r.write(map[string]any{"op": "bridge", "cmd": cmd, "profile": profile, "roots": roots})
}

// Close disconnects for good; the node stops its SDK sessions on EOF.
func (r *sshRunner) Close() {
	r.mu.Lock()
	r.closed = true
	in, cmd := r.stdin, r.cmd
	r.mu.Unlock()
	if in != nil {
		_ = in.Close()
	}
	if cmd != nil && cmd.Process != nil {
		p := cmd.Process
		time.AfterFunc(3*time.Second, func() { _ = p.Kill() })
	}
}
