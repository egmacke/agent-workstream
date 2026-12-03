package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/egmacke/agent-tracker/internal/claude"
	"github.com/egmacke/agent-tracker/internal/core"
)

// nodeCmd runs the remote helper a dashboard starts over SSH. stdout
// carries the protocol, so diagnostics go to stderr.
func nodeCmd(args []string) int {
	fs := flag.NewFlagSet("node", flag.ExitOnError)
	roots := fs.String("roots", os.Getenv("AGENT_TRACKER_NODE_ROOTS"), "comma-separated directories this host allows sessions in, on top of the dashboard's own roots (recommended in a forced command)")
	hook := fs.String("hook-listen", os.Getenv("AGENT_TRACKER_NODE_HOOKS"), "loopback address that receives Claude hooks on this host and relays them to the dashboard, e.g. 127.0.0.1:7789")
	check := fs.Bool("check", false, "print this host's capabilities as JSON and exit")
	noPersist := fs.Bool("no-persist", os.Getenv("AGENT_TRACKER_NODE_PERSIST") == "0", "serve only this connection: sessions stop when it drops (default: a per-user node keeps them running and the dashboard re-attaches)")
	daemon := fs.Bool("daemon", false, "run the persistent node (started automatically)")
	socket := fs.String("socket", "", "persistent node socket (with --daemon)")
	idle := fs.Duration("idle-exit", 10*time.Minute, "persistent node: exit after this long with no dashboard and no sessions")
	limit := fs.Duration("detached-limit", 24*time.Hour, "persistent node: after this long with no dashboard, stop running sessions and exit")
	_ = fs.Parse(args)
	p := defaultPaths()
	cfg := claude.NodeConfig{ClaudePath: claudePath(), NodePath: nodePath(), BridgeDir: p["bridge"], Version: version, HookListen: *hook,
		Log: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))}
	for _, r := range strings.Split(*roots, ",") {
		if r = strings.TrimSpace(r); r != "" {
			cfg.Roots = append(cfg.Roots, r)
		}
	}
	if *check {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		b, _ := json.MarshalIndent(claude.NodeCheck(ctx, cfg), "", "  ")
		fmt.Println(string(b))
		return 0
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if *daemon {
		signal.Ignore(syscall.SIGHUP)
		cfg.Log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
		if *socket == "" {
			fmt.Fprintln(os.Stderr, "agent-tracker node: --daemon needs --socket")
			return 2
		}
		if err := claude.RunNodeDaemon(ctx, cfg, claude.DaemonConfig{Socket: *socket, IdleExit: *idle, DetachedLimit: *limit}); err != nil {
			fmt.Fprintln(os.Stderr, "agent-tracker node:", err)
			return 1
		}
		return 0
	}
	if !*noPersist {
		sock, err := claude.NodeSocket(cfg)
		exe, err2 := os.Executable()
		if err == nil && err2 == nil {
			spawn := func() error {
				a := []string{"node", "--daemon", "--socket", sock, "--idle-exit", idle.String(), "--detached-limit", limit.String()}
				if *roots != "" {
					a = append(a, "--roots", *roots)
				}
				if *hook != "" {
					a = append(a, "--hook-listen", *hook)
				}
				return claude.SpawnNodeDaemon(exe, a, sock)
			}
			if err := claude.NodeAttach(ctx, sock, spawn, os.Stdin, os.Stdout); err != nil {
				fmt.Fprintln(os.Stderr, "agent-tracker node:", err)
				return 1
			}
			return 0
		}
		// No private runtime directory: serve this connection only.
		fmt.Fprintln(os.Stderr, "agent-tracker node: persistent node unavailable:", errors.Join(err, err2))
	}
	if err := claude.RunNode(ctx, cfg, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "agent-tracker node:", err)
		return 1
	}
	return 0
}

// remoteCmd installs the node helper on a host over SSH.
func remoteCmd(args []string) int {
	if len(args) == 0 || args[0] != "setup" {
		fmt.Fprintln(os.Stderr, "usage: agent-tracker remote setup [-p port] [-l user] [-i key] [-J jump] [--accept-new] [--binary path] [--no-bridge] <host>")
		return 2
	}
	fs := flag.NewFlagSet("remote setup", flag.ExitOnError)
	var t core.SSHTarget
	fs.IntVar(&t.Port, "p", 0, "ssh port")
	fs.StringVar(&t.User, "l", "", "ssh login name")
	fs.StringVar(&t.IdentityFile, "i", "", "ssh private key")
	fs.StringVar(&t.ProxyJump, "J", "", "ssh jump host(s)")
	acceptNew := fs.Bool("accept-new", false, "add the host key to known_hosts if the host is new (default: it must already be known)")
	binary := fs.String("binary", "", "agent-tracker binary to copy (default: this executable; use a cross-compiled one for another OS/arch)")
	noBridge := fs.Bool("no-bridge", false, "skip the Agent SDK bridge (discovery only: no sessions started from the dashboard)")
	_ = fs.Parse(args[1:])
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "remote setup: give exactly one host")
		return 2
	}
	t.Host = fs.Arg(0)
	if *acceptNew {
		t.HostKeyPolicy = "accept-new"
	}
	if err := claude.ValidateSSH(&t); err != nil {
		fmt.Fprintln(os.Stderr, "remote setup:", err)
		return 2
	}
	sshPath := lookup("AGENT_TRACKER_SSH", "ssh")
	if sshPath == "" {
		fmt.Fprintln(os.Stderr, "remote setup: ssh not found")
		return 1
	}
	run := func(stdin io.Reader, remote string) (string, error) {
		cmd := exec.Command(sshPath, claude.SSHArgs(t, remote)...)
		cmd.Stdin = stdin
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		if err != nil {
			return out.String(), fmt.Errorf("%v: %s", err, strings.TrimSpace(errb.String()))
		}
		return out.String(), nil
	}
	step := func(msg string) { fmt.Printf("==> %s\n", msg) }

	step("Checking " + claude.SSHDest(t))
	uname, err := run(nil, "uname -sm")
	if err != nil {
		fmt.Fprintln(os.Stderr, "remote setup:", err)
		return 1
	}
	remoteOS, remoteArch := unameToGo(uname)
	src := *binary
	if src == "" {
		if remoteOS != runtime.GOOS || remoteArch != runtime.GOARCH {
			fmt.Fprintf(os.Stderr, "remote setup: host is %s/%s but this binary is %s/%s.\nBuild one for the host and pass it with --binary:\n  GOOS=%s GOARCH=%s CGO_ENABLED=0 go build -o agent-tracker-%s-%s ./cmd/agent-tracker\n",
				remoteOS, remoteArch, runtime.GOOS, runtime.GOARCH, remoteOS, remoteArch, remoteOS, remoteArch)
			return 1
		}
		if src, err = os.Executable(); err != nil {
			fmt.Fprintln(os.Stderr, "remote setup:", err)
			return 1
		}
	}
	f, err := os.Open(src)
	if err != nil {
		fmt.Fprintln(os.Stderr, "remote setup:", err)
		return 1
	}
	step("Copying " + src + " to ~/.local/bin/agent-tracker")
	_, err = run(f, "mkdir -p ~/.local/bin && cat > ~/.local/bin/agent-tracker.new && chmod 755 ~/.local/bin/agent-tracker.new && mv -f ~/.local/bin/agent-tracker.new ~/.local/bin/agent-tracker")
	f.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, "remote setup:", err)
		return 1
	}
	if !*noBridge {
		bridgeDir := defaultPaths()["bridge"]
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, name := range []string{"bridge.mjs", "package.json", "package-lock.json"} {
			b, err := os.ReadFile(filepath.Join(bridgeDir, name))
			if err != nil {
				fmt.Fprintf(os.Stderr, "remote setup: bridge source %s: %v\n", bridgeDir, err)
				return 1
			}
			_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(b)), ModTime: time.Now()})
			_, _ = tw.Write(b)
		}
		_ = tw.Close()
		step("Installing the Agent SDK bridge in ~/.local/share/agent-tracker/bridge (npm ci)")
		_, err = run(&buf, "mkdir -p ~/.local/share/agent-tracker/bridge && tar -xf - -C ~/.local/share/agent-tracker/bridge && cd ~/.local/share/agent-tracker/bridge && npm ci --omit=dev --no-audit --no-fund --silent")
		if err != nil {
			fmt.Fprintln(os.Stderr, "remote setup: bridge install failed (Node.js 18+ and npm must be on the non-interactive PATH):", err)
			fmt.Fprintln(os.Stderr, "Discovery still works without the bridge; re-run after installing Node.js, or use --no-bridge.")
		}
	}
	step("Host capabilities")
	out, err := run(nil, "~/.local/bin/agent-tracker node --check")
	if err != nil {
		fmt.Fprintln(os.Stderr, "remote setup:", err)
		return 1
	}
	fmt.Print(out)
	fmt.Printf("\nDone. Add an SSH environment for %q in Settings → Remote.\n", t.Host)
	fmt.Println("For least privilege, restrict the key in the host's ~/.ssh/authorized_keys, for example:")
	fmt.Println(`  restrict,command="~/.local/bin/agent-tracker node --roots ~/src --hook-listen 127.0.0.1:7789" ssh-ed25519 AAAA... agent-tracker`)
	return 0
}

func unameToGo(s string) (goos, goarch string) {
	f := strings.Fields(strings.ToLower(s))
	if len(f) < 2 {
		return "unknown", "unknown"
	}
	goos = f[0]
	switch f[1] {
	case "x86_64", "amd64":
		goarch = "amd64"
	case "aarch64", "arm64":
		goarch = "arm64"
	case "armv7l", "armv6l":
		goarch = "arm"
	default:
		goarch = f[1]
	}
	return goos, goarch
}
