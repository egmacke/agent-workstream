package release

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type entry struct {
	name, body string
	mode       int64
	typ        byte
}

func archive(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Name: e.name, Mode: e.mode, Size: int64(len(e.body)), Typeflag: typ}
		if typ != tar.TypeReg {
			h.Size = 0
			h.Linkname = "/etc/passwd"
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			_, _ = tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func TestVerify(t *testing.T) {
	a := []byte("archive")
	name := ArchiveName("v1.2.3", "linux_amd64")
	if err := Verify(a, []byte(sum(a)+"  "+name+"\n"), name); err != nil {
		t.Fatal(err)
	}
	if err := Verify(a, []byte(sum(a)+" *"+name+"\n"), name); err != nil {
		t.Fatal("binary-mode line:", err)
	}
	if err := Verify([]byte("other"), []byte(sum(a)+"  "+name+"\n"), name); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("tampered archive accepted: %v", err)
	}
	if err := Verify(a, []byte(sum(a)+"  something-else.tar.gz\n"), name); err == nil {
		t.Fatal("unlisted archive accepted")
	}
}

func TestUnpackKeepsInsideAndSkipsLinks(t *testing.T) {
	dir := t.TempDir()
	a := archive(t,
		entry{name: "agent-workstream", body: "bin", mode: 0o755},
		entry{name: "bridge/bridge.mjs", body: "js", mode: 0o644},
		entry{name: "../escape", body: "x", mode: 0o644},
		entry{name: "/abs", body: "x", mode: 0o644},
		entry{name: "link", typ: tar.TypeSymlink},
	)
	if err := Unpack(a, dir); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, "agent-workstream"))
	if err != nil || st.Mode().Perm()&0o100 == 0 {
		t.Fatalf("binary not executable: %v %v", st, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "bridge", "bridge.mjs")); string(b) != "js" {
		t.Fatal("bridge file missing")
	}
	for _, p := range []string{filepath.Join(filepath.Dir(dir), "escape"), filepath.Join(dir, "link"), filepath.Join(dir, "abs")} {
		if _, err := os.Lstat(p); err == nil {
			t.Fatalf("%s was written", p)
		}
	}
	if err := Unpack(archive(t, entry{name: "README.md", body: "x"}), t.TempDir()); err == nil {
		t.Fatal("archive without a binary accepted")
	}
}

func TestCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
		ok   bool
	}{
		{"v1.2.3", "v1.2.4", -1, true}, {"v1.10.0", "v1.9.9", 1, true}, {"v0.2.0", "v0.2.0", 0, true},
		{"dev", "v1.0.0", 0, false}, {"v1.0.0-3-gabc", "v1.0.0", 0, false}, {"1.0.0", "v1.0.0", 0, false},
	}
	for _, c := range cases {
		got, ok := Compare(c.a, c.b)
		if got != c.want || ok != c.ok {
			t.Errorf("Compare(%s, %s) = %d, %v", c.a, c.b, got, ok)
		}
	}
}

// Serve publishes one release laid out as GitHub does.
func Serve(t *testing.T, tag string, files map[string][]byte) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/releases/tag/"+tag, http.StatusFound)
	})
	mux.HandleFunc("/releases/tag/"+tag, func(w http.ResponseWriter, r *http.Request) {})
	for name, b := range files {
		mux.HandleFunc("/releases/download/"+tag+"/"+name, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(b) })
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestLatestAndFetch(t *testing.T) {
	a := archive(t, entry{name: "agent-workstream", body: "bin", mode: 0o755})
	name := ArchiveName("v0.3.0", "linux_arm64")
	src := Source{BaseURL: Serve(t, "v0.3.0", map[string][]byte{name: a, "checksums.txt": []byte(sum(a) + "  " + name + "\n")})}
	tag, err := src.Latest(context.Background())
	if err != nil || tag != "v0.3.0" {
		t.Fatalf("Latest = %q, %v", tag, err)
	}
	dir := t.TempDir()
	if err := src.Fetch(context.Background(), tag, "linux_arm64", dir); err != nil {
		t.Fatal(err)
	}
	if err := src.Fetch(context.Background(), tag, "darwin_arm64", t.TempDir()); err == nil {
		t.Fatal("fetched an archive the release does not have")
	}
}

func TestLatestWithoutReleases(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	if _, err := (Source{BaseURL: srv.URL}).Latest(context.Background()); err != ErrNoRelease {
		t.Fatalf("err = %v", err)
	}
}
