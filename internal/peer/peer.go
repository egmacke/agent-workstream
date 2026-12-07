// Package peer holds the TLS identity agent-workstream instances use to talk
// to each other. Each instance has a self-signed ECDSA certificate; peers
// trust each other by pinning the SHA-256 fingerprint of that certificate
// in both directions (mutual TLS 1.3, no certificate authority).
package peer

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Identity is this instance's certificate and its fingerprint.
type Identity struct {
	Cert        tls.Certificate
	Fingerprint string
	CertPath    string
}

// LoadOrCreate reads the identity from dir, creating it on first use. The
// private key is written with mode 0600 in a 0700 directory.
func LoadOrCreate(dir string) (*Identity, error) {
	certPath, keyPath := filepath.Join(dir, "peer-cert.pem"), filepath.Join(dir, "peer-key.pem")
	if _, err := os.Stat(keyPath); errors.Is(err, os.ErrNotExist) {
		if err := create(dir, certPath, keyPath); err != nil {
			return nil, err
		}
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("peer identity: %w", err)
	}
	if st, err := os.Stat(keyPath); err == nil && st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("peer identity: %s must not be readable by others (chmod 600)", keyPath)
	}
	return &Identity{Cert: cert, Fingerprint: Fingerprint(cert.Certificate[0]), CertPath: certPath}, nil
}

func create(dir, certPath, keyPath string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	host, _ := os.Hostname()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "agent-workstream " + host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(20, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return err
	}
	return os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
}

// Fingerprint is the lowercase hex SHA-256 of a DER certificate.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// Normalize accepts a fingerprint with or without "sha256:", colons or
// spaces, and returns 64 lowercase hex characters.
func Normalize(fp string) (string, error) {
	fp = strings.ToLower(strings.TrimSpace(fp))
	fp = strings.TrimPrefix(fp, "sha256:")
	fp = strings.NewReplacer(":", "", " ", "", "-", "").Replace(fp)
	if len(fp) != 64 {
		return "", errors.New("fingerprint must be a SHA-256 (64 hex characters)")
	}
	if _, err := hex.DecodeString(fp); err != nil {
		return "", errors.New("fingerprint must be hexadecimal")
	}
	return fp, nil
}

// Pretty groups a fingerprint in blocks of four for reading aloud.
func Pretty(fp string) string {
	var b strings.Builder
	for i := 0; i < len(fp); i += 4 {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(fp[i:min(i+4, len(fp))])
	}
	return b.String()
}

func leafFingerprint(raw [][]byte) (string, error) {
	if len(raw) == 0 {
		return "", errors.New("no peer certificate")
	}
	c, err := x509.ParseCertificate(raw[0])
	if err != nil {
		return "", err
	}
	if now := time.Now(); now.Before(c.NotBefore) || now.After(c.NotAfter) {
		return "", errors.New("peer certificate expired or not yet valid")
	}
	return Fingerprint(raw[0]), nil
}

// ServerConfig requires a client certificate whose fingerprint allowed()
// accepts. TLS 1.3 only.
func ServerConfig(id *Identity, allowed func(fp string) bool) *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{id.Cert},
		ClientAuth:   tls.RequireAnyClientCert,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			fp, err := leafFingerprint(raw)
			if err != nil {
				return err
			}
			if !allowed(fp) {
				return errors.New("peer certificate not allowed")
			}
			return nil
		},
	}
}

// ClientConfig presents this identity and accepts only a server whose
// certificate matches pin. Chain verification is replaced by the pin, so
// no certificate authority is involved.
func ClientConfig(id *Identity, pin string) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		Certificates:       []tls.Certificate{id.Cert},
		InsecureSkipVerify: true, // verified by the pinned fingerprint below
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			fp, err := leafFingerprint(raw)
			if err != nil {
				return err
			}
			if subtle.ConstantTimeCompare([]byte(fp), []byte(pin)) != 1 {
				return fmt.Errorf("peer certificate fingerprint %s does not match the pinned %s", Pretty(fp), Pretty(pin))
			}
			return nil
		},
	}
}

// FromRequest returns the verified client fingerprint of a TLS request.
func FromRequest(state *tls.ConnectionState) string {
	if state == nil || len(state.PeerCertificates) == 0 {
		return ""
	}
	return Fingerprint(state.PeerCertificates[0].Raw)
}
