package claude

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/release"
	"net/http"
	"net/http/httptest"
)

func TestParseProbe(t *testing.T) {
	p, err := parseProbe("motd noise\nAT_PROBE=1\nAT_UNAME=Linux aarch64\nAT_BIN_SHA=abc\nAT_BRIDGE_STAMP=s1\nAT_BRIDGE_MODULES=1\nAT_NODE=/usr/bin/node\nAT_NODE_VERSION=v20.11.1\nAT_NPM=/usr/bin/npm\nAT_CLAUDE=/home/u/.local/bin/claude\n")
	if err != nil {
		t.Fatal(err)
	}
	if p.OS != "linux" || p.Arch != "arm64" || p.BinSHA != "abc" || p.BridgeStamp != "s1" || !p.BridgeModules || p.NodeMajor != 20 || p.NPM == "" || p.Claude == "" {
		t.Fatalf("probe = %+v", p)
	}
	// A forced-command key runs the node instead of the probe.
	if _, err := parseProbe(""); err != ErrRestrictedKey {
		t.Fatalf("empty probe: err = %v", err)
	}
}

func TestShellQuoteRunsUnderSh(t *testing.T) {
	script := `echo "it's $((1+1))"; X='a b'; echo "$X"`
	out, err := exec.Command("sh", "-c", "sh -c "+shellQuote(script)).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := string(out); got != "it's 2\na b\n" {
		t.Fatalf("got %q", got)
	}
}

func TestRemoteBin(t *testing.T) {
	for in, want := range map[string]string{"": "$HOME/.local/bin/agent-workstream", "~/bin/at": "$HOME/bin/at", "/opt/at": "/opt/at", "bin/at": "$HOME/bin/at"} {
		if got := remoteBin(core.SSHTarget{Command: in}); got != want {
			t.Errorf("remoteBin(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBridgeStampChangesWithSources(t *testing.T) {
	d := t.TempDir()
	for _, f := range []string{"bridge.mjs", "package.json"} {
		_ = os.WriteFile(filepath.Join(d, f), []byte(f), 0o644)
	}
	a, err := bridgeStamp(d) // no lock file is fine
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(d, "package-lock.json"), []byte("{}"), 0o644)
	b, _ := bridgeStamp(d)
	if a == b || len(a) != 32 {
		t.Fatalf("stamps %q %q", a, b)
	}
}

func TestMissingNode(t *testing.T) {
	for _, s := range []string{"ssh h: bash: line 1: /home/u/.local/bin/agent-workstream: No such file or directory", "ssh h: zsh:1: command not found: agent-workstream", "exit status 127"} {
		if !MissingNode(s) {
			t.Errorf("MissingNode(%q) = false", s)
		}
	}
	if MissingNode("ssh h: Permission denied (publickey).") {
		t.Error("auth failure taken for a missing node")
	}
}

func TestPickBinary(t *testing.T) {
	d := t.TempDir()
	if _, err := pickBinary(ProvisionOptions{DistDir: d}, "plan9", "mips"); err == nil || !strings.Contains(err.Error(), "plan9/mips") {
		t.Fatalf("err = %v", err)
	}
	p := filepath.Join(d, "agent-workstream-plan9-mips")
	_ = os.WriteFile(p, []byte("x"), 0o755)
	if got, err := pickBinary(ProvisionOptions{DistDir: d}, "plan9", "mips"); err != nil || got != p {
		t.Fatalf("got %q, %v", got, err)
	}
}

// A persistent node restarts into a replaced binary only once it runs no
// sessions, and refuses new sessions while it does.
func TestNodeRestartsIntoUpdateWhenIdle(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "agent-workstream")
	_ = os.WriteFile(exe, []byte("v1"), 0o755)
	st, _ := os.Stat(exe)
	n := newNode(NodeConfig{}, true)
	n.exe, n.exeStat = exe, st
	restarted := make(chan struct{}, 1)
	n.restart = func() { restarted <- struct{}{} }
	if n.updatePending() || n.restartIfUpdated() {
		t.Fatal("no update yet")
	}
	tmp := exe + ".new"
	_ = os.WriteFile(tmp, []byte("v2"), 0o755)
	_ = os.Rename(tmp, exe)
	if !n.updatePending() {
		t.Fatal("update not noticed")
	}
	n.hosted["k"] = &Hosted{Key: "k"}
	if n.restartIfUpdated() {
		t.Fatal("restarted with a session running")
	}
	delete(n.hosted, "k")
	if !n.restartIfUpdated() {
		t.Fatal("did not restart when idle")
	}
	select {
	case <-restarted:
	case <-time.After(2 * time.Second):
		t.Fatal("restart not called")
	}
	n.handleBridge(nodeReq{Cmd: map[string]any{"op": "start", "key": "s1", "cwd": "/"}})
	n.outMu.Lock()
	defer n.outMu.Unlock()
	if len(n.ring) == 0 || !strings.Contains(string(n.ring[len(n.ring)-1].b), "restarting to apply an update") {
		t.Fatalf("start while draining was not refused: %d events", len(n.ring))
	}
}

func TestWithinRootsEdgeRoots(t *testing.T) {
	d := t.TempDir()
	sub := filepath.Join(d, "a", "b")
	_ = os.MkdirAll(sub, 0o755)
	_ = os.MkdirAll(d+"x", 0o755)
	t.Cleanup(func() { os.RemoveAll(d + "x") })
	if !WithinRoots(sub, []string{"/"}) {
		t.Error("/ should contain everything")
	}
	if !WithinRoots(sub, []string{d}) || !WithinRoots(d, []string{d}) {
		t.Error("a root should contain itself and its children")
	}
	if WithinRoots(d+"x", []string{d}) {
		t.Error("sibling with a shared prefix accepted")
	}
	t.Setenv("HOME", d)
	if !WithinRoots(sub, []string{"~"}) {
		t.Error("~ should expand to the home directory")
	}
}

// A release build with no local build for a host's platform downloads the
// matching release archive, verified, and keeps it under a versioned name.
func TestPickBinaryDownloadsReleaseBuild(t *testing.T) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	_ = tw.WriteHeader(&tar.Header{Name: "agent-workstream", Mode: 0o755, Size: 3, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("bin"))
	tw.Close()
	zw.Close()
	archive := buf.Bytes()
	sum := sha256.Sum256(archive)
	name := release.ArchiveName("v9.8.7", "darwin_arm64")
	mux := http.NewServeMux()
	mux.HandleFunc("/releases/download/v9.8.7/"+name, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(archive) })
	mux.HandleFunc("/releases/download/v9.8.7/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(hex.EncodeToString(sum[:]) + "  " + name + "\n"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	t.Setenv("AGENT_WORKSTREAM_UPDATE_BASE_URL", srv.URL)

	d := t.TempDir()
	got, err := pickBinary(ProvisionOptions{DistDir: d, Version: "v9.8.7"}, "darwin", "arm64")
	if err != nil || got != filepath.Join(d, "agent-workstream-darwin-arm64-v9.8.7") {
		t.Fatalf("got %q, %v", got, err)
	}
	if b, _ := os.ReadFile(got); string(b) != "bin" {
		t.Fatalf("downloaded %q", b)
	}
	// A source build never downloads.
	if _, err := pickBinary(ProvisionOptions{DistDir: t.TempDir(), Version: "dev"}, "darwin", "arm64"); err == nil {
		t.Fatal("a source build fetched a release")
	}
}
