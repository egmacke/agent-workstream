// Package legacy carries an install made under the project's old name,
// agent-tracker, over to agent-workstream.
//
// Migrate runs first in every command, on the dashboard machine and on SSH
// hosts alike. Each step is skipped once done, so it costs a few stat calls
// on an install that has already moved.
package legacy

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const (
	// OldName is the project's former name.
	OldName = "agent-tracker"
	// NewName is the current one.
	NewName = "agent-workstream"

	oldEnv = "AGENT_TRACKER_"
	newEnv = "AGENT_WORKSTREAM_"
)

// Migrate moves the old configuration, data and state directories to their
// new names, renames the database, moves the assistant's Claude Code history
// with its working directory, and maps old environment variables to new ones.
// It returns what it did, for the log; failures are returned but never fatal.
func Migrate() (done []string, errs []error) {
	Env()
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, []error{err}
	}
	xdg := func(env, def string) string {
		if v := os.Getenv(env); v != "" {
			return v
		}
		return filepath.Join(home, def)
	}
	step := func(msg string, err error) {
		if err != nil {
			errs = append(errs, err)
		} else if msg != "" {
			done = append(done, msg)
		}
	}
	for _, base := range []string{xdg("XDG_CONFIG_HOME", ".config"), xdg("XDG_DATA_HOME", ".local/share"), xdg("XDG_STATE_HOME", ".local/state")} {
		step(moveDir(filepath.Join(base, OldName), filepath.Join(base, NewName)))
	}
	data := filepath.Join(xdg("XDG_DATA_HOME", ".local/share"), NewName)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		step(moveFile(filepath.Join(data, OldName+".db"+suffix), filepath.Join(data, NewName+".db"+suffix)))
	}
	// Claude Code keeps a session's history under a folder named after its
	// working directory, so the assistant's conversation moves with it.
	projects := filepath.Join(home, ".claude", "projects")
	step(moveDir(filepath.Join(projects, projectKey(filepath.Join(xdg("XDG_DATA_HOME", ".local/share"), OldName, "assistant"))),
		filepath.Join(projects, projectKey(filepath.Join(data, "assistant")))))
	return done, errs
}

// Env sets each AGENT_WORKSTREAM_* variable from its AGENT_TRACKER_*
// counterpart when only the old one is set, so an old env file keeps working.
func Env() {
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(k, oldEnv) {
			continue
		}
		nk := newEnv + strings.TrimPrefix(k, oldEnv)
		if _, set := os.LookupEnv(nk); !set {
			_ = os.Setenv(nk, v)
		}
	}
}

// projectKey is the folder name Claude Code gives a working directory.
func projectKey(dir string) string {
	return strings.NewReplacer("/", "-", ".", "-").Replace(dir)
}

// moveDir renames old to new when only old exists, and leaves a symlink at
// old so a process still running the previous version finds its files.
func moveDir(old, new string) (string, error) {
	st, err := os.Lstat(old)
	if err != nil || !st.IsDir() {
		return "", nil
	}
	if _, err := os.Lstat(new); err == nil {
		return "", nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err := os.Rename(old, new); err != nil {
		return "", err
	}
	_ = os.Symlink(new, old)
	return "moved " + old + " to " + new, nil
}

func moveFile(old, new string) (string, error) {
	if _, err := os.Lstat(old); err != nil {
		return "", nil
	}
	if _, err := os.Lstat(new); err == nil {
		return "", nil
	}
	if err := os.Rename(old, new); err != nil {
		return "", err
	}
	return "renamed " + old + " to " + new, nil
}

// Header reads a request header, falling back to its X-Agent-Tracker-*
// spelling, which Claude Code hooks installed before the rename still send.
func Header(h http.Header, name string) string {
	if v := h.Get(name); v != "" {
		return v
	}
	return h.Get(strings.Replace(name, "X-Agent-Workstream", "X-Agent-Tracker", 1))
}
