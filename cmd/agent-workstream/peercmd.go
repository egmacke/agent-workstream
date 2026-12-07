package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/discovery"
	"github.com/egmacke/agent-workstream/internal/peer"
	"github.com/egmacke/agent-workstream/internal/store"
	"github.com/egmacke/agent-workstream/internal/web"
)

// slogStd routes net/http's own log lines (TLS handshake failures from
// unknown clients, for example) to the structured log at debug level.
func slogStd(l *slog.Logger) *log.Logger { return slog.NewLogLogger(l.Handler(), slog.LevelDebug) }

const peerUsage = `usage:
  agent-workstream peer id                                   print this instance's certificate fingerprint
  agent-workstream peer allow <fingerprint> --name N [--control]
                                                          let another instance connect (read-only unless --control)
  agent-workstream peer revoke <fingerprint>                 remove an allowed instance
  agent-workstream peer add <id> <host:port> <fingerprint> [--name N] [--workspace W]
                                                          mirror another instance's sessions here
  agent-workstream peer remove <id>                          stop mirroring an instance
  agent-workstream peer list                                 show both lists
  agent-workstream peer nearby                               list instances found on the local network
  agent-workstream peer pairing [--control] [--close]        show a PIN another instance can pair with (5 minutes)
  agent-workstream peer pair <host:port|name> <PIN> [--control]
                                                          pair with an instance showing a PIN; each mirrors the
                                                          other, --control lets it control sessions here
Common flag: --db <path> (default: XDG data dir)`

func peerCmd(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, peerUsage)
		return 2
	}
	sub, rest := args[0], args[1:]
	fs := flag.NewFlagSet("peer "+sub, flag.ExitOnError)
	db := fs.String("db", "", "database path")
	name := fs.String("name", "", "display name")
	control := fs.Bool("control", false, "allow starting sessions, sending messages and answering prompts")
	ws := fs.String("workspace", "", "show the peer's sessions in this workspace")
	closeWin := fs.Bool("close", false, "close the pairing window")
	// Flags may follow the positional arguments.
	var pos []string
	for len(rest) > 0 {
		_ = fs.Parse(rest)
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	paths := defaultPaths()
	if sub == "id" {
		id, err := peer.LoadOrCreate(filepath.Join(paths["config"], "peer"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "agent-workstream peer:", err)
			return 1
		}
		fmt.Printf("fingerprint  %s\n             (%s)\ncertificate  %s\n", id.Fingerprint, peer.Pretty(id.Fingerprint), id.CertPath)
		return 0
	}
	if sub == "nearby" {
		return peerNearby()
	}
	if *db == "" {
		*db = paths["db"]
	}
	st, err := store.Open(*db)
	if err != nil {
		fmt.Fprintln(os.Stderr, "agent-workstream peer:", err)
		return 1
	}
	defer st.Close()
	need := func(n int) bool {
		if len(pos) != n {
			fmt.Fprintln(os.Stderr, peerUsage)
			return false
		}
		return true
	}
	switch sub {
	case "allow":
		if !need(1) {
			return 2
		}
		fp, err := peer.Normalize(pos[0])
		if err != nil || *name == "" {
			fmt.Fprintln(os.Stderr, "agent-workstream peer allow: a valid fingerprint and --name are required")
			return 2
		}
		if err := web.UpsertGrant(st.PeerGrants, st.SavePeerGrants, core.PeerGrant{Name: *name, Fingerprint: fp, Control: *control}); err != nil {
			fmt.Fprintln(os.Stderr, "agent-workstream peer:", err)
			return 1
		}
		st.Audit("peer.grant", fmt.Sprintf("%s %s control=%v (cli)", *name, fp, *control))
		fmt.Printf("allowed %s (%s), control=%v\n", *name, peer.Pretty(fp), *control)
	case "revoke":
		if !need(1) {
			return 2
		}
		fp, err := peer.Normalize(pos[0])
		if err != nil {
			fmt.Fprintln(os.Stderr, "agent-workstream peer revoke:", err)
			return 2
		}
		var keep []core.PeerGrant
		for _, g := range st.PeerGrants() {
			if g.Fingerprint != fp {
				keep = append(keep, g)
			}
		}
		_ = st.SavePeerGrants(keep)
		st.Audit("peer.revoke", fp+" (cli)")
		fmt.Println("revoked", peer.Pretty(fp))
	case "add":
		if !need(3) {
			return 2
		}
		fp, err := peer.Normalize(pos[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, "agent-workstream peer add:", err)
			return 2
		}
		if err := web.ValidatePeerAddr(pos[1]); err != nil {
			fmt.Fprintln(os.Stderr, "agent-workstream peer add:", err)
			return 2
		}
		p := core.Peer{ID: pos[0], Name: firstOr(*name, pos[0]), Addr: pos[1], Fingerprint: fp, Enabled: true, Workspace: *ws}
		peers := st.Peers()
		out := []core.Peer{p}
		for _, x := range peers {
			if x.ID != p.ID {
				out = append(out, x)
			}
		}
		_ = st.SavePeers(out)
		st.Audit("peer.save", p.ID+" "+p.Addr+" "+fp+" (cli)")
		fmt.Printf("added peer %s at %s (%s); a running dashboard picks it up within a minute\n", p.ID, p.Addr, peer.Pretty(fp))
	case "remove":
		if !need(1) {
			return 2
		}
		var keep []core.Peer
		for _, x := range st.Peers() {
			if x.ID != pos[0] {
				keep = append(keep, x)
			}
		}
		_ = st.SavePeers(keep)
		st.Audit("peer.delete", pos[0]+" (cli)")
		fmt.Println("removed", pos[0])
	case "pairing":
		if !need(0) {
			return 2
		}
		if *closeWin {
			web.ClosePairing(st)
			fmt.Println("pairing closed")
			return 0
		}
		if serviceEnv(paths, "AGENT_WORKSTREAM_PEER_LISTEN") == "" {
			fmt.Fprintln(os.Stderr, "agent-workstream peer pairing: the peer listener is off; set AGENT_WORKSTREAM_PEER_LISTEN=0.0.0.0:7790 in "+paths["env"]+" and restart the service")
			return 1
		}
		win, err := web.OpenPairing(st, *control)
		if err != nil {
			fmt.Fprintln(os.Stderr, "agent-workstream peer:", err)
			return 1
		}
		access := "view sessions here"
		if win.Control {
			access = "view and control sessions here"
		}
		fmt.Printf("PIN  %s %s\n\nOn the other instance, open Settings → Remote → Nearby and pair with this one, or run:\n  agent-workstream peer pair <this host>:<peer port> %s\nThe paired instance may %s. The PIN works once, for %d attempts, until %s.\n",
			win.PIN[:3], win.PIN[3:], win.PIN, access, web.MaxPairAttempts, win.Until.Format("15:04:05"))
	case "pair":
		if !need(2) {
			return 2
		}
		return peerPair(st, paths, pos[0], pos[1], *control)
	case "list":
		fmt.Println("Allowed to connect here:")
		for _, g := range st.PeerGrants() {
			fmt.Printf("  %-20s control=%-5v %s\n", g.Name, g.Control, peer.Pretty(g.Fingerprint))
		}
		fmt.Println("Mirrored here:")
		for _, p := range st.Peers() {
			fmt.Printf("  %-12s %-24s enabled=%-5v %s\n", p.ID, p.Addr, p.Enabled, peer.Pretty(p.Fingerprint))
		}
	default:
		fmt.Fprintln(os.Stderr, peerUsage)
		return 2
	}
	return 0
}

func firstOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func peerNearby() int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	found, err := discovery.Browse(ctx, 2*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "agent-workstream peer nearby:", err)
		return 1
	}
	if len(found) == 0 {
		fmt.Println("No instances found. Others appear when their peer listener is on a network address (AGENT_WORKSTREAM_PEER_LISTEN=0.0.0.0:7790) and multicast reaches this machine.")
		return 0
	}
	for _, f := range found {
		pairing := ""
		if f.Pairing {
			pairing = "  accepting pairing"
		}
		fmt.Printf("%-24s %-22s %-8s %s%s\n", f.Name, f.Addr, f.Version, peer.Pretty(f.Fingerprint)[:19], pairing)
	}
	return 0
}

// peerPair pairs with target, an address or the name of an instance found
// on the local network.
func peerPair(st *store.Store, paths map[string]string, target, pin string, control bool) int {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	addr := target
	if web.ValidatePeerAddr(target) != nil {
		found, _ := discovery.Browse(ctx, 2*time.Second)
		addr = ""
		for _, f := range found {
			if strings.EqualFold(f.Name, target) {
				addr = f.Addr
			}
		}
		if addr == "" {
			fmt.Fprintf(os.Stderr, "agent-workstream peer pair: no instance named %q on the local network; give its host:port\n", target)
			return 1
		}
	}
	id, err := peer.LoadOrCreate(filepath.Join(paths["config"], "peer"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "agent-workstream peer:", err)
		return 1
	}
	port := 0
	if _, p, err := net.SplitHostPort(serviceEnv(paths, "AGENT_WORKSTREAM_PEER_LISTEN")); err == nil {
		host, _, _ := net.SplitHostPort(serviceEnv(paths, "AGENT_WORKSTREAM_PEER_LISTEN"))
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			port, _ = strconv.Atoi(p)
		}
	}
	name, _ := os.Hostname()
	res, err := web.CompletePairing(ctx, st, id, addr, strings.ReplaceAll(pin, " ", ""), name, port, control)
	if err != nil {
		fmt.Fprintln(os.Stderr, "agent-workstream peer pair:", err)
		return 1
	}
	fmt.Printf("paired with %s (%s) as peer %q\n", res.Name, peer.Pretty(res.Fingerprint), res.PeerID)
	fmt.Printf("  here: mirroring it; it may %s\n", map[bool]string{true: "view and control sessions here", false: "view sessions here"}[res.Granted])
	fmt.Printf("  there: %s; this instance may %s\n", map[bool]string{true: "mirroring this instance", false: "not mirroring this instance (no peer listener on a network address here)"}[res.Mirrored],
		map[bool]string{true: "view and control its sessions", false: "view its sessions"}[res.Control])
	fmt.Println("A running dashboard picks the change up within a minute.")
	return 0
}
