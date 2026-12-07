package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/egmacke/agent-workstream/internal/peer"
)

func startPeerListener(t *testing.T, in *instance) string {
	t.Helper()
	ts := httptest.NewUnstartedServer(in.srv.PeerHandler())
	ts.TLS = in.srv.PeerTLS()
	ts.StartTLS()
	t.Cleanup(ts.Close)
	in.srv.PeerListen = ts.Listener.Addr().String()
	return in.srv.PeerListen
}

func wrongPIN(pin string) string {
	if pin == "000000" {
		return "000001"
	}
	return "000000"
}

func TestPairingWithPIN(t *testing.T) {
	box := newInstance(t, "box", true)
	laptop := newInstance(t, "laptop", false)
	addr := startPeerListener(t, box)
	ctx := context.Background()

	// Closed window: an unknown certificate is refused in the handshake.
	if _, err := CompletePairing(ctx, laptop.app.Store, laptop.id, addr, "123456", "laptop", 7790, true); err == nil {
		t.Fatal("pairing succeeded with no window open")
	}

	win, err := OpenPairing(box.app.Store, true)
	if err != nil {
		t.Fatal(err)
	}
	// While open, an unknown certificate reaches only the pairing endpoints.
	hc := peerClient(t, laptop.id, box.id.Fingerprint)
	if resp, err := hc.Get("https://" + addr + "/peer/v1/state"); err != nil || resp.StatusCode != 403 {
		t.Fatalf("state with an unknown certificate: %v %v", resp, err)
	}

	// A wrong PIN is refused and uses up an attempt.
	if _, err := CompletePairing(ctx, laptop.app.Store, laptop.id, addr, wrongPIN(win.PIN), "laptop", 7790, true); !errors.Is(err, peer.ErrWrongPIN) {
		t.Fatalf("wrong PIN: got %v", err)
	}
	if len(laptop.app.Store.Peers()) != 0 || len(box.app.Store.PeerGrants()) != 0 {
		t.Fatal("a wrong PIN must change nothing")
	}

	res, err := CompletePairing(ctx, laptop.app.Store, laptop.id, addr, win.PIN, "laptop", 7790, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Name != "box" || res.Fingerprint != box.id.Fingerprint || !res.Control || !res.Mirrored || !res.Granted {
		t.Fatalf("unexpected result %+v", res)
	}
	// The laptop mirrors the box and lets it connect back.
	ps := laptop.app.Store.Peers()
	if len(ps) != 1 || ps[0].Fingerprint != box.id.Fingerprint || ps[0].Addr != addr || ps[0].ID != "box" {
		t.Fatalf("laptop peers %+v", ps)
	}
	if g, ok := laptop.app.Store.PeerGrant(box.id.Fingerprint); !ok || !g.Control {
		t.Fatalf("laptop grant %+v %v", g, ok)
	}
	// The box lets the laptop control it, and mirrors it at the address the
	// request came from with the port it announced.
	if g, ok := box.app.Store.PeerGrant(laptop.id.Fingerprint); !ok || !g.Control || g.Name != "laptop" {
		t.Fatalf("box grant %+v %v", g, ok)
	}
	bp := box.app.Store.Peers()
	if len(bp) != 1 || bp[0].Fingerprint != laptop.id.Fingerprint || bp[0].Addr != "127.0.0.1:7790" {
		t.Fatalf("box peers %+v", bp)
	}
	// The PIN was single use.
	if _, open := CurrentPairing(box.app.Store); open {
		t.Fatal("pairing window still open after pairing")
	}
	// The paired laptop now uses the ordinary peer API.
	if st, err := laptop.app.Claude.TestPeer(ctx, "box"); err != nil || !st.Control {
		t.Fatalf("test peer after pairing: %+v %v", st, err)
	}
}

func TestPairingAttemptsRunOut(t *testing.T) {
	box := newInstance(t, "box", false)
	laptop := newInstance(t, "laptop", false)
	addr := startPeerListener(t, box)
	ctx := context.Background()
	win, _ := OpenPairing(box.app.Store, false)
	for range MaxPairAttempts {
		if _, err := CompletePairing(ctx, laptop.app.Store, laptop.id, addr, wrongPIN(win.PIN), "laptop", 0, false); !errors.Is(err, peer.ErrWrongPIN) {
			t.Fatalf("wrong PIN: got %v", err)
		}
	}
	// The window is spent: even the right PIN no longer works.
	if _, err := CompletePairing(ctx, laptop.app.Store, laptop.id, addr, win.PIN, "laptop", 0, false); err == nil {
		t.Fatal("pairing succeeded after the attempts ran out")
	}
	if len(box.app.Store.PeerGrants()) != 0 {
		t.Fatal("grant added")
	}
}

func TestPairingOneWayWithoutListener(t *testing.T) {
	box := newInstance(t, "box", false)
	laptop := newInstance(t, "laptop", false)
	addr := startPeerListener(t, box)
	win, _ := OpenPairing(box.app.Store, false)
	res, err := CompletePairing(context.Background(), laptop.app.Store, laptop.id, addr, win.PIN, "laptop", 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Mirrored || res.Control {
		t.Fatalf("box should neither mirror the laptop nor grant control: %+v", res)
	}
	if len(box.app.Store.Peers()) != 0 {
		t.Fatal("box added a peer with no address")
	}
	if g, ok := box.app.Store.PeerGrant(laptop.id.Fingerprint); !ok || g.Control {
		t.Fatalf("box grant %+v %v", g, ok)
	}
}

func TestPeerID(t *testing.T) {
	if got := peerID("Build Box.local", nil); got != "build-box-local" {
		t.Fatal(got)
	}
	if got := peerID("!!!", nil); got != "peer" {
		t.Fatal(got)
	}
	if got := peerID(strings.Repeat("a", 40), nil); len(got) != 32 {
		t.Fatal(got)
	}
}

func peerClient(t *testing.T, id *peer.Identity, pin string) *http.Client {
	t.Helper()
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: peer.ClientConfig(id, pin)}}
	t.Cleanup(c.CloseIdleConnections)
	return c
}
