package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "init.defaultBranch=main"}, args...)...)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, b)
	}
}

func TestWorkEnvs(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	a := demoApp(t)
	root := t.TempDir()
	ws, _ := a.Store.Workspace("synap-demo")
	ws.Environments = []core.Environment{{ID: "here", Host: "local", Kind: "local", Enabled: true, Roots: []string{root}}}
	if err := a.Store.SaveWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(root, "repo")
	_ = os.MkdirAll(main, 0o755)
	git(t, main, "init", "-q")
	writeFile(t, filepath.Join(main, "a.txt"), "a\n")
	git(t, main, "add", ".")
	git(t, main, "commit", "-qm", "init")

	// A worktree from before the session: never offered.
	old := filepath.Join(root, "old")
	git(t, main, "worktree", "add", "-q", "-b", "old", old)
	past := time.Now().Add(-3 * time.Hour)
	for _, f := range []string{"commondir", "gitdir"} {
		_ = os.Chtimes(filepath.Join(main, ".git", "worktrees", "old", f), past, past)
	}

	start := time.Now().Add(-time.Minute)
	sess := core.Session{ID: "local:s1", Name: "fix it", Env: "here", Cwd: main, StartedAt: start, LastActivity: time.Now(), Live: true, Status: core.SRunning}
	_ = a.Store.SaveSession(sess)
	clean := filepath.Join(root, "wt-clean")
	dirty := filepath.Join(main, ".claude", "worktrees", "dirty")
	git(t, main, "worktree", "add", "-q", "-b", "clean", clean)
	git(t, main, "worktree", "add", "-q", "-b", "dirty", dirty)
	writeFile(t, filepath.Join(dirty, "b.txt"), "b\n")

	if got := a.PendingWorkEnvs("", false); len(got) != 0 {
		t.Fatalf("running session must not prompt: %+v", got)
	}
	sess.Live, sess.Status = false, core.SCompleted
	_ = a.Store.SaveSession(sess)

	got := a.PendingWorkEnvs("local:s1", true)
	if len(got) != 2 {
		t.Fatalf("want 2 pending worktrees, got %+v", got)
	}
	for _, w := range got {
		if w.Dirty == nil || *w.Dirty != (w.Path == dirty) {
			t.Errorf("%s dirty=%v", w.Path, w.Dirty)
		}
	}

	if err := a.DecideWorkEnv("remove", "here", old, ""); err == nil {
		t.Error("worktree from before the session must not be removable")
	}
	if err := a.DecideWorkEnv("remove", "here", dirty, ""); err == nil {
		t.Error("git must refuse to remove a worktree with changes")
	}
	if err := a.DecideWorkEnv("remove", "here", clean, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(clean); !os.IsNotExist(err) {
		t.Errorf("clean worktree still there: %v", err)
	}
	if err := a.DecideWorkEnv("keep", "here", dirty, "dirty one"); err != nil {
		t.Fatal(err)
	}
	if cs := a.Checkouts(); len(cs) != 1 || cs[0].Path != dirty || cs[0].Label != "dirty one" {
		t.Errorf("kept checkout %+v", cs)
	}
	if got := a.PendingWorkEnvs("", false); len(got) != 0 {
		t.Errorf("still pending after decisions: %+v", got)
	}

	// Dismiss: another session's worktree.
	s2 := core.Session{ID: "local:s2", Env: "here", Cwd: main, StartedAt: time.Now().Add(-time.Second), Status: core.SStopped}
	other := filepath.Join(root, "wt-other")
	git(t, main, "worktree", "add", "-q", "-b", "other", other)
	s2.LastActivity = time.Now()
	_ = a.Store.SaveSession(s2)
	if err := a.DecideWorkEnv("dismiss", "here", other, ""); err != nil {
		t.Fatal(err)
	}
	if got := a.PendingWorkEnvs("", false); len(got) != 0 {
		t.Errorf("dismissed worktree still pending: %+v", got)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("dismiss must leave the worktree: %v", err)
	}
}
