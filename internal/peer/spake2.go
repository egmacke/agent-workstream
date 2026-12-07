package peer

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"strconv"

	"filippo.io/edwards25519"
)

// SPAKE2 (RFC 9382) over edwards25519 lets two instances that share a short
// PIN agree on keys without revealing the PIN: an eavesdropper learns nothing
// and an active attacker gets one guess per exchange. The exchange is bound
// to both TLS certificate fingerprints, so a man in the middle that
// terminates TLS with its own certificate cannot complete it either.
//
// M and N are derived here by hashing fixed labels to curve points, so
// nobody knows their discrete logarithms. Only agent-workstream speaks this
// exchange, so it does not need the RFC's published constants.

var spakeM, spakeN = hashToPoint("agent-workstream SPAKE2 M"), hashToPoint("agent-workstream SPAKE2 N")

func hashToPoint(label string) *edwards25519.Point {
	for i := 0; ; i++ {
		h := sha256.Sum256([]byte(label + " " + strconv.Itoa(i)))
		p, err := new(edwards25519.Point).SetBytes(h[:])
		if err != nil {
			continue
		}
		p.MultByCofactor(p)
		if p.Equal(edwards25519.NewIdentityPoint()) == 1 {
			continue
		}
		return p
	}
}

// pinScalar maps a PIN to the SPAKE2 password scalar w. A PIN is single use
// and expires within minutes, so no slow password hash is needed: an attacker
// still gets only one online guess per exchange.
func pinScalar(pin string) *edwards25519.Scalar {
	h := sha512.Sum512([]byte("agent-workstream pairing v1\x00" + pin))
	w, _ := edwards25519.NewScalar().SetUniformBytes(h[:])
	return w
}

// Spake is one side of a SPAKE2 exchange. A is the instance that connects
// (the client); B is the one that accepts.
type Spake struct {
	isA      bool
	w, x     *edwards25519.Scalar
	msg      []byte
	idA, idB []byte
}

// NewSpake starts an exchange for pin. idA and idB are the client's and the
// server's certificate fingerprints as this side saw them.
func NewSpake(isA bool, pin string, idA, idB string) (*Spake, error) {
	var seed [64]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return nil, err
	}
	x, _ := edwards25519.NewScalar().SetUniformBytes(seed[:])
	w := pinScalar(pin)
	blind := spakeM
	if !isA {
		blind = spakeN
	}
	p := new(edwards25519.Point).ScalarBaseMult(x)
	p.Add(p, new(edwards25519.Point).ScalarMult(w, blind))
	return &Spake{isA: isA, w: w, x: x, msg: p.Bytes(), idA: []byte(idA), idB: []byte(idB)}, nil
}

// Message is this side's public share, sent to the other side.
func (s *Spake) Message() []byte { return s.msg }

// Confirmations returns the confirmation this side sends and the one it
// expects to receive, given the other side's message. They match only when
// both sides used the same PIN and saw the same two fingerprints.
func (s *Spake) Confirmations(other []byte) (send, expect []byte, err error) {
	q, err := new(edwards25519.Point).SetBytes(other)
	if err != nil {
		return nil, nil, errors.New("pairing: malformed message")
	}
	blind := spakeN
	if !s.isA {
		blind = spakeM
	}
	// K = h·x·(q − w·blind), with h the cofactor, so a point in a small
	// subgroup cannot steer K.
	t := new(edwards25519.Point).Subtract(q, new(edwards25519.Point).ScalarMult(s.w, blind))
	t.MultByCofactor(t)
	k := new(edwards25519.Point).ScalarMult(s.x, t)
	if k.Equal(edwards25519.NewIdentityPoint()) == 1 {
		return nil, nil, errors.New("pairing: degenerate message")
	}
	pA, pB := s.msg, other
	if !s.isA {
		pA, pB = other, s.msg
	}
	var tt []byte
	for _, part := range [][]byte{s.idA, s.idB, pA, pB, k.Bytes(), s.w.Bytes()} {
		tt = binary.LittleEndian.AppendUint64(tt, uint64(len(part)))
		tt = append(tt, part...)
	}
	sum := sha256.Sum256(tt)
	keys, err := hkdf.Key(sha256.New, sum[16:], nil, "ConfirmationKeys", 32)
	if err != nil {
		return nil, nil, err
	}
	mac := func(key []byte) []byte {
		m := hmac.New(sha256.New, key)
		m.Write(tt)
		return m.Sum(nil)
	}
	cA, cB := mac(keys[:16]), mac(keys[16:])
	if s.isA {
		return cA, cB, nil
	}
	return cB, cA, nil
}
