package web

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egmacke/agent-workstream/internal/app"
	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/peer"
	"github.com/egmacke/agent-workstream/internal/store"
)

type instance struct {
	srv *Server
	app *app.App
	id  *peer.Identity
}

func newInstance(t *testing.T, host string, demo bool) *instance {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	id, err := peer.LoadOrCreate(filepath.Join(dir, "peer"))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cm := claude.New(claude.Config{Host: host, Demo: demo, PeerIdentity: id}, st, log)
	a := app.New(app.Config{Demo: demo}, st, cm, log)
	if demo {
		_ = st.SaveWorkspace(core.Workspace{ID: "w", Name: "W", Demo: true,
			Environments: []core.Environment{{ID: "demo", Kind: "local", Enabled: true, Roots: []string{"/demo"}}}})
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go cm.Run(ctx)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, ok := st.Session("demo:" + host + ":demo-a1"); ok {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	return &instance{srv: &Server{App: a, Log: log, Addr: "127.0.0.1:7788", Version: "test", Peer: id}, app: a, id: id}
}

func TestPeersMutualTLS(t *testing.T) {
	remote := newInstance(t, "box", true)
	local := newInstance(t, "laptop", false)

	ts := httptest.NewUnstartedServer(remote.srv.PeerHandler())
	ts.TLS = remote.srv.PeerTLS()
	ts.StartTLS()
	t.Cleanup(ts.Close)
	addr := ts.Listener.Addr().String()

	setPeer := func(fp string) {
		_ = local.app.Store.SavePeers([]core.Peer{{ID: "box", Name: "Box", Addr: addr, Fingerprint: fp, Enabled: true}})
	}
	cm := local.app.Claude
	ctx := context.Background()

	// Wrong pin: the connection is refused before any data is exchanged.
	setPeer(strings.Repeat("ab", 32))
	if _, err := cm.TestPeer(ctx, "box"); err == nil || !strings.Contains(err.Error(), "does not match the pinned") {
		t.Fatalf("wrong pin should fail, got %v", err)
	}

	// Correct pin, but the remote has not allowed this instance.
	setPeer(remote.id.Fingerprint)
	if _, err := cm.TestPeer(ctx, "box"); err == nil {
		t.Fatal("an unknown client certificate should be refused")
	}

	// Read-only grant: sessions are mirrored, control is refused.
	if err := UpsertGrant(remote.app.Store.PeerGrants, remote.app.Store.SavePeerGrants, core.PeerGrant{Name: "laptop", Fingerprint: local.id.Fingerprint}); err != nil {
		t.Fatal(err)
	}
	st, err := cm.TestPeer(ctx, "box")
	if err != nil || !st.Connected || st.Control || st.Host != "box" {
		t.Fatalf("read-only sync: %v %+v", err, st)
	}
	mid := "peer:box:demo:box:demo-a1"
	s, ok := local.app.Store.Session(mid)
	if !ok || s.Provider != "peer" || s.Env != "peer:box:demo" {
		t.Fatalf("mirrored session: %v %+v", ok, s)
	}
	cm.Decorate(&s, time.Now())
	if !s.Live || s.Controllable {
		t.Fatalf("read-only mirror should be live and not controllable: live=%v ctl=%v", s.Live, s.Controllable)
	}
	reqs, _ := local.app.Store.Requests(mid, true, 5)
	if len(reqs) != 1 || reqs[0].Origin != "peer" {
		t.Fatalf("mirrored pending request: %+v", reqs)
	}
	if _, err := cm.Decide(reqs[0].ID, claude.Decision{Behavior: "allow"}); !errors.Is(err, claude.ErrNotAllowed) {
		t.Fatalf("decide without control grant: %v", err)
	}
	if len(cm.PeerEnvironments()) != 0 {
		t.Fatal("no start targets without a control grant")
	}

	// Control grant: decisions go to the peer, which rejects duplicates.
	_ = UpsertGrant(remote.app.Store.PeerGrants, remote.app.Store.SavePeerGrants, core.PeerGrant{Name: "laptop", Fingerprint: local.id.Fingerprint, Control: true})
	if st, err := cm.TestPeer(ctx, "box"); err != nil || !st.Control {
		t.Fatalf("control sync: %v %+v", err, st)
	}
	got, err := cm.Decide(reqs[0].ID, claude.Decision{Behavior: "allow"})
	if err != nil || got.State != "allowed" || got.ID != reqs[0].ID {
		t.Fatalf("decide via peer: %v %+v", err, got)
	}
	if orig, _ := remote.app.Store.Request(strings.TrimPrefix(reqs[0].ID, "peer:box:")); orig.State != "allowed" {
		t.Fatalf("the peer should record the decision, got %s", orig.State)
	}
	if _, err := cm.Decide(reqs[0].ID, claude.Decision{Behavior: "deny"}); !errors.Is(err, claude.ErrConflict) {
		t.Fatalf("duplicate decision via peer: %v", err)
	}

	// Start a session on the peer's environment; detail comes from the peer.
	envs := cm.PeerEnvironments()
	if len(envs) != 1 || envs[0].ID != "peer:box:demo" {
		t.Fatalf("peer environments: %+v", envs)
	}
	ns, err := cm.Start(claude.StartOpts{Env: "peer:box:demo", Cwd: "/demo/synap/main", Prompt: "hello from the laptop"})
	if err != nil || !strings.HasPrefix(ns.ID, "peer:box:demo:box:") {
		t.Fatalf("start via peer: %v %+v", err, ns)
	}
	if _, err := cm.Start(claude.StartOpts{Env: "peer:box:demo", Cwd: "/etc", Prompt: "x"}); !errors.Is(err, claude.ErrNotAllowed) {
		t.Fatalf("start outside the peer's roots: %v", err)
	}
	det, err := local.app.SessionDetail(ns.ID, 0)
	if err != nil || len(det.Transcript) == 0 || det.Transcript[0].Text != "hello from the laptop" {
		t.Fatalf("detail via peer: %v %+v", err, det)
	}

	// Revoking the grant stops access on the next request.
	_ = remote.app.Store.SavePeerGrants(nil)
	if _, err := cm.TestPeer(ctx, "box"); err == nil {
		t.Fatal("revoked peer still connected")
	}
	s, _ = local.app.Store.Session(mid)
	cm.Decorate(&s, time.Now())
	if s.Live || s.Confidence != core.Stale || s.Controllable {
		t.Fatalf("unreachable peer's sessions must be stale: %+v", s)
	}

	// Removing the peer drops its mirror.
	_ = local.app.Store.SavePeers(nil)
	cm.Refresh(ctx)
	if _, ok := local.app.Store.Session(mid); ok {
		t.Fatal("mirror kept after the peer was removed")
	}
}

func TestPeerIdentity(t *testing.T) {
	dir := t.TempDir()
	a, err := peer.LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := peer.LoadOrCreate(dir)
	if err != nil || a.Fingerprint != b.Fingerprint {
		t.Fatal("identity should be stable across loads")
	}
	if fp, err := peer.Normalize("SHA256:" + strings.ToUpper(peer.Pretty(a.Fingerprint))); err != nil || fp != a.Fingerprint {
		t.Fatalf("normalize: %v %s", err, fp)
	}
	if _, err := peer.Normalize("abc"); err == nil {
		t.Fatal("short fingerprint accepted")
	}
}
