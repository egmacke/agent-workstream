package app

import (
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

// The constellation is one epic's tree: stories around the epic, their
// agents and pull requests around them, and blocked stories hanging off
// whatever blocks them.

// Item status in the constellation: run (moving), wait (needs you), blocked, idle
// (not started or draft), done.
const (
	FRun     = "run"
	FWait    = "wait"
	FBlocked = "blocked"
	FIdle    = "idle"
	FDone    = "done"
)

// shipWindow is how long finished work stays in the constellation.
const shipWindow = 7 * 24 * time.Hour

// flowCtx holds what the constellation derives from a dataset.
type flowCtx struct {
	d       *dataset
	waitIt  map[string]string // item id -> reason it needs the user
	waitSes map[string]string // session id -> reason
}

func (a *App) flowContext(wsID string) (*flowCtx, error) {
	d, err := a.load(wsID, "")
	if err != nil {
		return nil, err
	}
	var items []core.Item
	for _, it := range d.byWS {
		if !isExternal(it) {
			items = append(items, it)
		}
	}
	fc := &flowCtx{d: d, waitIt: map[string]string{}, waitSes: map[string]string{}}
	for _, at := range d.attention(items, a) {
		switch at.Kind {
		case "blocked", "sync":
			continue
		}
		if at.SessionID != "" {
			fc.waitSes[at.SessionID] = at.Reason
		} else if at.ItemID != "" {
			fc.waitIt[at.ItemID] = at.Reason
			// PR attention is filed under its story; mark the PR too.
			if strings.Contains(at.Key, ":") {
				if id := at.Key[strings.Index(at.Key, ":")+1:]; id != at.ItemID {
					fc.waitIt[id] = at.Reason
				}
			}
		}
	}
	return fc, nil
}

// openBlockers are the unfinished stories blocking id (unsynced ones count:
// nothing says they are done).
func (fc *flowCtx) openBlockers(id string) []core.Item {
	var out []core.Item
	for _, b := range fc.d.blockers(id) {
		if b.StateType != core.StateDone && b.StateType != core.StateCancelled {
			out = append(out, b)
		}
	}
	return out
}

func isDone(it core.Item) bool {
	if it.StateType == core.StateDone || it.StateType == core.StateCancelled {
		return true
	}
	return it.Kind == core.KindPR && dataOf[core.PRData](it).Merged
}

func (fc *flowCtx) itemStatus(it core.Item) (string, string) {
	if isDone(it) {
		return FDone, ""
	}
	if it.Kind == core.KindStory {
		if bl := fc.openBlockers(it.ID); len(bl) > 0 {
			return FBlocked, "blocked by " + bl[0].Ref + " " + bl[0].Title
		}
		if dataOf[core.StoryData](it).Blocked {
			return FBlocked, "flagged blocked in Shortcut"
		}
	}
	if why, ok := fc.waitIt[it.ID]; ok {
		return FWait, why
	}
	if it.Kind == core.KindPR && dataOf[core.PRData](it).Draft {
		return FIdle, "draft"
	}
	if it.StateType == core.StateStarted {
		return FRun, ""
	}
	return FIdle, ""
}

func sessionActive(s core.Session) bool {
	switch s.Status {
	case core.SRunning, core.SWaitingApproval, core.SWaitingInput:
		return true
	case core.SIdle:
		return s.Kind != "history"
	}
	return false
}

func (fc *flowCtx) sessionStatus(s core.Session) (string, string) {
	if why, ok := fc.waitSes[s.ID]; ok {
		return FWait, why
	}
	switch s.Status {
	case core.SWaitingApproval, core.SWaitingInput:
		return FWait, s.WaitingFor
	case core.SRunning:
		return FRun, ""
	}
	return FIdle, ""
}

func sessionTitle(s core.Session) string {
	return firstNonEmpty(s.Name, s.Branch, shortCwd(s.Cwd), s.SessionID, s.ID)
}

func shortCwd(p string) string {
	if i := strings.LastIndex(strings.TrimRight(p, "/"), "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// epicOf returns the epic a story belongs to, if synced.
func (d *dataset) epicOf(id string) string {
	for _, l := range d.out[id] {
		if l.Kind == core.LinkEpic {
			if _, ok := d.items[l.Dst]; ok {
				return l.Dst
			}
		}
	}
	return ""
}

// ---- constellation ----

// ConstNode is one body in an epic's constellation.
type ConstNode struct {
	ID       string    `json:"id"`
	Kind     string    `json:"kind"` // epic | project | story | pr | session
	Ref      string    `json:"ref"`
	Title    string    `json:"title"`
	Status   string    `json:"status"`
	Note     string    `json:"note,omitempty"`
	URL      string    `json:"url,omitempty"`
	Parent   string    `json:"parent,omitempty"`
	Via      string    `json:"via,omitempty"` // epic | blocks | outside | link
	Depth    int       `json:"depth"`         // blocking steps from the epic
	Ring     string    `json:"ring"`          // root | story | satellite | shipped
	External bool      `json:"external,omitempty"`
	Owners   []string  `json:"owners,omitempty"`
	State    string    `json:"state,omitempty"`
	Epic     string    `json:"epic,omitempty"` // for an outside blocker: its own epic
	Latest   string    `json:"latest,omitempty"`
	LatestBy string    `json:"latest_by,omitempty"`
	LatestAt time.Time `json:"latest_at,omitzero"`
}

// ConstBlock is a "blocks" relation between two nodes.
type ConstBlock struct {
	Src   string    `json:"src"`
	Dst   string    `json:"dst"`
	Since time.Time `json:"since,omitzero"`
	Open  bool      `json:"open"`
}

type Constellation struct {
	Root      ConstNode    `json:"root"`
	Workspace string       `json:"workspace"`
	Nodes     []ConstNode  `json:"nodes"`
	Blocks    []ConstBlock `json:"blocks"`
	Hidden    int          `json:"hidden,omitempty"` // nodes left out to stay readable
}

const constMaxNodes = 90

// BuildConstellation draws one epic (or a Notion project, through its
// epics). Every story traces back to the epic: directly, or through the
// open blocker that holds it up. A blocker from outside the epic joins
// the epic itself ("outside"), so the chain stays unbroken. Done stories
// from the last two weeks sit on the shipped ring.
func (a *App) BuildConstellation(id string) (*Constellation, error) {
	fc, err := a.flowContext(AllWorkspaces)
	if err != nil {
		return nil, err
	}
	d := fc.d
	root, ok := d.items[id]
	if !ok || (root.Kind != core.KindEpic && root.Kind != core.KindProject) {
		return nil, errors.New("not an epic or project")
	}
	epics := map[string]bool{}
	if root.Kind == core.KindEpic {
		epics[root.ID] = true
	}
	for _, l := range append(append([]core.Link{}, d.out[root.ID]...), d.in[root.ID]...) {
		if l.Kind != core.LinkProject {
			continue
		}
		for _, x := range []string{l.Src, l.Dst} {
			if it, ok := d.items[x]; ok && it.Kind == core.KindEpic {
				epics[x] = true
			}
		}
	}
	c := &Constellation{Workspace: root.Workspace}
	st, note := fc.itemStatus(root)
	c.Root = ConstNode{ID: root.ID, Kind: root.Kind, Ref: root.Ref, Title: root.Title, Status: st, Note: note, URL: root.URL, Ring: "root", State: root.State}

	member := map[string]bool{}
	var stories []core.Item
	for ep := range epics {
		for _, l := range d.in[ep] {
			if l.Kind != core.LinkEpic || member[l.Src] {
				continue
			}
			it, ok := d.items[l.Src]
			if !ok || isExternal(it) {
				continue
			}
			if isDone(it) && d.now.Sub(it.UpdatedAt) > 2*shipWindow {
				continue
			}
			member[it.ID] = true
			stories = append(stories, it)
		}
	}
	sort.Slice(stories, func(i, j int) bool { return stories[i].Ref < stories[j].Ref })

	nodes := map[string]*ConstNode{}
	var order []string
	addNode := func(n ConstNode) *ConstNode {
		if x := nodes[n.ID]; x != nil {
			return x
		}
		nodes[n.ID] = &n
		order = append(order, n.ID)
		return &n
	}
	storyNode := func(it core.Item) ConstNode {
		st, note := fc.itemStatus(it)
		sd := dataOf[core.StoryData](it)
		return ConstNode{ID: it.ID, Kind: it.Kind, Ref: it.Ref, Title: it.Title, Status: st, Note: note, URL: it.URL, Owners: it.Owners, State: it.State,
			Latest: sd.LatestComment, LatestBy: sd.LatestCommentBy, LatestAt: sd.LatestCommentAt}
	}
	for _, it := range stories {
		n := addNode(storyNode(it))
		if isDone(it) {
			n.Ring = "shipped"
		} else {
			n.Ring = "story"
		}
	}
	// Blocks relations touching a member; outside blockers become nodes.
	for _, it := range stories {
		for _, l := range d.in[it.ID] {
			if l.Kind != core.LinkBlocks {
				continue
			}
			b, ok := d.items[l.Src]
			if !ok {
				b = core.Item{ID: l.Src, Kind: core.KindStory, Ref: "sc-" + d.ref(l.Src).Ref, Title: "not synced", StateType: core.StateUnknown}
			}
			open := !isDone(b)
			c.Blocks = append(c.Blocks, ConstBlock{Src: b.ID, Dst: it.ID, Since: l.CreatedAt, Open: open})
			if !open || member[b.ID] {
				continue
			}
			n := addNode(storyNode(b))
			n.Ring, n.External = "story", true
			if ep := d.epicOf(b.ID); ep != "" {
				n.Epic = d.items[ep].Title
			}
			if !ok {
				n.Status, n.Note = FIdle, "not visible to this dashboard"
			}
		}
	}
	// Parents: a blocked story hangs off its first open blocker (one in the
	// epic preferred); everything else off the epic. Cycles fall back.
	parentOf := map[string]string{}
	for _, idx := range order {
		n := nodes[idx]
		if n.External {
			parentOf[n.ID], n.Via = root.ID, "outside"
			continue
		}
		parentOf[n.ID], n.Via = root.ID, "epic"
		if n.Ring != "story" {
			continue
		}
		best := ""
		for _, b := range c.Blocks {
			if b.Dst != n.ID || !b.Open || nodes[b.Src] == nil {
				continue
			}
			if best == "" || (!nodes[b.Src].External && nodes[best].External) {
				best = b.Src
			}
		}
		if best != "" {
			parentOf[n.ID], n.Via = best, "blocks"
		}
	}
	for _, idx := range order {
		n := nodes[idx]
		depth, seen := 0, map[string]bool{n.ID: true}
		for p := parentOf[n.ID]; p != root.ID; p = parentOf[p] {
			if seen[p] || p == "" {
				// A blocking cycle: hang it off the epic instead.
				parentOf[n.ID], n.Via, depth = root.ID, "epic", 0
				break
			}
			seen[p] = true
			depth++
		}
		n.Parent, n.Depth = parentOf[n.ID], depth
	}
	// Satellites: pull requests and agent sessions of active stories.
	for _, it := range stories {
		if isDone(it) {
			continue
		}
		prs, _ := d.storyPRs(it.ID)
		for _, pr := range prs {
			if isDone(pr) && d.now.Sub(pr.UpdatedAt) > shipWindow {
				continue
			}
			st, note := fc.itemStatus(pr)
			addNode(ConstNode{ID: pr.ID, Kind: pr.Kind, Ref: pr.Ref, Title: pr.Title, Status: st, Note: note, URL: pr.URL, Parent: it.ID, Via: "link", Ring: "satellite", State: pr.State})
		}
	}
	for _, s := range d.sessions {
		if !sessionActive(s) {
			continue
		}
		linked, _ := d.sessionLinks(s)
		for _, r := range linked {
			n := nodes[r.ID]
			if n == nil || n.Ring != "story" || n.External {
				continue
			}
			st, note := fc.sessionStatus(s)
			addNode(ConstNode{ID: s.ID, Kind: "session", Ref: firstNonEmpty(s.Host, "session"), Title: sessionTitle(s), Status: st, Note: note, Parent: r.ID, Via: "link", Ring: "satellite"})
			break
		}
	}
	for _, idx := range order {
		c.Nodes = append(c.Nodes, *nodes[idx])
	}
	if len(c.Nodes) > constMaxNodes {
		c.Hidden = len(c.Nodes) - constMaxNodes
		c.Nodes = c.Nodes[:constMaxNodes]
	}
	if c.Nodes == nil {
		c.Nodes = []ConstNode{}
	}
	if c.Blocks == nil {
		c.Blocks = []ConstBlock{}
	}
	return c, nil
}
