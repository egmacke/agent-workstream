package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/peer"
	"github.com/egmacke/agent-workstream/internal/store"
)

// Peers: other agent-workstream instances. A peer stays authoritative for its
// own sessions: this dashboard mirrors them (ids prefixed "peer:<id>:")
// and forwards control actions, which the peer validates and applies
// exactly as if they came from its own browser. All traffic is mutual
// TLS 1.3 with both certificates pinned.

// PeerHello is what a peer says about itself.
type PeerHello struct {
	Host         string             `json:"host"`
	Version      string             `json:"version"`
	Fingerprint  string             `json:"fingerprint"`
	Name         string             `json:"name"`    // the name the peer knows this dashboard by
	Control      bool               `json:"control"` // whether the peer lets this dashboard control sessions
	Environments []core.Environment `json:"environments"`
}

// PeerState is a snapshot of a peer's sessions and requests.
type PeerState struct {
	Host     string            `json:"host"`
	At       time.Time         `json:"at"`
	Sessions []core.Session    `json:"sessions"`
	Requests []core.Request    `json:"requests"`
	Aliases  map[string]string `json:"aliases"`
}

// PeerEnv is an environment on a peer that sessions can be started in.
type PeerEnv struct {
	ID        string   `json:"id"` // peer:<peer id>:<environment id>
	Kind      string   `json:"kind"`
	Peer      string   `json:"peer"`
	PeerName  string   `json:"peer_name"`
	RemoteEnv string   `json:"remote_env"`
	Host      string   `json:"host"`
	Roots     []string `json:"roots"`
	Workspace string   `json:"workspace"`
}

type peerLive struct {
	live, controllable bool
	confidence, reason string
}

type peerClient struct {
	m      *Manager
	cfg    core.Peer
	sig    string
	client *http.Client
	stream *http.Client
	cancel context.CancelFunc
	kick   chan struct{}

	mu      sync.Mutex
	hello   *PeerHello
	helloAt time.Time
	lastOK  time.Time
	err     string
	backoff time.Duration
	nextTry time.Time
	live    map[string]peerLive
	aliased map[string]bool
	syncMu  sync.Mutex
}

// IsPeerID reports whether a session or request id is mirrored from a peer.
func IsPeerID(id string) bool { return strings.HasPrefix(id, "peer:") }

func peerPrefix(pid string) string { return "peer:" + pid + ":" }

func splitPeerID(id string) (pid, rest string, ok bool) {
	if !IsPeerID(id) {
		return "", "", false
	}
	pid, rest, ok = strings.Cut(id[len("peer:"):], ":")
	return pid, rest, ok && pid != "" && rest != ""
}

func peerSig(p core.Peer) string { b, _ := json.Marshal(p); return string(b) }

func newPeerClient(m *Manager, p core.Peer) *peerClient {
	tr := &http.Transport{TLSClientConfig: peer.ClientConfig(m.cfg.PeerIdentity, p.Fingerprint), TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout: 90 * time.Second, MaxIdleConnsPerHost: 2, ForceAttemptHTTP2: true}
	return &peerClient{m: m, cfg: p, sig: peerSig(p), kick: make(chan struct{}, 1), live: map[string]peerLive{}, aliased: map[string]bool{},
		client: &http.Client{Transport: tr, Timeout: 30 * time.Second}, stream: &http.Client{Transport: tr}}
}

// reconcilePeers starts, restarts and stops peer connections to match config.
func (m *Manager) reconcilePeers() {
	want := map[string]core.Peer{}
	if m.cfg.PeerIdentity != nil {
		for _, p := range m.Peers() {
			if p.Enabled {
				want[p.ID] = p
			}
		}
	}
	m.mu.Lock()
	var stopped []string
	for id, pc := range m.peers {
		if p, ok := want[id]; !ok || peerSig(p) != pc.sig {
			pc.cancel()
			delete(m.peers, id)
			stopped = append(stopped, id)
		}
	}
	for id, p := range want {
		if m.peers[id] == nil {
			pc := newPeerClient(m, p)
			ctx, cancel := context.WithCancel(m.runCtx)
			pc.cancel = cancel
			m.peers[id] = pc
			go pc.loop(ctx)
		}
	}
	m.mu.Unlock()
	for _, id := range stopped {
		if _, ok := want[id]; !ok {
			m.dropPeerMirror(id)
		}
	}
}

// dropPeerMirror removes the mirrored records of a peer that was removed.
func (m *Manager) dropPeerMirror(pid string) {
	prefix := peerPrefix(pid)
	sessions, _ := m.st.Sessions()
	for _, s := range sessions {
		if strings.HasPrefix(s.ID, prefix) {
			m.st.DeleteSession(s.ID)
		}
	}
	_, _ = m.st.DB.Exec(`DELETE FROM requests WHERE id LIKE ? ESCAPE '\'`, likePrefix(prefix))
	m.Notify()
}

func likePrefix(p string) string {
	return strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(p) + "%"
}

func (m *Manager) peerByID(pid string) *peerClient {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.peers[pid]
}

func (pc *peerClient) base() string { return "https://" + pc.cfg.Addr }

// do performs one JSON request against the peer API.
func (pc *peerClient) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, pc.base()+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := pc.client.Do(req)
	if err != nil {
		return fmt.Errorf("peer %s: %w", pc.cfg.Name, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		if out != nil {
			_ = json.Unmarshal(b, out) // e.g. the request record that accompanies a decide error
		}
		msg := firstNonEmpty(e.Error, strings.TrimSpace(string(b)), resp.Status)
		err := remoteErr(msg)
		if !errors.Is(err, ErrNotAllowed) && !errors.Is(err, ErrConflict) && !errors.Is(err, ErrExpired) && !errors.Is(err, ErrUnsupported) {
			switch resp.StatusCode {
			case 403, 404:
				err = fmt.Errorf("%w: %s", ErrNotAllowed, msg)
			case 409:
				err = fmt.Errorf("%w: %s", ErrConflict, msg)
			case 410:
				err = fmt.Errorf("%w: %s", ErrExpired, msg)
			case 501:
				err = fmt.Errorf("%w: %s", ErrUnsupported, msg)
			}
		}
		return fmt.Errorf("peer %s: %w", pc.cfg.Name, err)
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

func (pc *peerClient) loop(ctx context.Context) {
	for ctx.Err() == nil {
		if err := pc.sync(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			pc.mu.Lock()
			if pc.err == "" {
				pc.m.st.Bump() // reachability changed: cached overviews are out of date
			}
			pc.err = err.Error()
			if pc.backoff == 0 {
				pc.backoff = 5 * time.Second
			} else if pc.backoff < 5*time.Minute {
				pc.backoff *= 2
			}
			wait := pc.backoff
			pc.nextTry = time.Now().Add(wait)
			pc.mu.Unlock()
			pc.m.Notify()
			pc.sleep(ctx, wait)
			continue
		}
		if pc.m.Watching() {
			pc.streamOnce(ctx) // returns when the stream breaks or nobody watches
			pc.sleep(ctx, time.Second)
			continue
		}
		pc.idle(ctx)
	}
}

// idle waits for the idle poll interval, but returns early when a browser
// starts watching here (to switch to the change stream) or on a poke.
func (pc *peerClient) idle(ctx context.Context) {
	deadline := time.Now().Add(pc.m.cfg.PollIdle)
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-pc.kick:
			return
		case <-t.C:
			if pc.m.Watching() {
				return
			}
		}
	}
}

func (pc *peerClient) sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	case <-pc.kick:
	}
}

func (pc *peerClient) poke() {
	select {
	case pc.kick <- struct{}{}:
	default:
	}
}

// streamOnce follows the peer's change events while a browser is watching
// here, re-reading the peer's state after each.
func (pc *peerClient) streamOnce(ctx context.Context) {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-sctx.Done():
				return
			case <-t.C:
				if !pc.m.Watching() {
					cancel()
					return
				}
			}
		}
	}()
	req, _ := http.NewRequestWithContext(sctx, "GET", pc.base()+"/peer/v1/events", nil)
	resp, err := pc.stream.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return
	}
	dirty := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-sctx.Done():
				return
			case <-dirty:
				time.Sleep(300 * time.Millisecond)
				_ = pc.sync(sctx)
			}
		}
	}()
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "event: changed") {
			select {
			case dirty <- struct{}{}:
			default:
			}
		}
	}
}

// sync reads the peer's hello (every 5 minutes) and state, and mirrors it.
func (pc *peerClient) sync(ctx context.Context) error {
	pc.syncMu.Lock()
	defer pc.syncMu.Unlock()
	pc.mu.Lock()
	needHello := pc.hello == nil || time.Since(pc.helloAt) > 5*time.Minute
	pc.mu.Unlock()
	if needHello {
		var h PeerHello
		if err := pc.do(ctx, "GET", "/peer/v1/hello", nil, &h); err != nil {
			return err
		}
		pc.mu.Lock()
		pc.hello, pc.helloAt = &h, time.Now()
		pc.mu.Unlock()
	}
	var st PeerState
	if err := pc.do(ctx, "GET", "/peer/v1/state", nil, &st); err != nil {
		return err
	}
	pc.apply(st)
	pc.mu.Lock()
	if pc.err != "" || pc.lastOK.IsZero() {
		pc.m.st.Bump()
	}
	pc.lastOK, pc.err, pc.backoff, pc.nextTry = time.Now(), "", 0, time.Time{}
	pc.mu.Unlock()
	pc.m.Notify()
	return nil
}

// mapSession turns a peer's session record into its local mirror.
func (pc *peerClient) mapSession(rs core.Session) core.Session {
	prefix := peerPrefix(pc.cfg.ID)
	ls := rs
	ls.ID = prefix + rs.ID
	if rs.ParentID != "" {
		ls.ParentID = prefix + rs.ParentID
	}
	ls.Provider = "peer"
	ls.Env = "peer:" + pc.cfg.ID
	if rs.Env != "" {
		ls.Env += ":" + rs.Env
	}
	ls.Workspace = pc.cfg.Workspace
	if rs.HandoffCmd != "" && !strings.HasPrefix(rs.HandoffCmd, "ssh ") {
		ls.HandoffCmd = "ssh -t " + rs.Host + " " + rs.HandoffCmd
	}
	ls.Live, ls.Confidence = false, ""
	return ls
}

func (pc *peerClient) mapRequest(rr core.Request) core.Request {
	prefix := peerPrefix(pc.cfg.ID)
	lr := rr
	lr.ID, lr.SessionID = prefix+rr.ID, prefix+rr.SessionID
	if rr.Origin != "hook" {
		lr.Origin = "peer"
	}
	return lr
}

func (pc *peerClient) remember(rs core.Session, local string) {
	pc.live[local] = peerLive{live: rs.Live, controllable: rs.Controllable, confidence: rs.Confidence, reason: rs.ControlReason}
}

func (pc *peerClient) apply(st PeerState) {
	m := pc.m
	prefix := peerPrefix(pc.cfg.ID)
	seen := map[string]bool{}
	live := map[string]peerLive{}
	for _, rs := range st.Sessions {
		if rs.Provider == "peer" || IsPeerID(rs.ID) {
			continue // never re-mirror a peer's own mirrors
		}
		ls := pc.mapSession(rs)
		seen[ls.ID] = true
		live[ls.ID] = peerLive{live: rs.Live, controllable: rs.Controllable, confidence: rs.Confidence, reason: rs.ControlReason}
		if old, ok := m.st.Session(ls.ID); !ok || !sameJSON(old, ls) {
			_ = m.st.SaveSession(ls)
		}
	}
	pc.mu.Lock()
	pc.live = live
	pc.mu.Unlock()
	sessions, _ := m.st.Sessions()
	for _, s := range sessions {
		if strings.HasPrefix(s.ID, prefix) && !seen[s.ID] {
			m.st.DeleteSession(s.ID)
		}
	}
	reported := map[string]bool{}
	for _, rr := range st.Requests {
		if IsPeerID(rr.ID) {
			continue
		}
		lr := pc.mapRequest(rr)
		reported[lr.ID] = true
		if old, ok := m.st.Request(lr.ID); !ok || !sameJSON(old, lr) {
			_ = m.st.SaveRequest(lr)
		}
	}
	pending, _ := m.st.Requests("", true, 1000)
	now := time.Now()
	for _, r := range pending {
		if strings.HasPrefix(r.ID, prefix) && !reported[r.ID] {
			r.State, r.DecidedAt, r.Outcome = "cancelled", &now, "No longer pending on "+pc.cfg.Name
			_ = m.st.SaveRequest(r)
		}
	}
	// Placeholders the peer renamed once Claude reported the session id.
	for ph, real := range st.Aliases {
		lph, lreal := prefix+ph, prefix+real
		pc.mu.Lock()
		done := pc.aliased[lph]
		pc.aliased[lph] = true
		pc.mu.Unlock()
		if done {
			continue
		}
		m.mu.Lock()
		m.alias[lph] = lreal
		m.mu.Unlock()
		_, _ = m.st.DB.Exec(`UPDATE links SET dst=? WHERE dst=?`, lreal, lph)
	}
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

func (pc *peerClient) status() RemoteStatus {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	reach := !pc.lastOK.IsZero() && time.Since(pc.lastOK) < pc.m.liveWindow() && pc.err == ""
	st := RemoteStatus{Env: "peer:" + pc.cfg.ID, Kind: "peer", Name: pc.cfg.Name, Target: pc.cfg.Addr, Connected: reach, Error: pc.err, Fingerprint: pc.cfg.Fingerprint}
	if pc.hello != nil {
		st.Host, st.Control = pc.hello.Host, pc.hello.Control
	}
	if !pc.lastOK.IsZero() {
		t := pc.lastOK
		st.LastOK = &t
	}
	if !reach && pc.nextTry.After(time.Now()) {
		t := pc.nextTry
		st.RetryAt = &t
	}
	return st
}

// decorate sets liveness and controllability of a mirrored session.
func (pc *peerClient) decorate(s *core.Session) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	reach := !pc.lastOK.IsZero() && time.Since(pc.lastOK) < pc.m.liveWindow() && pc.err == ""
	l, ok := pc.live[s.ID]
	control := pc.hello != nil && pc.hello.Control
	switch {
	case !reach:
		s.Live, s.Confidence, s.Controllable = false, core.Stale, false
		s.ControlReason = "Peer " + pc.cfg.Name + " is unreachable" + map[bool]string{true: ": " + pc.err, false: ""}[pc.err != ""]
	case !ok:
		s.Live, s.Confidence, s.Controllable = false, core.Stale, false
	default:
		s.Live, s.Confidence = l.live, l.confidence
		s.Controllable = l.controllable && control
		s.ControlReason = l.reason
		if l.controllable && !control {
			s.ControlReason = "Peer " + pc.cfg.Name + " has not granted this dashboard control."
		}
	}
}

// ---- Manager entry points ----

// PeerStatuses reports each configured peer connection.
func (m *Manager) peerStatuses() []RemoteStatus {
	m.mu.Lock()
	pcs := make([]*peerClient, 0, len(m.peers))
	for _, pc := range m.peers {
		pcs = append(pcs, pc)
	}
	m.mu.Unlock()
	out := make([]RemoteStatus, 0, len(pcs))
	for _, pc := range pcs {
		out = append(out, pc.status())
	}
	return out
}

// TestPeer syncs a peer now and returns its status.
func (m *Manager) TestPeer(ctx context.Context, pid string) (RemoteStatus, error) {
	m.reconcilePeers()
	pc := m.peerByID(pid)
	if pc == nil {
		return RemoteStatus{}, fmt.Errorf("%w: no enabled peer %q (or no peer identity)", ErrNotAllowed, pid)
	}
	pc.mu.Lock()
	pc.hello = nil // re-read the grant
	pc.mu.Unlock()
	err := pc.sync(ctx)
	if err != nil {
		pc.mu.Lock()
		if pc.err == "" {
			m.st.Bump()
		}
		pc.err = err.Error()
		pc.mu.Unlock()
	}
	return pc.status(), err
}

// PeerEnvironments lists environments on peers that granted control.
func (m *Manager) PeerEnvironments() []PeerEnv {
	m.mu.Lock()
	pcs := make([]*peerClient, 0, len(m.peers))
	for _, pc := range m.peers {
		pcs = append(pcs, pc)
	}
	m.mu.Unlock()
	out := []PeerEnv{}
	for _, pc := range pcs {
		pc.mu.Lock()
		h := pc.hello
		pc.mu.Unlock()
		if h == nil || !h.Control {
			continue
		}
		for _, e := range h.Environments {
			out = append(out, PeerEnv{ID: "peer:" + pc.cfg.ID + ":" + e.ID, Kind: e.Kind, Peer: pc.cfg.ID, PeerName: pc.cfg.Name, RemoteEnv: e.ID,
				Host: firstNonEmpty(e.Host, h.Host), Roots: e.Roots, Workspace: pc.cfg.Workspace})
		}
	}
	return out
}

// Aliases returns placeholder -> real session ids (served to peers).
func (m *Manager) Aliases() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.alias))
	for k, v := range m.alias {
		if !IsPeerID(k) {
			out[k] = v
		}
	}
	return out
}

func (m *Manager) peerFor(id string) (*peerClient, string, error) {
	pid, rest, ok := splitPeerID(id)
	if !ok {
		return nil, "", fmt.Errorf("%w: not a peer id", ErrNotAllowed)
	}
	pc := m.peerByID(pid)
	if pc == nil {
		return nil, "", fmt.Errorf("%w: peer %q is not configured or not enabled", ErrUnsupported, pid)
	}
	return pc, rest, nil
}

func peerCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 45*time.Second)
}

func (m *Manager) peerStart(o StartOpts) (core.Session, error) {
	pc, remoteEnv, err := m.peerFor(o.Env)
	if err != nil {
		return core.Session{}, err
	}
	body := StartOpts{Env: remoteEnv, Cwd: o.Cwd, Prompt: o.Prompt, Resume: o.Resume, PermissionMode: o.PermissionMode, Model: o.Model}
	var rs core.Session
	ctx, cancel := peerCtx()
	defer cancel()
	if err := pc.do(ctx, "POST", "/peer/v1/start", body, &rs); err != nil {
		return core.Session{}, err
	}
	ls := pc.mapSession(rs)
	pc.mu.Lock()
	pc.remember(rs, ls.ID)
	pc.mu.Unlock()
	_ = m.st.SaveSession(ls)
	m.st.Audit("session.start", fmt.Sprintf("%s via peer %s cwd=%s resume=%s", ls.ID, pc.cfg.Name, o.Cwd, o.Resume))
	if o.LinkItem != "" {
		_ = m.st.SetManualLink(o.Workspace, core.Link{Src: o.LinkItem, Dst: ls.ID, Kind: core.LinkSession, Evidence: "started from dashboard (peer " + pc.cfg.Name + ")"}, core.OriginManual)
	}
	pc.poke()
	m.Notify()
	m.Decorate(&ls, time.Now())
	return ls, nil
}

func (m *Manager) peerControl(id, op, text string) error {
	pc, rid, err := m.peerFor(id)
	if err != nil {
		return err
	}
	ctx, cancel := peerCtx()
	defer cancel()
	body := map[string]string{"id": rid}
	if op == "send" {
		body["text"] = text
	}
	if err := pc.do(ctx, "POST", "/peer/v1/"+op, body, nil); err != nil {
		return err
	}
	m.st.Audit("session."+op, id)
	pc.poke()
	return nil
}

func (m *Manager) peerDecide(reqID string, d Decision) (core.Request, error) {
	pc, rid, err := m.peerFor(reqID)
	if err != nil {
		return core.Request{}, err
	}
	var resp struct {
		Request core.Request `json:"request"`
	}
	ctx, cancel := peerCtx()
	defer cancel()
	err = pc.do(ctx, "POST", "/peer/v1/decide", map[string]any{"request_id": rid, "behavior": d.Behavior, "message": d.Message, "answers": d.Answers}, &resp)
	r := core.Request{}
	if resp.Request.ID != "" {
		r = pc.mapRequest(resp.Request)
		_ = m.st.SaveRequest(r)
	} else if old, ok := m.st.Request(reqID); ok {
		r = old
	}
	if err == nil {
		m.st.Audit("request."+r.State, r.ID+" "+r.Summary)
	}
	pc.poke()
	m.Notify()
	return r, err
}

// PeerSession fetches a mirrored session's detail from its peer.
func (m *Manager) PeerSession(id string, after int64) (core.Session, []core.Request, []store.TranscriptEntry, error) {
	pc, rid, err := m.peerFor(id)
	if err != nil {
		return core.Session{}, nil, nil, err
	}
	var det struct {
		Row        core.Session            `json:"row"`
		Requests   []core.Request          `json:"requests"`
		Transcript []store.TranscriptEntry `json:"transcript"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pc.do(ctx, "GET", "/peer/v1/session?id="+url.QueryEscape(rid)+fmt.Sprintf("&after=%d", after), nil, &det); err != nil {
		return core.Session{}, nil, nil, err
	}
	ls := pc.mapSession(det.Row)
	pc.mu.Lock()
	pc.remember(det.Row, ls.ID)
	pc.mu.Unlock()
	m.Decorate(&ls, time.Now())
	reqs := make([]core.Request, 0, len(det.Requests))
	for _, r := range det.Requests {
		reqs = append(reqs, pc.mapRequest(r))
	}
	if det.Transcript == nil {
		det.Transcript = []store.TranscriptEntry{}
	}
	return ls, reqs, det.Transcript, nil
}

// peerReach describes reachability of a mirrored session's peer.
func (m *Manager) peerReach(s core.Session) string {
	pid, _, _ := splitPeerID(s.ID)
	pc := m.peerByID(pid)
	if pc == nil {
		return "unreachable: peer removed or disabled"
	}
	st := pc.status()
	if st.Connected {
		return "reachable via peer " + pc.cfg.Name + " (" + pc.cfg.Addr + ", mutual TLS)"
	}
	if st.Error != "" {
		return "unreachable: " + st.Error
	}
	return "unreachable: peer " + pc.cfg.Name + " not connected yet"
}
