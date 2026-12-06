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
		if rel, err := filepath.Rel(rr, p); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func expandHome(p string) string {
	if p == "~" {
		if h, err := os.UserHomeDir(); err == nil {
			return h
		}
	}
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

// ExpandHome expands a leading "~/" to the user's home directory.
func ExpandHome(p string) string { return expandHome(p) }

// LinkedWorktree is a worktree added with `git worktree add`.
type LinkedWorktree struct {
	Path    string    `json:"path"`
	Name    string    `json:"name"`
	Branch  string    `json:"branch,omitempty"`
	Created time.Time `json:"created"`
}

// GitCommonDir returns the shared .git directory of the checkout holding
// cwd ("" when cwd is not in a git checkout). File reads only.
func GitCommonDir(cwd string) string {
	dir := filepath.Clean(cwd)
	for i := 0; i < 12; i++ {
		p := filepath.Join(dir, ".git")
		if st, err := os.Stat(p); err == nil {
			if st.IsDir() {
				return p
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return ""
			}
			line := strings.TrimSpace(string(b))
			if !strings.HasPrefix(line, "gitdir:") {
				return ""
			}
			gitDir := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
			if !filepath.IsAbs(gitDir) {
				gitDir = filepath.Join(dir, gitDir)
			}
			if b, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
				c := strings.TrimSpace(string(b))
				if !filepath.IsAbs(c) {
					c = filepath.Join(gitDir, c)
				}
				return filepath.Clean(c)
			}
			return gitDir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

// LinkedWorktrees lists the linked worktrees of a repository's common git
// dir that still exist. Created is when git wrote the worktree's
// administrative files, which it does once, at `git worktree add`.
func LinkedWorktrees(common string) []LinkedWorktree {
	ents, err := os.ReadDir(filepath.Join(common, "worktrees"))
	if err != nil {
		return nil
	}
	var out []LinkedWorktree
	for _, e := range ents {
		adm := filepath.Join(common, "worktrees", e.Name())
		b, err := os.ReadFile(filepath.Join(adm, "gitdir"))
		if err != nil {
			continue
		}
		p := strings.TrimSpace(string(b))
		if !filepath.IsAbs(p) {
			continue
		}
		dir := filepath.Dir(p)
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			continue
		}
		var created time.Time
		for _, f := range []string{"commondir", "gitdir"} {
			if st, err := os.Stat(filepath.Join(adm, f)); err == nil && (created.IsZero() || st.ModTime().Before(created)) {
				created = st.ModTime()
			}
		}
		w := LinkedWorktree{Path: dir, Name: e.Name(), Created: created}
		if h, err := os.ReadFile(filepath.Join(adm, "HEAD")); err == nil {
			if s := strings.TrimSpace(string(h)); strings.HasPrefix(s, "ref: refs/heads/") {
				w.Branch = strings.TrimPrefix(s, "ref: refs/heads/")
			}
		}
		out = append(out, w)
	}
	return out
}
