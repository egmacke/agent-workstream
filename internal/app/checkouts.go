package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/core"
)

// Checkout is an existing directory (usually a git checkout or worktree)
// where new agent sessions can be started. Checkouts are stored in the
// "checkouts" setting and must lie inside their environment's roots.
type Checkout struct {
	Env   string `json:"env"`
	Path  string `json:"path"`
	Label string `json:"label,omitempty"`
	Repo  string `json:"repo,omitempty"` // owner/name; filled from git for local checkouts
}

// CheckoutView is a configured checkout with live state and, when an item
// was given, how well it fits that item.
type CheckoutView struct {
	Checkout
	Kind    string   `json:"kind"`             // local | ssh
	Branch  string   `json:"branch,omitempty"` // current branch (local only)
	Missing bool     `json:"missing,omitempty"`
	Unsaved bool     `json:"unsaved,omitempty"` // not a saved checkout: where earlier work ran
	Busy    []string `json:"busy,omitempty"`    // ids of live sessions running in it
	Score   int      `json:"score"`
	Why     []string `json:"why,omitempty"`
	prev    *prevUse
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// CheckoutList is the picker payload.
type CheckoutList struct {
	Checkouts []CheckoutView `json:"checkouts"`
	Suggested string         `json:"suggested,omitempty"` // env + "\x00" + path of the best match
}

const (
	maxCheckouts     = 300
	discoverDepth    = 3
	discoverMaxDirs  = 20000
	discoverMaxFound = 300
)

// Checkouts returns the saved checkouts (no live state).
func (a *App) Checkouts() []Checkout {
	var out []Checkout
	if s := a.Store.Setting("checkouts"); s != "" {
		_ = json.Unmarshal([]byte(s), &out)
	}
	return out
}

func (a *App) envByID(id string) (core.Environment, bool) {
	for _, e := range a.Environments() {
		if e.ID == id {
			return e, true
		}
	}
	return core.Environment{}, false
}

// insideRoots checks a path against roots. Local paths are resolved through
// symlinks; SSH paths can only be checked lexically.
func insideRoots(env core.Environment, p string) bool {
	if env.Kind == "ssh" {
		p = path.Clean(p)
		for _, r := range env.Roots {
			r = path.Clean(r)
			if p == r || strings.HasPrefix(p, strings.TrimSuffix(r, "/")+"/") {
				return true
			}
		}
		return false
	}
	return claude.WithinRoots(p, env.Roots)
}

// SetCheckouts validates and saves the list, replacing the previous one.
// Entries already saved (same environment and path) are kept as they are,
// so one whose directory has gone or whose environment is disabled does not
// block every later save; ListCheckouts shows them as missing.
func (a *App) SetCheckouts(list []Checkout) error {
	if len(list) > maxCheckouts {
		return fmt.Errorf("at most %d checkouts", maxCheckouts)
	}
	saved := map[string]bool{}
	for _, c := range a.Checkouts() {
		saved[c.Env+"\x00"+c.Path] = true
	}
	seen := map[string]bool{}
	out := make([]Checkout, 0, len(list))
	for _, c := range list {
		c.Path = strings.TrimSpace(c.Path)
		c.Label = strings.TrimSpace(c.Label)
		c.Repo = strings.TrimSpace(c.Repo)
		if len(c.Path) > 1024 || len(c.Label) > 200 || len(c.Repo) > 200 {
			return errors.New("checkout field too long")
		}
		if k := c.Env + "\x00" + c.Path; saved[k] {
			if !seen[k] {
				seen[k] = true
				out = append(out, c)
			}
			continue
		}
		env, ok := a.envByID(c.Env)
		if !ok {
			return fmt.Errorf("unknown or disabled environment %q", c.Env)
		}
		if env.Kind == "ssh" {
			if !path.IsAbs(c.Path) {
				return fmt.Errorf("%s: path must be absolute", c.Path)
			}
			c.Path = path.Clean(c.Path)
		} else {
			c.Path = claude.ExpandHome(c.Path)
			if !filepath.IsAbs(c.Path) {
				return fmt.Errorf("%s: path must be absolute", c.Path)
			}
			c.Path = filepath.Clean(c.Path)
			if st, err := os.Stat(c.Path); err != nil || !st.IsDir() {
				return fmt.Errorf("%s: not a directory", c.Path)
			}
		}
		if !insideRoots(env, c.Path) {
			return fmt.Errorf("%s is outside the approved roots of %s", c.Path, env.ID)
		}
		if env.Kind != "ssh" && c.Repo == "" {
			c.Repo = repoName(claude.LookupGit(c.Path).Repo)
		}
		k := c.Env + "\x00" + c.Path
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, c)
	}
	b, _ := json.Marshal(out)
	if err := a.Store.SetSetting("checkouts", string(b)); err != nil {
		return err
	}
	a.Changed()
	return nil
}

// repoName keeps owner/name repos and drops filesystem fallbacks.
func repoName(r string) string {
	if strings.Count(r, "/") == 1 && !strings.HasPrefix(r, "/") {
		return r
	}
	return ""
}

// ListCheckouts returns saved checkouts with live state, ranked for itemID
// when one is given.
func (a *App) ListCheckouts(itemID string) CheckoutList {
	sessions := a.listedSessions()
	want := a.checkoutWants(itemID)
	var res CheckoutList
	for _, c := range a.Checkouts() {
		env, ok := a.envByID(c.Env)
		if !ok {
			continue
		}
		v := CheckoutView{Checkout: c, Kind: env.Kind}
		if v.Kind == "" {
			v.Kind = "local"
		}
		if v.Kind == "local" {
			if st, err := os.Stat(c.Path); err != nil || !st.IsDir() {
				v.Missing = true
			} else {
				g := claude.LookupGit(c.Path)
				v.Branch = g.Branch
				if r := repoName(g.Repo); r != "" {
					v.Repo = r
				}
			}
		}
		res.Checkouts = append(res.Checkouts, v)
	}
	// Where earlier work for this story or epic ran: boost the checkout
	// holding it, or offer the directory itself when it is not saved.
	if len(want.prev) > 0 {
		p := want.prev[0]
		hit := false
		for i := range res.Checkouts {
			if res.Checkouts[i].Env == p.env && under(p.cwd, res.Checkouts[i].Path) {
				res.Checkouts[i].prev = &p
				hit = true
				break
			}
		}
		if !hit {
			if env, ok := a.envByID(p.env); ok && env.Kind != "ssh" {
				dir := p.cwd
				if wt := claude.LookupGit(p.cwd).Worktree; wt != "" {
					dir = wt
				}
				if st, err := os.Stat(dir); err == nil && st.IsDir() && insideRoots(env, dir) {
					g := claude.LookupGit(dir)
					res.Checkouts = append(res.Checkouts, CheckoutView{Checkout: Checkout{Env: env.ID, Path: dir, Label: filepath.Base(dir), Repo: repoName(g.Repo)},
						Kind: "local", Branch: g.Branch, Unsaved: true, prev: &p})
				}
			}
		}
	}
	for i := range res.Checkouts {
		v := &res.Checkouts[i]
		for _, s := range sessions {
			if s.Live && s.Env == v.Env && s.Status != core.SCompleted && s.Status != core.SFailed && s.Status != core.SStopped && under(s.Cwd, v.Path) && !contains(v.Busy, s.ID) {
				v.Busy = append(v.Busy, s.ID)
			}
		}
		scoreCheckout(v, want)
	}
	sort.SliceStable(res.Checkouts, func(i, j int) bool { return res.Checkouts[i].Score > res.Checkouts[j].Score })
	if want.any() && len(res.Checkouts) > 0 && res.Checkouts[0].Score > 0 {
		res.Suggested = res.Checkouts[0].Env + "\x00" + res.Checkouts[0].Path
	}
	return res
}

func under(p, dir string) bool {
	p, dir = filepath.Clean(p), filepath.Clean(dir)
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

type checkoutWant struct {
	prev     []prevUse       // where earlier sessions for this item or its epic ran, newest first
	refs     []string        // story refs, lower case (sc-123)
	branches map[string]bool // PR head refs
	repos    map[string]bool // repos of linked PRs
	wsRepos  map[string]bool // repos the workspace tracks
}

func (w checkoutWant) any() bool {
	return len(w.refs)+len(w.branches)+len(w.repos)+len(w.wsRepos)+len(w.prev) > 0
}

// checkoutWants collects what a good checkout for item looks like: its
// story ref, linked PRs' repos and head branches, the workspace's repos.
func (a *App) checkoutWants(itemID string) checkoutWant {
	w := checkoutWant{branches: map[string]bool{}, repos: map[string]bool{}, wsRepos: map[string]bool{}}
	if itemID == "" {
		return w
	}
	it, ok := a.Store.Item(itemID)
	if !ok {
		return w
	}
	if ws, ok := a.Store.Workspace(it.Workspace); ok {
		for _, r := range ws.GitHub.Repos {
			w.wsRepos[strings.ToLower(r)] = true
		}
	}
	addPR := func(p core.Item) {
		var d core.PRData
		if json.Unmarshal(p.Data, &d) == nil {
			if d.Repo != "" {
				w.repos[strings.ToLower(d.Repo)] = true
			}
			if d.HeadRef != "" {
				w.branches[d.HeadRef] = true
			}
		}
	}
	links, _ := a.Store.Links(it.Workspace)
	if it.Kind == "pr" {
		addPR(it)
	} else {
		if it.Ref != "" {
			w.refs = append(w.refs, strings.ToLower(it.Ref))
		}
		for _, l := range links {
			if l.Src == it.ID && l.Kind == core.LinkPR {
				if p, ok := a.Store.Item(l.Dst); ok {
					addPR(p)
				}
			}
		}
	}
	w.prev = a.previousUses(it, links)
	return w
}

// prevUse is where an earlier session for the same story or epic ran.
type prevUse struct {
	env, cwd string
	at       time.Time
	same     bool // the session was for this very item
	epic     string
}

// previousUses finds sessions linked to the item, to stories (or their
// PRs) in the item's epic, or to the epic itself, newest first.
func (a *App) previousUses(it core.Item, links []core.Link) []prevUse {
	epicOf := map[string]string{} // story -> epic
	storyOfPR := map[string]string{}
	for _, l := range links {
		switch l.Kind {
		case core.LinkEpic:
			epicOf[l.Src] = l.Dst
		case core.LinkPR:
			storyOfPR[l.Dst] = l.Src
		}
	}
	story := it.ID
	if s, ok := storyOfPR[it.ID]; ok {
		story = s
	}
	epic := epicOf[story]
	if it.Kind == "epic" {
		epic = it.ID
	}
	inScope := func(src string) (bool, bool) {
		if src == it.ID || src == story {
			return true, true
		}
		if s, ok := storyOfPR[src]; ok {
			src = s
		}
		return epic != "" && (src == epic || epicOf[src] == epic), false
	}
	sessions := a.listedSessions()
	byID := make(map[string]core.Session, len(sessions))
	for _, s := range sessions {
		byID[s.ID] = s
	}
	var out []prevUse
	seen := map[string]bool{}
	for _, l := range links {
		if l.Kind != core.LinkSession || l.Origin == core.OriginRejected {
			continue
		}
		ok, same := inScope(l.Src)
		s, found := byID[l.Dst]
		if !ok || !found || s.Cwd == "" || seen[s.ID] {
			continue
		}
		seen[s.ID] = true
		at := s.LastActivity
		if at.IsZero() {
			at = s.StartedAt
		}
		epicTitle := ""
		if e, ok := a.Store.Item(epic); ok {
			epicTitle = e.Title
		}
		out = append(out, prevUse{env: s.Env, cwd: s.Cwd, at: at, same: same, epic: epicTitle})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].same != out[j].same {
			return out[i].same
		}
		return out[i].at.After(out[j].at)
	})
	return out
}

func scoreCheckout(v *CheckoutView, w checkoutWant) {
	if p := v.prev; p != nil {
		if p.same {
			v.Score += 12
			v.Why = append(v.Why, "used for this story's last session")
		} else {
			v.Score += 10
			what := "this epic"
			if p.epic != "" {
				what = p.epic
			}
			v.Why = append(v.Why, "used last for "+what)
		}
	}
	repo := strings.ToLower(v.Repo)
	switch {
	case repo != "" && w.repos[repo]:
		v.Score += 4
		v.Why = append(v.Why, "same repository as the PR")
	case repo != "" && len(w.repos) == 0 && w.wsRepos[repo]:
		v.Score += 2
		v.Why = append(v.Why, "repository this workspace tracks")
	}
	if v.Branch != "" {
		if w.branches[v.Branch] {
			v.Score += 5
			v.Why = append(v.Why, "already on the PR branch")
		} else {
			b := strings.ToLower(v.Branch)
			for _, r := range w.refs {
				if strings.Contains(b, r) {
					v.Score += 5
					v.Why = append(v.Why, "branch mentions "+r)
					break
				}
			}
		}
	}
	if len(v.Busy) > 0 {
		v.Score -= 3
		v.Why = append(v.Why, "an agent is already running here")
	}
	if v.Missing {
		v.Score -= 10
		v.Why = append(v.Why, "directory not found")
	}
}

// DiscoverCheckouts walks a local environment's roots and returns git
// checkouts and linked worktrees found there. Nothing is saved.
func (a *App) DiscoverCheckouts(envID string) ([]Checkout, error) {
	env, ok := a.envByID(envID)
	if !ok {
		return nil, fmt.Errorf("unknown or disabled environment %q", envID)
	}
	if env.Kind == "ssh" {
		return nil, errors.New("finding checkouts works on local environments only; add SSH checkouts by path")
	}
	found := map[string]bool{}
	var out []Checkout
	add := func(dir string) {
		dir = filepath.Clean(dir)
		if found[dir] || len(out) >= discoverMaxFound || !claude.WithinRoots(dir, env.Roots) {
			return
		}
		found[dir] = true
		g := claude.LookupGit(dir)
		out = append(out, Checkout{Env: env.ID, Path: dir, Repo: repoName(g.Repo), Label: filepath.Base(dir)})
	}
	visited := 0
	for _, r := range env.Roots {
		root := filepath.Clean(claude.ExpandHome(r))
		var walk func(dir string, depth int)
		walk = func(dir string, depth int) {
			if visited >= discoverMaxDirs || len(out) >= discoverMaxFound {
				return
			}
			visited++
			if st, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
				add(dir)
				if st.IsDir() {
					for _, wt := range linkedWorktrees(filepath.Join(dir, ".git")) {
						add(wt)
					}
				}
			}
			if depth >= discoverDepth {
				return
			}
			ents, err := os.ReadDir(dir)
			if err != nil {
				return
			}
			for _, e := range ents {
				n := e.Name()
				if !e.IsDir() || strings.HasPrefix(n, ".") || n == "node_modules" || n == "vendor" {
					continue
				}
				walk(filepath.Join(dir, n), depth+1)
			}
		}
		walk(root, 0)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// linkedWorktrees reads <gitdir>/worktrees/*/gitdir, which point at each
// linked worktree's .git file.
func linkedWorktrees(gitDir string) []string {
	ents, err := os.ReadDir(filepath.Join(gitDir, "worktrees"))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(gitDir, "worktrees", e.Name(), "gitdir"))
		if err != nil {
			continue
		}
		p := strings.TrimSpace(string(b))
		if filepath.IsAbs(p) {
			if st, err := os.Stat(filepath.Dir(p)); err == nil && st.IsDir() {
				out = append(out, filepath.Dir(p))
			}
		}
	}
	return out
}
