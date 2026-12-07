// Package release finds, verifies and unpacks published agent-workstream builds.
//
// It speaks the same protocol as install.sh at the root of the repository:
// the same archive names, the same checksums.txt and the same GitHub release
// layout. A machine installed by either can be upgraded by either.
//
// Nothing here trusts a download. An archive that is not listed in the
// release's own checksums.txt, or whose digest does not match it, is
// discarded before a single file is written.
package release

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Repo is the GitHub repository releases are published to.
const Repo = "egmacke/agent-workstream"

// BinaryName is the executable at the root of every release archive.
const BinaryName = "agent-workstream"

// maxArchive caps what is read from the network, so a wrong or hostile URL
// cannot fill the disk.
const maxArchive = 128 << 20

// ErrNoRelease reports that the repository has no published release yet.
var ErrNoRelease = errors.New("no published release found")

var client = &http.Client{Timeout: 2 * time.Minute}

// Platforms are the targets the release workflow builds.
var Platforms = []string{"linux_amd64", "linux_arm64", "darwin_amd64", "darwin_arm64"}

// PlatformOf returns the archive infix for an OS and architecture, such as
// "linux_amd64", or an error when no release build exists for it.
func PlatformOf(goos, goarch string) (string, error) {
	p := goos + "_" + goarch
	for _, x := range Platforms {
		if x == p {
			return p, nil
		}
	}
	return "", fmt.Errorf("agent-workstream publishes builds for linux and darwin on amd64 and arm64 only, not %s/%s; build from source with ./scripts/install.sh", goos, goarch)
}

// Platform is PlatformOf for the running build.
func Platform() (string, error) { return PlatformOf(runtime.GOOS, runtime.GOARCH) }

// ArchiveName is the release asset for a platform.
func ArchiveName(tag, platform string) string {
	return fmt.Sprintf("%s_%s_%s.tar.gz", BinaryName, tag, platform)
}

// Source locates published releases. The zero value reads from github.com.
type Source struct {
	// BaseURL overrides https://github.com/<Repo>, for tests.
	BaseURL string
}

func (s Source) base() string {
	if s.BaseURL != "" {
		return strings.TrimSuffix(s.BaseURL, "/")
	}
	return "https://github.com/" + Repo
}

// PageURL is the release notes page for a tag.
func (s Source) PageURL(tag string) string { return s.base() + "/releases/tag/" + tag }

// Latest resolves the tag of the most recent published release.
//
// It follows the redirect on /releases/latest rather than calling the REST
// API, which allows unauthenticated callers sixty requests an hour.
func (s Source) Latest(ctx context.Context) (string, error) {
	url := s.base() + "/releases/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "agent-workstream-update")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("could not reach %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", ErrNoRelease
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s returned %s", url, resp.Status)
	}
	dir, tag := path.Split(resp.Request.URL.Path)
	if !strings.HasSuffix(dir, "/releases/tag/") || tag == "" {
		return "", ErrNoRelease
	}
	return tag, nil
}

// Fetch downloads the archive for tag on platform, checks it against the
// release's checksums.txt and unpacks it into dir.
func (s Source) Fetch(ctx context.Context, tag, platform, dir string) error {
	name := ArchiveName(tag, platform)
	base := fmt.Sprintf("%s/releases/download/%s", s.base(), tag)
	archive, err := s.get(ctx, base+"/"+name)
	if err != nil {
		return fmt.Errorf("could not download %s: %w", name, err)
	}
	sums, err := s.get(ctx, base+"/checksums.txt")
	if err != nil {
		return fmt.Errorf("could not download the checksums for %s (refusing to install an unverified build): %w", tag, err)
	}
	if err := Verify(archive, sums, name); err != nil {
		return err
	}
	return Unpack(archive, dir)
}

func (s Source) get(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "agent-workstream-update")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New(resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxArchive))
}

// Verify checks archive against the "<digest>  <name>" line for name in a
// checksums.txt document. An archive the file does not list fails too.
func Verify(archive, checksums []byte, name string) error {
	want := ""
	for _, line := range strings.Split(string(checksums), "\n") {
		digest, file, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		if strings.TrimPrefix(strings.TrimSpace(file), "*") == name {
			want = digest
			break
		}
	}
	if want == "" {
		return fmt.Errorf("%s is not listed in checksums.txt; refusing to install", name)
	}
	sum := sha256.Sum256(archive)
	if got := hex.EncodeToString(sum[:]); !strings.EqualFold(want, got) {
		return fmt.Errorf("checksum mismatch for %s\n  expected %s\n  actual   %s\nThe download is corrupt or has been tampered with. Nothing was installed", name, want, got)
	}
	return nil
}

// Unpack writes the regular files and directories of a verified archive into
// dir. Entries that would land outside dir, links and devices are skipped.
func Unpack(archive []byte, dir string) error {
	zr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return fmt.Errorf("could not read the archive: %w", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	found := false
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("could not read the archive: %w", err)
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		if name == "." || path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			continue
		}
		dst := filepath.Join(dir, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(0o644)
			if h.Mode&0o111 != 0 {
				mode = 0o755
			}
			f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, io.LimitReader(tr, maxArchive)); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
			if name == BinaryName {
				found = true
			}
		}
	}
	if !found {
		return fmt.Errorf("the archive did not contain an %s binary", BinaryName)
	}
	return nil
}

// Compare orders two version tags, returning -1, 0 or 1. ok is false when
// either side is not a plain vX.Y.Z release tag.
func Compare(a, b string) (order int, ok bool) {
	av, aok := parse(a)
	bv, bok := parse(b)
	if !aok || !bok {
		return 0, false
	}
	for i := range av {
		if av[i] != bv[i] {
			if av[i] < bv[i] {
				return -1, true
			}
			return 1, true
		}
	}
	return 0, true
}

// IsReleaseTag reports whether v is a published release's vX.Y.Z tag. A
// source build carries "dev" or a git describe string instead.
func IsReleaseTag(v string) bool {
	_, ok := parse(v)
	return ok
}

func parse(v string) ([3]int, bool) {
	var out [3]int
	if !strings.HasPrefix(strings.TrimSpace(v), "v") {
		return out, false
	}
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(v), "v"), ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}
