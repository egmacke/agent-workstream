package claude

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// GitInfo identifies a checkout without spawning git: repository identity
// (from the origin remote), worktree root and current branch.
type GitInfo struct {
	Repo     string `json:"repo,omitempty"`     // owner/name from origin, or the common dir path
	Worktree string `json:"worktree,omitempty"` // checkout root
	Branch   string `json:"branch,omitempty"`
}

type gitCache struct {
	mu sync.Mutex
	m  map[string]gitEntry
}

type gitEntry struct {
	at   time.Time
	info GitInfo
}

var gc = gitCache{m: map[string]gitEntry{}}

var remoteRE = regexp.MustCompile(`(?:github\.com[:/])([^/\s]+/[^/\s]+?)(?:\.git)?\s*$`)

// LookupGit inspects cwd (bounded walk upwards, file reads only).
func LookupGit(cwd string) GitInfo {
	if cwd == "" {
		return GitInfo{}
	}
	gc.mu.Lock()
	if e, ok := gc.m[cwd]; ok && time.Since(e.at) < 30*time.Second {
		gc.mu.Unlock()
		return e.info
	}
	gc.mu.Unlock()
	info := lookupGit(cwd)
	gc.mu.Lock()
	if len(gc.m) > 500 {
		gc.m = map[string]gitEntry{}
	}
	gc.m[cwd] = gitEntry{time.Now(), info}
	gc.mu.Unlock()
	return info
}

func lookupGit(cwd string) GitInfo {
	dir := filepath.Clean(cwd)
	for i := 0; i < 12; i++ {
		p := filepath.Join(dir, ".git")
		st, err := os.Stat(p)
		if err == nil {
			gitDir := p
			if !st.IsDir() {
				b, err := os.ReadFile(p)
				if err != nil {
					return GitInfo{}
				}
				line := strings.TrimSpace(string(b))
				if !strings.HasPrefix(line, "gitdir:") {
					return GitInfo{}
				}
				gitDir = strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
				if !filepath.IsAbs(gitDir) {
					gitDir = filepath.Join(dir, gitDir)
				}
			}
			common := gitDir
			if b, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
				c := strings.TrimSpace(string(b))
				if !filepath.IsAbs(c) {
					c = filepath.Join(gitDir, c)
				}
				common = filepath.Clean(c)
			}
			info := GitInfo{Worktree: dir, Repo: originRepo(common)}
			if info.Repo == "" {
				info.Repo = filepath.Dir(common)
			}
			if b, err := os.ReadFile(filepath.Join(gitDir, "HEAD")); err == nil {
				h := strings.TrimSpace(string(b))
				if strings.HasPrefix(h, "ref: refs/heads/") {
					info.Branch = strings.TrimPrefix(h, "ref: refs/heads/")
				} else if len(h) >= 7 {
					info.Branch = "detached@" + h[:7]
				}
			}
			return info
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return GitInfo{}
}

func originRepo(common string) string {
	f, err := os.Open(filepath.Join(common, "config"))
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	inOrigin := false
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(l, "[") {
			inOrigin = l == `[remote "origin"]`
			continue
		}
		if inOrigin && strings.HasPrefix(l, "url") {
			if m := remoteRE.FindStringSubmatch(l); m != nil {
				return m[1]
			}
		}
	}
	return ""
}

// WithinRoots reports whether path is inside one of roots (after resolving symlinks).
func WithinRoots(path string, roots []string) bool {
	p, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	for _, r := range roots {
		rr, err := filepath.EvalSymlinks(expandHome(r))
		if err != nil {
			continue
		}
		if p == rr || strings.HasPrefix(p, rr+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

// ExpandHome expands a leading "~/" to the user's home directory.
func ExpandHome(p string) string { return expandHome(p) }
