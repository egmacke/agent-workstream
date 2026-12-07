package app

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/store"
)

// AllWorkspaces selects the combined view.
const AllWorkspaces = "all"

type Ref struct {
	ID    string `json:"id"`
	Ref   string `json:"ref"`
	Title string `json:"title"`
	URL   string `json:"url,omitempty"`
	State string `json:"state,omitempty"`
}

type PRSummary struct {
	Ref
	Author string      `json:"author"`
	Draft  bool        `json:"draft"`
	Base   string      `json:"base"`
	Head   string      `json:"head"`
	Action core.Action `json:"action"`
	Origin string      `json:"origin"`
	Checks core.Checks `json:"checks"`
	Review string      `json:"review"`
	Stack  string      `json:"stacked_on,omitempty"`
}

type TicketRow struct {
	ID         string      `json:"id"`
	Workspace  string      `json:"workspace"`
	Workspaces []string    `json:"workspaces,omitempty"`
	Kind       string      `json:"kind"`
	Provider   string      `json:"provider"`
	Ref        string      `json:"ref"`
	Title      string      `json:"title"`
	State      string      `json:"state"`
	StateType  string      `json:"state_type"`
	Owners     []string    `json:"owners"`
	Mine       bool        `json:"mine"`
	URL        string      `json:"url"`
	Priority   int         `json:"priority"`
	UpdatedAt  time.Time   `json:"updated_at"`
	Activity   string      `json:"activity,omitempty"`
	Epic       *Ref        `json:"epic,omitempty"`
	Mapped     []Ref       `json:"mapped,omitempty"` // overlapping project records (epic <-> notion)
	Next       core.Action `json:"next"`
	PRs        []PRSummary `json:"prs,omitempty"`
	Sessions   int         `json:"sessions"`
	Basis      string      `json:"basis"`
	SyncedAt   time.Time   `json:"synced_at"`
	Pinned     bool        `json:"pinned,omitempty"`
	Ranked     bool        `json:"ranked,omitempty"`
	Deferred   *time.Time  `json:"deferred_until,omitempty"`
	Progress   string      `json:"progress,omitempty"`
}

type Attention struct {
	Key       string        `json:"key"`
	Kind      string        `json:"kind"` // blocked | review | ci | conflict | changes | claude_request | claude_waiting | sync
	Title     string        `json:"title"`
	Reason    string        `json:"reason"`
	Actor     core.Actor    `json:"actor"`
	Action    string        `json:"action"`
	URL       string        `json:"url,omitempty"`
	ItemID    string        `json:"item_id,omitempty"`
	SessionID string        `json:"session_id,omitempty"`
	RequestID string        `json:"request_id,omitempty"`
	Workspace string        `json:"workspace"`
	Basis     string        `json:"basis"`
	At        time.Time     `json:"at"`
	Severity  int           `json:"severity"`
	Request   *core.Request `json:"request,omitempty"`
}

type SessionRow struct {
	core.Session
	Pending   int          `json:"pending"`
	Children  []SessionRow `json:"children,omitempty"`
	LinkedTo  []Ref        `json:"linked_to,omitempty"`
	Suggested []Ref        `json:"suggested,omitempty"`
	EnvReach  string       `json:"env_reachable"`
}

type Queue struct {
	Items    []TicketRow `json:"items"`
	Deferred []TicketRow `json:"deferred"`
}

type SyncRow struct {
	core.SyncStatus
	Enabled bool `json:"enabled"`
	Stale   bool `json:"stale"`
	HasAuth bool `json:"has_auth"`
}

type Overview struct {
	Version        int64        `json:"version"`
	GeneratedAt    time.Time    `json:"generated_at"`
	Workspace      string       `json:"workspace"`
	Workstream     string       `json:"workstream"`
	Attention      []Attention  `json:"attention"`
	ActiveTickets  []TicketRow  `json:"active_tickets"`
	ActiveProjects []TicketRow  `json:"active_projects"`
	NextTickets    Queue        `json:"next_tickets"`
	NextProjects   Queue        `json:"next_projects"`
	TrackedAgents  []SessionRow `json:"tracked_agents"`
	OtherAgents    []SessionRow `json:"other_agents"`
	HistoryAgents  int          `json:"history_agents"`
	Sync           []SyncRow    `json:"sync"`
	Coverage       string       `json:"coverage"`
	Truncated      []string     `json:"truncated,omitempty"`
}

// dataset is everything an overview or detail view needs, loaded once.
type dataset struct {
	now       time.Time
	wss       map[string]core.Workspace
	items     map[string]core.Item
	byWS      []core.Item
	links     []core.Link
	out       map[string][]core.Link // by src
	in        map[string][]core.Link // by dst
	sessions  []core.Session
	sessByID  map[string]core.Session
	pending   map[string][]core.Request
	basis     map[string]string // ws/provider -> confirmed|stale
	me        map[string]core.Me
	stream    *core.Workstream
	streamSet map[string]bool
	prByHead  map[string][]core.Item
	rejectSet map[[2]string]bool
	sessLinks map[string][2][]Ref
	wsID      string
}

func (a *App) load(wsID, streamID string) (*dataset, error) {
	d := &dataset{wsID: wsID, now: time.Now(), wss: map[string]core.Workspace{}, items: map[string]core.Item{}, out: map[string][]core.Link{},
		in: map[string][]core.Link{}, sessByID: map[string]core.Session{}, pending: map[string][]core.Request{}, basis: map[string]string{}, me: map[string]core.Me{}}
	wss, err := a.Store.Workspaces()
	if err != nil {
		return nil, err
	}
	for _, w := range wss {
		d.wss[w.ID] = w
		d.me[w.ID] = core.MeFor(w)
	}
	scope := wsID
	if wsID == AllWorkspaces {
		scope = ""
	}
	items, err := a.Store.Items(scope)
	if err != nil {
		return nil, err
	}
	for _, it := range items {
		if _, ok := d.wss[it.Workspace]; !ok {
			continue
		}
		d.items[it.ID] = it
		d.byWS = append(d.byWS, it)
	}
	links, err := a.Store.Links(scope)
	if err != nil {
		return nil, err
	}
	d.links = links
	d.prByHead, d.rejectSet, d.sessLinks = map[string][]core.Item{}, map[[2]string]bool{}, map[string][2][]Ref{}
	for _, it := range d.byWS {
		if it.Kind == core.KindPR {
			pd := dataOf[core.PRData](it)
			d.prByHead[pd.HeadRef] = append(d.prByHead[pd.HeadRef], it)
		}
	}
	for _, l := range links {
		if l.Origin == core.OriginRejected {
			d.rejectSet[[2]string{l.Src, l.Dst}] = true
			continue
		}
		d.out[l.Src] = append(d.out[l.Src], l)
		d.in[l.Dst] = append(d.in[l.Dst], l)
	}
	sessions, err := a.Store.Sessions()
	if err != nil {
		return nil, err
	}
	a.applyRCLinks(sessions)
	for i := range sessions {
		a.Claude.Decorate(&sessions[i], d.now)
		d.sessByID[sessions[i].ID] = sessions[i]
	}
	// The dashboard's own assistant stays reachable by id but out of lists.
	d.sessions = sessions[:0:0]
	for _, s := range sessions {
		if !a.Claude.IsAssistant(s) {
			d.sessions = append(d.sessions, s)
		}
	}
	reqs, _ := a.Store.Requests("", true, 500)
	for _, r := range reqs {
		d.pending[r.SessionID] = append(d.pending[r.SessionID], r)
	}
	statuses, _ := a.Store.SyncStatuses()
	for _, st := range statuses {
		w := d.wss[st.Workspace]
		every := time.Duration(w.SyncMinutes) * time.Minute
		if every <= 0 {
			every = 5 * time.Minute
		}
		b := core.Stale
		if st.LastSuccess != nil && st.Error == "" && d.now.Sub(*st.LastSuccess) < 3*every+time.Minute {
			b = core.Confirmed
		}
		d.basis[st.Workspace+"/"+st.Source] = b
	}
	if streamID != "" {
		streams, _ := a.Store.Workstreams(scope)
		for _, s := range streams {
			if s.ID == streamID {
				ss := s
				d.stream = &ss
			}
		}
		if d.stream != nil {
			d.streamSet = d.computeStream()
		}
	}
	return d, nil
}

// isExternal: a story synced only because it blocks a synced one.
func isExternal(it core.Item) bool {
	return it.Kind == core.KindStory && strings.Contains(string(it.Data), `"external":true`) && dataOf[core.StoryData](it).External
}

func (d *dataset) itemBasis(it core.Item) string {
	if b, ok := d.basis[it.Workspace+"/"+it.Provider]; ok {
		return b
	}
	return core.Stale
}

func dataOf[T any](it core.Item) T {
	var v T
	_ = json.Unmarshal(it.Data, &v)
	return v
}

// computeStream resolves workstream membership from epics, labels, repos,
// paths and explicit items, then extends to linked PRs/stories/projects.
func (d *dataset) computeStream() map[string]bool {
	s := d.stream
	set := map[string]bool{}
	for _, id := range s.ItemIDs {
		set[id] = true
	}
	for _, it := range d.byWS {
		if it.Workspace != s.Workspace {
			continue
		}
		switch it.Kind {
		case core.KindStory:
			sd := dataOf[core.StoryData](it)
			if core.ContainsFold(s.EpicIDs, sd.EpicID) && sd.EpicID != "" {
				set[it.ID] = true
			}
			for _, l := range sd.Labels {
				if core.ContainsFold(s.Labels, l) {
					set[it.ID] = true
				}
			}
		case core.KindEpic:
			if core.ContainsFold(s.EpicIDs, it.NativeID) {
				set[it.ID] = true
			}
		case core.KindPR:
			pd := dataOf[core.PRData](it)
			if core.ContainsFold(s.Repos, pd.Repo) {
				set[it.ID] = true
			}
		}
	}
	// One hop of relationships: story<->pr, epic<->project, story->epic.
	for id := range copySet(set) {
		for _, l := range d.out[id] {
			if l.Kind == core.LinkPR || l.Kind == core.LinkProject || l.Kind == core.LinkNote {
				set[l.Dst] = true
			}
		}
		for _, l := range d.in[id] {
			if l.Kind == core.LinkPR || l.Kind == core.LinkProject || l.Kind == core.LinkEpic {
				set[l.Src] = true
			}
		}
	}
	return set
}

func copySet(m map[string]bool) map[string]bool {
	c := make(map[string]bool, len(m))
	for k := range m {
		c[k] = true
	}
	return c
}

func (d *dataset) inStream(id string) bool { return d.stream == nil || d.streamSet[id] }

func (d *dataset) sessionInStream(s core.Session, linked []Ref) bool {
	if d.stream == nil {
		return true
	}
	for _, r := range linked {
		if d.streamSet[r.ID] {
			return true
		}
	}
	for _, p := range d.stream.Paths {
		if p != "" && strings.HasPrefix(s.Cwd, p) {
			return true
		}
	}
	return s.Repo != "" && core.ContainsFold(d.stream.Repos, s.Repo)
}

func (d *dataset) ref(id string) Ref {
	if it, ok := d.items[id]; ok {
		return Ref{ID: id, Ref: it.Ref, Title: it.Title, URL: it.URL, State: it.State}
	}
	if s, ok := d.sessByID[id]; ok {
		return Ref{ID: id, Ref: "session", Title: s.Name}
	}
	parts := strings.Split(id, ":")
	return Ref{ID: id, Ref: parts[len(parts)-1], Title: "(not synced)"}
}

func (d *dataset) storyPRs(id string) (prs []core.Item, origin map[string]string) {
	origin = map[string]string{}
	for _, l := range d.out[id] {
		if l.Kind == core.LinkPR && l.Origin != core.OriginSuggested {
			if pr, ok := d.items[l.Dst]; ok {
				if _, dup := origin[pr.ID]; !dup {
					prs = append(prs, pr)
				}
				if origin[pr.ID] != core.OriginProvider && origin[pr.ID] != core.OriginManual {
					origin[pr.ID] = l.Origin
				}
			}
		}
	}
	sort.Slice(prs, func(i, j int) bool { return prs[i].ID < prs[j].ID })
	return
}

func (d *dataset) blockers(id string) []core.Item {
	var out []core.Item
	for _, l := range d.in[id] {
		if l.Kind == core.LinkBlocks {
			if b, ok := d.items[l.Src]; ok {
				out = append(out, b)
			} else {
				// Blocker outside our synced set: show it as unknown state.
				r := d.ref(l.Src)
				out = append(out, core.Item{ID: l.Src, Ref: "sc-" + r.Ref, Title: "not synced", State: "unknown", StateType: core.StateUnknown})
			}
		}
	}
	return out
}

func (d *dataset) prSummary(pr core.Item, origin string, me core.Me) PRSummary {
	pd := dataOf[core.PRData](pr)
	basis := d.itemBasis(pr)
	if origin == core.OriginReference && basis == core.Confirmed {
		basis = core.Inferred
	}
	s := PRSummary{Ref: Ref{ID: pr.ID, Ref: pr.Ref, Title: pr.Title, URL: pr.URL, State: pr.State}, Author: pd.Author, Draft: pd.Draft,
		Base: pd.BaseRef, Head: pd.HeadRef, Action: core.PRAction(pr, me, basis), Origin: origin, Checks: pd.Checks, Review: pd.ReviewDecision}
	for _, l := range d.out[pr.ID] {
		if l.Kind == core.LinkStackedOn {
			s.Stack = d.ref(l.Dst).Ref
		}
	}
	return s
}

func (d *dataset) ticketRow(it core.Item) TicketRow {
	me := d.me[it.Workspace]
	row := TicketRow{ID: it.ID, Workspace: it.Workspace, Kind: it.Kind, Provider: it.Provider, Ref: it.Ref, Title: it.Title, State: it.State,
		StateType: it.StateType, Owners: it.Owners, URL: it.URL, Priority: it.Priority, UpdatedAt: it.UpdatedAt, Activity: it.Activity,
		Basis: d.itemBasis(it), SyncedAt: it.SyncedAt}
	row.Mine = me.Attribute(providerOf(it), it.Owners).Who == "me"
	switch it.Kind {
	case core.KindStory:
		for _, l := range d.out[it.ID] {
			if l.Kind == core.LinkEpic {
				r := d.ref(l.Dst)
				row.Epic = &r
			}
		}
		prs, origin := d.storyPRs(it.ID)
		basis := map[string]string{}
		for _, pr := range prs {
			ps := d.prSummary(pr, origin[pr.ID], me)
			basis[pr.ID] = ps.Action.Basis
			row.PRs = append(row.PRs, ps)
		}
		row.Next = core.StoryAction(it, d.blockers(it.ID), prs, basis, me, row.Basis)
	case core.KindEpic, core.KindProject:
		pd := dataOf[core.ProjectData](it)
		if pd.StoryCount > 0 {
			row.Progress = fmt.Sprintf("%d/%d done", pd.DoneCount, pd.StoryCount)
		}
		for _, l := range append(append([]core.Link{}, d.out[it.ID]...), d.in[it.ID]...) {
			if l.Kind == core.LinkProject {
				other := l.Dst
				if other == it.ID {
					other = l.Src
				}
				row.Mapped = append(row.Mapped, d.ref(other))
			}
		}
	}
	row.Sessions = len(d.linkedSessions(it.ID))
	return row
}

func providerOf(it core.Item) string { return it.Provider }

// linkedSessions returns session ids linked to an item, explicitly or by
// branch/PR evidence.
func (d *dataset) linkedSessions(itemID string) []string {
	var out []string
	for _, l := range d.out[itemID] {
		if l.Kind == core.LinkSession {
			out = append(out, l.Dst)
		}
	}
	return out
}

// sessionLinks computes what a session is linked to: manual links first,
// then branch evidence (PR head branch or verified story reference).
func (d *dataset) sessionLinks(s core.Session) (linked, suggested []Ref) {
	if c, ok := d.sessLinks[s.ID]; ok {
		return c[0], c[1]
	}
	linked, suggested = d.computeSessionLinks(s)
	d.sessLinks[s.ID] = [2][]Ref{linked, suggested}
	return
}

func (d *dataset) computeSessionLinks(s core.Session) (linked, suggested []Ref) {
	seen := map[string]bool{}
	for _, l := range d.in[s.ID] {
		if l.Kind == core.LinkSession && !seen[l.Src] {
			seen[l.Src] = true
			if l.Origin == core.OriginSuggested {
				suggested = append(suggested, d.ref(l.Src))
			} else {
				linked = append(linked, d.ref(l.Src))
			}
		}
	}
	if s.Branch == "" {
		return
	}
	for _, it := range d.prByHead[s.Branch] {
		{
			pd := dataOf[core.PRData](it)
			if (s.Repo == "" || strings.EqualFold(pd.Repo, s.Repo)) && !seen[it.ID] {
				seen[it.ID] = true
				linked = append(linked, d.ref(it.ID))
				for _, l := range d.in[it.ID] {
					if l.Kind == core.LinkPR && l.Origin != core.OriginSuggested && !seen[l.Src] {
						seen[l.Src] = true
						linked = append(linked, d.ref(l.Src))
					}
				}
			}
		}
	}
	for _, n := range core.StoryRefs(s.Branch) {
		for wsID := range d.wss {
			id := core.ItemID("shortcut", wsID, core.KindStory, n)
			if _, ok := d.items[id]; ok && !seen[id] {
				seen[id] = true
				linked = append(linked, d.ref(id))
			}
		}
	}
	// Rejected links override derived ones.
	var keep []Ref
	for _, r := range linked {
		if !d.rejected(r.ID, s.ID) {
			keep = append(keep, r)
		}
	}
	return keep, suggested
}

func (d *dataset) rejected(src, dst string) bool {
	return d.rejectSet[[2]string{src, dst}]
}

func (d *dataset) sessionWorkspace(s core.Session, linked []Ref) string {
	for _, r := range linked {
		if it, ok := d.items[r.ID]; ok {
			return it.Workspace
		}
	}
	if s.Workspace != "" {
		return s.Workspace
	}
	for id, w := range d.wss {
		if s.Repo != "" && core.ContainsFold(w.GitHub.Repos, s.Repo) {
			return id
		}
	}
	for id, w := range d.wss {
		for _, e := range w.Environments {
			for _, r := range e.Roots {
				if r != "" && strings.HasPrefix(s.Cwd, strings.TrimSuffix(r, "/")) {
					return id
				}
			}
		}
	}
	return ""
}

func (a *App) envReach(s core.Session) string {
	if r := a.Claude.RemoteReach(s); r != "" {
		return r
	}
	switch {
	case s.Provider == "demo" || s.Provider == "demo-stale":
		return "demo"
	case s.Host == a.Claude.Host():
		caps := a.Claude.Capabilities()
		if caps.AgentsJSON {
			return "reachable"
		}
		return "unreachable: " + caps.AgentsError
	default:
		return "remote (hooks only)"
	}
}

// BuildOverview computes the overview for a workspace (or "all") and optional workstream.
func (a *App) BuildOverview(wsID, streamID string) (*Overview, error) {
	d, err := a.load(wsID, streamID)
	if err != nil {
		return nil, err
	}
	ov := &Overview{Version: a.Store.Version(), GeneratedAt: d.now, Workspace: wsID, Workstream: streamID}
	ov.Coverage = a.Claude.Capabilities().AccountWide

	// Deduplicate the combined view by provider record identity.
	seenNative := map[string]string{}
	dupOf := map[string]string{}
	var items []core.Item
	for _, it := range d.byWS {
		if isExternal(it) {
			continue // only known as a blocker of something synced
		}
		k := it.Provider + "|" + it.Kind + "|" + it.NativeID
		if first, ok := seenNative[k]; ok {
			dupOf[it.ID] = first
			continue
		}
		seenNative[k] = it.ID
		items = append(items, it)
	}
	extraWS := map[string][]string{}
	for dup, first := range dupOf {
		extraWS[first] = append(extraWS[first], d.items[dup].Workspace)
	}

	qt, _ := a.Store.Queue("tickets")
	qp, _ := a.Store.Queue("projects")
	var readyStories, upcomingProjects []core.Item
	for _, it := range items {
		if !d.inStream(it.ID) {
			continue
		}
		w := d.wss[it.Workspace]
		me := d.me[it.Workspace]
		mine := me.Attribute(it.Provider, it.Owners).Who == "me"
		switch it.Kind {
		case core.KindStory:
			switch it.StateType {
			case core.StateStarted:
				if mine || w.Shortcut.IncludeTeam || d.stream != nil {
					r := d.ticketRow(it)
					r.Workspaces = extraWS[it.ID]
					ov.ActiveTickets = append(ov.ActiveTickets, r)
				}
			case core.StateUnstarted:
				if mine || len(it.Owners) == 0 {
					readyStories = append(readyStories, it)
				}
			}
		case core.KindEpic, core.KindProject:
			switch it.StateType {
			case core.StateStarted:
				ov.ActiveProjects = append(ov.ActiveProjects, d.ticketRow(it))
			case core.StateUnstarted:
				upcomingProjects = append(upcomingProjects, it)
			}
		}
	}
	sort.SliceStable(ov.ActiveTickets, func(i, j int) bool {
		a, b := ov.ActiveTickets[i], ov.ActiveTickets[j]
		if a.Mine != b.Mine {
			return a.Mine
		}
		return a.UpdatedAt.After(b.UpdatedAt)
	})
	sort.SliceStable(ov.ActiveProjects, func(i, j int) bool { return ov.ActiveProjects[i].UpdatedAt.After(ov.ActiveProjects[j].UpdatedAt) })

	meAny := core.Me{Shortcut: map[string]bool{}, GitHub: map[string]bool{}, Notion: map[string]bool{}}
	for _, m := range d.me {
		for k := range m.Shortcut {
			meAny.Shortcut[k] = true
		}
		for k := range m.GitHub {
			meAny.GitHub[k] = true
		}
		for k := range m.Notion {
			meAny.Notion[k] = true
		}
	}
	ov.NextTickets = d.queue(readyStories, qt, meAny, 300)
	ov.NextProjects = d.queue(upcomingProjects, qp, meAny, 200)
	if len(ov.ActiveTickets) > 400 {
		ov.Truncated = append(ov.Truncated, fmt.Sprintf("active tickets: showing 400 of %d", len(ov.ActiveTickets)))
		ov.ActiveTickets = ov.ActiveTickets[:400]
	}

	ov.Attention = d.attention(items, a)
	defer func() {
		for _, p := range []*[]TicketRow{&ov.ActiveTickets, &ov.ActiveProjects, &ov.NextTickets.Items, &ov.NextTickets.Deferred, &ov.NextProjects.Items, &ov.NextProjects.Deferred} {
			if *p == nil {
				*p = []TicketRow{}
			}
		}
		for _, p := range []*[]SessionRow{&ov.TrackedAgents, &ov.OtherAgents} {
			if *p == nil {
				*p = []SessionRow{}
			}
		}
		if ov.Attention == nil {
			ov.Attention = []Attention{}
		}
	}()
	ov.TrackedAgents, ov.OtherAgents, ov.HistoryAgents = a.agentRows(d, wsID)
	ov.Sync = a.syncRows(d, wsID)
	return ov, nil
}

func (d *dataset) queue(items []core.Item, prefs map[string]store.QueueEntry, me core.Me, limit int) Queue {
	cp := map[string]core.QueuePref{}
	for id, e := range prefs {
		cp[id] = core.QueuePref{Rank: e.Rank, Pinned: e.Pinned, DeferredUntil: e.DeferredUntil}
	}
	ordered, deferred := core.OrderQueue(items, cp, me, d.now)
	var q Queue
	for i, it := range ordered {
		if i >= limit {
			break
		}
		r := d.ticketRow(it)
		r.Pinned, r.Ranked = cp[it.ID].Pinned, cp[it.ID].Rank != nil
		q.Items = append(q.Items, r)
	}
	for _, it := range deferred {
		r := d.ticketRow(it)
		t := cp[it.ID].DeferredUntil
		r.Deferred = &t
		q.Deferred = append(q.Deferred, r)
	}
	return q
}

func (d *dataset) attention(items []core.Item, a *App) []Attention {
	var out []Attention
	seenPR := map[string]bool{}
	for _, it := range items {
		if !d.inStream(it.ID) {
			continue
		}
		me := d.me[it.Workspace]
		basis := d.itemBasis(it)
		switch it.Kind {
		case core.KindStory:
			if it.StateType == core.StateDone || it.StateType == core.StateCancelled {
				continue
			}
			mine := me.Attribute("shortcut", it.Owners).Who == "me"
			if !mine {
				continue
			}
			bl := d.blockers(it.ID)
			sd := dataOf[core.StoryData](it)
			act := core.StoryAction(it, bl, nil, nil, me, basis)
			if act.Code == "blocked" || sd.Blocked {
				reason := act.Evidence
				if act.Code != "blocked" {
					reason = "Flagged blocked in Shortcut"
				}
				out = append(out, Attention{Key: "blocked:" + it.ID, Kind: "blocked", Title: it.Ref + " " + it.Title, Reason: reason, Actor: act.Actor,
					Action: act.Label, URL: act.URL, ItemID: it.ID, Workspace: it.Workspace, Basis: basis, At: it.UpdatedAt, Severity: 2})
			}
		case core.KindPR:
			pd := dataOf[core.PRData](it)
			if seenPR[it.ID] || pd.Merged {
				continue
			}
			mineAuthor := me.Is("github", pd.Author)
			linkedToMine := false
			storyID := ""
			for _, l := range d.in[it.ID] {
				if l.Kind == core.LinkPR {
					if s, ok := d.items[l.Src]; ok {
						storyID = s.ID
						if me.Attribute("shortcut", s.Owners).Who == "me" {
							linkedToMine = true
						}
					}
				}
			}
			act := core.PRAction(it, me, basis)
			kind := ""
			switch act.Code {
			case "review_requested":
				kind = "review"
			case "fix_ci":
				kind = "ci"
			case "resolve_conflicts":
				kind = "conflict"
			case "respond_changes":
				kind = "changes"
			}
			if kind == "" || (kind != "review" && !mineAuthor && !linkedToMine) {
				continue
			}
			seenPR[it.ID] = true
			target := it.ID
			if storyID != "" {
				target = storyID
			}
			sev := map[string]int{"review": 3, "ci": 3, "conflict": 3, "changes": 3}[kind]
			out = append(out, Attention{Key: kind + ":" + it.ID, Kind: kind, Title: it.Ref + " " + it.Title, Reason: act.Evidence, Actor: act.Actor,
				Action: act.Label, URL: act.URL, ItemID: target, Workspace: it.Workspace, Basis: act.Basis, At: it.UpdatedAt, Severity: sev})
		}
	}
	// Claude prompts awaiting a reply or approval.
	for sid, reqs := range d.pending {
		s, ok := d.sessByID[sid]
		if !ok {
			continue
		}
		linked, _ := d.sessionLinks(s)
		if !d.sessionInStream(s, linked) {
			continue
		}
		wsID := d.sessionWorkspace(s, linked)
		if !d.wsVisible(wsID) {
			continue
		}
		for _, r := range reqs {
			rr := r
			action := "Approve or deny in dashboard"
			if r.Kind == "question" {
				action = "Answer in dashboard"
			}
			if r.Origin == "hook" {
				action = "Answer in Claude (not dashboard-controlled)"
			}
			basis := s.Confidence
			out = append(out, Attention{Key: "req:" + r.ID, Kind: "claude_request", Title: firstNonEmpty(s.Name, s.SessionID), Reason: r.Kind + ": " + r.Summary,
				Actor: core.Actor{Who: "me"}, Action: action, URL: s.HandoffURL, SessionID: s.ID, RequestID: r.ID, Workspace: wsID, Basis: basis, At: r.CreatedAt,
				Severity: 1, Request: &rr})
		}
	}
	// Sessions waiting with no request we can see (observe-only).
	for _, s := range d.sessions {
		if len(d.pending[s.ID]) > 0 || !s.Live || (s.Status != core.SWaitingInput && s.Status != core.SWaitingApproval) {
			continue
		}
		linked, _ := d.sessionLinks(s)
		if !d.sessionInStream(s, linked) {
			continue
		}
		if !d.wsVisible(d.sessionWorkspace(s, linked)) {
			continue
		}
		action := "Open the session"
		if s.HandoffCmd != "" {
			action = "Run: " + s.HandoffCmd
		}
		if s.HandoffURL != "" {
			action = "Open Remote Control"
		}
		out = append(out, Attention{Key: "wait:" + s.ID, Kind: "claude_waiting", Title: firstNonEmpty(s.Name, s.SessionID),
			Reason: strings.ReplaceAll(s.Status, "_", " ") + ": " + firstNonEmpty(s.WaitingFor, s.RawStatus), Actor: core.Actor{Who: "me"}, Action: action,
			URL: s.HandoffURL, SessionID: s.ID, Workspace: d.sessionWorkspace(s, linked), Basis: s.Confidence, At: s.ObservedAt, Severity: 1})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Severity != out[j].Severity {
			return out[i].Severity < out[j].Severity
		}
		return out[i].At.After(out[j].At)
	})
	return out
}

// wsVisible: sessions assigned to another workspace stay out of a
// workspace view; unassigned sessions are visible everywhere.
func (d *dataset) wsVisible(ws string) bool {
	return d.wsID == AllWorkspaces || ws == "" || ws == d.wsID
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func (a *App) agentRows(d *dataset, wsID string) (tracked, other []SessionRow, history int) {
	rows := map[string]*SessionRow{}
	var order []string
	for _, s := range d.sessions {
		linked, suggested := d.sessionLinks(s)
		ws := d.sessionWorkspace(s, linked)
		if wsID != AllWorkspaces && ws != wsID && ws != "" {
			continue
		}
		if wsID != AllWorkspaces && ws == "" && d.stream != nil {
			continue
		}
		if !d.sessionInStream(s, linked) {
			continue
		}
		if s.Kind == "history" && len(linked) == 0 && len(d.pending[s.ID]) == 0 {
			history++
			if d.now.Sub(s.LastActivity) > 7*24*time.Hour {
				continue
			}
		}
		r := &SessionRow{Session: s, Pending: len(d.pending[s.ID]), LinkedTo: linked, Suggested: suggested, EnvReach: a.envReach(s)}
		if r.Session.Workspace == "" {
			r.Session.Workspace = ws
		}
		rows[s.ID] = r
		order = append(order, s.ID)
	}
	// Nest children under parents when the parent is visible.
	sort.SliceStable(order, func(i, j int) bool { return sessionLess(rows[order[i]], rows[order[j]]) })
	for _, id := range order {
		r := rows[id]
		if r.ParentID != "" {
			if p, ok := rows[r.ParentID]; ok {
				p.Children = append(p.Children, *r)
				continue
			}
		}
	}
	for _, id := range order {
		r := rows[id]
		if r.ParentID != "" {
			if _, ok := rows[r.ParentID]; ok {
				continue
			}
		}
		if len(r.LinkedTo) > 0 {
			tracked = append(tracked, *r)
		} else {
			other = append(other, *r)
		}
	}
	return
}

func sessionLess(a, b *SessionRow) bool {
	ra, rb := statusRank(a), statusRank(b)
	if ra != rb {
		return ra < rb
	}
	return a.LastActivity.After(b.LastActivity)
}

func statusRank(r *SessionRow) int {
	switch {
	case r.Pending > 0 || (r.Live && (r.Status == core.SWaitingApproval || r.Status == core.SWaitingInput)):
		return 0
	case r.Live && r.Status == core.SRunning:
		return 1
	case r.Live:
		return 2
	case r.Kind != "history":
		return 3
	}
	return 4
}

func (a *App) syncRows(d *dataset, wsID string) []SyncRow {
	statuses, _ := a.Store.SyncStatuses()
	byKey := map[string]core.SyncStatus{}
	for _, s := range statuses {
		byKey[s.Workspace+"/"+s.Source] = s
	}
	out := []SyncRow{}
	ids := make([]string, 0, len(d.wss))
	for id := range d.wss {
		if wsID == AllWorkspaces || id == wsID {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		w := d.wss[id]
		secrets := a.Store.SecretSet(id)
		for _, src := range Sources {
			st := byKey[id+"/"+src]
			st.Workspace, st.Source = id, src
			st.Running = a.SyncRunning(id, src)
			out = append(out, SyncRow{SyncStatus: st, Enabled: enabled(w, src), Stale: d.basis[id+"/"+src] != core.Confirmed,
				HasAuth: w.Demo || secrets[src] || (src == "github" && w.GitHub.UseGH)})
		}
	}
	return out
}

// OverviewJSON returns a cached, encoded overview (warm path for workspace switches).
func (a *App) OverviewJSON(wsID, streamID string) ([]byte, error) {
	key := wsID + "|" + streamID
	v := a.Store.Version()
	bucket := time.Now().Unix() / 20 // relative ages and liveness refresh every 20s
	a.mu.Lock()
	c, ok := a.cache[key]
	a.mu.Unlock()
	if ok && c.version == v && c.bucket == bucket {
		return c.body, nil
	}
	ov, err := a.BuildOverview(wsID, streamID)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(ov)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	if len(a.cache) > 64 {
		a.cache = map[string]cached{}
	}
	a.cache[key] = cached{version: v, bucket: bucket, body: b}
	a.mu.Unlock()
	return b, nil
}

// Prewarm builds overviews for every workspace so switches hit the cache.
func (a *App) Prewarm() {
	wss, _ := a.Store.Workspaces()
	_, _ = a.OverviewJSON(AllWorkspaces, "")
	for _, w := range wss {
		_, _ = a.OverviewJSON(w.ID, "")
	}
}
