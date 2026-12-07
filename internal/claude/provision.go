package claude

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/release"
)

// Provisioning installs or updates `agent-workstream node` on an SSH host from
// this machine, so a host needs nothing but sshd, a POSIX shell and the
// Claude Code CLI. It copies:
//   - this binary (or a cross-built one for the host's OS/architecture),
//   - the Agent SDK bridge, installed with the host's npm when it has one,
//     otherwise copied with its node_modules from this machine,
//   - a Node.js runtime from this machine when the host has none (same
//     OS/architecture only).
// Each part is compared by hash first, so an up-to-date host costs one
// round trip. Everything lands under the login user's home directory;
// nothing is installed system-wide and no privileges are needed.

// ProvisionOptions says where the local parts come from.
type ProvisionOptions struct {
	SSHPath string
	// Binary overrides the agent-workstream binary to copy.
	Binary string
	// DistDir holds cross-built binaries named agent-workstream-<os>-<arch>,
	// used when the host's platform differs from this one.
	DistDir string
	// BridgeDir is the local, installed bridge (bridge.mjs, package.json,
	// package-lock.json and, after npm ci, node_modules).
	BridgeDir string
	// NodePath is the local node, copied when the host has none.
	NodePath string
	// Version is this build's version. For a published release, a build for
	// another platform missing from DistDir is downloaded from that release.
	Version  string
	NoBridge bool
	Progress func(string)
}

// ProvisionResult reports what was done.
type ProvisionResult struct {
	Steps   []string   `json:"steps"`
	Changed bool       `json:"changed"` // something was copied or installed
	Hello   *NodeHello `json:"hello,omitempty"`
	Warning string     `json:"warning,omitempty"` // installed, but something is missing
}

// ErrRestrictedKey means the ssh key only runs a forced command, so files
// cannot be copied with it.
var ErrRestrictedKey = errors.New("this ssh key only runs a forced command on the host; install with an unrestricted key (agent-workstream remote setup), or remove the restriction")

const (
	remoteData    = "$HOME/.local/share/agent-workstream"
	remoteNodeBin = remoteData + "/node/bin/node"
	minNodeMajor  = 18
)

// RemoteNodePathFallback is where a node copied by Provision lives, relative to $HOME.
const RemoteNodePathFallback = ".local/share/agent-workstream/node/bin/node"

type probe struct {
	OS, Arch      string
	BinSHA        string
	BridgeStamp   string
	BridgeModules bool
	Node          string
	NodeMajor     int
	NPM           string
	Claude        string
}

// remoteBin is the shell form of the host's agent-workstream path.
func remoteBin(t core.SSHTarget) string {
	c := firstNonEmpty(t.Command, defaultCmd)
	if strings.HasPrefix(c, "~/") {
		return "$HOME/" + c[2:]
	}
	if !strings.HasPrefix(c, "/") {
		return "$HOME/" + c
	}
	return c
}

// probeScript prints what is installed. It runs under sh whatever the
// login shell is, and uses only POSIX tools (sha256sum or shasum).
func probeScript(bin string) string {
	return `B="` + bin + `"; D="` + remoteData + `"
echo AT_PROBE=1
echo "AT_UNAME=$(uname -sm)"
sum() { (sha256sum "$1" 2>/dev/null || shasum -a 256 "$1" 2>/dev/null) | cut -d' ' -f1; }
[ -f "$B" ] && echo "AT_BIN_SHA=$(sum "$B")"
[ -f "$D/bridge/.stamp" ] && echo "AT_BRIDGE_STAMP=$(cat "$D/bridge/.stamp")"
[ -d "$D/bridge/node_modules/@anthropic-ai/claude-agent-sdk" ] && echo AT_BRIDGE_MODULES=1
N=$(command -v node 2>/dev/null)
for f in "$HOME/.volta/bin/node" "$HOME/.nvm/current/bin/node" "$HOME/.local/bin/node" "$D/node/bin/node"; do [ -z "$N" ] && [ -x "$f" ] && N="$f"; done
if [ -n "$N" ]; then echo "AT_NODE=$N"; echo "AT_NODE_VERSION=$("$N" --version 2>/dev/null)"; fi
P=$(command -v npm 2>/dev/null); [ -z "$P" ] && [ -n "$N" ] && [ -x "$(dirname "$N")/npm" ] && P="$(dirname "$N")/npm"
[ -n "$P" ] && echo "AT_NPM=$P"
C=$(command -v claude 2>/dev/null)
for f in "$HOME/.local/bin/claude" "$HOME/.claude/local/claude" "$HOME/.volta/bin/claude" "$HOME/.npm-global/bin/claude"; do [ -z "$C" ] && [ -x "$f" ] && C="$f"; done
[ -n "$C" ] && echo "AT_CLAUDE=$C"
exit 0
`
}

func parseProbe(out string) (probe, error) {
	var p probe
	seen := false
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok {
			continue
		}
		switch k {
		case "AT_PROBE":
			seen = true
		case "AT_UNAME":
			p.OS, p.Arch = unameToGo(v)
		case "AT_BIN_SHA":
			p.BinSHA = v
		case "AT_BRIDGE_STAMP":
			p.BridgeStamp = v
		case "AT_BRIDGE_MODULES":
			p.BridgeModules = true
		case "AT_NODE":
			p.Node = v
		case "AT_NODE_VERSION":
			p.NodeMajor = nodeMajor(v)
		case "AT_NPM":
			p.NPM = v
		case "AT_CLAUDE":
			p.Claude = v
		}
	}
	if !seen {
		return p, ErrRestrictedKey
	}
	return p, nil
}

func nodeMajor(v string) int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	m, _, _ := strings.Cut(v, ".")
	n, _ := strconv.Atoi(m)
	return n
}

// unameToGo maps `uname -sm` to GOOS/GOARCH.
func unameToGo(s string) (goos, goarch string) {
	f := strings.Fields(strings.ToLower(s))
	if len(f) < 2 {
		return "unknown", "unknown"
	}
	goos = f[0]
	switch f[1] {
	case "x86_64", "amd64":
		goarch = "amd64"
	case "aarch64", "arm64":
		goarch = "arm64"
	case "armv7l", "armv6l":
		goarch = "arm"
	default:
		goarch = f[1]
	}
	return goos, goarch
}

func fileSHA(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// bridgeStamp identifies a bridge install by its sources and lock file.
func bridgeStamp(dir string) (string, error) {
	h := sha256.New()
	for _, name := range []string{"bridge.mjs", "package.json", "package-lock.json"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil && !(name == "package-lock.json" && errors.Is(err, fs.ErrNotExist)) {
			return "", err
		}
		h.Write([]byte(name + "\x00"))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))[:32], nil
}

// pickBinary finds an agent-workstream binary for the host's platform.
func pickBinary(o ProvisionOptions, goos, goarch string) (string, error) {
	if o.Binary != "" {
		return o.Binary, nil
	}
	if goos == runtime.GOOS && goarch == runtime.GOARCH {
		return os.Executable()
	}
	if o.DistDir != "" {
		name := "agent-workstream-" + goos + "-" + goarch
		for _, p := range []string{filepath.Join(o.DistDir, name+"-"+o.Version), filepath.Join(o.DistDir, name)} {
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
				return p, nil
			}
		}
		if release.IsReleaseTag(o.Version) {
			return fetchRelease(o, goos, goarch)
		}
	}
	return "", fmt.Errorf("the host is %s/%s and no agent-workstream build for it was found in %s; rerun ./scripts/install.sh (it builds linux/amd64, linux/arm64, darwin/amd64 and darwin/arm64) or build one: GOOS=%s GOARCH=%s CGO_ENABLED=0 go build -o agent-workstream-%s-%s ./cmd/agent-workstream",
		goos, goarch, firstNonEmpty(o.DistDir, "the dist directory"), goos, goarch, goos, goarch)
}

// tarFiles packs files (name -> path) or a whole directory, gzipped.
func tarDir(dir string, only []string) (*bytes.Buffer, error) {
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	tw := tar.NewWriter(zw)
	add := func(path, name string, info fs.FileInfo) error {
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(name)
		hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "", ""
		if info.Mode()&fs.ModeSymlink != 0 {
			if hdr.Linkname, err = os.Readlink(path); err != nil {
				return err
			}
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	}
	var err error
	if only != nil {
		for _, name := range only {
			p := filepath.Join(dir, name)
			info, e := os.Lstat(p)
			if e != nil {
				if errors.Is(e, fs.ErrNotExist) && name == "package-lock.json" {
					continue
				}
				return nil, e
			}
			if err = add(p, name, info); err != nil {
				return nil, err
			}
		}
	} else {
		err = filepath.Walk(dir, func(p string, info fs.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(dir, p)
			if rel == "." || rel == ".stamp" {
				return nil
			}
			return add(p, rel, info)
		})
		if err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return &buf, nil
}

// realNode resolves a version-manager shim (volta, asdf) to the node binary.
func realNode(ctx context.Context, nodePath string) string {
	if nodePath == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, nodePath, "-p", "process.execPath").Output()
	if err != nil {
		return ""
	}
	p := strings.TrimSpace(string(out))
	if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
		return ""
	}
	return p
}

// Provision installs or updates agent-workstream node on the host.
func Provision(ctx context.Context, t core.SSHTarget, o ProvisionOptions) (ProvisionResult, error) {
	var res ProvisionResult
	step := func(s string) {
		res.Steps = append(res.Steps, s)
		if o.Progress != nil {
			o.Progress(s)
		}
	}
	if o.SSHPath == "" {
		return res, errors.New("ssh client not found (set AGENT_WORKSTREAM_SSH)")
	}
	if err := ValidateSSH(&t); err != nil {
		return res, err
	}
	run := func(stdin io.Reader, script string, timeout time.Duration) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		// The script is an argument, run by sh whatever the login shell
		// is; stdin carries only the payload.
		cmd := exec.CommandContext(ctx, o.SSHPath, SSHArgs(t, "sh -c "+shellQuote(script))...)
		cmd.SysProcAttr = childAttr()
		cmd.Stdin = stdin
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		if ctx.Err() == context.DeadlineExceeded {
			return out.String(), fmt.Errorf("timed out after %s", timeout)
		}
		if err != nil {
			msg := strings.TrimSpace(errb.String())
			if len(msg) > 600 {
				msg = "…" + msg[len(msg)-600:]
			}
			return out.String(), fmt.Errorf("%v: %s", err, msg)
		}
		return out.String(), nil
	}
	bin := remoteBin(t)

	step("Checking " + SSHDest(t))
	out, err := run(nil, probeScript(bin), 30*time.Second)
	if err != nil {
		return res, fmt.Errorf("ssh %s: %w", SSHDest(t), err)
	}
	p, err := parseProbe(out)
	if err != nil {
		return res, err
	}
	step(fmt.Sprintf("Host is %s/%s", p.OS, p.Arch))

	// The binary.
	src, err := pickBinary(o, p.OS, p.Arch)
	if err != nil {
		return res, err
	}
	sum, err := fileSHA(src)
	if err != nil {
		return res, err
	}
	if sum == p.BinSHA {
		step("agent-workstream is up to date")
	} else {
		f, err := os.Open(src)
		if err != nil {
			return res, err
		}
		step("Copying agent-workstream to " + strings.Replace(bin, "$HOME", "~", 1))
		script := `set -e; B="` + bin + `"; mkdir -p "$(dirname "$B")"; T="$B.new.$$"
cat > "$T"
chmod 755 "$T"; mv -f "$T" "$B"
(sha256sum "$B" 2>/dev/null || shasum -a 256 "$B") | cut -d' ' -f1
`
		out, err := run(f, script, 10*time.Minute)
		f.Close()
		if err != nil {
			return res, fmt.Errorf("copying agent-workstream: %w", err)
		}
		if got := strings.TrimSpace(out); got != sum {
			return res, fmt.Errorf("copying agent-workstream: checksum mismatch on the host (%q)", Truncate(got, 80))
		}
		res.Changed = true
	}

	// The Agent SDK bridge and, if needed, a Node.js runtime.
	var warn []string
	if !o.NoBridge {
		w, changed, err := provisionBridge(ctx, o, p, run, step)
		if err != nil {
			warn = append(warn, err.Error())
		}
		if w != "" {
			warn = append(warn, w)
		}
		res.Changed = res.Changed || changed
	}
	if p.Claude == "" {
		warn = append(warn, "Claude Code is not installed on the host: install it there (https://claude.com/claude-code) and log in once with `claude`")
	}

	step("Checking the node")
	out, err = run(nil, `exec "`+bin+`" node --check`+"\n", 60*time.Second)
	if err != nil {
		return res, fmt.Errorf("agent-workstream node --check: %w", err)
	}
	var h NodeHello
	if err := json.Unmarshal([]byte(out), &h); err != nil {
		return res, fmt.Errorf("agent-workstream node --check: unexpected output: %s", Truncate(out, 200))
	}
	res.Hello = &h
	if !h.Bridge && !o.NoBridge && h.BridgeReason != "" {
		warn = append(warn, "bridge: "+h.BridgeReason)
	}
	res.Warning = strings.Join(dedupe(warn), "; ")
	if res.Warning != "" {
		step("Warning: " + res.Warning)
	}
	step("Done")
	return res, nil
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// shellQuote quotes s for a POSIX (or fish) login shell.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

type runFunc func(stdin io.Reader, script string, timeout time.Duration) (string, error)

// provisionBridge installs the bridge on the host. It returns a warning for
// a partial install (no node: discovery only).
func provisionBridge(ctx context.Context, o ProvisionOptions, p probe, run runFunc, step func(string)) (warn string, changed bool, err error) {
	if o.BridgeDir == "" {
		return "", false, errors.New("bridge: no local bridge directory")
	}
	stamp, err := bridgeStamp(o.BridgeDir)
	if err != nil {
		return "", false, fmt.Errorf("bridge: local sources: %w", err)
	}
	nodeOK := p.Node != "" && p.NodeMajor >= minNodeMajor
	if !nodeOK {
		// Copy this machine's node when the platform matches.
		local := realNode(ctx, o.NodePath)
		if local == "" || p.OS != runtime.GOOS || p.Arch != runtime.GOARCH {
			why := "Node.js " + strconv.Itoa(minNodeMajor) + "+ was not found on the host"
			if p.Node != "" {
				why = fmt.Sprintf("the host's Node.js (%s) is older than %d", p.Node, minNodeMajor)
			}
			return why + ": install it there to start and control sessions from the dashboard (discovery works without it)", false, nil
		}
		f, err := os.Open(local)
		if err != nil {
			return "", false, fmt.Errorf("bridge: %w", err)
		}
		defer f.Close()
		step("Copying Node.js to ~/.local/share/agent-workstream/node (the host has none)")
		script := `set -e; N="` + remoteNodeBin + `"; mkdir -p "$(dirname "$N")"; T="$N.new.$$"
cat > "$T"
chmod 755 "$T"; mv -f "$T" "$N"; "$N" --version
`
		if _, err := run(f, script, 10*time.Minute); err != nil {
			return "", false, fmt.Errorf("copying node: %w", err)
		}
		p.Node, p.NodeMajor, p.NPM, changed = remoteNodeBin, minNodeMajor, "", true
	}
	if p.BridgeStamp == stamp && p.BridgeModules {
		step("Agent SDK bridge is up to date")
		return "", changed, nil
	}
	swap := `echo "` + stamp + `" > "$D/bridge.new/.stamp"
rm -rf "$D/bridge.old"; if [ -d "$D/bridge" ]; then mv "$D/bridge" "$D/bridge.old"; fi; mv "$D/bridge.new" "$D/bridge"
`
	if p.NPM != "" {
		buf, err := tarDir(o.BridgeDir, []string{"bridge.mjs", "package.json", "package-lock.json"})
		if err != nil {
			return "", changed, fmt.Errorf("bridge: %w", err)
		}
		step("Installing the Agent SDK bridge with npm on the host")
		script := `set -e; D="` + remoteData + `"; mkdir -p "$D"; rm -rf "$D/bridge.new"; mkdir "$D/bridge.new"
tar -xzf - -C "$D/bridge.new"
cd "$D/bridge.new"; PATH="$(dirname "` + p.Node + `"):$PATH"; export PATH
"` + p.NPM + `" ci --omit=dev --omit=optional --no-audit --no-fund --loglevel=error >&2 || "` + p.NPM + `" install --omit=dev --omit=optional --no-audit --no-fund --loglevel=error >&2
cd /
` + swap
		if _, err := run(buf, script, 10*time.Minute); err == nil {
			return "", true, nil
		} else if !hasModules(o.BridgeDir) {
			return "", changed, fmt.Errorf("bridge: npm on the host failed: %w", err)
		} else {
			step("npm failed on the host (" + Truncate(err.Error(), 160) + "); copying the bridge with its modules instead")
		}
	}
	if !hasModules(o.BridgeDir) {
		return "", changed, errors.New("bridge: the host has no npm and this machine's bridge has no node_modules to copy (rerun ./scripts/install.sh)")
	}
	buf, err := tarDir(o.BridgeDir, nil)
	if err != nil {
		return "", changed, fmt.Errorf("bridge: %w", err)
	}
	step(fmt.Sprintf("Copying the Agent SDK bridge with its modules (%.1f MiB)", float64(buf.Len())/(1<<20)))
	script := `set -e; D="` + remoteData + `"; mkdir -p "$D"; rm -rf "$D/bridge.new"; mkdir "$D/bridge.new"
tar -xzf - -C "$D/bridge.new"
` + swap
	if _, err := run(buf, script, 15*time.Minute); err != nil {
		return "", changed, fmt.Errorf("bridge: %w", err)
	}
	return "", true, nil
}

func hasModules(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "node_modules", "@anthropic-ai", "claude-agent-sdk"))
	return err == nil
}

// MissingNode reports whether an ssh error says agent-workstream is not
// installed on the host (exit 127 from the login shell, or no such file).
func MissingNode(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "exit status 127") || strings.Contains(m, "command not found") ||
		strings.Contains(m, "flag provided but not defined") || // an older agent-workstream
		(strings.Contains(m, "agent-workstream") && strings.Contains(m, "no such file or directory"))
}

// fetchRelease downloads this release's build for another platform into
// DistDir, named with the version so an upgrade never reuses a stale build.
func fetchRelease(o ProvisionOptions, goos, goarch string) (string, error) {
	platform, err := release.PlatformOf(goos, goarch)
	if err != nil {
		return "", err
	}
	if o.Progress != nil {
		o.Progress("downloading agent-workstream " + o.Version + " for " + goos + "/" + goarch)
	}
	if err := os.MkdirAll(o.DistDir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(o.DistDir, ".fetch-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := (release.Source{BaseURL: os.Getenv("AGENT_WORKSTREAM_UPDATE_BASE_URL")}).Fetch(ctx, o.Version, platform, tmp); err != nil {
		return "", fmt.Errorf("no local build for %s/%s, and downloading release %s failed: %w", goos, goarch, o.Version, err)
	}
	dst := filepath.Join(o.DistDir, "agent-workstream-"+goos+"-"+goarch+"-"+o.Version)
	if err := os.Rename(filepath.Join(tmp, release.BinaryName), dst); err != nil {
		return "", err
	}
	return dst, nil
}
