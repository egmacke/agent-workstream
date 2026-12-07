package main

import (
	"flag"
	"fmt"
	"log"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/egmacke/agent-workstream/internal/core"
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
