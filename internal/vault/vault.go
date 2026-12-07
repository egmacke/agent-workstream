// Package vault keeps provider credentials out of the database in plain
// text. The preferred backend is the desktop keyring (Secret Service over
// the user's D-Bus session, e.g. GNOME Keyring or KWallet). Where there is
// none, credentials are encrypted with AES-256-GCM under a key kept in a
// separate 0600 file, so the database alone (a copy, a backup) does not
// reveal them.
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/egmacke/agent-workstream/internal/legacy"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/zalando/go-keyring"
)

// Vault seals a secret under a name and returns what to store in the
// database (a marker or a ciphertext). Open reverses it.
type Vault interface {
	Seal(name, secret string) (stored string, err error)
	Open(name, stored string) (string, error)
	Delete(name, stored string) error
	// Backend describes where secrets live, for the UI.
	Backend() string
}

const (
	service      = "agent-workstream"
	keyringMark  = "keyring:v1"
	cipherPrefix = "aesgcm:v1:"
)

// ErrLegacy marks a value stored before the vault existed (plain text).
var ErrLegacy = errors.New("plain-text secret from an older version")

// IsSealed reports whether a stored value came from a vault.
func IsSealed(stored string) bool {
	return stored == keyringMark || strings.HasPrefix(stored, cipherPrefix)
}

// Open picks a backend. mode is keyring, file or auto (keyring when the
// Secret Service answers, otherwise file).
func Open(mode, keyPath string) (Vault, error) {
	switch mode {
	case "keyring":
		if err := probeKeyring(); err != nil {
			return nil, fmt.Errorf("keyring unavailable: %w", err)
		}
		return &keyringVault{file: &fileVault{path: keyPath}}, nil
	case "file":
		return newFileVault(keyPath)
	case "", "auto":
		if probeKeyring() == nil {
			return &keyringVault{file: &fileVault{path: keyPath}}, nil
		}
		return newFileVault(keyPath)
	}
	return nil, fmt.Errorf("unknown secret store %q (keyring, file or auto)", mode)
}

// Describe reports which backend Open would use, without creating a key
// file or storing anything (for diagnostics).
func Describe(mode, keyPath string) (string, error) {
	kerr := probeKeyring()
	switch {
	case (mode == "keyring" || mode == "" || mode == "auto") && kerr == nil:
		return (&keyringVault{}).Backend(), nil
	case mode == "keyring":
		return "", fmt.Errorf("keyring unavailable: %w", kerr)
	case mode != "file" && mode != "" && mode != "auto":
		return "", fmt.Errorf("unknown secret store %q (keyring, file or auto)", mode)
	}
	note := ""
	if mode != "file" {
		note = " (desktop keyring not usable: " + kerr.Error() + ")"
	}
	st, err := os.Stat(keyPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "encrypted in the database; key will be created at " + keyPath + note, nil
	case err != nil:
		return "", err
	case st.Mode().Perm()&0o077 != 0:
		return "", fmt.Errorf("%s must not be readable by others (chmod 600)", keyPath)
	}
	return (&fileVault{path: keyPath}).Backend() + note, nil
}

func probeKeyring() error {
	_, err := keyring.Get(service, "__probe__")
	if err == nil || errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	return err
}

// ---- keyring ----

type keyringVault struct {
	file *fileVault // reads values sealed by the file backend earlier
}

func (k *keyringVault) Backend() string { return "desktop keyring (Secret Service)" }

func (k *keyringVault) Seal(name, secret string) (string, error) {
	if err := keyring.Set(service, name, secret); err != nil {
		return "", fmt.Errorf("keyring: %w", err)
	}
	return keyringMark, nil
}

func (k *keyringVault) Open(name, stored string) (string, error) {
	switch {
	case stored == keyringMark:
		v, err := keyring.Get(service, name)
		if errors.Is(err, keyring.ErrNotFound) {
			// Saved before the rename: move it to the new service name.
			if v, err = keyring.Get(legacy.OldName, name); err == nil {
				if keyring.Set(service, name, v) == nil {
					_ = keyring.Delete(legacy.OldName, name)
				}
			}
		}
		if err != nil {
			if strings.Contains(err.Error(), "unlock") {
				return "", fmt.Errorf("the desktop keyring is locked (log in to the desktop session to unlock it, or run agent-workstream setup again with AGENT_WORKSTREAM_SECRETS=file): %w", err)
			}
			return "", fmt.Errorf("keyring: %w", err)
		}
		return v, nil
	case strings.HasPrefix(stored, cipherPrefix):
		return k.file.Open(name, stored)
	case stored == "":
		return "", nil
	}
	return stored, ErrLegacy
}

func (k *keyringVault) Delete(name, stored string) error {
	if stored == keyringMark {
		if err := keyring.Delete(service, name); err != nil && !errors.Is(err, keyring.ErrNotFound) {
			return err
		}
	}
	return nil
}

// ---- encrypted file key ----

type fileVault struct {
	path string
	mu   sync.Mutex // guards aead, loaded on first use
	aead cipher.AEAD
}

func newFileVault(path string) (*fileVault, error) {
	f := &fileVault{path: path}
	if _, err := f.cipher(); err != nil {
		return nil, err
	}
	return f, nil
}

// cipher returns the AEAD, loading the key file on first use.
func (f *fileVault) cipher() (cipher.AEAD, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.aead == nil {
		if err := f.load(); err != nil {
			return nil, err
		}
	}
	return f.aead, nil
}

func (f *fileVault) Backend() string { return "encrypted in the database; key in " + f.path }

// load reads (or creates) the 32-byte key file and refuses a key that
// other users can read. Callers hold f.mu.
func (f *fileVault) load() error {
	key, err := os.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(f.path, key, 0o600); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if st, err := os.Stat(f.path); err == nil && st.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s must not be readable by others (chmod 600)", f.path)
	}
	if len(key) != 32 {
		return fmt.Errorf("%s: expected a 32-byte key", f.path)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	f.aead, err = cipher.NewGCM(block)
	return err
}

func (f *fileVault) Seal(name, secret string) (string, error) {
	aead, err := f.cipher()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	// The name is authenticated, so a ciphertext cannot be moved to another slot.
	ct := aead.Seal(nonce, nonce, []byte(secret), []byte(name))
	return cipherPrefix + base64.StdEncoding.EncodeToString(ct), nil
}

func (f *fileVault) Open(name, stored string) (string, error) {
	if stored == "" {
		return "", nil
	}
	if stored == keyringMark {
		return "", errors.New("secret is in the desktop keyring, which is not available now")
	}
	if !strings.HasPrefix(stored, cipherPrefix) {
		return stored, ErrLegacy
	}
	aead, err := f.cipher()
	if err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, cipherPrefix))
	if err != nil || len(raw) < aead.NonceSize() {
		return "", errors.New("corrupt sealed secret")
	}
	pt, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], []byte(name))
	if err != nil {
		return "", errors.New("cannot decrypt secret (wrong key file?)")
	}
	return string(pt), nil
}

func (f *fileVault) Delete(name, stored string) error { return nil }
