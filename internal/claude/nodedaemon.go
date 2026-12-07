package claude

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// The persistent node: `agent-workstream node` (run by ssh) attaches to a
// long-lived node process owned by the same user, starting it if needed,
// and copies the connection through. The two talk over a unix socket in a
// directory only that user can open; the node also checks the peer's uid.

// DaemonConfig bounds how long a node lives without a dashboard.
type DaemonConfig struct {
	Socket string
	// IdleExit: with no dashboard attached and no sessions running, exit
	// after this long (default 10 minutes).
	IdleExit time.Duration
	// DetachedLimit: with no dashboard attached for this long, stop any
	// sessions still running and exit (default 24 hours), so agents do not
	// run unwatched forever.
	DetachedLimit time.Duration
}

// NodeSocket returns the socket path for a node configuration. Different
// roots or hook ports get separate nodes. The version is left out: a newer
// binary attaches to the running node, which keeps its sessions and
// restarts into the new binary once none run (see restartIfUpdated).
func NodeSocket(cfg NodeConfig) (string, error) {
	dir, err := nodeRuntimeDir()
	if err != nil {
		return "", err
	}
	h := sha256.Sum256([]byte(strings.Join([]string{cfg.Client, cfg.ClaudePath, cfg.BridgeDir, cfg.HookListen, strings.Join(cfg.Roots, "\x00")}, "\x01")))
	return filepath.Join(dir, "node-"+hex.EncodeToString(h[:6])+".sock"), nil
}

// nodeRuntimeDir is $XDG_STATE_HOME/agent-workstream/run (~/.local/state by
// default), or a per-user directory under the temp dir when that path is
// too long for a unix socket. It is created 0700 and checked to be ours.
// $XDG_RUNTIME_DIR is not used: systemd-logind removes it when the user's
// last login ends, which would orphan a node that outlives the connection.
func nodeRuntimeDir() (string, error) {
	dir := ""
	if base := os.Getenv("XDG_STATE_HOME"); base != "" {
		dir = filepath.Join(base, "agent-workstream", "run")
	} else if h, err := os.UserHomeDir(); err == nil {
		dir = filepath.Join(h, ".local", "state", "agent-workstream", "run")
	}
	// sun_path holds 104-108 bytes; leave room for "/node-<12 hex>.sock.lock".
	if dir == "" || len(dir) > 80 {
		dir = filepath.Join(os.TempDir(), fmt.Sprintf("agent-workstream-%d", os.Getuid()))
	} else if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && int(sys.Uid) != os.Getuid() {
		return "", fmt.Errorf("%s belongs to another user", dir)
	}
	if st.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// RunNodeDaemon serves dashboards on a unix socket until it is idle or
// ctx ends. A second daemon for the same socket exits at once.
func RunNodeDaemon(ctx context.Context, cfg NodeConfig, dc DaemonConfig) error {
	if dc.IdleExit <= 0 {
		dc.IdleExit = 10 * time.Minute
	}
	if dc.DetachedLimit <= 0 {
		dc.DetachedLimit = 24 * time.Hour
	}
	lock, err := os.OpenFile(dc.Socket+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil // another node serves this socket
	}
	_ = os.Remove(dc.Socket) // left by a node that crashed
	old := syscall.Umask(0o177)
	ln, err := net.Listen("unix", dc.Socket)
	syscall.Umask(old)
	if err != nil {
		return err
	}
	defer os.Remove(dc.Socket)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	n := newNode(cfg, true)
	n.restart = cancel
	defer n.bridge.Stop()
	n.start(ctx)
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	go func() {
		t := time.NewTicker(min(30*time.Second, dc.IdleExit/2, dc.DetachedLimit/2))
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if n.restartIfUpdated() {
				return
			}
			n.outMu.Lock()
			since := n.detached
			n.outMu.Unlock()
			if since.IsZero() {
				continue
			}
			idle := time.Since(since)
			if hosted := n.hostedCount(); (hosted == 0 && idle > dc.IdleExit) || idle > dc.DetachedLimit {
				cfg.Log.Info("node exiting", "detached_for", idle.Round(time.Second), "sessions_stopped", hosted)
				cancel()
				return
			}
		}
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if err := checkPeerUID(conn); err != nil {
			cfg.Log.Warn("refused node connection", "err", err)
			_ = conn.Close()
			continue
		}
		go func() {
			defer conn.Close()
			_ = n.serve(ctx, conn, &nodeClient{w: conn, stop: func() { _ = conn.Close() }})
		}()
	}
}

// NodeAttach connects stdin/stdout (the ssh session) to the user's
// persistent node, starting it with spawn if it is not running.
func NodeAttach(ctx context.Context, socket string, spawn func() error, in io.Reader, out io.Writer) error {
	conn, err := net.Dial("unix", socket)
	if err != nil {
		if err := spawn(); err != nil {
			return fmt.Errorf("starting the node: %w", err)
		}
		deadline := time.Now().Add(15 * time.Second)
		for {
			if conn, err = net.Dial("unix", socket); err == nil {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("the node did not start (see %s.log): %w", socket, err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	defer conn.Close()
	go func() {
		_, _ = io.Copy(conn, in)
		if uc, ok := conn.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
	}()
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(out, conn)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return nil
	}
}

// SpawnNodeDaemon starts `exe args...` detached from the ssh session (new
// session, no terminal), logging to socket+".log".
func SpawnNodeDaemon(exe string, args []string, socket string) error {
	logf, err := os.OpenFile(socket+".log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	if st, err := logf.Stat(); err == nil && st.Size() > 4<<20 {
		_ = logf.Truncate(0)
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
