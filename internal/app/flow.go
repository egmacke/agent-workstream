package app

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

// The flow view: work grouped by workstream (or epic) across five stages,
// plan → track → build → review → ship, so the dashboard can draw how much
// sits where and what is stuck. The constellation is one epic's tree:
// stories around the epic, their agents and pull requests around them, and
// blocked stories hanging off whatever blocks them.

// FlowStages are the stage keys, in order.
var FlowStages = []string{"plan", "track", "build", "review", "ship"}

const (
	stPlan = iota
	stTrack
	stBuild
	stReview
	stShip
)

// Item status in the flow: run (moving), wait (needs you), blocked, idle
// (not started or draft), done.
const (
	FRun     = "run"
	FWait    = "wait"
	FBlocked = "blocked"
	FIdle    = "idle"
	FDone    = "done"
)

// shipWindow is how long finished work stays in the ship stage.
const shipWindow = 7 * 24 * time.Hour

type FlowItem struct {
	ID        string `json:"id"`
	Ref       string `json:"ref"`
	Title     string `json:"title"`
	Kind      string `json:"kind"` // story | epic | project | pr | session
	Status    string `json:"status"`
	URL       string `json:"url,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Note      string `json:"note,omitempty"` // why it waits or is blocked
}

type FlowGroup struct {
	Key       string       `json:"key"` // stream:<id> | epic:<item id> | other:<workspace>
	Name      string       `json:"name"`
	Kind      string       `json:"kind"` // workstream | epic | other
	Workspace string       `json:"workspace"`
	Epics     []Ref        `json:"epics"` // constellation roots
	Stages    [][]FlowItem `json:"stages"`
	Total     int          `json:"total"`
	Waiting   int          `json:"waiting"`
	Blocked   int          `json:"blocked"`
	Agents    int          `json:"agents"`
	Pile      *FlowPile    `json:"pile,omitempty"`
}

// FlowPile names where a group's work is stuck.
type FlowPile struct {
	Stage int    `json:"stage"`
	Text  string `json:"text"`
}

type Flow struct {
	Version     int64       `json:"version"`
	GeneratedAt time.Time   `json:"generated_at"`
	Workspace   string      `json:"workspace"`
	Stages      []string    `json:"stages"`
	Groups      []FlowGroup `json:"groups"`
	Merged      int         `json:"merged,omitempty"` // groups folded into "Other" to stay readable
}

const flowMaxGroups = 12

// flowCtx holds what both views derive from a dataset.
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

func (fc *flowCtx) flowItem(it core.Item) FlowItem {
	st, note := fc.itemStatus(it)
	return FlowItem{ID: it.ID, Ref: it.Ref, Title: it.Title, Kind: it.Kind, Status: st, URL: it.URL, Workspace: it.Workspace, Note: note}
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

// BuildFlow groups the workspace's active work by workstream, then by
// epic for what no workstream claims.
func (a *App) BuildFlow(wsID string) (*Flow, error) {
	fc, err := a.flowContext(wsID)
	if err != nil {
		return nil, err
	}
	d := fc.d
	scope := wsID
	if wsID == AllWorkspaces {
		scope = ""
	}
	type group struct {
		FlowGroup
		set    map[string]bool
		stream *core.Workstream
	}
	var groups []*group
	owner := map[string]*group{}
	byKey := map[string]*group{}
	newGroup := func(key, name, kind, ws string) *group {
		if g := byKey[key]; g != nil {
			return g
		}
		g := &group{FlowGroup: FlowGroup{Key: key, Name: name, Kind: kind, Workspace: ws, Stages: make([][]FlowItem, len(FlowStages))}, set: map[string]bool{}}
		groups = append(groups, g)
		byKey[key] = g
		return g
	}
	claim := func(g *group, id string) {
		if owner[id] == nil {
			owner[id] = g
			g.set[id] = true
		}
	}
	// Workstreams claim first, in their configured order.
	streams, _ := a.Store.Workstreams(scope)
	for i := range streams {
		s := streams[i]
		if _, ok := d.wss[s.Workspace]; !ok {
			continue
		}
		d.stream = &s
		set := d.computeStream()
		d.stream = nil
		g := newGroup("stream:"+s.ID, s.Name, "workstream", s.Workspace)
		g.stream = &s
		for id := range set {
			claim(g, id)
		}
	}
	// Then epics, for their stories; PRs follow their story.
	for _, it := range d.byWS {
		if it.Kind != core.KindStory || isExternal(it) || owner[it.ID] != nil {
			continue
		}
		if ep := d.epicOf(it.ID); ep != "" {
			if g := owner[ep]; g != nil {
				claim(g, it.ID)
				continue
			}
			e := d.items[ep]
			g := newGroup("epic:"+ep, e.Title, "epic", e.Workspace)
			claim(g, ep)
			claim(g, it.ID)
		}
	}
	for _, it := range d.byWS {
		if owner[it.ID] != nil {
			continue
		}
		switch it.Kind {
		case core.KindPR:
			for _, l := range d.in[it.ID] {
				if l.Kind == core.LinkPR && owner[l.Src] != nil {
					claim(owner[l.Src], it.ID)
					break
				}
			}
		case core.KindProject, core.KindEpic:
			// Same project as a claimed epic or project.
			for _, l := range append(append([]core.Link{}, d.out[it.ID]...), d.in[it.ID]...) {
				other := l.Dst
				if other == it.ID {
					other = l.Src
				}
				if l.Kind == core.LinkProject && owner[other] != nil {
					claim(owner[other], it.ID)
					break
				}
			}
		}
	}
	other := func(ws string) *group { return newGroup("other:"+ws, "Other", "other", ws) }

	now := d.now
	add := func(g *group, stage int, fi FlowItem) {
		g.Stages[stage] = append(g.Stages[stage], fi)
	}
	for _, it := range d.byWS {
		if isExternal(it) {
			continue
		}
		g := owner[it.ID]
		var stage int
		done := isDone(it)
		switch it.Kind {
		case core.KindProject, core.KindEpic:
			if it.StateType != core.StateStarted {
				continue
			}
			stage = stPlan
		case core.KindStory:
			switch {
			case done && now.Sub(it.UpdatedAt) < shipWindow:
				stage = stShip
			case it.StateType == core.StateStarted || it.StateType == core.StateUnstarted:
				stage = stTrack
			default:
				continue
			}
		case core.KindPR:
			switch {
			case done && now.Sub(it.UpdatedAt) < shipWindow && dataOf[core.PRData](it).Merged:
				stage = stShip
			case !done:
				stage = stReview
			default:
				continue
			}
		default:
			continue
		}
		if g == nil {
			// Unclaimed stories and PRs only show when they are the user's.
			me := d.me[it.Workspace]
			mine := false
			switch it.Kind {
			case core.KindStory:
				mine = me.Attribute("shortcut", it.Owners).Who == "me"
			case core.KindPR:
				pd := dataOf[core.PRData](it)
				mine = me.Is("github", pd.Author) || fc.waitIt[it.ID] != ""
			case core.KindProject, core.KindEpic:
				mine = true
			}
			if !mine {
				continue
			}
			g = other(it.Workspace)
		}
		add(g, stage, fc.flowItem(it))
	}
	for _, s := range d.sessions {
		if !sessionActive(s) {
			continue
		}
		linked, _ := d.sessionLinks(s)
		var g *group
		for _, r := range linked {
			if owner[r.ID] != nil {
				g = owner[r.ID]
				break
			}
		}
		if g == nil {
			for _, x := range groups {
				if x.stream == nil {
					continue
				}
				d.stream = x.stream
				in := d.sessionInStream(s, linked)
				d.stream = nil
				if in {
					g = x
					break
				}
			}
		}
		ws := d.sessionWorkspace(s, linked)
		if wsID != AllWorkspaces && ws != "" && ws != wsID {
			continue
		}
		if g == nil {
			if ws == "" {
				ws = wsID
			}
			g = other(ws)
		}
		st, note := fc.sessionStatus(s)
		add(g, stBuild, FlowItem{ID: s.ID, Ref: firstNonEmpty(s.Host, "session"), Title: sessionTitle(s), Kind: "session", Status: st, Workspace: ws, Note: note})
	}

	var out []FlowGroup
	for _, g := range groups {
		total := 0
		for _, st := range g.Stages {
			total += len(st)
		}
		if total == 0 {
			continue
		}
		finishGroup(&g.FlowGroup, d)
		out = append(out, g.FlowGroup)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.Kind == "other") != (b.Kind == "other") {
			return b.Kind == "other"
		}
		if (a.Kind == "workstream") != (b.Kind == "workstream") {
			return a.Kind == "workstream"
		}
		if a.Waiting+a.Blocked != b.Waiting+b.Blocked {
			return a.Waiting+a.Blocked > b.Waiting+b.Blocked
		}
		return a.Total > b.Total
	})
	f := &Flow{Version: a.Store.Version(), GeneratedAt: d.now, Workspace: wsID, Stages: FlowStages}
	if len(out) > flowMaxGroups {
		rest := FlowGroup{Key: "other:more", Name: "Other", Kind: "other", Stages: make([][]FlowItem, len(FlowStages))}
		for _, g := range out[flowMaxGroups-1:] {
			for i := range g.Stages {
				rest.Stages[i] = append(rest.Stages[i], g.Stages[i]...)
			}
			f.Merged++
		}
		rest.count()
		out = append(out[:flowMaxGroups-1], rest)
	}
	for i := range out {
		for j := range out[i].Stages {
			if out[i].Stages[j] == nil {
				out[i].Stages[j] = []FlowItem{}
			}
		}
		if out[i].Epics == nil {
			out[i].Epics = []Ref{}
		}
	}
	f.Groups = out
	if f.Groups == nil {
		f.Groups = []FlowGroup{}
	}
	return f, nil
}

func (g *FlowGroup) count() {
	g.Total, g.Waiting, g.Blocked, g.Agents = 0, 0, 0, 0
	for i, st := range g.Stages {
		g.Total += len(st)
		for _, x := range st {
			switch x.Status {
			case FWait:
				g.Waiting++
			case FBlocked:
				g.Blocked++
			}
		}
		if i == stBuild {
			g.Agents = len(st)
		}
	}
}

// finishGroup sorts items (needs-you first), counts, finds the group's
// epics and names where work piles up.
func finishGroup(g *FlowGroup, d *dataset) {
	rank := map[string]int{FWait: 0, FBlocked: 1, FRun: 2, FIdle: 3, FDone: 4}
	epics := map[string]bool{}
	for i := range g.Stages {
		sort.SliceStable(g.Stages[i], func(a, b int) bool { return rank[g.Stages[i][a].Status] < rank[g.Stages[i][b].Status] })
		for _, x := range g.Stages[i] {
			switch x.Kind {
			case core.KindEpic:
				epics[x.ID] = true
			case core.KindStory:
				if ep := d.epicOf(x.ID); ep != "" {
					epics[ep] = true
				}
			}
		}
	}
	for id := range epics {
		g.Epics = append(g.Epics, d.ref(id))
	}
	sort.Slice(g.Epics, func(i, j int) bool { return g.Epics[i].Title < g.Epics[j].Title })
	g.count()
	g.Pile = pileOf(g, d)
}

func pileOf(g *FlowGroup, d *dataset) *FlowPile {
	countIn := func(stage int, status string) int {
		n := 0
		for _, x := range g.Stages[stage] {
			if x.Status == status {
				n++
			}
		}
		return n
	}
	if n := countIn(stTrack, FBlocked); n > 0 {
		other := 0
		for _, x := range g.Stages[stTrack] {
			if x.Status != FBlocked {
				continue
			}
			for _, l := range d.in[x.ID] {
				if l.Kind != core.LinkBlocks {
					continue
				}
				if b, ok := d.items[l.Src]; !ok || isExternal(b) {
					other++
					break
				}
			}
		}
		text := plural(n, "story", "stories") + " blocked"
		if other > 0 {
			text += fmt.Sprintf(", %d by other teams", other)
		}
		return &FlowPile{Stage: stTrack, Text: text}
	}
	if n := countIn(stReview, FWait); n >= 2 {
		return &FlowPile{Stage: stReview, Text: plural(n, "PR", "PRs") + " waiting on you"}
	}
	if n := countIn(stBuild, FWait); n > 0 {
		return &FlowPile{Stage: stBuild, Text: plural(n, "agent", "agents") + " waiting on you"}
	}
	if n := len(g.Stages[stTrack]); n >= 4 && len(g.Stages[stBuild]) == 0 {
		return &FlowPile{Stage: stTrack, Text: plural(n, "story", "stories") + ", no agents"}
	}
	if n := len(g.Stages[stReview]); n >= 4 && n > 2*len(g.Stages[stShip]) {
		return &FlowPile{Stage: stReview, Text: plural(n, "PR", "PRs") + " open"}
	}
	return nil
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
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
