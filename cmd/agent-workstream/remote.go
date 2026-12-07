package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/core"
)

// nodeCmd runs the remote helper a dashboard starts over SSH. stdout
// carries the protocol, so diagnostics go to stderr.
func nodeCmd(args []string) int {
	fs := flag.NewFlagSet("node", flag.ExitOnError)
	roots := fs.String("roots", os.Getenv("AGENT_WORKSTREAM_NODE_ROOTS"), "comma-separated directories this host allows sessions in, on top of the dashboard's own roots (recommended in a forced command)")
	hook := fs.String("hook-listen", os.Getenv("AGENT_WORKSTREAM_NODE_HOOKS"), "loopback address that receives Claude hooks on this host and relays them to the dashboard, e.g. 127.0.0.1:7789")
	client := fs.String("client", "", "dashboard environment this connection belongs to (set by the dashboard): each gets its own persistent node")
	check := fs.Bool("check", false, "print this host's capabilities as JSON and exit")
	noPersist := fs.Bool("no-persist", os.Getenv("AGENT_WORKSTREAM_NODE_PERSIST") == "0", "serve only this connection: sessions stop when it drops (default: a per-user node keeps them running and the dashboard re-attaches)")
	daemon := fs.Bool("daemon", false, "run the persistent node (started automatically)")
	socket := fs.String("socket", "", "persistent node socket (with --daemon)")
	idle := fs.Duration("idle-exit", 10*time.Minute, "persistent node: exit after this long with no dashboard and no sessions")
	limit := fs.Duration("detached-limit", 24*time.Hour, "persistent node: after this long with no dashboard, stop running sessions and exit")
	_ = fs.Parse(args)
	p := defaultPaths()
	cfg := claude.NodeConfig{ClaudePath: claudePath(), NodePath: nodePath(), BridgeDir: p["bridge"], Version: version, HookListen: *hook, Client: *client,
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
			fmt.Fprintln(os.Stderr, "agent-workstream node: --daemon needs --socket")
			return 2
		}
		if err := claude.RunNodeDaemon(ctx, cfg, claude.DaemonConfig{Socket: *socket, IdleExit: *idle, DetachedLimit: *limit}); err != nil {
			fmt.Fprintln(os.Stderr, "agent-workstream node:", err)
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
				if *client != "" {
					a = append(a, "--client", *client)
				}
				return claude.SpawnNodeDaemon(exe, a, sock)
			}
			if err := claude.NodeAttach(ctx, sock, spawn, os.Stdin, os.Stdout); err != nil {
				fmt.Fprintln(os.Stderr, "agent-workstream node:", err)
				return 1
			}
			return 0
		}
		// No private runtime directory: serve this connection only.
		fmt.Fprintln(os.Stderr, "agent-workstream node: persistent node unavailable:", errors.Join(err, err2))
	}
	if err := claude.RunNode(ctx, cfg, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "agent-workstream node:", err)
		return 1
	}
	return 0
}

// remoteCmd installs the node helper on a host over SSH.
func remoteCmd(args []string) int {
	if len(args) == 0 || args[0] != "setup" {
		fmt.Fprintln(os.Stderr, "usage: agent-workstream remote setup [-p port] [-l user] [-i key] [-J jump] [--accept-new] [--binary path] [--no-bridge] <host>")
		return 2
	}
	fs := flag.NewFlagSet("remote setup", flag.ExitOnError)
	var t core.SSHTarget
	fs.IntVar(&t.Port, "p", 0, "ssh port")
	fs.StringVar(&t.User, "l", "", "ssh login name")
	fs.StringVar(&t.IdentityFile, "i", "", "ssh private key")
	fs.StringVar(&t.ProxyJump, "J", "", "ssh jump host(s)")
	acceptNew := fs.Bool("accept-new", false, "add the host key to known_hosts if the host is new (default: it must already be known)")
	binary := fs.String("binary", "", "agent-workstream binary to copy (default: this executable; use a cross-compiled one for another OS/arch)")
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
	sshPath := lookup("AGENT_WORKSTREAM_SSH", "ssh")
	if sshPath == "" {
		fmt.Fprintln(os.Stderr, "remote setup: ssh not found")
		return 1
	}
	p := defaultPaths()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, err := claude.Provision(ctx, t, claude.ProvisionOptions{
		SSHPath: sshPath, Binary: *binary, DistDir: p["dist"], BridgeDir: p["bridge"], NodePath: nodePath(), NoBridge: *noBridge, Version: version,
		Progress: func(s string) { fmt.Printf("==> %s\n", s) },
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "remote setup:", err)
		return 1
	}
	if res.Hello != nil {
		b, _ := json.MarshalIndent(res.Hello, "", "  ")
		fmt.Println(string(b))
	}
	fmt.Printf("\nDone. Add an SSH environment for %q in Settings → Remote.\n", t.Host)
	fmt.Println("The dashboard keeps it up to date from now on (unless auto-install is turned off for the host).")
	fmt.Println("For least privilege, restrict the key in the host's ~/.ssh/authorized_keys, for example:")
	fmt.Println(`  restrict,command="~/.local/bin/agent-workstream node --roots ~/src --hook-listen 127.0.0.1:7789" ssh-ed25519 AAAA... agent-workstream`)
	fmt.Println("A restricted key cannot install updates: rerun this command with an unrestricted key after upgrading.")
	return 0
}
