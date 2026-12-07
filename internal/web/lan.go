package web

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html/template"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egmacke/agent-workstream/internal/store"
)

// Network access: the same UI on a non-loopback address, only over HTTPS
// (TLS 1.3) and only after a password login. The loopback listener is
// unchanged and needs no login; Claude hooks are accepted only there.

// LANConfig configures the network listener.
type LANConfig struct {
	Addr        string // e.g. 0.0.0.0:7443
	Fingerprint string // SHA-256 of the served certificate (hex)
	CertPath    string
	Custom      bool // certificate supplied by the user
}

type ctxKey int

const lanKey ctxKey = 1

func isLAN(r *http.Request) bool { return r.Context().Value(lanKey) != nil }

const (
	cookieName      = "__Host-agent_workstream"
	sessionLifetime = 30 * 24 * time.Hour
	pbkdf2Iter      = 600_000
	minPassword     = 12
)

type webSession struct {
	Expires time.Time `json:"expires"`
	Created time.Time `json:"created"`
	From    string    `json:"from"`
	// Gen fingerprints the password the session signed in with (pwGen):
	// a new password, even one set by the CLI while the service runs,
	// ends every older session.
	Gen string `json:"gen"`
}

// pwGen fingerprints a stored password hash ("" when none is set).
func pwGen(stored string) string {
	if stored == "" {
		return ""
	}
	h := sha256.Sum256([]byte(stored))
	return hex.EncodeToString(h[:8])
}

// maxPasswordChecks bounds concurrent PBKDF2 checks, so parallel sign-in
// attempts can neither outrun the throttle nor peg the CPU.
const maxPasswordChecks = 2

type lanAuth struct {
	st *store.Store
	mu sync.Mutex
	// sessions are keyed by the SHA-256 of the cookie value, so the
	// database does not hold usable cookies.
	sessions map[string]webSession
	fails    map[string][]time.Time // client IP -> recent failed (or in-flight) logins
	allFails []time.Time
	checks   chan struct{} // semaphore of maxPasswordChecks
	addrs    struct {
		at  time.Time
		set map[string]bool
	}
}

func newLANAuth(st *store.Store) *lanAuth {
	a := &lanAuth{st: st, sessions: map[string]webSession{}, fails: map[string][]time.Time{}, checks: make(chan struct{}, maxPasswordChecks)}
	_ = json.Unmarshal([]byte(st.Setting("web.sessions")), &a.sessions)
	// Sessions saved before Gen existed belong to the current password
	// (setting one clears the saved sessions).
	gen := pwGen(st.Setting("web.password"))
	for k, v := range a.sessions {
		if v.Gen == "" {
			v.Gen = gen
			a.sessions[k] = v
		}
	}
	return a
}

// saveLocked drops expired sessions and those of an older password, then
// writes the rest. Callers hold a.mu.
func (a *lanAuth) saveLocked() {
	now := time.Now()
	gen := pwGen(a.st.Setting("web.password"))
	for k, v := range a.sessions {
		if now.After(v.Expires) || v.Gen != gen {
			delete(a.sessions, k)
		}
	}
	b, _ := json.Marshal(a.sessions)
	_ = a.st.SetSetting("web.sessions", string(b))
}

func tokenKey(tok string) string {
	h := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(h[:])
}

func (a *lanAuth) valid(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	if err != nil || len(c.Value) < 40 {
		return false
	}
	// Read on every request (one indexed row), so a password set by the
	// CLI takes effect at once.
	gen := pwGen(a.st.Setting("web.password"))
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[tokenKey(c.Value)]
	return ok && gen != "" && s.Gen == gen && time.Now().Before(s.Expires)
}

// HashPassword returns a PBKDF2-SHA256 hash string for storage.
func HashPassword(pw string) (string, error) {
	if len([]rune(pw)) < minPassword {
		return "", fmt.Errorf("use at least %d characters", minPassword)
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	k, err := pbkdf2.Key(sha256.New, pw, salt, pbkdf2Iter, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Iter, base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(k)), nil
}

func checkPassword(stored, pw string) bool {
	p := strings.Split(stored, "$")
	if len(p) != 4 || p[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(p[1])
	salt, err2 := base64.RawStdEncoding.DecodeString(p[2])
	want, err3 := base64.RawStdEncoding.DecodeString(p[3])
	if err != nil || err2 != nil || err3 != nil || iter < 100_000 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, pw, salt, iter, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// SetWebPassword stores a new password and signs every browser out
// (sessions of the old password stop being valid; see webSession.Gen).
func SetWebPassword(st *store.Store, pw string) error {
	h, err := HashPassword(pw)
	if err != nil {
		return err
	}
	return storeWebPassword(st, h)
}

func storeWebPassword(st *store.Store, hash string) error {
	if err := st.SetSetting("web.password", hash); err != nil {
		return err
	}
	_ = st.SetSetting("web.sessions", "{}")
	st.Audit("web.password", "set; all network sessions signed out")
	return nil
}

// reserve counts a sign-in attempt as failed before the password is
// checked, so parallel attempts cannot all pass the throttle: 5 per
// address or 30 overall in 15 minutes. It returns false when the client
// must wait; release undoes the reservation after a correct password.
func (a *lanAuth) reserve(ip string) (at time.Time, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	cut := now.Add(-15 * time.Minute)
	keep := func(ts []time.Time) []time.Time {
		return slices.DeleteFunc(ts, func(t time.Time) bool { return t.Before(cut) })
	}
	a.fails[ip] = keep(a.fails[ip])
	a.allFails = keep(a.allFails)
	if len(a.fails[ip]) >= 5 || len(a.allFails) >= 30 {
		return now, false
	}
	a.fails[ip] = append(a.fails[ip], now)
	a.allFails = append(a.allFails, now)
	return now, true
}

func (a *lanAuth) release(ip string, at time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	drop := func(ts []time.Time) []time.Time {
		if i := slices.Index(ts, at); i >= 0 {
			return slices.Delete(ts, i, i+1)
		}
		return ts
	}
	a.fails[ip] = drop(a.fails[ip])
	a.allFails = drop(a.allFails)
}

// localAddr reports whether host is an address of this machine (Host
// headers may use any of its addresses; the set is refreshed as
// interfaces change).
func (a *lanAuth) localAddr(host string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.addrs.set == nil || time.Since(a.addrs.at) > 30*time.Second {
		a.addrs.set, a.addrs.at = map[string]bool{}, time.Now()
		if as, err := net.InterfaceAddrs(); err == nil {
			for _, x := range as {
				if n, ok := x.(*net.IPNet); ok {
					a.addrs.set[n.IP.String()] = true
				}
			}
		}
	}
	return a.addrs.set[strings.Trim(host, "[]")]
}

// LocalNames are the host names the network listener answers to.
func LocalNames() []string {
	h, _ := os.Hostname()
	names := []string{"localhost"}
	if h != "" {
		names = append(names, h, strings.ToLower(h))
		if !strings.Contains(h, ".") {
			names = append(names, strings.ToLower(h)+".local")
		}
	}
	return names
}

func (s *Server) lanHostOK(hostport string) bool {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return false
	}
	_, lport, _ := net.SplitHostPort(s.LAN.Addr)
	if port != lport {
		return false
	}
	if s.allowed[hostport] || slices.Contains(LocalNames(), strings.ToLower(host)) {
		return true
	}
	return s.lan.localAddr(host)
}

// hostOK checks an Origin host for writes on whichever listener served r.
func (s *Server) hostOK(r *http.Request, hostport string) bool {
	if isLAN(r) {
		return s.lanHostOK(hostport)
	}
	return s.allowed[hostport]
}

// LANHandler serves the UI on the network listener.
func (s *Server) LANHandler() http.Handler {
	if s.stop == nil {
		s.stop = make(chan struct{})
	}
	if s.allowed == nil {
		s.Handler() // fills allowed and the stop channel
	}
	s.lan = newLANAuth(s.App.Store)
	mux := s.routes()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.lanHostOK(r.Host) {
			http.Error(w, "host not allowed (add it to AGENT_WORKSTREAM_ALLOWED_HOSTS)", http.StatusMisdirectedRequest)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), lanKey, true))
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		switch {
		case r.URL.Path == "/hooks/claude" || r.URL.Path == "/api/web-password" || strings.HasPrefix(r.URL.Path, "/api/peer-grants"):
			http.Error(w, "only on the loopback address", http.StatusForbidden)
			return
		case r.URL.Path == "/login":
			s.login(w, r)
			return
		case r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/static/"):
		case (r.URL.Path == "/oauth/notion/callback" || r.URL.Path == "/oauth/shortcut/callback") && r.Method == http.MethodGet:
			// Authorised by its single-use state, not the cookie (see notionCallback).
		case !s.lan.valid(r):
			if strings.HasPrefix(r.URL.Path, "/api/") {
				http.Error(w, "sign in required", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

var loginPage = template.Must(template.New("login").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>agent-workstream: sign in</title><link rel="stylesheet" href="/static/app.css"></head>
<body class="login"><main class="login-box"><h1>agent-workstream</h1>
{{if .NoPassword}}<p>Network access is not set up yet. On the machine running agent-workstream, run <code>agent-workstream web-password</code> or set a password in Settings at <code>http://127.0.0.1</code>.</p>
{{else}}<form method="post" action="/login">
<label for="pw">Password</label> <input id="pw" name="password" type="password" autocomplete="current-password" autofocus required>
<button class="btn primary" type="submit">Sign in</button></form>{{end}}
{{if .Error}}<p class="err" role="alert">{{.Error}}</p>{{end}}
</main></body></html>`))

func clientIP(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	stored := s.App.Store.Setting("web.password")
	data := struct {
		NoPassword bool
		Error      string
	}{NoPassword: stored == ""}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodPost && stored != "" {
		ip := clientIP(r)
		status := http.StatusUnauthorized
		// Same-origin only (no login CSRF).
		if !s.sameOrigin(r) {
			data.Error = "Sign-in refused: cross-site request."
		} else if s.tryLogin(w, r, ip, stored, &data.Error, &status) {
			return
		}
		w.WriteHeader(status)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = loginPage.Execute(w, data)
}

// tryLogin checks the posted password and, if it is right, starts a
// session and redirects (returning true). Otherwise it sets msg and status.
func (s *Server) tryLogin(w http.ResponseWriter, r *http.Request, ip, stored string, msg *string, status *int) bool {
	select {
	case s.lan.checks <- struct{}{}:
		defer func() { <-s.lan.checks }()
	default:
		*msg, *status = "Busy checking other sign-ins. Try again in a moment.", http.StatusTooManyRequests
		return false
	}
	at, ok := s.lan.reserve(ip)
	if !ok {
		*msg, *status = "Too many attempts. Try again in 15 minutes.", http.StatusTooManyRequests
		s.App.Log.Warn("network sign-in throttled", "from", ip)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if !checkPassword(stored, r.PostFormValue("password")) {
		s.App.Store.Audit("web.login.failed", "from "+ip)
		*msg = "Wrong password."
		return false
	}
	s.lan.release(ip, at)
	tok := make([]byte, 32)
	_, _ = rand.Read(tok)
	v := base64.RawURLEncoding.EncodeToString(tok)
	s.lan.mu.Lock()
	s.lan.sessions[tokenKey(v)] = webSession{Created: time.Now(), Expires: time.Now().Add(sessionLifetime), From: ip, Gen: pwGen(stored)}
	s.lan.saveLocked()
	s.lan.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: v, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
		MaxAge: int(sessionLifetime.Seconds())})
	s.App.Store.Audit("web.login", "from "+ip)
	http.Redirect(w, r, "/", http.StatusSeeOther)
	return true
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil && s.lan != nil {
		s.lan.mu.Lock()
		delete(s.lan.sessions, tokenKey(c.Value))
		s.lan.saveLocked()
		s.lan.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// POST /api/web-password {password}: loopback only (the LAN handler
// refuses the path), so the network password cannot be changed remotely.
func (s *Server) setWebPassword(w http.ResponseWriter, r *http.Request) {
	if isLAN(r) {
		fail(w, errors.New("only on the loopback address"))
		return
	}
	var b struct {
		Password string `json:"password"`
	}
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	h, err := HashPassword(b.Password)
	if err != nil {
		fail(w, err)
		return
	}
	// Store and reset under lan.mu (hashing above stays outside it), so a
	// sign-in finishing meanwhile cannot write old sessions back.
	err = func() error {
		if s.lan != nil {
			s.lan.mu.Lock()
			defer s.lan.mu.Unlock()
			s.lan.sessions = map[string]webSession{}
		}
		return storeWebPassword(s.App.Store, h)
	}()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) lanInfo(r *http.Request) map[string]any {
	if s.LAN == nil {
		return map[string]any{"enabled": false}
	}
	return map[string]any{"enabled": true, "addr": s.LAN.Addr, "fingerprint": s.LAN.Fingerprint, "custom_cert": s.LAN.Custom,
		"password_set": s.App.Store.Setting("web.password") != "", "via_network": isLAN(r)}
}

// LANTLS returns the server TLS config for the network listener: the
// user's certificate (AGENT_WORKSTREAM_TLS_CERT/_KEY) or a self-signed one
// kept in dir, renewed when it nears expiry or the host name changed.
func LANTLS(dir, certFile, keyFile string) (*tls.Config, *LANConfig, error) {
	info := &LANConfig{}
	var cert tls.Certificate
	var err error
	if certFile != "" || keyFile != "" {
		if cert, err = tls.LoadX509KeyPair(certFile, keyFile); err != nil {
			return nil, nil, fmt.Errorf("TLS certificate: %w", err)
		}
		info.Custom, info.CertPath = true, certFile
	} else {
		if cert, err = selfSigned(dir); err != nil {
			return nil, nil, err
		}
		info.CertPath = filepath.Join(dir, "cert.pem")
	}
	sum := sha256.Sum256(cert.Certificate[0])
	info.Fingerprint = hex.EncodeToString(sum[:])
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}, info, nil
}

func selfSigned(dir string) (tls.Certificate, error) {
	cp, kp := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	names := LocalNames()
	if c, err := tls.LoadX509KeyPair(cp, kp); err == nil {
		if x, err := x509.ParseCertificate(c.Certificate[0]); err == nil && time.Until(x.NotAfter) > 30*24*time.Hour && x.VerifyHostname(names[len(names)-1]) == nil {
			return c, nil
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return tls.Certificate{}, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: names[len(names)-1], Organization: []string{"agent-workstream (self-signed)"}},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(825 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: names,
	}
	if as, err := net.InterfaceAddrs(); err == nil {
		for _, a := range as {
			if n, ok := a.(*net.IPNet); ok {
				tmpl.IPAddresses = append(tmpl.IPAddresses, n.IP)
			}
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(kp, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(cp, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return tls.Certificate{}, err
	}
	return tls.LoadX509KeyPair(cp, kp)
}
