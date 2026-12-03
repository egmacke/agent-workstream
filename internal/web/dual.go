package web

import (
	"bufio"
	"crypto/tls"
	"errors"
	"log"
	"net"
	"net/http"
	"sync"
	"time"
)

// One port for everyone: the main listener may bind a network address.
// Connections from this machine (loopback) get the dashboard as before,
// over plain HTTP or TLS, without a login. Connections from elsewhere must
// speak TLS and sign in; plain HTTP from them only gets a redirect to
// https on the same port. The protocol is told apart by the first byte
// (0x16 starts a TLS handshake).

// DualServers returns the plain and TLS servers for a dual listener.
func (s *Server) DualServers(tc *tls.Config, errLog *log.Logger) (plain, secure *http.Server) {
	local := s.Handler()
	network := s.LANHandler()
	plain = &http.Server{ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second, ErrorLog: errLog,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if loopbackPeer(r) {
				local.ServeHTTP(w, r)
				return
			}
			// Never serve content unencrypted off this machine.
			if !s.lanHostOK(r.Host) {
				http.Error(w, "host not allowed", http.StatusMisdirectedRequest)
				return
			}
			w.Header().Set("Connection", "close")
			http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusPermanentRedirect)
		})}
	secure = &http.Server{ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second, ErrorLog: errLog, TLSConfig: tc,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if loopbackPeer(r) && s.allowed[r.Host] {
				local.ServeHTTP(w, r)
				return
			}
			network.ServeHTTP(w, r)
		})}
	return plain, secure
}

func loopbackPeer(r *http.Request) bool {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(h)
	return err == nil && ip != nil && ip.IsLoopback()
}

// ServeDual accepts on ln and hands each connection to plain or secure.
// It returns when ln is closed.
func ServeDual(ln net.Listener, plain, secure *http.Server) error {
	pl, tl := newChanListener(ln.Addr()), newChanListener(ln.Addr())
	go func() { _ = plain.Serve(pl) }()
	go func() { _ = secure.ServeTLS(tl, "", "") }()
	defer pl.Close()
	defer tl.Close()
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return http.ErrServerClosed
			}
			return err
		}
		go func() {
			_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
			br := bufio.NewReader(c)
			b, err := br.Peek(1)
			_ = c.SetReadDeadline(time.Time{})
			if err != nil {
				_ = c.Close()
				return
			}
			pc := &peekedConn{Conn: c, r: br}
			if b[0] == 0x16 {
				tl.put(pc)
			} else {
				pl.put(pc)
			}
		}()
	}
}

type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (p *peekedConn) Read(b []byte) (int, error) { return p.r.Read(b) }

type chanListener struct {
	addr net.Addr
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
}

func newChanListener(a net.Addr) *chanListener {
	return &chanListener{addr: a, ch: make(chan net.Conn), done: make(chan struct{})}
}

func (l *chanListener) put(c net.Conn) {
	select {
	case l.ch <- c:
	case <-l.done:
		_ = c.Close()
	}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return l.addr }
