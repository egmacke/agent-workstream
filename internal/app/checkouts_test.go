package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egmacke/agent-tracker/internal/core"
)

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeRepo lays out just enough of a .git directory for LookupGit.
func fakeRepo(t *testing.T, dir, repo, branch string) {
	writeFile(t, filepath.Join(dir, ".git", "HEAD"), "ref: refs/heads/"+branch+"\n")
	writeFile(t, filepath.Join(dir, ".git", "config"), "[remote \"origin\"]\n\turl = git@github.com:"+repo+".git\n")
}

func fakeWorktree(t *testing.T, main, name, dir, branch string) {
	wd := filepath.Join(main, ".git", "worktrees", name)
	writeFile(t, filepath.Join(wd, "HEAD"), "ref: refs/heads/"+branch+"\n")
	writeFile(t, filepath.Join(wd, "commondir"), "../..\n")
	writeFile(t, filepath.Join(wd, "gitdir"), filepath.Join(dir, ".git")+"\n")
	writeFile(t, filepath.Join(dir, ".git"), "gitdir: "+wd+"\n")
}

func TestCheckouts(t *testing.T) {
	a := demoApp(t)
	root := t.TempDir()
	outside := t.TempDir()
	ws, _ := a.Store.Workspace("synap-demo")
	ws.Environments = []core.Environment{
		{ID: "here", Host: "local", Kind: "local", Enabled: true, Roots: []string{root}},
		{ID: "box", Host: "box", Kind: "ssh", Enabled: true, Roots: []string{"/srv/code"}, SSH: &core.SSHTarget{Host: "box"}},
	}
	if err := a.Store.SaveWorkspace(ws); err != nil {
		t.Fatal(err)
	}

	// A story with a linked PR: its checkout should rank first.
	links, _ := a.Store.Links("synap-demo")
	var story, pr core.Item
	for _, l := range links {
		if l.Kind == core.LinkPR {
			s, ok1 := a.Store.Item(l.Src)
			p, ok2 := a.Store.Item(l.Dst)
			if ok1 && ok2 && s.Ref != "" {
				story, pr = s, p
				break
			}
		}
	}
	if story.ID == "" {
		t.Fatal("demo data has no story with a PR")
	}
	var prd core.PRData
	_ = json.Unmarshal(pr.Data, &prd)

	main := filepath.Join(root, "work", "synap")
	fakeRepo(t, main, prd.Repo, "master")
	wt := filepath.Join(root, "wt", "story")
	fakeWorktree(t, main, "story", wt, prd.HeadRef)
	other := filepath.Join(root, "other")
	fakeRepo(t, other, "someone/else", strings.ToLower(story.Ref)+"-old")
	_ = os.MkdirAll(filepath.Join(root, "node_modules", "x", ".git"), 0o755)
	fakeRepo(t, filepath.Join(outside, "r"), prd.Repo, "master")

	found, err := a.DiscoverCheckouts("here")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, c := range found {
		paths = append(paths, c.Path)
	}
	if strings.Join(paths, ",") != strings.Join([]string{other, main, wt}, ",") {
		t.Fatalf("discover found %v", paths)
	}
	for _, c := range found {
		if c.Path == main && c.Repo != prd.Repo {
			t.Errorf("repo of main checkout = %q", c.Repo)
		}
	}
	if _, err := a.DiscoverCheckouts("box"); err == nil {
		t.Error("discover on ssh must be refused")
	}

	// Validation.
	bad := [][]Checkout{
		{{Env: "here", Path: filepath.Join(outside, "r")}},
		{{Env: "here", Path: "relative/path"}},
		{{Env: "nope", Path: main}},
		{{Env: "here", Path: filepath.Join(root, "missing")}},
		{{Env: "box", Path: "/srv/code/../etc"}},
		{{Env: "box", Path: "/srv/codex"}},
	}
	for i, b := range bad {
		if err := a.SetCheckouts(b); err == nil {
			t.Errorf("bad list %d accepted", i)
		}
	}
	if err := a.SetCheckouts(append(found, Checkout{Env: "box", Path: "/srv/code/synap/", Label: "box"}, found[0])); err != nil {
		t.Fatal(err)
	}
	saved := a.Checkouts()
	if len(saved) != 4 || saved[3].Path != "/srv/code/synap" {
		t.Fatalf("saved %+v", saved)
	}

	l := a.ListCheckouts(story.ID)
	if l.Checkouts[0].Path != wt || l.Suggested != "here\x00"+wt {
		t.Fatalf("best match %+v suggested %q", l.Checkouts[0], l.Suggested)
	}
	if l.Checkouts[0].Branch != prd.HeadRef {
		t.Errorf("branch %q", l.Checkouts[0].Branch)
	}
	if none := a.ListCheckouts(""); none.Suggested != "" || len(none.Checkouts) != 4 {
		t.Errorf("unranked list %+v", none)
	}
}
