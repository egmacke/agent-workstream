package peer

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// Pairing turns a PIN shown on one instance into mutual trust: each side
// learns and pins the other's certificate, and each grants the other the
// access chosen on its own screen. The exchange runs over the peer listener
// in two requests:
//
//	start   client → {SPAKE2 share A, its name and peer port}
//	        server ← {session, SPAKE2 share B, server confirmation}
//	finish  client → {session, client confirmation}   (sent only if the
//	                                                  server's confirmation
//	                                                  proved the same PIN)
//	        server ← {what it granted}
//
// The server counts every start against the PIN, so a wrong guess costs an
// attacker one of a few attempts.

// PairStartRequest is the client's first message.
type PairStartRequest struct {
	Msg  []byte `json:"msg"`
	Name string `json:"name"`
	// Port of the client's own peer listener on a network address, or 0.
	// With it the server mirrors the client too.
	Port int `json:"port,omitempty"`
}

// PairStartResponse is the server's answer.
type PairStartResponse struct {
	Session string `json:"session"`
	Msg     []byte `json:"msg"`
	Confirm []byte `json:"confirm"`
	Name    string `json:"name"`
}

// PairFinishRequest completes the exchange.
type PairFinishRequest struct {
	Session string `json:"session"`
	Confirm []byte `json:"confirm"`
}

// PairFinishResponse says what the server set up.
type PairFinishResponse struct {
	Control  bool `json:"control"`  // the server lets the client control it
	Mirrored bool `json:"mirrored"` // the server now mirrors the client
}

// Paired is the result of a successful pairing, from the client's side.
type Paired struct {
	Name        string
	Fingerprint string
	Addr        string
	PairFinishResponse
}

// ErrWrongPIN means the other instance used a different PIN.
var ErrWrongPIN = errors.New("the PIN does not match the one shown on the other instance")

// Pair runs the client side of pairing against the peer listener at addr.
// port is this instance's own peer listener port on a network address, or 0.
func Pair(ctx context.Context, id *Identity, addr, pin, name string, port int) (Paired, error) {
	fp, err := probe(ctx, id, addr)
	if err != nil {
		return Paired{}, err
	}
	if fp == id.Fingerprint {
		return Paired{}, errors.New("that address is this instance")
	}
	hc := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{TLSClientConfig: ClientConfig(id, fp)}}
	defer hc.CloseIdleConnections()
	sp, err := NewSpake(true, pin, id.Fingerprint, fp)
	if err != nil {
		return Paired{}, err
	}
	var st PairStartResponse
	if err := post(ctx, hc, addr, "start", PairStartRequest{Msg: sp.Message(), Name: name, Port: port}, &st); err != nil {
		return Paired{}, err
	}
	send, expect, err := sp.Confirmations(st.Msg)
	if err != nil {
		return Paired{}, err
	}
	if !hmac.Equal(expect, st.Confirm) {
		return Paired{}, ErrWrongPIN
	}
	var done PairFinishResponse
	if err := post(ctx, hc, addr, "finish", PairFinishRequest{Session: st.Session, Confirm: send}, &done); err != nil {
		return Paired{}, err
	}
	return Paired{Name: st.Name, Fingerprint: fp, Addr: addr, PairFinishResponse: done}, nil
}

// probe connects once to learn the server's certificate fingerprint. It is
// not trusted yet: the SPAKE2 exchange, which is bound to it, proves it.
func probe(ctx context.Context, id *Identity, addr string) (string, error) {
	var fp string
	cfg := &tls.Config{
		MinVersion:         tls.VersionTLS13,
		Certificates:       []tls.Certificate{id.Cert},
		InsecureSkipVerify: true, // authenticated by the PIN exchange instead
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			var err error
			fp, err = leafFingerprint(raw)
			return err
		},
	}
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: cfg}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", fmt.Errorf("could not reach %s: %w (is pairing allowed there right now?)", addr, err)
	}
	_ = c.Close()
	return fp, nil
}

func post(ctx context.Context, hc *http.Client, addr, step string, in, out any) error {
	b, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, "POST", "https://"+addr+"/peer/v1/pair/"+step, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		var e struct{ Error string }
		if json.Unmarshal(body, &e) == nil && e.Error != "" {
			if resp.StatusCode == http.StatusUnauthorized {
				return ErrWrongPIN
			}
			return errors.New(e.Error)
		}
		return fmt.Errorf("pairing %s: HTTP %d", step, resp.StatusCode)
	}
	return json.Unmarshal(body, out)
}
