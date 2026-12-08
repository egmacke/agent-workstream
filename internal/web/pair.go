package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/discovery"
	"github.com/egmacke/agent-workstream/internal/peer"
	"github.com/egmacke/agent-workstream/internal/store"
)

// ---- pairing with a PIN ----
//
// "Allow pairing" opens a window of a few minutes in which this instance
// shows a 6-digit PIN and accepts pairing requests from instances it does
// not know yet. The PIN is single use: a successful pairing closes the
// window, and so do MaxPairAttempts tries. Outside the window an unknown
// certificate is refused during the TLS handshake, as before.

const (
	pairSetting     = "peer.pairing"
	PairWindow      = 5 * time.Minute
	MaxPairAttempts = 3
)

// PairingWindow is the stored state of an open pairing window. It is kept in
// the database so `agent-workstream peer pairing` can open one for a running
// service.
type PairingWindow struct {
	PIN      string    `json:"pin"`
	Until    time.Time `json:"until"`
	Control  bool      `json:"control"` // what the paired instance may do here
	Attempts int       `json:"attempts"`
}

// OpenPairing starts a pairing window with a new PIN.
func OpenPairing(st *store.Store, control bool) (PairingWindow, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return PairingWindow{}, err
	}
	w := PairingWindow{PIN: fmt.Sprintf("%06d", n.Int64()), Until: time.Now().Add(PairWindow), Control: control}
	b, _ := json.Marshal(w)
	if err := st.SetSetting(pairSetting, string(b)); err != nil {
		return PairingWindow{}, err
	}
	st.Audit("peer.pairing.open", fmt.Sprintf("control=%v", control))
	return w, nil
}

// ClosePairing ends the window.
func ClosePairing(st *store.Store) { _ = st.SetSetting(pairSetting, "") }

// CurrentPairing returns the open window, if any.
func CurrentPairing(st *store.Store) (PairingWindow, bool) {
	var w PairingWindow
	if v := st.Setting(pairSetting); v == "" || json.Unmarshal([]byte(v), &w) != nil {
		return w, false
	}
	if time.Now().After(w.Until) || w.Attempts >= MaxPairAttempts {
		return w, false
	}
	return w, true
}

// PairingOpen reports whether this instance accepts pairing now; the mDNS
// record advertises it.
func (s *Server) PairingOpen() bool {
	_, ok := CurrentPairing(s.App.Store)
	return ok
}

type pendingPair struct {
	fp      string
	expect  []byte
	name    string
	ip      string
	port    int
	control bool
	until   time.Time
}

type pairState struct {
	mu      sync.Mutex
	pending map[string]pendingPair
	last    *pairedNote
}

type pairedNote struct {
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

func (s *Server) pairs() *pairState {
	s.pairOnce.Do(func() { s.pairing.pending = map[string]pendingPair{} })
	return &s.pairing
}

func cleanName(n string) string {
	n = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(n))
	if len(n) > 64 {
		n = n[:64]
	}
	return n
}

// pairStart: the first pairing request, from an instance that may be unknown.
func (s *Server) pairStart(w http.ResponseWriter, r *http.Request) {
	fp := peer.FromRequest(r.TLS)
	if fp == "" || fp == s.Peer.Fingerprint {
		writeJSON(w, 403, map[string]string{"error": "no usable client certificate"})
		return
	}
	var in peer.PairStartRequest
	if err := decode(r, &in); err != nil {
		fail(w, err)
		return
	}
	ps := s.pairs()
	ps.mu.Lock()
	defer ps.mu.Unlock()
	win, ok := CurrentPairing(s.App.Store)
	if !ok {
		writeJSON(w, 403, map[string]string{"error": "that instance is not accepting pairing; choose Allow pairing there first"})
		return
	}
	// Every start uses up an attempt, whether or not the PIN turns out right.
	win.Attempts++
	b, _ := json.Marshal(win)
	_ = s.App.Store.SetSetting(pairSetting, string(b))
	sp, err := peer.NewSpake(false, win.PIN, fp, s.Peer.Fingerprint)
	if err != nil {
		fail(w, err)
		return
	}
	send, expect, err := sp.Confirmations(in.Msg)
	if err != nil {
		fail(w, err)
		return
	}
	sid := make([]byte, 16)
	_, _ = rand.Read(sid)
	id := hex.EncodeToString(sid)
	now := time.Now()
	for k, p := range ps.pending {
		if now.After(p.until) {
			delete(ps.pending, k)
		}
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	port := in.Port
	if port < 0 || port > 65535 {
		port = 0
	}
	ps.pending[id] = pendingPair{fp: fp, expect: expect, name: cleanName(in.Name), ip: ip, port: port, control: win.Control, until: now.Add(time.Minute)}
	writeJSON(w, 200, peer.PairStartResponse{Session: id, Msg: sp.Message(), Confirm: send, Name: s.App.Claude.Host()})
}

// pairFinish: the client proved it knows the PIN; trust it both ways.
func (s *Server) pairFinish(w http.ResponseWriter, r *http.Request) {
	var in peer.PairFinishRequest
	if err := decode(r, &in); err != nil {
		fail(w, err)
		return
	}
	fp := peer.FromRequest(r.TLS)
	ps := s.pairs()
	ps.mu.Lock()
	defer ps.mu.Unlock()
	p, ok := ps.pending[in.Session]
	delete(ps.pending, in.Session)
	if !ok || p.fp != fp || time.Now().After(p.until) {
		writeJSON(w, 403, map[string]string{"error": "no pairing in progress; start again"})
		return
	}
	if !hmac.Equal(in.Confirm, p.expect) {
		s.App.Store.Audit("peer.pairing.failed", fp)
		writeJSON(w, 401, map[string]string{"error": "wrong PIN"})
		return
	}
	if _, open := CurrentPairing(s.App.Store); !open {
		writeJSON(w, 403, map[string]string{"error": "the pairing window closed; start again"})
		return
	}
	ClosePairing(s.App.Store)
	name := p.name
	if name == "" {
		name = "peer " + fp[:8]
	}
	if err := UpsertGrant(s.App.Store.PeerGrants, s.App.Store.SavePeerGrants, core.PeerGrant{Name: name, Fingerprint: fp, Control: p.control}); err != nil {
		fail(w, err)
		return
	}
	mirrored := false
	if p.port > 0 && p.ip != "" {
		if err := s.addPairedPeer(name, net.JoinHostPort(p.ip, strconv.Itoa(p.port)), fp); err == nil {
			mirrored = true
		} else {
			s.Log.Warn("pairing: could not add the peer", "err", err)
		}
	}
	s.App.Store.Audit("peer.paired", fmt.Sprintf("%s %s control=%v mirrored=%v", name, fp, p.control, mirrored))
	s.Log.Info("paired with another instance", "name", name, "fingerprint", fp, "control", p.control, "mirrored", mirrored)
	ps.last = &pairedNote{Name: name, At: time.Now()}
	s.App.Changed()
	writeJSON(w, 200, peer.PairFinishResponse{Control: p.control, Mirrored: mirrored})
}

// addPairedPeer mirrors an instance, updating the entry that already pins
// its fingerprint or adding one with an id made from its name.
func (s *Server) addPairedPeer(name, addr, fp string) error {
	peers := s.App.Store.Peers()
	found := false
	for i := range peers {
		if peers[i].Fingerprint == fp {
			peers[i].Addr, peers[i].Enabled, found = addr, true, true
			if peers[i].Name == "" {
				peers[i].Name = name
			}
		}
	}
	if !found {
		peers = append(peers, core.Peer{ID: peerID(name, peers), Name: name, Addr: addr, Fingerprint: fp, Enabled: true})
	}
	if err := s.App.Store.SavePeers(peers); err != nil {
		return err
	}
	go s.App.Claude.Refresh(context.Background())
	return nil
}

// peerID makes a peer id (lowercase letters, digits, - and _) from a name,
// unique among peers.
func peerID(name string, peers []core.Peer) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	base := strings.Trim(b.String(), "-")
	if len(base) > 32 {
		base = strings.Trim(base[:32], "-")
	}
	if base == "" {
		base = "peer"
	}
	id := base
	for i := 2; slices.ContainsFunc(peers, func(p core.Peer) bool { return p.ID == id }); i++ {
		id = base + "-" + strconv.Itoa(i)
	}
	return id
}

// ---- browser API ----

// peerPort is this instance's peer listener port when the listener is on a
// network address (so other machines can reach it), else 0.
func (s *Server) peerPort() int {
	host, port, err := net.SplitHostPort(s.PeerListen)
	if err != nil {
		return 0
	}
	if ip := net.ParseIP(host); (ip != nil && ip.IsLoopback()) || host == "localhost" {
		return 0
	}
	n, _ := strconv.Atoi(port)
	return n
}

func (s *Server) nearby(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	found, err := discovery.Browse(ctx, 1500*time.Millisecond)
	if err != nil {
		fail(w, err)
		return
	}
	type row struct {
		discovery.Found
		Mirrored bool `json:"mirrored"` // we mirror it
		Allowed  bool `json:"allowed"`  // it may connect here
	}
	out := []row{}
	for _, f := range found {
		if s.Peer != nil && f.Fingerprint == s.Peer.Fingerprint {
			continue
		}
		x := row{Found: f}
		x.Mirrored = slices.ContainsFunc(s.App.Store.Peers(), func(p core.Peer) bool { return p.Fingerprint == f.Fingerprint })
		_, x.Allowed = s.App.Store.PeerGrant(f.Fingerprint)
		out = append(out, x)
	}
	writeJSON(w, 200, map[string]any{"found": out, "listening": s.peerPort() > 0})
}

func (s *Server) pairingInfo(w http.ResponseWriter, r *http.Request) {
	win, open := CurrentPairing(s.App.Store)
	out := map[string]any{"open": open, "listen": s.PeerListen, "network": s.peerPort() > 0}
	if open {
		out["until"], out["control"], out["attempts_left"] = win.Until, win.Control, MaxPairAttempts-win.Attempts
		if !isLAN(r) { // the PIN is shown only on this machine
			out["pin"] = win.PIN
		}
	}
	if last := s.pairs().last; last != nil {
		out["last"] = last
	}
	writeJSON(w, 200, out)
}

// setPairing opens or closes the pairing window. Pairing grants another
// instance access, so like other grants it is only possible on loopback.
func (s *Server) setPairing(w http.ResponseWriter, r *http.Request) {
	if isLAN(r) {
		fail(w, errors.New("only on the loopback address"))
		return
	}
	var b struct {
		Open    bool `json:"open"`
		Control bool `json:"control"`
	}
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	if !b.Open {
		ClosePairing(s.App.Store)
		s.pairingInfo(w, r)
		return
	}
	if s.Peer == nil || s.PeerListen == "" {
		fail(w, errors.New("the peer listener is off, so other instances cannot reach this one; set AGENT_WORKSTREAM_PEER_LISTEN=0.0.0.0:7790 in the env file and restart"))
		return
	}
	s.pairs().last = nil
	if _, err := OpenPairing(s.App.Store, b.Control); err != nil {
		fail(w, err)
		return
	}
	s.pairingInfo(w, r)
}

// pairWith pairs with another instance using the PIN it shows.
func (s *Server) pairWith(w http.ResponseWriter, r *http.Request) {
	if isLAN(r) {
		fail(w, errors.New("only on the loopback address"))
		return
	}
	var b struct {
		Addr    string `json:"addr"`
		PIN     string `json:"pin"`
		Control bool   `json:"control"`
	}
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	if s.Peer == nil {
		fail(w, errors.New("this instance has no peer identity: "+s.PeerError))
		return
	}
	b.Addr, b.PIN = strings.TrimSpace(b.Addr), strings.ReplaceAll(strings.TrimSpace(b.PIN), " ", "")
	if err := ValidatePeerAddr(b.Addr); err != nil {
		fail(w, err)
		return
	}
	if len(b.PIN) != 6 || strings.Trim(b.PIN, "0123456789") != "" {
		fail(w, errors.New("the PIN is 6 digits"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	res, err := CompletePairing(ctx, s.App.Store, s.Peer, b.Addr, b.PIN, s.App.Claude.Host(), s.peerPort(), b.Control)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	go s.App.Claude.Refresh(context.Background())
	s.App.Changed()
	writeJSON(w, 200, res)
}

// PairResult is what pairing set up, from the side that entered the PIN.
type PairResult struct {
	Name        string `json:"name"`
	Fingerprint string `json:"fingerprint"`
	PeerID      string `json:"peer_id"`
	Control     bool   `json:"control"`  // it lets this instance control it
	Mirrored    bool   `json:"mirrored"` // it mirrors this instance
	Granted     bool   `json:"granted"`  // this instance lets it control here
}

// CompletePairing pairs with the instance at addr and records it here: it
// is mirrored, and allowed to connect back with control if control is set.
func CompletePairing(ctx context.Context, st *store.Store, id *peer.Identity, addr, pin, name string, port int, control bool) (PairResult, error) {
	p, err := peer.Pair(ctx, id, addr, pin, name, port)
	if err != nil {
		return PairResult{}, err
	}
	pname := cleanName(p.Name)
	if pname == "" {
		pname = "peer " + p.Fingerprint[:8]
	}
	peers := st.Peers()
	pid := ""
	for i := range peers {
		if peers[i].Fingerprint == p.Fingerprint {
			peers[i].Addr, peers[i].Enabled, pid = addr, true, peers[i].ID
		}
	}
	if pid == "" {
		pid = peerID(pname, peers)
		peers = append(peers, core.Peer{ID: pid, Name: pname, Addr: addr, Fingerprint: p.Fingerprint, Enabled: true})
	}
	if err := st.SavePeers(peers); err != nil {
		return PairResult{}, err
	}
	if err := UpsertGrant(st.PeerGrants, st.SavePeerGrants, core.PeerGrant{Name: pname, Fingerprint: p.Fingerprint, Control: control}); err != nil {
		return PairResult{}, err
	}
	st.Audit("peer.paired", fmt.Sprintf("%s %s at %s control=%v", pname, p.Fingerprint, addr, control))
	return PairResult{Name: pname, Fingerprint: p.Fingerprint, PeerID: pid, Control: p.Control, Mirrored: p.Mirrored, Granted: control}, nil
}
