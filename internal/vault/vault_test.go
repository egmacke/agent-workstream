package vault

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

func TestFileVault(t *testing.T) {
	key := filepath.Join(t.TempDir(), "k", "secret.key")
	v, err := Open("file", key)
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(key); st.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode %v", st.Mode().Perm())
	}
	sealed, err := v.Seal("ws/github", "ghp_secret")
	if err != nil || strings.Contains(sealed, "ghp_secret") || !IsSealed(sealed) {
		t.Fatalf("seal: %v %q", err, sealed)
	}
	if got, err := v.Open("ws/github", sealed); err != nil || got != "ghp_secret" {
		t.Fatalf("open: %v %q", err, got)
	}
	// Bound to its slot: a ciphertext copied to another provider fails.
	if _, err := v.Open("ws/notion", sealed); err == nil {
		t.Fatal("ciphertext opened under another name")
	}
	if got, err := v.Open("ws/github", "plain"); !errors.Is(err, ErrLegacy) || got != "plain" {
		t.Fatalf("legacy: %v %q", err, got)
	}
	// Reopening uses the same key.
	v2, _ := Open("file", key)
	if got, _ := v2.Open("ws/github", sealed); got != "ghp_secret" {
		t.Fatal("key not reused")
	}
	// A key other users can read is refused.
	_ = os.Chmod(key, 0o644)
	if _, err := Open("file", key); err == nil {
		t.Fatal("world-readable key accepted")
	}
}

func TestKeyringVault(t *testing.T) {
	keyring.MockInit()
	v, err := Open("keyring", filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := v.Seal("ws/shortcut", "tok")
	if err != nil || sealed != keyringMark {
		t.Fatalf("seal: %v %q", err, sealed)
	}
	if got, err := v.Open("ws/shortcut", sealed); err != nil || got != "tok" {
		t.Fatalf("open: %v %q", err, got)
	}
	if err := v.Delete("ws/shortcut", sealed); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Open("ws/shortcut", sealed); err == nil {
		t.Fatal("deleted secret still readable")
	}
	keyring.MockInitWithError(errors.New("no secret service"))
	if _, err := Open("keyring", ""); err == nil {
		t.Fatal("keyring mode must fail without a keyring")
	}
	if v, err := Open("auto", filepath.Join(t.TempDir(), "secret.key")); err != nil || !strings.Contains(v.Backend(), "key in") {
		t.Fatalf("auto falls back to file: %v", err)
	}
}

// The keyring backend loads the file key lazily; concurrent first uses
// must not race (run with -race).
func TestFileKeyLazyLoadConcurrent(t *testing.T) {
	key := filepath.Join(t.TempDir(), "secret.key")
	f, err := newFileVault(key)
	if err != nil {
		t.Fatal(err)
	}
	sealed, _ := f.Seal("n", "s")
	k := &keyringVault{file: &fileVault{path: key}}
	done := make(chan string)
	for range 8 {
		go func() { v, _ := k.Open("n", sealed); done <- v }()
	}
	for range 8 {
		if v := <-done; v != "s" {
			t.Fatalf("open = %q", v)
		}
	}
}
