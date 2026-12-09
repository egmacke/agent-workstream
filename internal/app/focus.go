package app

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/store"
)

// The focus view answers four questions in one ordered list:
// what needs me, what is blocked and why, what to pick up next, and
// whether there is room for more. Steps are ordered in three tiers:
// fixes to work already in flight, then clearing blockers, then new
// work. Blockers and new work follow the user's epic priority.

const (
	focusEpicQueue   = "epics"
	noEpic           = "none"
	defaultWIPLimit  = 8
	defaultAgentSlot = 3
)

type FocusRef struct {
	ID    string `json:"id"`
	Ref   string `json:"ref"`
	Title string `json:"title"`
	URL   string `json:"url,omitempty"`
	Epic  string `json:"epic"`
	Agent string `json:"agent,omitempty"` // working | waiting: a live agent is on this item
}

// FocusAgent is a live agent session working on a step's items.
type FocusAgent struct {
	SessionID string    `json:"session_id"`
	Name      string    `json:"name,omitempty"`
	Status    string    `json:"status"` // running | waiting_input | waiting_approval | idle | ...
	Live      bool      `json:"live"`
	Ref       string    `json:"ref,omitempty"` // first linked item
	ItemTitle string    `json:"item_title,omitempty"`
	At        time.Time `json:"at"`
}

type FocusStep struct {
	Key       string       `json:"key"`
	Kind      string       `json:"kind"` // need | progress | blocked | next
	Code      string       `json:"code"` // answer | continue | fix_ci | rebase | respond | merge | request_review | review | get_reviews | finish | start | ask | check
	Title     string       `json:"title"`
	Why       string       `json:"why"`
	First     string       `json:"first,omitempty"`
	Starts    bool         `json:"starts"` // starts new work: sits below the capacity line
	URL       string       `json:"url,omitempty"`
	SessionID string       `json:"session_id,omitempty"`
	Workspace string       `json:"workspace,omitempty"`
	Items     []FocusRef   `json:"items"`
	Epics     []string     `json:"epics"` // every epic the step touches, its own items first
	Unblocks  int          `json:"unblocks,omitempty"`
	Prompt    string       `json:"prompt,omitempty"` // suggested agent prompt
	Link      string       `json:"link,omitempty"`   // item to link an agent session to
	Agents    []FocusAgent `json:"agents,omitempty"` // live agents already on these items
	rank      int
	weight    int
	order     int
}

type FocusCounts struct {
	Need    int `json:"need"`
	Blocked int `json:"blocked"`
	Moving  int `json:"moving"` // in review or being built
	Todo    int `json:"todo"`
	Done    int `json:"done"`
}

type FocusEpic struct {
	ID        string      `json:"id"`
	Ref       string      `json:"ref"`
	Title     string      `json:"title"`
	Short     string      `json:"short"` // up to 4 characters, e.g. the stories' "ETC:" tag
	URL       string      `json:"url,omitempty"`
	Workspace string      `json:"workspace,omitempty"`
	Rank      int         `json:"rank"`
	Ranked    bool        `json:"ranked"`
	Counts    FocusCounts `json:"counts"`
	Open      int         `json:"open"`
	Steps     int         `json:"steps"`
	Agents    int         `json:"agents,omitempty"` // live agents on this epic's work
}

type FocusSummary struct {
	Need          int `json:"need"`
	Blocked       int `json:"blocked"`
	BlockedRoots  int `json:"blocked_roots"`
	Ready         int `json:"ready"`
	InFlight      int `json:"in_flight"`         // work items in flight: a PR stack counts once
	InFlightStory int `json:"in_flight_stories"` // started stories, counted one by one
	Stacks        int `json:"stacks"`            // stacks of two or more stories among them
	Limit         int `json:"limit"`
	AgentsRunning int `json:"agents_running"`
	AgentSlots    int `json:"agent_slots"`
}

type Focus struct {
	Version     int64        `json:"version"`
	GeneratedAt time.Time    `json:"generated_at"`
	Workspace   string       `json:"workspace"`
	Unassigned  bool         `json:"unassigned"`
	Summary     FocusSummary `json:"summary"`
	Epics       []FocusEpic  `json:"epics"`
	Steps       []FocusStep  `json:"steps"`
	Sessions    []FocusAgent `json:"sessions"` // live and recent sessions, to jump back into
	// Moving: my started stories that need nothing from me right now (in
	// review, CI running, being built). Not steps; shown under All.
	Moving []FocusMoving `json:"moving"`
	// Suspended: work you put aside until a time. It is out of the steps
	// and does not count toward work in progress until then.
	Suspended []FocusSuspended `json:"suspended"`
}

// FocusSuspended is a story (or a step without stories) put aside.
type FocusSuspended struct {
	ID    string    `json:"id"`
	Ref   string    `json:"ref,omitempty"`
	Title string    `json:"title"`
	Until time.Time `json:"until"`
	Hold  bool      `json:"hold,omitempty"` // on hold until resumed, not until a time
	// Epic: a whole epic put aside; Stories counts my open stories in it.
	Epic    bool `json:"epic,omitempty"`
	Stories int  `json:"stories,omitempty"`
}

// FocusHoldUntil is the end time of work put on hold: it stays aside until
// it is resumed.
var FocusHoldUntil = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

func suspendedEntry(id, ref, title string, until time.Time) FocusSuspended {
	return FocusSuspended{ID: id, Ref: ref, Title: title, Until: until, Hold: !until.Before(FocusHoldUntil)}
}

type FocusMoving struct {
	FocusRef
	State string `json:"state,omitempty"` // provider state, e.g. In Review
	Why   string `json:"why,omitempty"`   // what it waits on, from its PRs
}

// FocusLimits returns the saved stories-in-flight limit and agent slots.
func (a *App) FocusLimits() (wip, agents int) {
	wip, agents = defaultWIPLimit, defaultAgentSlot
	if n, err := strconv.Atoi(a.Store.Setting("focus_wip")); err == nil && n > 0 {
		wip = n
	}
	if n, err := strconv.Atoi(a.Store.Setting("focus_agents")); err == nil && n > 0 {
		agents = n
	}
	return
}

func (a *App) SetFocusLimits(wip, agents int) error {
	if wip > 0 {
		if err := a.Store.SetSetting("focus_wip", strconv.Itoa(wip)); err != nil {
			return err
		}
	}
	if agents > 0 {
		if err := a.Store.SetSetting("focus_agents", strconv.Itoa(agents)); err != nil {
			return err
		}
	}
	a.Store.Bump()
	a.Changed()
	return nil
}

type focusCtx struct {
	d         *dataset
	mine      map[string]bool // my open stories
	epicOf    map[string]string
	bucket    map[string]string // story -> need|blocked|moving|todo
	prs       map[string][]core.Item
	prStory   map[string]string
	used      map[string]bool // stories already placed in a step
	suspended map[string]bool // my stories put aside for now
}

func (fc *focusCtx) story(id string) core.Item { return fc.d.items[id] }

func (fc *focusCtx) epic(id string) string {
	if e, ok := fc.epicOf[id]; ok {
		return e
	}
	e := fc.d.epicOf(id)
	if e == "" {
		e = noEpic
	}
	fc.epicOf[id] = e
	return e
}

func (fc *focusCtx) ref(id string) FocusRef {
	it, ok := fc.d.items[id]
	if !ok {
		r := fc.d.ref(id)
		return FocusRef{ID: id, Ref: r.Ref, Title: r.Title, Epic: noEpic}
	}
	epic := noEpic
	if s := fc.prStory[id]; s != "" {
		epic = fc.epic(s)
	} else if it.Kind == core.KindStory {
		epic = fc.epic(id)
	}
	return FocusRef{ID: id, Ref: it.Ref, Title: it.Title, URL: it.URL, Epic: epic}
}

func (fc *focusCtx) openBlockers(id string) []core.Item {
	var out []core.Item
	for _, b := range fc.d.blockers(id) {
		if b.StateType != core.StateDone && b.StateType != core.StateCancelled {
			out = append(out, b)
		}
	}
	return out
}

// roots walks blockers upward to the open items that are not blocked themselves.
func (fc *focusCtx) roots(id string) []core.Item {
	seen := map[string]bool{id: true}
	var out []core.Item
	var walk func(string, int)
	walk = func(cur string, depth int) {
		for _, b := range fc.openBlockers(cur) {
			if seen[b.ID] {
				continue
			}
			seen[b.ID] = true
			if depth < 12 && len(fc.openBlockers(b.ID)) > 0 {
				walk(b.ID, depth+1)
				continue
			}
			out = append(out, b)
		}
	}
	walk(id, 0)
	return out
}

func (fc *focusCtx) openPRs(storyID string) []core.Item {
	var out []core.Item
	for _, pr := range fc.prs[storyID] {
		if !dataOf[core.PRData](pr).Merged && pr.StateType != core.StateDone && pr.StateType != core.StateCancelled {
			out = append(out, pr)
		}
	}
	return out
}

// stackedAbove counts open PRs stacked on pr, directly or not.
func (fc *focusCtx) stackedAbove(prID string) int {
	n, seen := 0, map[string]bool{prID: true}
	var walk func(string)
	walk = func(id string) {
		for _, l := range fc.d.in[id] {
			if l.Kind == core.LinkStackedOn && !seen[l.Src] {
				seen[l.Src] = true
				if it, ok := fc.d.items[l.Src]; ok && !isDone(it) {
					n++
				}
				walk(l.Src)
			}
		}
	}
	walk(prID)
	return n
}

// inFlightUnits counts my started stories for the WIP limit, with every
// stack of pull requests (GitHub base branches, as stk builds them)
// counting once however many layers it has. It also returns how many
// stacks hold two or more stories.
func (fc *focusCtx) inFlightUnits(stories []core.Item) (units, stacks int) {
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		if p, ok := parent[x]; ok && p != x {
			r := find(p)
			parent[x] = r
			return r
		}
		parent[x] = x
		return x
	}
	union := func(a, b string) { parent[find(a)] = find(b) }
	var started []string
	for _, it := range stories {
		// Suspended stories stay in the graph so they still join their
		// stack, but a unit counts only if some of it is not suspended.
		if !fc.mine[it.ID] && !fc.suspended[it.ID] || it.StateType != core.StateStarted {
			continue
		}
		started = append(started, it.ID)
		find(it.ID)
		for _, pr := range fc.openPRs(it.ID) {
			union(it.ID, pr.ID)
			for _, l := range fc.d.out[pr.ID] {
				if l.Kind == core.LinkStackedOn {
					union(pr.ID, l.Dst)
				}
			}
		}
	}
	size := map[string]int{}
	live := map[string]bool{}
	for _, id := range started {
		size[find(id)]++
		if !fc.suspended[id] {
			live[find(id)] = true
		}
	}
	for r := range size {
		if !live[r] {
			delete(size, r)
		}
	}
	for _, n := range size {
		if n > 1 {
			stacks++
		}
	}
	return len(size), stacks
}

func stepKey(kind, code string, ids []string) string {
	s := append([]string{}, ids...)
	sort.Strings(s)
	h := sha256.Sum256([]byte(kind + "|" + code + "|" + strings.Join(s, ",")))
	return code + ":" + hex.EncodeToString(h[:6])
}

func plural2(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// BuildFocus builds the ordered focus list for a workspace (or all).
func (a *App) BuildFocus(wsID string, unassigned bool) (*Focus, error) {
	d, err := a.load(wsID, "")
	if err != nil {
		return nil, err
	}
	f := &Focus{Version: a.Store.Version(), GeneratedAt: d.now, Workspace: wsID, Unassigned: unassigned}
	fc := &focusCtx{d: d, mine: map[string]bool{}, epicOf: map[string]string{}, bucket: map[string]string{}, prs: map[string][]core.Item{},
		prStory: map[string]string{}, used: map[string]bool{}, suspended: map[string]bool{}}

	susp, _ := a.Store.Queue(FocusSuspendQueue)
	// Epics put aside hide all my stories in them; each is listed once.
	type heldEpic struct {
		until   time.Time
		stories int
	}
	held := map[string]*heldEpic{}
	// My open stories, deduplicated across workspaces.
	seen := map[string]bool{}
	var stories []core.Item
	for _, it := range d.byWS {
		if it.Kind != core.KindStory || isExternal(it) || isDone(it) {
			continue
		}
		k := it.Provider + "|" + it.NativeID
		if seen[k] {
			continue
		}
		seen[k] = true
		if d.me[it.Workspace].Attribute("shortcut", it.Owners).Who == "me" {
			// A suspended story is left out of my work, and of work in
			// progress, until its time is up.
			e := fc.epic(it.ID)
			if until, ok := suspendedUntil(susp, it.ID, d.now); ok {
				fc.suspended[it.ID] = true
				r := fc.ref(it.ID)
				f.Suspended = append(f.Suspended, suspendedEntry(it.ID, r.Ref, r.Title, until))
			} else if until, ok := suspendedUntil(susp, e, d.now); ok {
				fc.suspended[it.ID] = true
				if held[e] == nil {
					held[e] = &heldEpic{until: until}
				}
				held[e].stories++
			} else {
				fc.mine[it.ID] = true
			}
		}
		stories = append(stories, it)
	}
	myEpics := map[string]bool{}
	for _, it := range stories {
		if fc.mine[it.ID] {
			myEpics[fc.epic(it.ID)] = true
		}
		prs, _ := d.storyPRs(it.ID)
		fc.prs[it.ID] = prs
		for _, pr := range prs {
			if fc.prStory[pr.ID] == "" || fc.mine[it.ID] {
				fc.prStory[pr.ID] = it.ID
			}
		}
	}

	// Bucket each of my stories.
	actions := map[string]core.Action{} // pr id -> action
	for _, it := range stories {
		if !fc.mine[it.ID] {
			continue
		}
		me := d.me[it.Workspace]
		b := "todo"
		if it.StateType == core.StateStarted {
			b = "moving"
			f.Summary.InFlightStory++
		}
		for _, pr := range fc.openPRs(it.ID) {
			act := core.PRAction(pr, me, d.itemBasis(pr))
			actions[pr.ID] = act
			switch act.Code {
			case "fix_ci", "resolve_conflicts", "respond_changes", "ready_to_merge", "request_review":
				b = "need"
			}
		}
		if len(fc.openBlockers(it.ID)) > 0 || dataOf[core.StoryData](it).Blocked {
			b = "blocked"
		}
		fc.bucket[it.ID] = b
	}

	// Which of my blocked stories wait on each root item.
	blocks := map[string][]string{}
	for _, it := range stories {
		if fc.bucket[it.ID] == "blocked" {
			for _, r := range fc.roots(it.ID) {
				blocks[r.ID] = append(blocks[r.ID], it.ID)
			}
		}
	}

	f.Summary.InFlight, f.Summary.Stacks = fc.inFlightUnits(stories)

	var steps []FocusStep
	add := func(s FocusStep) {
		ids := []string{}
		for _, r := range s.Items {
			ids = append(ids, r.ID)
		}
		if s.Key == "" {
			s.Key = stepKey(s.Kind, s.Code, ids)
		}
		s.order = len(steps)
		if s.Items == nil {
			s.Items = []FocusRef{}
		}
		if s.Epics == nil {
			seenE := map[string]bool{}
			for _, r := range s.Items {
				if !seenE[r.Epic] {
					seenE[r.Epic] = true
					s.Epics = append(s.Epics, r.Epic)
				}
			}
		}
		if len(s.Epics) > 1 {
			kept := []string{}
			for _, e := range s.Epics {
				if e != noEpic {
					kept = append(kept, e)
				}
			}
			s.Epics = kept
		}
		if s.Epics == nil {
			s.Epics = []string{}
		}
		steps = append(steps, s)
	}

	// --- Tier 1: things already in flight that need me.
	var items []core.Item
	for _, it := range d.byWS {
		if !isExternal(it) {
			items = append(items, it)
		}
	}
	for _, at := range d.attention(items, a) {
		if at.Kind != "claude_request" && at.Kind != "claude_waiting" {
			continue
		}
		add(FocusStep{Kind: "need", Code: "answer", Title: "Answer " + at.Title, Why: at.Reason, First: "An agent is waiting on you.",
			SessionID: at.SessionID, URL: at.URL, Workspace: at.Workspace, weight: 1000})
	}

	// Open PRs that are mine: linked to my stories, or authored by me.
	type prRow struct {
		pr    core.Item
		act   core.Action
		story string
	}
	var mineCI, mineConf, mineResp, mineMerge, mineReq, reviewMe []prRow
	seenPR := map[string]bool{}
	for _, pr := range d.byWS {
		if pr.Kind != core.KindPR || isDone(pr) || seenPR[pr.ID] {
			continue
		}
		pd := dataOf[core.PRData](pr)
		if pd.Draft {
			continue
		}
		seenPR[pr.ID] = true
		me := d.me[pr.Workspace]
		story := fc.prStory[pr.ID]
		ownStory := story != "" && fc.mine[story]
		act, ok := actions[pr.ID]
		if !ok {
			act = core.PRAction(pr, me, d.itemBasis(pr))
		}
		mine := ownStory || me.Is("github", pd.Author)
		if story != "" && !fc.mine[story] && !me.Is("github", pd.Author) {
			mine = false
		}
		row := prRow{pr, act, story}
		switch {
		case act.Code == "review_requested":
			reviewMe = append(reviewMe, row)
		case !mine:
		case act.Code == "fix_ci":
			mineCI = append(mineCI, row)
		case act.Code == "resolve_conflicts":
			mineConf = append(mineConf, row)
		case act.Code == "respond_changes":
			mineResp = append(mineResp, row)
		case act.Code == "ready_to_merge":
			mineMerge = append(mineMerge, row)
		case act.Code == "request_review":
			mineReq = append(mineReq, row)
		}
	}
	refOf := func(r prRow) FocusRef {
		if r.story != "" {
			fr := fc.ref(r.story)
			fr.URL = r.pr.URL
			fr.Title = r.pr.Title
			fr.Ref = fc.d.items[r.story].Ref + " · " + r.pr.Ref
			return fr
		}
		return fc.ref(r.pr.ID)
	}
	refs := func(rs []prRow) []FocusRef {
		out := []FocusRef{}
		for _, r := range rs {
			out = append(out, refOf(r))
		}
		return out
	}
	link := func(rs []prRow) string {
		for _, r := range rs {
			if r.story != "" {
				return r.story
			}
		}
		return ""
	}
	// unblockNote says which blocked stories a set of PRs holds up.
	unblockNote := func(rs []prRow) (string, int) {
		seenS, n := map[string]bool{}, 0
		var refs []string
		for _, r := range rs {
			for _, b := range blocks[r.story] {
				if !seenS[b] {
					seenS[b] = true
					n++
					refs = append(refs, d.items[b].Ref)
				}
			}
		}
		if n == 0 {
			return "", 0
		}
		sort.Strings(refs)
		return fmt.Sprintf(" Holds up %s (%s).", plural2(n, "blocked story", "blocked stories"), strings.Join(refs, ", ")), n
	}
	storyRef := func(prID string) string {
		if st := fc.prStory[prID]; st != "" {
			return d.items[st].Ref
		}
		return fc.ref(prID).Ref
	}
	sortRows := func(rs []prRow) { sort.Slice(rs, func(i, j int) bool { return rs[i].pr.Ref < rs[j].pr.Ref }) }

	// Failing checks, grouped by the first failing check name.
	byCheck := map[string][]prRow{}
	for _, r := range mineCI {
		name := "checks"
		if f := dataOf[core.PRData](r.pr).Checks.Failing; len(f) > 0 {
			name = f[0]
		}
		byCheck[name] = append(byCheck[name], r)
	}
	var singles []prRow
	checkNames := make([]string, 0, len(byCheck))
	for n := range byCheck {
		checkNames = append(checkNames, n)
	}
	sort.Strings(checkNames)
	for _, name := range checkNames {
		rs := byCheck[name]
		sortRows(rs)
		if len(rs) < 2 {
			singles = append(singles, rs...)
			continue
		}
		add(FocusStep{Kind: "need", Code: "fix_ci", Title: "Fix the " + name + " check",
			Why:   fmt.Sprintf("%d of your PRs fail the same %s job. Likely one shared cause.", len(rs), name) + func() string { n, _ := unblockNote(rs); return n }(),
			First: fmt.Sprintf("Moves %d stories at once, and no one else is needed.", len(rs)), Items: refs(rs), URL: rs[0].act.URL,
			Link: link(rs), Prompt: fmt.Sprintf("The %q CI check fails on these PRs: %s. Find the shared cause and fix it on each branch.", name, joinRefs(rs, func(r prRow) string { return r.pr.Ref + " (" + dataOf[core.PRData](r.pr).HeadRef + ")" })),
			weight: 100 + len(rs)})
	}
	if len(singles) > 0 {
		sortRows(singles)
		pd0 := dataOf[core.PRData](singles[0].pr)
		fl := pd0.Checks.Failing
		if len(fl) > 2 {
			fl = append(fl[:2:2], "…")
		}
		title, why := "Fix checks on "+storyRef(singles[0].pr.ID), plural2(pd0.Checks.Failed, "check fails", "checks fail")+": "+strings.Replace(strings.Join(fl, ", ")+".", "….", "…", 1)
		if len(singles) > 1 {
			title, why = fmt.Sprintf("Fix %d other failing PRs", len(singles)), "Each fails a different check."
		}
		add(FocusStep{Kind: "need", Code: "fix_ci", Title: title, Why: why, First: "Already in flight; small.", Items: refs(singles), URL: singles[0].act.URL,
			Link: link(singles), Prompt: "Fix the failing CI checks on: " + joinRefs(singles, func(r prRow) string { return r.pr.Ref + " (" + dataOf[core.PRData](r.pr).HeadRef + ")" }),
			weight: 60 + len(singles)})
	}

	// Conflicts: with a stack base get their own step; the rest group by base branch.
	byBase := map[string][]prRow{}
	for _, r := range mineConf {
		base := ""
		for _, l := range d.out[r.pr.ID] {
			if l.Kind == core.LinkStackedOn {
				base = l.Dst
			}
		}
		if base != "" {
			above := fc.stackedAbove(r.pr.ID)
			why := "Conflicts with the PR it is stacked on."
			first := "Small, already in flight."
			if above > 0 {
				why = fmt.Sprintf("Conflicts with its stack base. %s stacked above it wait.", plural2(above, "PR", "PRs"))
				first = fmt.Sprintf("Unsticks a stack of %d.", above+1)
			}
			add(FocusStep{Kind: "need", Code: "rebase", Title: "Rebase " + storyRef(r.pr.ID) + " onto " + storyRef(base), Why: why, First: first,
				Items: []FocusRef{refOf(r)}, URL: r.pr.URL, Link: r.story,
				Prompt: fmt.Sprintf("Rebase %s (branch %s) onto its base %s and resolve the conflicts.", r.pr.Ref, dataOf[core.PRData](r.pr).HeadRef, dataOf[core.PRData](r.pr).BaseRef),
				weight: 80 + above})
			continue
		}
		b := dataOf[core.PRData](r.pr).BaseRef
		byBase[b] = append(byBase[b], r)
	}
	for b, rs := range byBase {
		sortRows(rs)
		title := "Rebase " + storyRef(rs[0].pr.ID) + " onto " + b
		if len(rs) > 1 {
			title = fmt.Sprintf("Rebase %d PRs onto %s", len(rs), b)
		}
		add(FocusStep{Kind: "need", Code: "rebase", Title: title, Why: "Conflicts with " + b + ".", First: "Small, already in flight.", Items: refs(rs), URL: rs[0].pr.URL,
			Link: link(rs), Prompt: "Rebase these PRs onto " + b + " and resolve the conflicts: " + joinRefs(rs, func(r prRow) string { return r.pr.Ref + " (" + dataOf[core.PRData](r.pr).HeadRef + ")" }),
			weight: 50 + len(rs)})
	}
	for _, r := range mineResp {
		add(FocusStep{Kind: "need", Code: "respond", Title: "Respond to review on " + storyRef(r.pr.ID), Why: r.act.Evidence, First: "A reviewer is waiting on you.",
			Items: []FocusRef{refOf(r)}, URL: r.pr.URL, Link: r.story, weight: 90})
	}
	if len(mineMerge) > 0 {
		sortRows(mineMerge)
		add(FocusStep{Kind: "need", Code: "merge", Title: "Merge " + plural2(len(mineMerge), "approved PR", "approved PRs"), Why: "Approved and green.",
			First: "Done except for the click.", Items: refs(mineMerge), URL: mineMerge[0].pr.URL, weight: 95})
	}
	if len(mineReq) > 0 {
		sortRows(mineReq)
		note, n := unblockNote(mineReq)
		first := "Nobody knows they are ready."
		if n > 0 {
			first = "Clears blocked work without writing code."
		}
		add(FocusStep{Kind: "need", Code: "request_review", Title: "Ask for review on " + plural2(len(mineReq), "PR", "PRs"), Why: "Checks pass, but no reviewer is requested." + note,
			First: first, Items: refs(mineReq), URL: mineReq[0].pr.URL, Unblocks: n, weight: 40 + 10*n})
	}
	if len(reviewMe) > 0 {
		sortRows(reviewMe)
		add(FocusStep{Kind: "need", Code: "review", Title: "Review " + plural2(len(reviewMe), "PR", "PRs") + " waiting on you", Why: "Teammates asked you to review.",
			First: "Others are blocked on you.", Items: refs(reviewMe), URL: reviewMe[0].pr.URL, weight: 30})
	}

	// Worktrees that finished sessions created: keep, remove or leave.
	if pend := a.PendingWorkEnvs("", false); len(pend) > 0 {
		var paths []string
		for _, w := range pend {
			paths = append(paths, w.Path)
		}
		why := "Finished sessions left " + plural2(len(pend), "worktree", "worktrees") + " behind: " + joinPaths(paths) + "."
		add(FocusStep{Kind: "need", Code: "cleanup", Key: stepKey("need", "cleanup", paths), Title: "Keep or clean up " + plural2(len(pend), "worktree", "worktrees") + " from finished sessions",
			Why: why, First: "Save it for the next task, or remove it while you still remember what it was.", Epics: []string{}, weight: 5})
	}

	// --- Tier 2: blockers, grouped by root cause.
	type rootAgg struct {
		root   core.Item
		waits  map[string]bool
		review []prRow
	}
	roots := map[string]*rootAgg{}
	reviewByEpic := map[string]*rootAgg{}
	var rootOrder, reviewOrder []string
	blockedStories := 0
	for _, it := range stories {
		if fc.bucket[it.ID] != "blocked" {
			continue
		}
		blockedStories++
		for _, r := range fc.roots(it.ID) {
			// A root with an open PR waiting on reviewers: group those per epic.
			var waiting []prRow
			for _, pr := range fc.openPRs(r.ID) {
				act := core.PRAction(pr, d.me[pr.Workspace], d.itemBasis(pr))
				if act.Code == "await_review" || act.Code == "wait_ci" || act.Code == "merge_blocked" {
					waiting = append(waiting, prRow{pr, act, r.ID})
				}
			}
			if len(waiting) > 0 {
				e := fc.epic(r.ID)
				g := reviewByEpic[e]
				if g == nil {
					g = &rootAgg{waits: map[string]bool{}}
					reviewByEpic[e] = g
					reviewOrder = append(reviewOrder, e)
				}
				g.waits[it.ID] = true
				for _, w := range waiting {
					dup := false
					for _, x := range g.review {
						dup = dup || x.pr.ID == w.pr.ID
					}
					if !dup {
						g.review = append(g.review, w)
					}
				}
				continue
			}
			if fc.bucket[r.ID] == "need" {
				continue // already a tier 1 step
			}
			g := roots[r.ID]
			if g == nil {
				g = &rootAgg{root: r, waits: map[string]bool{}}
				roots[r.ID] = g
				rootOrder = append(rootOrder, r.ID)
			}
			g.waits[it.ID] = true
		}
	}
	f.Summary.Blocked = blockedStories
	f.Summary.BlockedRoots = len(roots) + len(reviewByEpic)
	waitEpics := func(g *rootAgg, own []string) []string {
		out, seenE := []string{}, map[string]bool{}
		for _, e := range own {
			if !seenE[e] {
				seenE[e] = true
				out = append(out, e)
			}
		}
		ids := make([]string, 0, len(g.waits))
		for id := range g.waits {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			if e := fc.epic(id); !seenE[e] {
				seenE[e] = true
				out = append(out, e)
			}
		}
		return out
	}
	waitRefs := func(g *rootAgg) string {
		ids := make([]string, 0, len(g.waits))
		for id := range g.waits {
			ids = append(ids, fc.d.items[id].Ref)
		}
		sort.Strings(ids)
		if len(ids) > 4 {
			ids = append(ids[:4], "…")
		}
		return strings.Join(ids, ", ")
	}
	for _, e := range reviewOrder {
		g := reviewByEpic[e]
		sortRows(g.review)
		n := len(g.waits)
		add(FocusStep{Kind: "blocked", Code: "get_reviews", Title: "Get " + plural2(len(g.review), "green PR", "green PRs") + " reviewed",
			Why:   fmt.Sprintf("Checks pass, no approvals yet. %s wait on them (%s).", plural2(n, "blocked story", "blocked stories"), waitRefs(g)),
			First: "Clears blocked work without writing code.", Items: refs(g.review), URL: g.review[0].pr.URL, Unblocks: n,
			Epics: waitEpics(g, []string{e}), weight: n})
	}
	// Unsynced roots that hold up the same stories become one step.
	unsynced := map[string][]core.Item{}
	var unsyncedOrder []string
	for _, id := range rootOrder {
		r := roots[id].root
		if r.StateType != core.StateUnknown && r.Title != "not synced" {
			continue
		}
		k := waitRefs(roots[id])
		if unsynced[k] == nil {
			unsyncedOrder = append(unsyncedOrder, k)
		}
		unsynced[k] = append(unsynced[k], r)
	}
	for _, k := range unsyncedOrder {
		rs := unsynced[k]
		g := roots[rs[0].ID]
		var its []FocusRef
		for _, r := range rs {
			fr := fc.ref(r.ID)
			if !strings.Contains(fr.Ref, "-") {
				fr.Ref = "sc-" + fr.Ref
			}
			fr.URL = ""
			its = append(its, fr)
		}
		n := len(g.waits)
		title := "Check " + its[0].Ref
		if len(its) > 1 {
			title = fmt.Sprintf("Check %d blockers outside your view", len(its))
		}
		add(FocusStep{Kind: "blocked", Code: "check", Title: title, Why: "Not synced here, so their state is unknown. " + plural2(n, "story waits", "stories wait") + " on them (" + k + ").",
			First: "They may already be done.", Items: its, Unblocks: n, Epics: waitEpics(g, nil), weight: n})
	}
	for _, id := range rootOrder {
		g := roots[id]
		if g.root.StateType == core.StateUnknown || g.root.Title == "not synced" {
			continue
		}
		r := g.root
		n := len(g.waits)
		ref := fc.ref(r.ID)
		owner := d.me[r.Workspace].Attribute("shortcut", r.Owners)
		s := FocusStep{Kind: "blocked", Items: []FocusRef{ref}, URL: r.URL, Unblocks: n, Epics: waitEpics(g, []string{ref.Epic}), weight: n,
			First: "Unblocks " + plural2(n, "story", "stories") + ".", Link: r.ID, Workspace: r.Workspace}
		waits := plural2(n, "story waits", "stories wait") + " on it (" + waitRefs(g) + ")."
		switch {
		case r.StateType == core.StateUnknown || r.Title == "not synced":
			s.Code, s.Title, s.Why = "check", "Check "+ref.Ref, "Not synced, so its state is unknown. "+waits
		case owner.Who == "other":
			s.Code, s.Title, s.Why = "ask", "Ask "+strings.Join(owner.Names, ", ")+" about "+ref.Ref, ref.Title+" is "+r.State+". "+waits
		case r.StateType == core.StateStarted:
			s.Code, s.Title, s.Why = "finish", "Finish "+ref.Ref, ref.Title+" is "+r.State+" with no PR yet. "+waits
			s.Prompt = fmt.Sprintf("Continue %s: %s.", ref.Ref, ref.Title)
		default:
			s.Code, s.Title, s.Starts = "start", "Start "+ref.Ref, true
			s.Why = ref.Title + " is " + r.State + ". " + waits
			s.Prompt = fmt.Sprintf("Work on %s: %s.", ref.Ref, ref.Title)
		}
		fc.used[r.ID] = true
		add(s)
	}

	// --- In progress: my started stories that no other step covers. Nothing
	// is needed from anyone else, so they most likely wait on me to work on
	// them. "Skip for now" puts one on hold, out of work in progress.
	for _, it := range stories {
		if !fc.mine[it.ID] || fc.used[it.ID] || fc.bucket[it.ID] != "moving" {
			continue
		}
		ref := fc.ref(it.ID)
		why := fc.movingWhy(it.ID, actions)
		s := FocusStep{Kind: "progress", Code: "continue", Title: "Continue " + ref.Ref, Items: []FocusRef{ref}, URL: it.URL, Link: it.ID, Workspace: it.Workspace,
			Why: ref.Title + " is " + firstNonEmpty(it.State, "started") + ". " + why + ".", First: "Already started; finishing it frees room for new work."}
		s.Prompt = fmt.Sprintf("Continue %s: %s.", ref.Ref, ref.Title)
		if prs := fc.openPRs(it.ID); len(prs) > 0 {
			s.URL = prs[0].URL
			s.Prompt += " Pull request: " + prs[0].Ref + "."
		}
		fc.used[it.ID] = true
		add(s)
	}

	// --- Tier 3: new work. My unstarted, unblocked stories in queue order;
	// optionally unassigned ones in my epics.
	var ready []core.Item
	for _, it := range stories {
		if fc.used[it.ID] || it.StateType == core.StateStarted || len(fc.openBlockers(it.ID)) > 0 {
			continue
		}
		if fc.mine[it.ID] || (unassigned && len(it.Owners) == 0 && myEpics[fc.epic(it.ID)] && fc.epic(it.ID) != noEpic) {
			ready = append(ready, it)
		}
	}
	qt, _ := a.Store.Queue("tickets")
	cp := map[string]core.QueuePref{}
	for id, e := range qt {
		cp[id] = core.QueuePref{Rank: e.Rank, Pinned: e.Pinned, DeferredUntil: e.DeferredUntil}
	}
	meAny := core.Me{Shortcut: map[string]bool{}, GitHub: map[string]bool{}, Notion: map[string]bool{}}
	for _, m := range d.me {
		for k := range m.Shortcut {
			meAny.Shortcut[k] = true
		}
	}
	ordered, _ := core.OrderQueue(ready, cp, meAny, d.now)
	for i, it := range ordered {
		if i >= 60 {
			break
		}
		ref := fc.ref(it.ID)
		why, first := it.State+".", "Next in your queue."
		if it.StateType == core.StateUnstarted && strings.Contains(strings.ToLower(it.State), "ready") {
			first = "Ready to start."
		}
		code := "start"
		if !fc.mine[it.ID] {
			code, why = "assign", "Unassigned · "+it.State+"."
		}
		add(FocusStep{Kind: "next", Code: code, Title: "Start " + ref.Ref, Why: ref.Title + " · " + why, First: first, Starts: true, Items: []FocusRef{ref},
			URL: it.URL, Link: it.ID, Workspace: it.Workspace, Prompt: fmt.Sprintf("Work on %s: %s.", ref.Ref, ref.Title), weight: -i})
		if fc.mine[it.ID] {
			f.Summary.Ready++
		}
	}

	// --- Epics I am in, with my priority.
	prefs, _ := a.Store.Queue(focusEpicQueue)
	counts := map[string]*FocusCounts{}
	open := map[string]int{}
	for _, it := range stories {
		if !fc.mine[it.ID] {
			continue
		}
		e := fc.epic(it.ID)
		c := counts[e]
		if c == nil {
			c = &FocusCounts{}
			counts[e] = c
		}
		open[e]++
		switch fc.bucket[it.ID] {
		case "need":
			c.Need++
			f.Summary.Need++
		case "blocked":
			c.Blocked++
		case "moving":
			c.Moving++
			f.Moving = append(f.Moving, FocusMoving{FocusRef: fc.ref(it.ID), State: it.State, Why: fc.movingWhy(it.ID, actions)})
		default:
			c.Todo++
		}
	}
	for _, s := range steps {
		if s.Code == "answer" {
			f.Summary.Need++
		}
	}
	for e := range myEpics {
		fe := FocusEpic{ID: e, Ref: "", Title: "No epic", Rank: 1 << 30}
		if it, ok := d.items[e]; ok {
			fe.Ref, fe.Title, fe.URL, fe.Workspace = it.Ref, it.Title, it.URL, it.Workspace
			fe.Counts.Done = dataOf[core.ProjectData](it).DoneCount
		}
		if c := counts[e]; c != nil {
			done := fe.Counts.Done
			fe.Counts = *c
			fe.Counts.Done = done
		}
		fe.Open = open[e]
		if e == noEpic {
			fe.Short = "—"
		} else {
			fe.Short = epicShort(fe.Title, d.epicStoryTitles(e))
		}
		if p, ok := prefs[e]; ok && p.Rank != nil {
			fe.Rank, fe.Ranked = int(*p.Rank), true
		}
		f.Epics = append(f.Epics, fe)
	}
	sort.SliceStable(f.Epics, func(i, j int) bool {
		x, y := f.Epics[i], f.Epics[j]
		if x.Ranked != y.Ranked {
			return x.Ranked
		}
		if x.Ranked && x.Rank != y.Rank {
			return x.Rank < y.Rank
		}
		if (x.ID == noEpic) != (y.ID == noEpic) {
			return y.ID == noEpic
		}
		ux, uy := x.Counts.Need+x.Counts.Blocked, y.Counts.Need+y.Counts.Blocked
		if ux != uy {
			return ux > uy
		}
		if x.Open != y.Open {
			return x.Open > y.Open
		}
		return x.Title < y.Title
	})
	pos := map[string]int{}
	for i := range f.Epics {
		f.Epics[i].Rank = i + 1
		pos[f.Epics[i].ID] = i
	}

	// --- Order: tier, then (for blockers and new work) epic priority.
	for i := range steps {
		best := len(f.Epics) + 1
		for _, e := range steps[i].Epics {
			if p, ok := pos[e]; ok && p < best {
				best = p
			}
		}
		steps[i].rank = best
	}
	// Fixes to work in flight, then the rest of that work, then blockers,
	// then new work.
	tier := func(s FocusStep) int {
		switch {
		case s.Starts:
			return 3
		case s.Kind == "need":
			return 0
		case s.Kind == "progress":
			return 1
		default:
			return 2
		}
	}
	kindOrder := map[string]int{"blocked": 0, "next": 1, "need": 0}
	sort.SliceStable(steps, func(i, j int) bool {
		x, y := steps[i], steps[j]
		tx, ty := tier(x), tier(y)
		if tx != ty {
			return tx < ty
		}
		if tx > 0 {
			if x.rank != y.rank {
				return x.rank < y.rank
			}
			if kindOrder[x.Kind] != kindOrder[y.Kind] {
				return kindOrder[x.Kind] < kindOrder[y.Kind]
			}
		}
		if x.weight != y.weight {
			return x.weight > y.weight
		}
		return x.order < y.order
	})
	for i := range f.Epics {
		for _, s := range steps {
			for _, e := range s.Epics {
				if e == f.Epics[i].ID {
					f.Epics[i].Steps++
					break
				}
			}
		}
	}
	markActive(d, steps, f.Epics, f.Moving)
	if f.Moving == nil {
		f.Moving = []FocusMoving{}
	}
	f.Sessions = focusSessions(d)
	if stkInstalled() {
		for i := range steps {
			if h := stkHint(steps[i].Code); h != "" && steps[i].Prompt != "" {
				steps[i].Prompt += "\n\n" + h
			}
		}
	}
	for e, h := range held {
		x := suspendedEntry(e, "", "No epic", h.until)
		if it, ok := d.items[e]; ok {
			x.Ref, x.Title = it.Ref, it.Title
		}
		x.Epic, x.Stories = true, h.stories
		f.Suspended = append(f.Suspended, x)
	}
	f.Steps = []FocusStep{}
	for _, st := range steps {
		// A step only about epics put aside goes with them; one that also
		// touches other epics stays, without the hidden ones.
		if len(held) > 0 && len(st.Epics) > 0 {
			kept := []string{}
			for _, e := range st.Epics {
				if held[e] == nil {
					kept = append(kept, e)
				}
			}
			if len(kept) == 0 {
				continue
			}
			st.Epics = kept
		}
		// A step is suspended by its key, or when all its items are.
		until, ok := suspendedUntil(susp, st.Key, d.now)
		all := len(st.Items) > 0
		for _, r := range st.Items {
			if _, s := suspendedUntil(susp, r.ID, d.now); !s {
				all = false
			}
		}
		switch {
		case ok:
			f.Suspended = append(f.Suspended, suspendedEntry(st.Key, "", st.Title, until))
		case all:
		default:
			f.Steps = append(f.Steps, st)
		}
	}
	if f.Suspended == nil {
		f.Suspended = []FocusSuspended{}
	}
	sort.SliceStable(f.Suspended, func(i, j int) bool {
		x, y := f.Suspended[i], f.Suspended[j]
		if !x.Until.Equal(y.Until) {
			return x.Until.Before(y.Until)
		}
		return x.Title < y.Title
	})
	if f.Epics == nil {
		f.Epics = []FocusEpic{}
	}
	f.Summary.Limit, f.Summary.AgentSlots = a.FocusLimits()
	for _, s := range d.sessions {
		if s.Live && (s.Status == core.SRunning || s.Status == core.SWaitingInput || s.Status == core.SWaitingApproval) {
			f.Summary.AgentsRunning++
		}
	}
	return f, nil
}

func joinRefs[T any](rs []T, f func(T) string) string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, f(r))
	}
	return strings.Join(out, ", ")
}

// SetEpicPriority stores the user's epic order (first = primary focus).
func (a *App) SetEpicPriority(ids []string) error {
	if err := a.Store.ClearQueue(focusEpicQueue); err != nil {
		return err
	}
	if err := a.Store.SetQueueOrder(focusEpicQueue, "", ids); err != nil {
		return err
	}
	a.Changed()
	return nil
}

func joinPaths(ps []string) string {
	names := make([]string, 0, 3)
	for i, p := range ps {
		if i == 3 {
			names = append(names, fmt.Sprintf("and %d more", len(ps)-3))
			break
		}
		names = append(names, filepath.Base(p))
	}
	return strings.Join(names, ", ")
}

// markActive flags steps, items and epics that a live agent is working on.
// A session counts for the items it is linked to (or whose PR branch it is
// on), and a story and its PRs share their agents.
func markActive(d *dataset, steps []FocusStep, epics []FocusEpic, moving []FocusMoving) {
	active := map[string][]FocusAgent{}
	for _, s := range d.sessions {
		if !s.Live || (s.Status != core.SRunning && s.Status != core.SWaitingInput && s.Status != core.SWaitingApproval) {
			continue
		}
		ag := FocusAgent{SessionID: s.ID, Name: s.Name, Status: s.Status}
		linked, _ := d.sessionLinks(s)
		seen := map[string]bool{}
		mark := func(id string) {
			if !seen[id] {
				seen[id] = true
				active[id] = append(active[id], ag)
			}
		}
		for _, r := range linked {
			mark(r.ID)
			for _, l := range d.out[r.ID] {
				if l.Kind == core.LinkPR {
					mark(l.Dst)
				}
			}
			for _, l := range d.in[r.ID] {
				if l.Kind == core.LinkPR {
					mark(l.Src)
				}
			}
		}
	}
	if len(active) == 0 {
		return
	}
	for i := range moving {
		for _, ag := range active[moving[i].ID] {
			moving[i].Agent = "working"
			if ag.Status != core.SRunning {
				moving[i].Agent = "waiting"
			}
		}
	}
	epicAgents := map[string]map[string]bool{}
	for i := range steps {
		st := &steps[i]
		seen := map[string]bool{}
		for j := range st.Items {
			ags := active[st.Items[j].ID]
			if len(ags) == 0 {
				continue
			}
			st.Items[j].Agent = "working"
			for _, ag := range ags {
				if ag.Status != core.SRunning {
					st.Items[j].Agent = "waiting"
				}
				if ag.SessionID != st.SessionID && !seen[ag.SessionID] {
					seen[ag.SessionID] = true
					st.Agents = append(st.Agents, ag)
				}
				if epicAgents[st.Items[j].Epic] == nil {
					epicAgents[st.Items[j].Epic] = map[string]bool{}
				}
				epicAgents[st.Items[j].Epic][ag.SessionID] = true
			}
		}
	}
	for i := range epics {
		epics[i].Agents = len(epicAgents[epics[i].ID])
	}
}

// focusSessions lists sessions worth jumping back into: every live one,
// then up to 4 that ended in the last day. Subagents are left out.
func focusSessions(d *dataset) []FocusAgent {
	var live, recent []FocusAgent
	for _, s := range d.sessions {
		if s.ParentID != "" || s.Kind == "history" || s.Kind == "subagent" {
			continue
		}
		at := s.LastActivity
		if at.IsZero() {
			at = s.ObservedAt
		}
		ag := FocusAgent{SessionID: s.ID, Name: s.Name, Status: s.Status, Live: s.Live, At: at}
		if linked, _ := d.sessionLinks(s); len(linked) > 0 {
			ag.Ref, ag.ItemTitle = linked[0].Ref, linked[0].Title
		}
		switch {
		case s.Live:
			live = append(live, ag)
		case d.now.Sub(at) < 24*time.Hour:
			recent = append(recent, ag)
		}
	}
	rank := map[string]int{core.SWaitingApproval: 0, core.SWaitingInput: 0, core.SRunning: 1}
	sort.SliceStable(live, func(i, j int) bool {
		ri, ok := rank[live[i].Status]
		if !ok {
			ri = 2
		}
		rj, ok := rank[live[j].Status]
		if !ok {
			rj = 2
		}
		if ri != rj {
			return ri < rj
		}
		return live[i].At.After(live[j].At)
	})
	sort.SliceStable(recent, func(i, j int) bool { return recent[i].At.After(recent[j].At) })
	if len(recent) > 4 {
		recent = recent[:4]
	}
	out := append(live, recent...)
	if out == nil {
		out = []FocusAgent{}
	}
	return out
}

// movingWhy says what a started story's pull requests wait on, or that it
// has none yet.
func (fc *focusCtx) movingWhy(storyID string, actions map[string]core.Action) string {
	var whys []string
	for _, pr := range fc.openPRs(storyID) {
		if a, ok := actions[pr.ID]; ok && a.Label != "" {
			whys = append(whys, pr.Ref+": "+a.Label)
		}
	}
	if len(whys) == 0 {
		return "No pull request yet"
	}
	return strings.Join(whys, " · ")
}

// FocusSuspendQueue holds suspended stories and steps; an entry's
// deferred_until is when it comes back.
const FocusSuspendQueue = "focus.suspend"

func suspendedUntil(q map[string]store.QueueEntry, id string, now time.Time) (time.Time, bool) {
	e, ok := q[id]
	return e.DeferredUntil, ok && e.DeferredUntil.After(now)
}

// SuspendFocus puts stories or steps aside until a time; a zero time
// brings them back now.
func (a *App) SuspendFocus(ids []string, until time.Time) error {
	for _, id := range ids {
		if err := a.Store.SetQueueFlags(FocusSuspendQueue, id, nil, &until, false); err != nil {
			return err
		}
	}
	a.Changed()
	return nil
}
