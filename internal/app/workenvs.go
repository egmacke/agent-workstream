package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/core"
)

// WorkEnv is a git worktree that was created while a session ran, after
// that session ended. It waits for a decision: keep it as a checkout,
// remove it, or leave it alone.
type WorkEnv struct {
	Env         string    `json:"env"`
	Path        string    `json:"path"`
	Repo        string    `json:"repo,omitempty"`
	Branch      string    `json:"branch,omitempty"`
	Created     time.Time `json:"created"`
	SessionID   string    `json:"session_id"`
	SessionName string    `json:"session_name,omitempty"`
	Dirty       *bool     `json:"dirty,omitempty"`   // uncommitted changes (only with detail)
	Changes     string    `json:"changes,omitempty"` // first lines of `git status --short`
}

const (
	workEnvLookback = 14 * 24 * time.Hour
	workEnvSlack    = 2 * time.Minute
)

func sessionEnded(s core.Session) bool {
	switch s.Status {
	case core.SCompleted, core.SFailed, core.SStopped:
		return true
	}
	return !s.Live
}

func (a *App) dismissedWorkEnvs() map[string]bool {
	var list []string
	_ = json.Unmarshal([]byte(a.Store.Setting("workenv_dismissed")), &list)
	m := make(map[string]bool, len(list))
	for _, p := range list {
		m[p] = true
	}
	return m
}

// PendingWorkEnvs lists worktrees created during sessions that have ended,
// that still exist and are neither saved as checkouts nor dismissed. With
// sessionID, only that session's. With detail, git reports whether each
// has uncommitted changes.
func (a *App) PendingWorkEnvs(sessionID string, detail bool) []WorkEnv {
	sessions := a.listedSessions()
	saved := map[string]bool{}
	for _, c := range a.Checkouts() {
		saved[c.Env+"\x00"+c.Path] = true
	}
	dismissed := a.dismissedWorkEnvs()
	now := time.Now()
	wts := map[string][]claude.LinkedWorktree{} // common dir -> worktrees
	var out []WorkEnv
	seen := map[string]bool{}
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].StartedAt.Before(sessions[j].StartedAt) })
	for _, s := range sessions {
		if (sessionID != "" && s.ID != sessionID) || s.Cwd == "" || s.StartedAt.IsZero() || !sessionEnded(s) {
			continue
		}
		end := s.LastActivity
		if end.Before(s.StartedAt) {
			end = s.ObservedAt
		}
		if now.Sub(end) > workEnvLookback {
			continue
		}
		env, ok := a.envByID(s.Env)
		if !ok || (env.Kind != "" && env.Kind != "local") {
			continue
		}
		common := claude.GitCommonDir(s.Cwd)
		if common == "" {
			continue
		}
		list, ok := wts[common]
		if !ok {
			list = claude.LinkedWorktrees(common)
			wts[common] = list
		}
		for _, w := range list {
			if w.Created.Before(s.StartedAt.Add(-workEnvSlack)) || w.Created.After(end.Add(workEnvSlack)) {
				continue
			}
			k := env.ID + "\x00" + w.Path
			if seen[k] || saved[k] || dismissed[w.Path] {
				continue
			}
			seen[k] = true
			out = append(out, WorkEnv{Env: env.ID, Path: w.Path, Branch: w.Branch, Created: w.Created,
				Repo: repoName(claude.LookupGit(w.Path).Repo), SessionID: s.ID, SessionName: s.Name})
		}
	}
	if detail {
		for i := range out {
			ch, err := gitOut(out[i].Path, "status", "--short")
			if err != nil {
				continue
			}
			dirty := strings.TrimSpace(ch) != ""
			out[i].Dirty = &dirty
			if lines := strings.Split(strings.TrimSpace(ch), "\n"); dirty {
				if len(lines) > 8 {
					lines = append(lines[:8], fmt.Sprintf("… and %d more", len(lines)-8))
				}
				out[i].Changes = strings.Join(lines, "\n")
			}
		}
	}
	return out
}

func gitOut(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	b, err := cmd.CombinedOutput()
	if err != nil {
		return string(b), fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(string(b)))
	}
	return string(b), nil
}

func (a *App) pendingWorkEnv(env, path string) (WorkEnv, bool) {
	for _, w := range a.PendingWorkEnvs("", false) {
		if w.Env == env && w.Path == filepath.Clean(path) {
			return w, true
		}
	}
	return WorkEnv{}, false
}

// DecideWorkEnv applies a decision to a pending worktree:
//   - keep: save it as a checkout
//   - remove: `git worktree remove` (git refuses if there are uncommitted
//     changes; the branch and its commits stay)
//   - dismiss: stop asking
//
// Only worktrees in the pending list can be changed.
func (a *App) DecideWorkEnv(action, env, path, label string) error {
	w, ok := a.pendingWorkEnv(env, path)
	if !ok {
		return errors.New("not a pending worktree from a finished session")
	}
	switch action {
	case "keep":
		list := a.Checkouts()
		list = append(list, Checkout{Env: w.Env, Path: w.Path, Label: strings.TrimSpace(label), Repo: w.Repo})
		return a.SetCheckouts(list)
	case "remove":
		e, ok := a.envByID(w.Env)
		if !ok || !insideRoots(e, w.Path) {
			return fmt.Errorf("%s is outside the approved roots of %s", w.Path, w.Env)
		}
		main := filepath.Dir(claude.GitCommonDir(w.Path)) // run from the main checkout, not the one being removed
		if _, err := gitOut(main, "worktree", "remove", w.Path); err != nil {
			return err
		}
		a.Store.Audit("worktree.remove", w.Path)
		a.Changed()
		return nil
	case "dismiss":
		var list []string
		_ = json.Unmarshal([]byte(a.Store.Setting("workenv_dismissed")), &list)
		list = append(list, w.Path)
		if len(list) > 500 {
			list = list[len(list)-500:]
		}
		b, _ := json.Marshal(list)
		if err := a.Store.SetSetting("workenv_dismissed", string(b)); err != nil {
			return err
		}
		a.Changed()
		return nil
	}
	return fmt.Errorf("unknown action %q", action)
}
