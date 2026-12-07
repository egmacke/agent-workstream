package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

const (
	shortcutAPI           = "https://api.app.shortcut.com/api/v3"
	shortcutMaxStories    = 2000
	shortcutMaxDetail     = 300
	shortcutMaxTeamEpics  = 50
	shortcutDetailWorkers = 4
	// shortcutMaxBlockers bounds the extra stories fetched per sync because
	// they block a synced story without being synced themselves.
	shortcutMaxBlockers = 40
)

// Shortcut reads stories and epics from the Shortcut REST API v3.
type Shortcut struct {
	h    *HTTP
	base string
}

func NewShortcut(h *HTTP, baseURL string) *Shortcut {
	if baseURL == "" {
		baseURL = shortcutAPI
	}
	return &Shortcut{h: h, base: strings.TrimRight(baseURL, "/")}
}

func (s *Shortcut) Name() string { return "shortcut" }

type scState struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

type scMember struct {
	ID      string `json:"id"`
	Profile struct {
		MentionName string `json:"mention_name"`
	} `json:"profile"`
}

type scStoryLink struct {
	Verb      string `json:"verb"`
	SubjectID int64  `json:"subject_id"`
	ObjectID  int64  `json:"object_id"`
	CreatedAt string `json:"created_at"`
}

type scComment struct {
	Text      string `json:"text"`
	AuthorID  string `json:"author_id"`
	CreatedAt string `json:"created_at"`
	Deleted   bool   `json:"deleted"`
}

type scStory struct {
	ID              int64    `json:"id"`
	Name            string   `json:"name"`
	AppURL          string   `json:"app_url"`
	Description     string   `json:"description"`
	WorkflowID      int64    `json:"workflow_id"`
	WorkflowStateID int64    `json:"workflow_state_id"`
	OwnerIDs        []string `json:"owner_ids"`
	EpicID          *int64   `json:"epic_id"`
	Blocked         bool     `json:"blocked"`
	Blocker         bool     `json:"blocker"`
	Archived        bool     `json:"archived"`
	Completed       bool     `json:"completed"`
	Labels          []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Estimate  *int   `json:"estimate"`
	StoryType string `json:"story_type"`
	UpdatedAt string `json:"updated_at"`
	// Pointers distinguish "absent" (slim result) from "empty".
	Branches *[]struct {
		Name string `json:"name"`
	} `json:"branches"`
	PullRequests *[]struct {
		BranchName string `json:"branch_name"`
	} `json:"pull_requests"`
	StoryLinks   *[]scStoryLink `json:"story_links"`
	Comments     []scComment    `json:"comments"`
	CustomFields []struct {
		FieldID string `json:"field_id"`
		ValueID string `json:"value_id"`
		Value   string `json:"value"`
	} `json:"custom_fields"`
}

type scEpic struct {
	ID          int64    `json:"id"`
	Name        string   `json:"name"`
	AppURL      string   `json:"app_url"`
	EpicStateID int64    `json:"epic_state_id"`
	State       string   `json:"state"`
	OwnerIDs    []string `json:"owner_ids"`
	Deadline    *string  `json:"deadline"`
	UpdatedAt   string   `json:"updated_at"`
	Archived    bool     `json:"archived"`
	Stats       struct {
		NumStoriesTotal int `json:"num_stories_total"`
		NumStoriesDone  int `json:"num_stories_done"`
	} `json:"stats"`
}

type scCustomField struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Values []struct {
		ID    string `json:"id"`
		Value string `json:"value"`
	} `json:"values"`
}

// scSync holds lookup tables for one sync.
type scSync struct {
	ws          core.Workspace
	members     map[string]string // member id -> mention name
	states      map[int64]scState // workflow state id -> state
	epicStates  map[int64]scState
	priorityFld string            // custom field id of "Priority"
	priorityVal map[string]string // value id -> name
}

func (s *Shortcut) get(ctx context.Context, token, path string, out any) error {
	u := path
	if !strings.HasPrefix(path, "http") {
		u = s.base + path
	}
	_, err := s.h.Do(ctx, request("GET", u, s.headers(token), nil), out)
	if err != nil {
		return fmt.Errorf("shortcut GET %s: %w", path, err)
	}
	return nil
}

func (s *Shortcut) headers(token string) map[string]string {
	// An OAuth grant arrives as "Bearer <token>"; an API token as itself.
	if strings.HasPrefix(token, "Bearer ") {
		return map[string]string{"Authorization": token, "Content-Type": "application/json"}
	}
	return map[string]string{"Shortcut-Token": token, "Content-Type": "application/json"}
}

func (s *Shortcut) Sync(ctx context.Context, ws core.Workspace, token, cursor string) (core.Snapshot, error) {
	if token == "" {
		return core.Snapshot{}, ErrUnauthorized
	}
	cfg := ws.Shortcut
	st := &scSync{ws: ws, members: map[string]string{}, states: map[int64]scState{}, epicStates: map[int64]scState{}}

	owner := cfg.Owner
	if owner == "" {
		var me scMember
		if err := s.get(ctx, token, "/member", &me); err != nil {
			return core.Snapshot{}, err
		}
		owner = me.Profile.MentionName
	}

	var members []scMember
	if err := s.get(ctx, token, "/members", &members); err != nil {
		return core.Snapshot{}, err
	}
	for _, m := range members {
		st.members[m.ID] = m.Profile.MentionName
	}

	var workflows []struct {
		ID     int64     `json:"id"`
		Name   string    `json:"name"`
		States []scState `json:"states"`
	}
	if err := s.get(ctx, token, "/workflows", &workflows); err != nil {
		return core.Snapshot{}, err
	}
	// States of every workflow are mapped (stories may live in another
	// workflow); the configured workflow is checked so a typo surfaces.
	found := cfg.Workflow == ""
	for _, wf := range workflows {
		if strings.EqualFold(wf.Name, cfg.Workflow) {
			found = true
		}
		for _, x := range wf.States {
			st.states[x.ID] = x
		}
	}
	if !found {
		return core.Snapshot{}, fmt.Errorf("shortcut: workflow %q not found", cfg.Workflow)
	}

	var epicWF struct {
		EpicStates []scState `json:"epic_states"`
	}
	if err := s.get(ctx, token, "/epic-workflow", &epicWF); err != nil {
		return core.Snapshot{}, err
	}
	for _, x := range epicWF.EpicStates {
		st.epicStates[x.ID] = x
	}

	// Custom fields are optional (not on every plan); only auth errors are fatal.
	var fields []scCustomField
	if err := s.get(ctx, token, "/custom-fields", &fields); err != nil {
		if fatal(ctx, err) {
			return core.Snapshot{}, err
		}
	}
	for _, f := range fields {
		if strings.EqualFold(f.Name, "Priority") {
			st.priorityFld = f.ID
			st.priorityVal = map[string]string{}
			for _, v := range f.Values {
				st.priorityVal[v.ID] = v.Value
			}
		}
	}

	var epics []scEpic
	if err := s.get(ctx, token, "/epics", &epics); err != nil {
		return core.Snapshot{}, err
	}

	// Story search.
	complete := true
	seen := map[int64]bool{}
	var stories []*scStory
	queries := []string{fmt.Sprintf("owner:%s !is:done !is:archived", owner)}
	if cfg.IncludeTeam {
		n := 0
		for _, e := range epics {
			if e.Archived || st.epicStates[e.EpicStateID].Type != "started" {
				continue
			}
			if n == shortcutMaxTeamEpics {
				complete = false
				break
			}
			queries = append(queries, fmt.Sprintf("epic:%d !is:done !is:archived", e.ID))
			n++
		}
	}
	for _, q := range queries {
		capped, err := s.search(ctx, token, q, seen, &stories)
		if err != nil {
			return core.Snapshot{}, err
		}
		if capped {
			complete = false
			break
		}
	}

	if err := s.fillDetails(ctx, token, st, stories); err != nil {
		return core.Snapshot{}, err
	}
	external, err := s.fetchBlockers(ctx, token, seen, &stories)
	if err != nil {
		return core.Snapshot{}, err
	}

	now := time.Now()
	snap := core.Snapshot{Kinds: []string{core.KindStory, core.KindEpic}}
	var maxUpdated time.Time
	linkSeen := map[string]bool{}
	addLink := func(l core.Link) {
		key := l.Src + "|" + l.Dst + "|" + l.Kind
		if linkSeen[key] {
			return
		}
		linkSeen[key] = true
		l.Workspace = ws.ID
		l.Origin = core.OriginProvider
		if l.CreatedAt.IsZero() {
			l.CreatedAt = now
		}
		snap.Links = append(snap.Links, l)
	}
	storyID := func(id int64) string {
		return core.ItemID("shortcut", ws.ID, core.KindStory, strconv.FormatInt(id, 10))
	}
	epicID := func(id int64) string {
		return core.ItemID("shortcut", ws.ID, core.KindEpic, strconv.FormatInt(id, 10))
	}

	referencedEpics := map[int64]bool{}
	for _, sty := range stories {
		it := st.storyItem(sty, now)
		if external[sty.ID] {
			it.Data = withExternal(it.Data)
		}
		snap.Items = append(snap.Items, it)
		if !external[sty.ID] && it.UpdatedAt.After(maxUpdated) { // the cursor follows the search only
			maxUpdated = it.UpdatedAt
		}
		if sty.EpicID != nil {
			referencedEpics[*sty.EpicID] = true
			addLink(core.Link{Src: it.ID, Dst: epicID(*sty.EpicID), Kind: core.LinkEpic, Evidence: "Shortcut epic"})
		}
		if sty.StoryLinks != nil {
			for _, l := range *sty.StoryLinks {
				switch l.Verb {
				case "blocks":
					addLink(core.Link{Src: storyID(l.SubjectID), Dst: storyID(l.ObjectID), Kind: core.LinkBlocks, Evidence: "Shortcut story link: blocks", CreatedAt: parseTime(l.CreatedAt)})
				case "relates to", "duplicates":
					addLink(core.Link{Src: storyID(l.SubjectID), Dst: storyID(l.ObjectID), Kind: core.LinkRelates, Evidence: "Shortcut story link: " + l.Verb})
				}
			}
		}
	}

	for _, e := range epics {
		state := st.epicStates[e.EpicStateID]
		if !referencedEpics[e.ID] && (e.Archived || state.Type == "done") {
			continue
		}
		it := st.epicItem(&e, now)
		snap.Items = append(snap.Items, it)
		if it.UpdatedAt.After(maxUpdated) {
			maxUpdated = it.UpdatedAt
		}
	}

	snap.Full = complete
	snap.Cursor = cursorOf(maxUpdated)
	if snap.Cursor == "" {
		snap.Cursor = cursor
	}
	return snap, nil
}

// search runs one story search following `next` pagination, appending unseen
// stories. It reports whether the global story cap was reached.
func (s *Shortcut) search(ctx context.Context, token, query string, seen map[int64]bool, out *[]*scStory) (bool, error) {
	path := "/search/stories?" + url.Values{"query": {query}, "page_size": {"25"}, "detail": {"full"}}.Encode()
	for path != "" {
		var page struct {
			Data []scStory `json:"data"`
			Next *string   `json:"next"`
		}
		if err := s.get(ctx, token, path, &page); err != nil {
			return false, err
		}
		for i := range page.Data {
			sty := page.Data[i]
			if seen[sty.ID] || sty.Archived {
				continue
			}
			if len(*out) >= shortcutMaxStories {
				return true, nil
			}
			seen[sty.ID] = true
			*out = append(*out, &sty)
		}
		path = ""
		if page.Next != nil && *page.Next != "" && len(page.Data) > 0 {
			next, err := s.nextURL(*page.Next, query)
			if err != nil {
				return false, err
			}
			path = next
		}
	}
	return false, nil
}

// nextURL turns Shortcut's `next` value (normally a path like
// /api/v3/search/stories?query=...&next=TOKEN) into a request URL.
func (s *Shortcut) nextURL(next, query string) (string, error) {
	if strings.HasPrefix(next, "/") || strings.HasPrefix(next, "http") {
		return resolveURL(s.base, next)
	}
	// Bare token.
	return "/search/stories?" + url.Values{"query": {query}, "page_size": {"25"}, "detail": {"full"}, "next": {next}}.Encode(), nil
}

// fetchBlockers fetches stories that block a synced, unfinished story but
// were not synced themselves (another team's work, or not assigned to
// anyone here), so the dashboard can say what the blocker is, who owns it
// and how it is going. They are marked external: shown as blockers only,
// never as the user's own work.
func (s *Shortcut) fetchBlockers(ctx context.Context, token string, seen map[int64]bool, stories *[]*scStory) (map[int64]bool, error) {
	var need []int64
	want := map[int64]bool{}
	for _, sty := range *stories {
		if sty.Completed || sty.StoryLinks == nil {
			continue
		}
		for _, l := range *sty.StoryLinks {
			if l.Verb == "blocks" && l.ObjectID == sty.ID && !seen[l.SubjectID] && !want[l.SubjectID] {
				want[l.SubjectID] = true
				need = append(need, l.SubjectID)
			}
		}
	}
	sort.Slice(need, func(i, j int) bool { return need[i] < need[j] })
	if len(need) > shortcutMaxBlockers {
		need = need[:shortcutMaxBlockers]
	}
	got := make([]*scStory, len(need))
	err := forEach(ctx, len(need), shortcutDetailWorkers, func(ctx context.Context, i int) error {
		var full scStory
		if err := s.get(ctx, token, fmt.Sprintf("/stories/%d", need[i]), &full); err != nil {
			if errors.Is(err, ErrUnauthorized) || ctx.Err() != nil {
				return err
			}
			return nil // deleted or not visible: stays "not synced"
		}
		got[i] = &full
		return nil
	})
	if err != nil {
		return nil, err
	}
	external := map[int64]bool{}
	for _, sty := range got {
		if sty == nil || sty.ID == 0 || seen[sty.ID] {
			continue
		}
		seen[sty.ID] = true
		external[sty.ID] = true
		*stories = append(*stories, sty)
	}
	return external, nil
}

func withExternal(data json.RawMessage) json.RawMessage {
	var d core.StoryData
	_ = json.Unmarshal(data, &d)
	d.External = true
	return mustJSON(d)
}

// fillDetails fetches full stories for non-done search results that lack
// story_links or branches.
func (s *Shortcut) fillDetails(ctx context.Context, token string, st *scSync, stories []*scStory) error {
	var need []*scStory
	for _, sty := range stories {
		if sty.Completed || st.states[sty.WorkflowStateID].Type == "done" {
			continue
		}
		if sty.StoryLinks == nil || sty.Branches == nil {
			need = append(need, sty)
		}
		if len(need) == shortcutMaxDetail {
			break
		}
	}
	return forEach(ctx, len(need), shortcutDetailWorkers, func(ctx context.Context, i int) error {
		var full scStory
		if err := s.get(ctx, token, fmt.Sprintf("/stories/%d", need[i].ID), &full); err != nil {
			if errors.Is(err, ErrUnauthorized) || ctx.Err() != nil {
				return err
			}
			return nil // keep the slim record
		}
		*need[i] = full
		return nil
	})
}

func (st *scSync) owners(ids []string) []string {
	var out []string
	for _, id := range ids {
		if m := st.members[id]; m != "" {
			out = append(out, m)
		}
	}
	return out
}

// normState maps a provider state to a normalised state type. ready/active
// lists override the type; unstarted states not in a non-empty ready list
// are treated as backlog.
func normState(name, typ string, ready, active []string) string {
	switch {
	case core.ContainsFold(active, name):
		return core.StateStarted
	case core.ContainsFold(ready, name):
		return core.StateUnstarted
	}
	switch typ {
	case "started":
		return core.StateStarted
	case "done":
		return core.StateDone
	case "unstarted":
		if len(ready) > 0 {
			return core.StateBacklog
		}
		return core.StateUnstarted
	}
	return core.StateUnknown
}

func priorityRank(name string) int {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "highest":
		return 1
	case "high":
		return 2
	case "medium":
		return 3
	case "low":
		return 4
	}
	return 0
}

func (st *scSync) storyItem(sty *scStory, now time.Time) core.Item {
	native := strconv.FormatInt(sty.ID, 10)
	state := st.states[sty.WorkflowStateID]
	d := core.StoryData{
		Blocked:     sty.Blocked,
		Blocker:     sty.Blocker,
		StoryType:   sty.StoryType,
		Description: Truncate(sty.Description, descLimit),
	}
	if sty.EpicID != nil {
		d.EpicID = strconv.FormatInt(*sty.EpicID, 10)
	}
	// The latest comment says how a blocker is going without opening it.
	var last *scComment
	for i := range sty.Comments {
		c := &sty.Comments[i]
		if !c.Deleted && strings.TrimSpace(c.Text) != "" && (last == nil || c.CreatedAt > last.CreatedAt) {
			last = c
		}
	}
	if last != nil {
		d.LatestComment = Truncate(strings.Join(strings.Fields(last.Text), " "), 200)
		d.LatestCommentBy = st.members[last.AuthorID]
		d.LatestCommentAt = parseTime(last.CreatedAt)
	}
	if sty.WorkflowID != 0 {
		d.WorkflowID = strconv.FormatInt(sty.WorkflowID, 10)
	}
	if sty.Estimate != nil {
		d.Estimate = *sty.Estimate
	}
	for _, l := range sty.Labels {
		d.Labels = append(d.Labels, l.Name)
	}
	branches := map[string]bool{}
	addBranch := func(b string) {
		if b != "" && !branches[b] {
			branches[b] = true
			d.Branches = append(d.Branches, b)
		}
	}
	if sty.Branches != nil {
		for _, b := range *sty.Branches {
			addBranch(b.Name)
		}
	}
	if sty.PullRequests != nil {
		for _, p := range *sty.PullRequests {
			addBranch(p.BranchName)
		}
	}
	prio := 0
	if st.priorityFld != "" {
		for _, cf := range sty.CustomFields {
			if cf.FieldID != st.priorityFld {
				continue
			}
			name := cf.Value
			if name == "" {
				name = st.priorityVal[cf.ValueID]
			}
			d.PriorityName = name
			prio = priorityRank(name)
		}
	}
	stateType := normState(state.Name, state.Type, st.ws.Shortcut.ReadyStates, st.ws.Shortcut.ActiveStates)
	if state.Name == "" && sty.Completed {
		stateType = core.StateDone
	}
	return core.Item{
		ID:        core.ItemID("shortcut", st.ws.ID, core.KindStory, native),
		Workspace: st.ws.ID,
		Provider:  "shortcut",
		Kind:      core.KindStory,
		NativeID:  native,
		Ref:       "sc-" + native,
		Title:     sty.Name,
		State:     state.Name,
		StateType: stateType,
		Owners:    st.owners(sty.OwnerIDs),
		URL:       sty.AppURL,
		Priority:  prio,
		UpdatedAt: parseTime(sty.UpdatedAt),
		Data:      mustJSON(d),
		SyncedAt:  now,
	}
}

func (st *scSync) epicItem(e *scEpic, now time.Time) core.Item {
	native := strconv.FormatInt(e.ID, 10)
	state, ok := st.epicStates[e.EpicStateID]
	if !ok {
		// Legacy field: "to do" | "in progress" | "done".
		state = scState{Name: e.State, Type: map[string]string{"to do": "unstarted", "in progress": "started", "done": "done"}[e.State]}
	}
	d := core.ProjectData{
		Status:     state.Name,
		StoryCount: e.Stats.NumStoriesTotal,
		DoneCount:  e.Stats.NumStoriesDone,
	}
	if e.Deadline != nil {
		d.TargetDate = *e.Deadline
		if t := parseTime(*e.Deadline); !t.IsZero() {
			d.TargetDate = t.Format("2006-01-02")
		}
	}
	return core.Item{
		ID:        core.ItemID("shortcut", st.ws.ID, core.KindEpic, native),
		Workspace: st.ws.ID,
		Provider:  "shortcut",
		Kind:      core.KindEpic,
		NativeID:  native,
		Ref:       "epic-" + native,
		Title:     e.Name,
		State:     state.Name,
		StateType: normState(state.Name, state.Type, st.ws.Shortcut.EpicStates, nil),
		Owners:    st.owners(e.OwnerIDs),
		URL:       e.AppURL,
		UpdatedAt: parseTime(e.UpdatedAt),
		Data:      mustJSON(d),
		SyncedAt:  now,
	}
}
