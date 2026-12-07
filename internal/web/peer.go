package web

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/peer"
)

// ---- peer listener: other agent-workstream instances (mutual TLS) ----

// PeerTLS returns the TLS configuration of the peer listener: TLS 1.3,
// client certificate required and accepted only if it is granted here, or
// while a pairing window is open (unknown certificates then reach only the
// pairing endpoints; see peerAuth).
func (s *Server) PeerTLS() *tls.Config {
	return peer.ServerConfig(s.Peer, func(fp string) bool {
		_, ok := s.App.Store.PeerGrant(fp)
		return ok || s.PairingOpen()
	})
}

// PeerHandler serves the peer API. Every request is authorised again by
// its client certificate, so a revoked grant stops working at once.
func (s *Server) PeerHandler() http.Handler {
	if s.stop == nil {
		s.stop = make(chan struct{})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /peer/v1/hello", s.peerAuth(false, s.peerHello))
	mux.HandleFunc("GET /peer/v1/state", s.peerAuth(false, s.peerState))
	mux.HandleFunc("GET /peer/v1/session", s.peerAuth(false, s.peerSession))
	mux.HandleFunc("GET /peer/v1/events", s.peerAuth(false, s.peerEvents))
	mux.HandleFunc("POST /peer/v1/start", s.peerAuth(true, s.peerStart))
	mux.HandleFunc("POST /peer/v1/send", s.peerAuth(true, s.peerSend))
	mux.HandleFunc("POST /peer/v1/interrupt", s.peerAuth(true, s.peerSimple("interrupt")))
	mux.HandleFunc("POST /peer/v1/close", s.peerAuth(true, s.peerSimple("close")))
	mux.HandleFunc("POST /peer/v1/decide", s.peerAuth(true, s.peerDecide))
	mux.HandleFunc("POST /peer/v1/pair/start", s.pairOnly(s.pairStart))
	mux.HandleFunc("POST /peer/v1/pair/finish", s.pairOnly(s.pairFinish))
	return mux
}

// pairOnly guards the pairing endpoints, which instances not yet allowed
// may call: bodies are small and nothing is cached.
func (s *Server) pairOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		w.Header().Set("Cache-Control", "no-store")
		h(w, r)
	}
}

func (s *Server) peerAuth(control bool, h func(http.ResponseWriter, *http.Request, core.PeerGrant)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		g, ok := s.App.Store.PeerGrant(peer.FromRequest(r.TLS))
		if !ok {
			writeJSON(w, 403, map[string]string{"error": "not allowed: this instance does not know your certificate"})
			return
		}
		if control && !g.Control {
			writeJSON(w, 403, map[string]string{"error": "not allowed: this instance grants " + g.Name + " read access only"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		w.Header().Set("Cache-Control", "no-store")
		h(w, r, g)
	}
}

func (s *Server) peerHello(w http.ResponseWriter, r *http.Request, g core.PeerGrant) {
	host := s.App.Claude.Host()
	envs := []core.Environment{}
	for _, e := range s.App.Environments() {
		e.SSH = nil // how this instance reaches its hosts is not the peer's business
		if e.Host == "" || e.Host == "local" {
			e.Host = host
		}
		envs = append(envs, e)
	}
	writeJSON(w, 200, claude.PeerHello{Host: host, Version: s.Version, Fingerprint: s.Peer.Fingerprint, Name: g.Name, Control: g.Control, Environments: envs})
}

func (s *Server) peerState(w http.ResponseWriter, r *http.Request, g core.PeerGrant) {
	sessions, _ := s.App.ListedSessions()
	now := time.Now()
	st := claude.PeerState{Host: s.App.Claude.Host(), At: now, Sessions: []core.Session{}, Requests: []core.Request{}, Aliases: s.App.Claude.Aliases()}
	for _, x := range sessions {
		if claude.IsPeerID(x.ID) {
			continue
		}
		s.App.Claude.Decorate(&x, now)
		st.Sessions = append(st.Sessions, x)
	}
	reqs, _ := s.App.Store.Requests("", false, 300)
	for _, x := range reqs {
		if !claude.IsPeerID(x.ID) && (x.State == "pending" || now.Sub(x.CreatedAt) < 24*time.Hour) {
			st.Requests = append(st.Requests, x)
		}
	}
	writeJSON(w, 200, st)
}

func (s *Server) peerSession(w http.ResponseWriter, r *http.Request, g core.PeerGrant) {
	id := r.URL.Query().Get("id")
	if claude.IsPeerID(id) {
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	d, err := s.App.SessionDetail(id, after)
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, d)
}

func (s *Server) peerEvents(w http.ResponseWriter, r *http.Request, g core.PeerGrant) {
	s.events(w, r)
}

func (s *Server) peerStart(w http.ResponseWriter, r *http.Request, g core.PeerGrant) {
	var o claude.StartOpts
	if err := decode(r, &o); err != nil {
		fail(w, err)
		return
	}
	if claude.IsPeerID(o.Env) {
		fail(w, fmt.Errorf("%w: sessions cannot be relayed through more than one peer", claude.ErrNotAllowed))
		return
	}
	o.Workspace, o.LinkItem = "", "" // the peer's workspaces and items mean nothing here
	sess, err := s.App.Claude.Start(o)
	if err != nil {
		fail(w, err)
		return
	}
	s.App.Store.Audit("peer.start", g.Name+" "+sess.ID)
	writeJSON(w, 200, sess)
}

func (s *Server) peerSend(w http.ResponseWriter, r *http.Request, g core.PeerGrant) {
	var b struct{ ID, Text string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	if claude.IsPeerID(b.ID) {
		fail(w, fmt.Errorf("%w: not a session of this instance", claude.ErrNotAllowed))
		return
	}
	if err := s.App.Claude.Send(b.ID, b.Text); err != nil {
		fail(w, err)
		return
	}
	s.App.Store.Audit("peer.send", g.Name+" "+b.ID)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) peerSimple(op string) func(http.ResponseWriter, *http.Request, core.PeerGrant) {
	return func(w http.ResponseWriter, r *http.Request, g core.PeerGrant) {
		var b struct{ ID string }
		if err := decode(r, &b); err != nil {
			fail(w, err)
			return
		}
		if claude.IsPeerID(b.ID) {
			fail(w, fmt.Errorf("%w: not a session of this instance", claude.ErrNotAllowed))
			return
		}
		var err error
		if op == "interrupt" {
			err = s.App.Claude.Interrupt(b.ID)
		} else {
			err = s.App.Claude.Close(b.ID)
		}
		if err != nil {
			fail(w, err)
			return
		}
		s.App.Store.Audit("peer."+op, g.Name+" "+b.ID)
		writeJSON(w, 200, map[string]bool{"ok": true})
	}
}

func (s *Server) peerDecide(w http.ResponseWriter, r *http.Request, g core.PeerGrant) {
	var b struct {
		RequestID string `json:"request_id"`
		claude.Decision
	}
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	if claude.IsPeerID(b.RequestID) {
		fail(w, fmt.Errorf("%w: not a request of this instance", claude.ErrNotAllowed))
		return
	}
	req, err := s.App.Claude.Decide(b.RequestID, b.Decision)
	s.App.Store.Audit("peer.decide", g.Name+" "+b.RequestID+" "+b.Behavior)
	if err != nil {
		writeJSON(w, statusOf(err), map[string]any{"error": err.Error(), "request": req})
		return
	}
	writeJSON(w, 200, map[string]any{"request": req})
}

func statusOf(err error) int {
	switch {
	case errors.Is(err, claude.ErrConflict):
		return 409
	case errors.Is(err, claude.ErrExpired):
		return 410
	case errors.Is(err, claude.ErrUnsupported):
		return 501
	case errors.Is(err, claude.ErrNotAllowed):
		return 403
	}
	return 400
}

// ---- browser API for peer configuration (loopback, same-origin) ----

func (s *Server) peersInfo(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"listen": s.PeerListen, "grants": s.App.Store.PeerGrants(), "peers": s.App.Store.Peers(),
		"status": s.App.Claude.Capabilities().Remotes}
	if s.Peer != nil {
		out["fingerprint"], out["pretty"], out["cert_path"] = s.Peer.Fingerprint, peer.Pretty(s.Peer.Fingerprint), s.Peer.CertPath
	} else {
		out["error"] = s.PeerError
	}
	if out["grants"] == nil {
		out["grants"] = []core.PeerGrant{}
	}
	writeJSON(w, 200, out)
}

// ValidatePeerAddr checks a host:port peer address.
func ValidatePeerAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || strings.HasPrefix(host, "-") {
		return errors.New("address must be host:port")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return errors.New("port out of range")
	}
	if !validHost(strings.Trim(host, "[]")) && net.ParseIP(strings.Trim(host, "[]")) == nil {
		return errors.New("bad host name")
	}
	return nil
}

func (s *Server) savePeer(w http.ResponseWriter, r *http.Request) {
	var p core.Peer
	if err := decode(r, &p); err != nil {
		fail(w, err)
		return
	}
	if !validID(p.ID) {
		fail(w, errors.New("peer id: lowercase letters, digits, - or _"))
		return
	}
	p.Addr, p.Name = strings.TrimSpace(p.Addr), strings.TrimSpace(p.Name)
	if err := ValidatePeerAddr(p.Addr); err != nil {
		fail(w, err)
		return
	}
	fp, err := peer.Normalize(p.Fingerprint)
	if err != nil {
		fail(w, err)
		return
	}
	if s.Peer != nil && fp == s.Peer.Fingerprint {
		fail(w, errors.New("that is this instance's own fingerprint"))
		return
	}
	p.Fingerprint = fp
	if p.Name == "" || len(p.Name) > 64 {
		p.Name = p.ID
	}
	if p.Workspace != "" {
		if _, ok := s.App.Store.Workspace(p.Workspace); !ok {
			fail(w, errors.New("unknown workspace"))
			return
		}
	}
	peers := s.App.Store.Peers()
	replaced := false
	for i := range peers {
		if peers[i].ID == p.ID {
			peers[i], replaced = p, true
		}
	}
	if !replaced {
		peers = append(peers, p)
	}
	if err := s.App.Store.SavePeers(peers); err != nil {
		fail(w, err)
		return
	}
	s.App.Store.Audit("peer.save", p.ID+" "+p.Addr+" "+p.Fingerprint)
	go s.App.Claude.Refresh(context.Background())
	writeJSON(w, 200, p)
}

func (s *Server) deletePeer(w http.ResponseWriter, r *http.Request) {
	var b struct{ ID string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	var keep []core.Peer
	for _, p := range s.App.Store.Peers() {
		if p.ID != b.ID {
			keep = append(keep, p)
		}
	}
	if err := s.App.Store.SavePeers(keep); err != nil {
		fail(w, err)
		return
	}
	s.App.Store.Audit("peer.delete", b.ID)
	go s.App.Claude.Refresh(context.Background())
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) testPeer(w http.ResponseWriter, r *http.Request) {
	var b struct{ ID string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, err := s.App.Claude.TestPeer(ctx, b.ID)
	if err != nil {
		writeJSON(w, 502, map[string]any{"error": err.Error(), "status": st})
		return
	}
	writeJSON(w, 200, map[string]any{"status": st})
}

func (s *Server) saveGrant(w http.ResponseWriter, r *http.Request) {
	if isLAN(r) { // granting control to peers stays on this machine
		fail(w, errors.New("only on the loopback address"))
		return
	}
	var g core.PeerGrant
	if err := decode(r, &g); err != nil {
		fail(w, err)
		return
	}
	fp, err := peer.Normalize(g.Fingerprint)
	if err != nil {
		fail(w, err)
		return
	}
	g.Name = strings.TrimSpace(g.Name)
	if g.Name == "" || len(g.Name) > 64 {
		fail(w, errors.New("give the peer a name (up to 64 characters)"))
		return
	}
	if err := UpsertGrant(s.App.Store.PeerGrants, s.App.Store.SavePeerGrants, core.PeerGrant{Name: g.Name, Fingerprint: fp, Control: g.Control}); err != nil {
		fail(w, err)
		return
	}
	s.App.Store.Audit("peer.grant", fmt.Sprintf("%s %s control=%v", g.Name, fp, g.Control))
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// UpsertGrant adds or updates a grant, keeping its original date.
func UpsertGrant(get func() []core.PeerGrant, save func([]core.PeerGrant) error, g core.PeerGrant) error {
	grants := get()
	for i := range grants {
		if grants[i].Fingerprint == g.Fingerprint {
			g.Added = grants[i].Added
			grants[i] = g
			return save(grants)
		}
	}
	g.Added = time.Now()
	return save(append(grants, g))
}

func (s *Server) deleteGrant(w http.ResponseWriter, r *http.Request) {
	if isLAN(r) { // granting control to peers stays on this machine
		fail(w, errors.New("only on the loopback address"))
		return
	}
	var b struct{ Fingerprint string }
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	var keep []core.PeerGrant
	for _, g := range s.App.Store.PeerGrants() {
		if g.Fingerprint != b.Fingerprint {
			keep = append(keep, g)
		}
	}
	if err := s.App.Store.SavePeerGrants(keep); err != nil {
		fail(w, err)
		return
	}
	s.App.Store.Audit("peer.revoke", b.Fingerprint)
	writeJSON(w, 200, map[string]bool{"ok": true})
}
