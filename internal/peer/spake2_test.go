package peer

import (
	"bytes"
	"testing"

	"filippo.io/edwards25519"
)

func exchange(t *testing.T, pinA, pinB, idA1, idB1, idA2, idB2 string) bool {
	t.Helper()
	a, err := NewSpake(true, pinA, idA1, idB1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewSpake(false, pinB, idA2, idB2)
	if err != nil {
		t.Fatal(err)
	}
	aSend, aExpect, err := a.Confirmations(b.Message())
	if err != nil {
		t.Fatal(err)
	}
	bSend, bExpect, err := b.Confirmations(a.Message())
	if err != nil {
		t.Fatal(err)
	}
	okA, okB := bytes.Equal(aExpect, bSend), bytes.Equal(bExpect, aSend)
	if okA != okB {
		t.Fatalf("sides disagree: A accepts %v, B accepts %v", okA, okB)
	}
	return okA
}

func TestSpakeSamePINAgrees(t *testing.T) {
	if !exchange(t, "123456", "123456", "fa", "fb", "fa", "fb") {
		t.Fatal("same PIN and fingerprints must agree")
	}
}

func TestSpakeWrongPINFails(t *testing.T) {
	if exchange(t, "123456", "123457", "fa", "fb", "fa", "fb") {
		t.Fatal("different PINs must not agree")
	}
}

func TestSpakeBindsFingerprints(t *testing.T) {
	// A man in the middle terminating TLS makes each side see a different
	// certificate for the other.
	if exchange(t, "123456", "123456", "fa", "fmitm", "fmitm", "fb") {
		t.Fatal("different views of the fingerprints must not agree")
	}
}

func TestSpakeConfirmationsDiffer(t *testing.T) {
	a, _ := NewSpake(true, "1", "a", "b")
	b, _ := NewSpake(false, "1", "a", "b")
	send, expect, err := a.Confirmations(b.Message())
	if err != nil || bytes.Equal(send, expect) {
		t.Fatal("A's and B's confirmations must differ, so one cannot be reflected back")
	}
}

func TestSpakeRejectsBadMessages(t *testing.T) {
	a, _ := NewSpake(true, "1", "a", "b")
	if _, _, err := a.Confirmations([]byte("short")); err == nil {
		t.Fatal("malformed message accepted")
	}
	// w·N unblinds to the identity point, so K is the identity.
	if _, _, err := a.Confirmations(spakeIdentityPlusBlind(t, "1")); err == nil {
		t.Fatal("message that cancels to the identity accepted")
	}
}

// spakeIdentityPlusBlind builds w·N, which the A side unblinds to the
// identity point.
func spakeIdentityPlusBlind(t *testing.T, pin string) []byte {
	t.Helper()
	return new(edwards25519.Point).ScalarMult(pinScalar(pin), spakeN).Bytes()
}
