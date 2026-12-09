// Command agent-workstream is a local workstream dashboard: Shortcut, Notion,
// GitHub and Claude Code sessions in one browser view.
package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/egmacke/agent-workstream/internal/app"
	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/legacy"
	"github.com/egmacke/agent-workstream/internal/peer"
	"github.com/egmacke/agent-workstream/internal/store"
	"github.com/egmacke/agent-workstream/internal/update"
	"github.com/egmacke/agent-workstream/internal/vault"
	"github.com/egmacke/agent-workstream/internal/web"
)

var version = "0.1.0-dev"

func main() {
	// Carry an install made under the old name (agent-tracker) over first.
	moved, errs := legacy.Migrate()
	for _, m := range moved {
		fmt.Fprintln(os.Stderr, "agent-workstream:", m)
	}
	for _, err := range errs {
		fmt.Fprintln(os.Stderr, "agent-workstream: migrating from agent-tracker:", err)
	}
	cmd := "serve"
	args := os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "serve":
		os.Exit(serve(args))
	case "bench":
		os.Exit(bench(args))
	case "doctor":
		os.Exit(doctor())
	case "node":
		os.Exit(nodeCmd(args))
	case "mcp":
		os.Exit(mcpCmd(args))
	case "remote":
		os.Exit(remoteCmd(args))
	case "peer":
		os.Exit(peerCmd(args))
	case "setup":
		os.Exit(setupCmd(args))
	case "web-password":
		os.Exit(webPasswordCmd(args))
	case "paths":
		p := defaultPaths()
		for _, k := range []string{"config", "data", "db", "bridge", "env"} {
			fmt.Printf("%-7s %s\n", k, p[k])
		}
	case "upgrade":
		os.Exit(upgradeCmd(args))
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprintf(os.Stderr, "usage: agent-workstream [serve|setup|web-password|mcp|upgrade|bench|doctor|paths|version|node|remote|peer] [flags]\n")
		os.Exit(2)
	}
}

func xdg(env, fallback string) string {
	if v := os.Getenv(env); v != "" {
		return v
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, fallback)
}

func defaultPaths() map[string]string {
	cfg := filepath.Join(xdg("XDG_CONFIG_HOME", ".config"), "agent-workstream")
	data := filepath.Join(xdg("XDG_DATA_HOME", ".local/share"), "agent-workstream")
	bridge := os.Getenv("AGENT_WORKSTREAM_BRIDGE")
	if bridge == "" {
		bridge = filepath.Join(data, "bridge")
		if _, err := os.Stat(filepath.Join(bridge, "bridge.mjs")); err != nil {
			if wd, err := os.Getwd(); err == nil {
				if _, err := os.Stat(filepath.Join(wd, "bridge", "bridge.mjs")); err == nil {
					bridge = filepath.Join(wd, "bridge") // running from a source checkout
				}
			}
		}
	}
	return map[string]string{"config": cfg, "data": data, "db": filepath.Join(data, "agent-workstream.db"), "bridge": bridge, "env": filepath.Join(cfg, "env"),
		"dist": filepath.Join(data, "dist")}
}

func claudePath() string {
	return lookup("AGENT_WORKSTREAM_CLAUDE", "claude", ".local/bin/claude", ".claude/local/claude", ".volta/bin/claude", ".npm-global/bin/claude")
}

func nodePath() string {
	return lookup("AGENT_WORKSTREAM_NODE", "node", ".volta/bin/node", ".nvm/current/bin/node", ".local/bin/node", claude.RemoteNodePathFallback)
}

// lookup finds a binary without relying on an interactive shell's PATH.
func lookup(envVar, name string, fallbacks ...string) string {
	if v := os.Getenv(envVar); v != "" {
		return v
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	h, _ := os.UserHomeDir()
	for _, f := range fallbacks {
		p := filepath.Join(h, f)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	for _, f := range []string{"/usr/local/bin/" + name, "/usr/bin/" + name} {
		if _, err := os.Stat(f); err == nil {
			return f
		}
	}
	return ""
}

type options struct {
	addr       string
	demo       bool
	bench      bool
	db         string
	quiet      bool
	peerListen string
	lanListen  string
}

func serve(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	var o options
	fs.StringVar(&o.addr, "addr", envOr("AGENT_WORKSTREAM_ADDR", "127.0.0.1:7788"), "listen address (loopback by default)")
	fs.BoolVar(&o.demo, "demo", os.Getenv("AGENT_WORKSTREAM_DEMO") == "1", "add demo workspaces with fixture data (no credentials needed)")
	fs.StringVar(&o.db, "db", "", "database path (default: XDG data dir)")
	fs.StringVar(&o.lanListen, "lan-listen", os.Getenv("AGENT_WORKSTREAM_LAN_LISTEN"), "also serve the dashboard on this network address over HTTPS with a password login, e.g. 0.0.0.0:7443 (set the password with agent-workstream web-password)")
	fs.StringVar(&o.peerListen, "peer-listen", os.Getenv("AGENT_WORKSTREAM_PEER_LISTEN"), "also accept other agent-workstream instances on this address (mutual TLS; only fingerprints you allow), e.g. 0.0.0.0:7790")
	_ = fs.Parse(args)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv, a, err := build(o)
	if err != nil {
		fmt.Fprintln(os.Stderr, "agent-workstream:", err)
		return 1
	}
	defer a.Store.Close()
	return run(ctx, srv, a, o)
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func build(o options) (*web.Server, *app.App, error) {
	paths := defaultPaths()
	if o.db != "" {
		paths["db"] = o.db
	}
	level := slog.LevelInfo
	if o.quiet {
		level = slog.LevelWarn
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	host, port, err := net.SplitHostPort(o.addr)
	if err != nil {
		return nil, nil, fmt.Errorf("bad --addr: %w", err)
	}
	if !loopbackAddr(host) && o.lanListen != "" {
		return nil, nil, fmt.Errorf("--addr %s already serves the network (HTTPS with sign-in); drop --lan-listen", o.addr)
	}
	_ = port
	var st *store.Store
	if o.bench {
		st, err = store.Open(paths["db"]) // fixtures only: no credentials
	} else {
		st, err = openStoreWithVault(paths, log)
	}
	if err != nil {
		return nil, nil, err
	}
	if !o.bench {
		log.Info("credentials", "store", st.SecretBackend())
	}
	if err := seed(st, o.demo, o.bench); err != nil {
		return nil, nil, err
	}
	wss, _ := st.Workspaces()
	demo := false
	for _, w := range wss {
		demo = demo || w.Demo
	}
	tok := st.Setting("hook_token")
	if tok == "" {
		b := make([]byte, 24)
		_, _ = rand.Read(b)
		tok = hex.EncodeToString(b)
		_ = st.SetSetting("hook_token", tok)
	}
	apiTok := st.Setting("api_token")
	if apiTok == "" {
		b := make([]byte, 24)
		_, _ = rand.Read(b)
		apiTok = hex.EncodeToString(b)
		_ = st.SetSetting("api_token", apiTok)
	}
	self, _ := os.Executable()
	if self != "" {
		self, _ = filepath.EvalSymlinks(self)
	}
	var ident *peer.Identity
	var identErr string
	if !o.bench {
		if ident, err = peer.LoadOrCreate(filepath.Join(paths["config"], "peer")); err != nil {
			identErr = err.Error()
			if o.peerListen != "" {
				return nil, nil, err
			}
			log.Warn("peer identity unavailable; peers disabled", "err", err)
		}
	}
	cm := claude.New(claude.Config{
		ClaudePath: claudePath(), NodePath: nodePath(), BridgeDir: paths["bridge"], Demo: demo,
		SSHPath: lookup("AGENT_WORKSTREAM_SSH", "ssh"), HookToken: tok, PeerIdentity: ident,
		Version: version, DistDir: paths["dist"], AssistantDir: filepath.Join(paths["data"], "assistant"),
	}, st, log)
	a := app.New(app.Config{Demo: demo, BenchScale: o.bench}, st, cm, log)
	srv := &web.Server{App: a, Log: log, Addr: o.addr, HookToken: tok, APIToken: apiTok, SelfExe: self, Version: version, Paths: paths, Started: time.Now(),
		Peer: ident, PeerError: identErr, PeerListen: o.peerListen}
	if !o.bench && o.db == "" {
		srv.Updates = update.New(version, releaseSource(), os.Getenv(update.EnvDisable) == "")
		srv.Updates.OnChange = func() { a.Hub.Broadcast("update") }
	}
	return srv, a, nil
}

func run(ctx context.Context, srv *web.Server, a *app.App, o options) int {
	ln, err := net.Listen("tcp", o.addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "agent-workstream:", err)
		return 1
	}
	errc := make(chan error, 4)
	var hs, hsTLS *http.Server
	if host, _, _ := net.SplitHostPort(o.addr); !loopbackAddr(host) {
		// Network address: this machine keeps plain HTTP on loopback; every
		// other client must use HTTPS and sign in, on the same port.
		info, tc, err := networkTLS(srv)
		if err != nil {
			fmt.Fprintln(os.Stderr, "agent-workstream:", err)
			return 1
		}
		info.Addr = o.addr
		srv.LAN = info
		hs, hsTLS = srv.DualServers(tc, slogStd(a.Log))
		go func() { errc <- web.ServeDual(ln, hs, hsTLS) }()
		logNetwork(a, srv, o.addr)
	} else {
		hs = &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
		go func() { errc <- hs.Serve(ln) }()
	}
	if !o.bench && o.db == "" {
		// Lets `agent-workstream mcp` find this dashboard.
		if err := writeAPIFile(srv.LocalURL(), srv.APIToken); err != nil {
			a.Log.Warn("api file", "err", err)
		}
	}
	go a.Claude.Run(ctx)
	go a.RunSync(ctx)
	if srv.Updates != nil {
		go srv.Updates.Run(ctx)
	}
	go func() {
		time.Sleep(3 * time.Second)
		a.Prewarm()
	}()
	_, port, _ := net.SplitHostPort(o.addr)
	a.Log.Info("agent-workstream listening", "url", "http://127.0.0.1:"+port+"/", "version", version, "db", srv.Paths["db"], "bridge", srv.Paths["bridge"])
	var ls *http.Server
	if o.lanListen != "" {
		info, tc, err := networkTLS(srv)
		if err != nil {
			fmt.Fprintln(os.Stderr, "agent-workstream: network listener:", err)
			return 1
		}
		info.Addr = o.lanListen
		srv.LAN = info
		lln, err := net.Listen("tcp", o.lanListen)
		if err != nil {
			fmt.Fprintln(os.Stderr, "agent-workstream: network listener:", err)
			return 1
		}
		ls = &http.Server{Handler: srv.LANHandler(), TLSConfig: tc, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second, ErrorLog: slogStd(a.Log)}
		go func() { errc <- ls.ServeTLS(lln, "", "") }()
		logNetwork(a, srv, o.lanListen)
	}
	var ps *http.Server
	if o.peerListen != "" {
		pln, err := net.Listen("tcp", o.peerListen)
		if err != nil {
			fmt.Fprintln(os.Stderr, "agent-workstream: peer listener:", err)
			return 1
		}
		ps = &http.Server{Handler: srv.PeerHandler(), TLSConfig: srv.PeerTLS(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second,
			ErrorLog: slogStd(a.Log)}
		go func() { errc <- ps.ServeTLS(pln, "", "") }()
		a.Log.Info("peer listener (mutual TLS)", "addr", pln.Addr().String(), "fingerprint", srv.Peer.Fingerprint, "allowed", len(a.Store.PeerGrants()))
		startDiscovery(ctx, srv, a, pln.Addr())
	}
	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			a.Log.Error("server", "err", err)
			return 1
		}
	}
	srv.Stop()
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = ln.Close()
	_ = hs.Shutdown(sctx)
	if hsTLS != nil {
		_ = hsTLS.Shutdown(sctx)
	}
	if ls != nil {
		_ = ls.Shutdown(sctx)
	}
	if ps != nil {
		_ = ps.Shutdown(sctx)
	}
	return 0
}

func loopbackAddr(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// networkTLS loads the certificate for HTTPS network access.
func networkTLS(srv *web.Server) (*web.LANConfig, *tls.Config, error) {
	tc, info, err := web.LANTLS(filepath.Join(srv.Paths["config"], "web"), os.Getenv("AGENT_WORKSTREAM_TLS_CERT"), os.Getenv("AGENT_WORKSTREAM_TLS_KEY"))
	if err != nil {
		return nil, nil, fmt.Errorf("network access: %w", err)
	}
	return info, tc, nil
}

func logNetwork(a *app.App, srv *web.Server, addr string) {
	_, port, _ := net.SplitHostPort(addr)
	host, _ := os.Hostname()
	a.Log.Info("network access (HTTPS, password sign-in)", "url", "https://"+host+":"+port+"/", "cert_sha256", srv.LAN.Fingerprint, "cert", srv.LAN.CertPath,
		"password_set", a.Store.Setting("web.password") != "")
	if a.Store.Setting("web.password") == "" {
		a.Log.Warn("network sign-in is disabled until a password is set: run `agent-workstream web-password` or use Settings on http://127.0.0.1:" + port)
	}
}

// seed creates the initial Synap workspace (configurable defaults) and,
// with --demo, two demo workspaces backed by fixtures.
func seed(st *store.Store, demo, fixturesOnly bool) error {
	wss, err := st.Workspaces()
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, w := range wss {
		have[w.ID] = true
	}
	h, _ := os.UserHomeDir()
	if len(wss) == 0 && !fixturesOnly {
		w := core.Workspace{ID: "synap", Name: "Synap", SyncMinutes: 5,
			Shortcut: core.ShortcutCfg{Enabled: true, Owner: "egmacke", Workflow: "Development",
				ReadyStates: []string{"Ready for Development"}, ActiveStates: []string{"In Development", "In Review", "Ready for Review"}, EpicStates: []string{"To Do"}},
			GitHub:       core.GitHubCfg{Enabled: true, Repos: []string{"SynapLearning/synap"}, Login: "egmacke", UseGH: true},
			Notion:       core.NotionCfg{Enabled: false},
			Environments: []core.Environment{{ID: "local", Host: "local", Kind: "local", Enabled: true, Roots: []string{filepath.Join(h, "workspace")}}},
			Identities:   []core.Identity{{Name: "Me", Me: true, Shortcut: "egmacke", GitHub: "egmacke"}},
		}
		if err := st.SaveWorkspace(w); err != nil {
			return err
		}
		_ = st.SaveWorkstream(core.Workstream{ID: "synap-all", Workspace: "synap", Name: "Synap app", Repos: []string{"SynapLearning/synap"}})
	}
	if demo && !have["synap-demo"] {
		for _, w := range []core.Workspace{
			{ID: "synap-demo", Name: "Synap (demo)", Demo: true, SyncMinutes: 5,
				Shortcut: core.ShortcutCfg{Enabled: true, Owner: "egmacke", Workflow: "Development", ReadyStates: []string{"Ready for Development"},
					ActiveStates: []string{"In Development", "In Review"}, EpicStates: []string{"To Do"}},
				GitHub:       core.GitHubCfg{Enabled: true, Repos: []string{"SynapLearning/synap"}, Login: "egmacke"},
				Notion:       core.NotionCfg{Enabled: true, Sources: []core.NotionSource{{ID: "demo-projects", Name: "Projects (demo)", TitleProp: "Name", StatusProp: "Status", OwnerProp: "Owner", ActiveValues: []string{"Active"}, NextValues: []string{"Next"}}}},
				Environments: []core.Environment{{ID: "demo", Host: "demo-host", Kind: "local", Enabled: true, Roots: []string{"/demo"}}},
				Identities:   []core.Identity{{Name: "Me", Me: true, Shortcut: "egmacke", GitHub: "egmacke"}}},
			{ID: "personal-demo", Name: "Personal (demo)", Demo: true, SyncMinutes: 5,
				Shortcut:   core.ShortcutCfg{Enabled: true, Owner: "egmacke", Workflow: "Development", EpicStates: []string{"To Do"}},
				GitHub:     core.GitHubCfg{Enabled: true, Repos: []string{"egmacke/dotfiles"}, Login: "egmacke"},
				Notion:     core.NotionCfg{Enabled: true},
				Identities: []core.Identity{{Name: "Me", Me: true, Shortcut: "egmacke", GitHub: "egmacke"}}},
		} {
			if err := st.SaveWorkspace(w); err != nil {
				return err
			}
		}
		for _, ws := range []core.Workstream{
			{ID: "demo-webhooks", Workspace: "synap-demo", Name: "Webhooks", EpicIDs: []string{"100", "110"}, Labels: []string{"backend"}},
			{ID: "demo-frontend", Workspace: "synap-demo", Name: "Frontend", Labels: []string{"frontend"}},
			{ID: "demo-dotfiles", Workspace: "personal-demo", Name: "Dotfiles", Repos: []string{"egmacke/dotfiles"}, Paths: []string{"/demo/home/dotfiles"}},
		} {
			_ = st.SaveWorkstream(ws)
		}
	}
	return nil
}

// doctor checks that dependencies and authentication resolve without an
// interactive shell (run it through systemd-run to see the service's view).
func doctor() int {
	ok := true
	check := func(name string, good bool, detail string) {
		mark := "ok  "
		if !good {
			mark, ok = "FAIL", false
		}
		fmt.Printf("[%s] %-22s %s\n", mark, name, detail)
	}
	warn := func(name, detail string) { fmt.Printf("[warn] %-22s %s\n", name, detail) }
	p := defaultPaths()
	if err := os.MkdirAll(p["data"], 0o700); err != nil {
		check("data dir", false, err.Error())
	} else {
		check("data dir", true, p["data"])
	}
	if d, err := vault.Describe(secretMode(p), filepath.Join(p["config"], "secret.key")); err != nil {
		check("credential store", false, err.Error())
	} else {
		check("credential store", true, d)
	}
	cl := claudePath()
	check("claude CLI", cl != "", cl)
	if cl != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		out, err := exec.CommandContext(ctx, cl, "agents", "--json").Output()
		cancel()
		check("claude agents --json", err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "["), fmt.Sprintf("%d bytes", len(out)))
	}
	node := nodePath()
	if node == "" {
		warn("node", "not found: dashboard control of Claude sessions disabled (discovery still works)")
	} else {
		check("node", true, node)
		_, err := os.Stat(filepath.Join(p["bridge"], "node_modules", "@anthropic-ai", "claude-agent-sdk"))
		check("Agent SDK bridge", err == nil, p["bridge"])
	}
	if sshp := lookup("AGENT_WORKSTREAM_SSH", "ssh"); sshp == "" {
		warn("ssh", "not found: SSH environments (remote hosts) unavailable")
	} else {
		check("ssh", true, sshp)
	}
	if _, err := exec.LookPath("gh"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		// Check what the service will see: it does not read shell profiles,
		// so a GH_TOKEN exported there does not count.
		c := exec.CommandContext(ctx, "gh", "auth", "token")
		c.Env = withoutEnv(os.Environ(), "GH_TOKEN", "GITHUB_TOKEN")
		err := c.Run()
		cancel()
		switch {
		case err == nil:
			check("gh auth token", true, "available (value not shown)")
		case os.Getenv("GH_TOKEN") != "" || os.Getenv("GITHUB_TOKEN") != "":
			warn("gh auth token", "only in this shell's GH_TOKEN, which the service and its agents do not see; run `gh auth login` (or use Log in on a session's GitHub CLI notice in the dashboard)")
		default:
			warn("gh auth token", "no stored gh credential for the service; run `gh auth login`, use Log in in the dashboard, or paste a GitHub token in Settings")
		}
	} else {
		warn("gh", "not on PATH; paste a GitHub token in Settings if you use GitHub")
	}
	if !ok {
		return 1
	}
	return 0
}

// withoutEnv drops the named variables from an environment list.
func withoutEnv(env []string, names ...string) []string {
	out := env[:0:0]
	for _, kv := range env {
		keep := true
		for _, n := range names {
			if strings.HasPrefix(kv, n+"=") {
				keep = false
			}
		}
		if keep {
			out = append(out, kv)
		}
	}
	return out
}
