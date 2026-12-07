package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

// DemoScale sets fixture sizes per workspace.
type DemoScale struct {
	Stories, Epics, Projects, PRs int
}

// BenchScale is the reproducible benchmark fixture: 1,000 tickets,
// 100 projects (50 epics + 50 Notion records), 250 PRs (per workspace set).
var BenchScale = DemoScale{Stories: 1000, Epics: 50, Projects: 50, PRs: 250}

// DemoFailures lets the demo simulate an unauthorised/failed connector.
var DemoFailures = struct {
	sync.Mutex
	M map[string]bool // "workspace/provider" -> fail
}{M: map[string]bool{}}

// Demo returns a connector that serves deterministic fixtures for provider
// ("shortcut" | "github" | "notion").
func Demo(provider string, scale func(ws string) DemoScale) Connector {
	return &demo{provider: provider, scale: scale}
}

type demo struct {
	provider string
	scale    func(ws string) DemoScale
}

func (d *demo) Name() string { return d.provider }

func (d *demo) Sync(ctx context.Context, ws core.Workspace, _ string, _ string) (core.Snapshot, error) {
	DemoFailures.Lock()
	fail := DemoFailures.M[ws.ID+"/"+d.provider]
	DemoFailures.Unlock()
	if fail {
		return core.Snapshot{}, fmt.Errorf("demo: simulated failure: %w", ErrUnauthorized)
	}
	data := demoData(ws, d.scale(ws.ID))
	var snap core.Snapshot
	snap.Full = true
	for _, it := range data.items {
		if it.Provider == d.provider {
			if !applyDemoEdit(&it) {
				continue
			}
			it.SyncedAt = time.Now()
			snap.Items = append(snap.Items, it)
		}
	}
	for _, l := range data.links {
		if strings.HasPrefix(l.Src, d.provider+":") {
			snap.Links = append(snap.Links, l)
		}
	}
	switch d.provider {
	case "shortcut":
		snap.Kinds = []string{core.KindStory, core.KindEpic}
	case "github":
		snap.Kinds = []string{core.KindPR}
	case "notion":
		snap.Kinds = []string{core.KindProject}
	}
	return snap, ctx.Err()
}

type fixture struct {
	items []core.Item
	links []core.Link
}

var (
	fixMu    sync.Mutex
	fixCache = map[string]fixture{}
)

var demoPeople = []string{"egmacke", "priya", "sam", "lena", "tomasz", "aiko"}
var demoWords = []string{"webhook", "billing", "search", "onboarding", "SSO", "export", "audit log", "reports", "notifications", "cache",
	"rate limiter", "importer", "editor", "analytics", "permissions", "mobile nav", "invoices", "queue", "scheduler", "uploads"}
var demoVerbs = []string{"Retry", "Fix", "Add", "Refactor", "Speed up", "Harden", "Document", "Migrate", "Polish", "Paginate"}

func demoData(ws core.Workspace, sc DemoScale) fixture {
	key := fmt.Sprintf("%s/%v", ws.ID, sc)
	fixMu.Lock()
	defer fixMu.Unlock()
	if f, ok := fixCache[key]; ok {
		return f
	}
	f := genFixture(ws, sc)
	fixCache[key] = f
	return f
}

func mustData(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

func genFixture(ws core.Workspace, sc DemoScale) fixture {
	seed := int64(0)
	for _, c := range ws.ID {
		seed = seed*31 + int64(c)
	}
	r := rand.New(rand.NewSource(seed))
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	now := time.Now()
	me := ws.Shortcut.Owner
	if me == "" {
		me = "egmacke"
	}
	repo := "SynapLearning/synap"
	if len(ws.GitHub.Repos) > 0 {
		repo = ws.GitHub.Repos[0]
	}
	repoName := repo[strings.Index(repo, "/")+1:]
	org := strings.Split(repo, "/")[0]
	offset := 1000
	if ws.ID != "synap-demo" {
		offset = 5000
	}
	var f fixture
	sid := func(n int) string { return core.ItemID("shortcut", ws.ID, core.KindStory, fmt.Sprint(n)) }
	eid := func(n int) string { return core.ItemID("shortcut", ws.ID, core.KindEpic, fmt.Sprint(n)) }
	title := func() string {
		return demoVerbs[r.Intn(len(demoVerbs))] + " " + demoWords[r.Intn(len(demoWords))] + " " + []string{"flow", "API", "UI", "job", "tests", "edge cases"}[r.Intn(6)]
	}

	// Epics.
	epicStates := []string{"In Progress", "In Progress", "To Do", "To Do", "Backlog"}
	for i := 0; i < sc.Epics; i++ {
		n := offset/10 + i
		st := epicStates[i%len(epicStates)]
		stype := map[string]string{"In Progress": core.StateStarted, "To Do": core.StateUnstarted, "Backlog": core.StateBacklog}[st]
		f.items = append(f.items, core.Item{ID: eid(n), Workspace: ws.ID, Provider: "shortcut", Kind: core.KindEpic, NativeID: fmt.Sprint(n),
			Ref: fmt.Sprintf("epic-%d", n), Title: strings.Title(demoWords[i%len(demoWords)]) + " " + []string{"revamp", "v2", "hardening", "launch"}[i%4],
			State: st, StateType: stype, Owners: []string{demoPeople[i%len(demoPeople)]}, URL: fmt.Sprintf("https://app.shortcut.com/demo/epic/%d", n),
			Priority: 1 + i%4, UpdatedAt: base.Add(-time.Duration(i) * 7 * time.Hour),
			Data: mustData(core.ProjectData{Status: st, StoryCount: 8 + i%9, DoneCount: i % 8, TargetDate: base.AddDate(0, 0, 7+i*3).Format("2006-01-02")})})
	}
	// Stories.
	states := []struct{ name, typ string }{{"In Development", core.StateStarted}, {"In Review", core.StateStarted}, {"Ready for Development", core.StateUnstarted},
		{"Ready for Development", core.StateUnstarted}, {"Backlog", core.StateBacklog}, {"Done", core.StateDone}}
	prioNames := []string{"", "Highest", "High", "Medium", "Low"}
	for i := 0; i < sc.Stories; i++ {
		n := offset + i
		st := states[r.Intn(len(states))]
		owner := me
		if r.Intn(3) == 0 {
			owner = demoPeople[1+r.Intn(len(demoPeople)-1)]
		}
		var owners []string
		if r.Intn(9) > 0 || st.typ == core.StateStarted {
			owners = []string{owner}
		}
		epic := ""
		if sc.Epics > 0 && r.Intn(5) > 0 {
			epic = fmt.Sprint(offset/10 + r.Intn(sc.Epics))
		}
		p := r.Intn(5)
		sd := core.StoryData{EpicID: epic, StoryType: []string{"feature", "bug", "chore"}[r.Intn(3)], Estimate: 1 + r.Intn(5), PriorityName: prioNames[p],
			Labels: []string{[]string{"backend", "frontend", "infra"}[r.Intn(3)]}}
		it := core.Item{ID: sid(n), Workspace: ws.ID, Provider: "shortcut", Kind: core.KindStory, NativeID: fmt.Sprint(n), Ref: fmt.Sprintf("sc-%d", n),
			Title: title(), State: st.name, StateType: st.typ, Owners: owners, URL: fmt.Sprintf("https://app.shortcut.com/demo/story/%d", n),
			Priority: p, UpdatedAt: base.Add(-time.Duration(r.Intn(400)) * time.Hour)}
		if st.typ == core.StateStarted {
			sd.Branches = []string{fmt.Sprintf("%s/sc-%d-%s", owner, n, strings.ReplaceAll(strings.ToLower(demoWords[i%len(demoWords)]), " ", "-"))}
			it.Activity = []string{"moved to " + st.name, "PR updated", "comment from " + demoPeople[r.Intn(len(demoPeople))]}[r.Intn(3)]
			it.UpdatedAt = now.Add(-time.Duration(r.Intn(72)) * time.Hour)
		}
		it.Data = mustData(sd)
		f.items = append(f.items, it)
		if epic != "" {
			f.links = append(f.links, core.Link{Workspace: ws.ID, Src: it.ID, Dst: eid(atoi(epic)), Kind: core.LinkEpic, Origin: core.OriginProvider, Evidence: "Shortcut epic"})
		}
	}
	// Notion projects.
	nStates := []struct{ name, typ string }{{"Active", core.StateStarted}, {"Next", core.StateUnstarted}, {"Next", core.StateUnstarted}, {"Planning", core.StateBacklog}, {"Done", core.StateDone}}
	for i := 0; i < sc.Projects; i++ {
		st := nStates[i%len(nStates)]
		native := fmt.Sprintf("%08x-demo-%04d", seed&0xffffffff, i)
		id := core.ItemID("notion", ws.ID, core.KindProject, native)
		fields := map[string]string{"Status": st.name, "Owner": demoPeople[i%len(demoPeople)], "Priority": fmt.Sprintf("P%d", i%4)}
		f.items = append(f.items, core.Item{ID: id, Workspace: ws.ID, Provider: "notion", Kind: core.KindProject, NativeID: native, Ref: "notion",
			Title: strings.Title(demoWords[(i*7)%len(demoWords)]) + " " + []string{"programme", "initiative", "research", "rollout"}[i%4],
			State: st.name, StateType: st.typ, Owners: []string{demoPeople[i%len(demoPeople)]}, URL: "https://www.notion.so/demo/" + native,
			Priority: 1 + i%4, UpdatedAt: base.Add(-time.Duration(i*5) * time.Hour),
			Data: mustData(core.ProjectData{Source: "demo-projects", Status: st.name, Fields: fields, TargetDate: base.AddDate(0, 1, i).Format("2006-01-02")})})
		// Half of the Notion projects map to a Shortcut epic explicitly.
		if sc.Epics > 0 && i%2 == 0 && i/2 < sc.Epics {
			f.links = append(f.links, core.Link{Workspace: ws.ID, Src: id, Dst: eid(offset/10 + i/2), Kind: core.LinkProject, Origin: core.OriginProvider, Evidence: "Notion property Shortcut Epic"})
		}
	}
	// Pull requests: reference started stories via branch names.
	var started []core.Item
	for _, it := range f.items {
		if it.Kind == core.KindStory && it.StateType == core.StateStarted {
			started = append(started, it)
		}
	}
	prNum := 400
	addPR := func(story *core.Item, pd core.PRData, title string, upd time.Time) core.Item {
		prNum++
		pd.Repo, pd.Number, pd.DefaultBranch = repo, prNum, "main"
		if pd.BaseRef == "" {
			pd.BaseRef = "main"
		}
		if pd.HeadSHA == "" {
			pd.HeadSHA = fmt.Sprintf("%016x%016x%08x", r.Uint64(), r.Uint64(), r.Uint32())
		}
		if pd.Checks.SHA == "" {
			pd.Checks.SHA = pd.HeadSHA
		}
		state := "open"
		if pd.Draft {
			state = "draft"
		}
		it := core.Item{ID: core.ItemID("github", ws.ID, core.KindPR, fmt.Sprintf("%s#%d", repo, prNum)), Workspace: ws.ID, Provider: "github", Kind: core.KindPR,
			NativeID: fmt.Sprintf("%s#%d", repo, prNum), Ref: fmt.Sprintf("%s#%d", repoName, prNum), Title: title, State: state, StateType: core.StateStarted,
			Owners: []string{pd.Author}, URL: fmt.Sprintf("https://github.com/%s/%s/pull/%d", org, repoName, prNum), UpdatedAt: upd, Data: mustData(pd)}
		f.items = append(f.items, it)
		return it
	}
	// Acceptance scenario: blocked story with multiple (stacked) PRs.
	if ws.ID == "synap-demo" && sc.Stories > 42 {
		blocked := findItem(f.items, sid(offset+42))
		blocker := findItem(f.items, sid(offset+30))
		blocked.Title, blocked.State, blocked.StateType, blocked.Owners = "Retry webhook delivery with backoff", "In Development", core.StateStarted, []string{me}
		blocked.Activity, blocked.UpdatedAt, blocked.Priority = "review requested on stacked PR", now.Add(-40*time.Minute), 1
		var sd core.StoryData
		_ = json.Unmarshal(blocked.Data, &sd)
		sd.Branches = []string{me + "/sc-1042-retry-webhooks", me + "/sc-1042-retry-webhooks-ui"}
		sd.Blocked = true
		blocked.Data = mustData(sd)
		blocker.Title, blocker.State, blocker.StateType, blocker.Owners = "Webhook signing secrets rotation", "In Review", core.StateStarted, []string{"priya"}
		f.links = append(f.links, core.Link{Workspace: ws.ID, Src: blocker.ID, Dst: blocked.ID, Kind: core.LinkBlocks, Origin: core.OriginProvider, Evidence: "Shortcut story link: blocks"})
		addPR(blocked, core.PRData{Author: me, HeadRef: me + "/sc-1042-retry-webhooks", ReviewDecision: "REVIEW_REQUIRED", MergeableState: "unstable",
			RequestedReviewers: []string{"sam"}, Checks: core.Checks{Total: 9, Passed: 7, Failed: 2, Failing: []string{"test (integration)", "lint"}}},
			"sc-1042: retry webhook delivery with exponential backoff", now.Add(-50*time.Minute))
		addPR(blocked, core.PRData{Author: me, HeadRef: me + "/sc-1042-retry-webhooks-ui", BaseRef: me + "/sc-1042-retry-webhooks", ReviewDecision: "CHANGES_REQUESTED",
			Reviews: []core.Review{{User: "sam", State: "CHANGES_REQUESTED", At: now.Add(-3 * time.Hour)}}, MergeableState: "clean",
			Checks: core.Checks{Total: 9, Passed: 9}}, "sc-1042: surface retry state in delivery log UI", now.Add(-3*time.Hour))
		// Review requested from me on someone else's PR.
		addPR(nil, core.PRData{Author: "priya", HeadRef: "priya/sc-1030-secret-rotation", RequestedReviewers: []string{me}, MergeableState: "clean",
			Checks: core.Checks{Total: 9, Passed: 9}}, "sc-1030 rotate webhook signing secrets", now.Add(-2*time.Hour))
	}
	// Blockers in the first epic: a chain inside the epic (A blocks B
	// blocks C) and a story from another team blocking a fourth.
	{
		byEpic := map[string][]*core.Item{}
		epic := ""
		for i := range f.items {
			it := &f.items[i]
			if it.Kind != core.KindStory || (it.StateType != core.StateStarted && it.StateType != core.StateUnstarted) {
				continue
			}
			var sd core.StoryData
			_ = json.Unmarshal(it.Data, &sd)
			if sd.EpicID != "" && !sd.Blocked {
				byEpic[sd.EpicID] = append(byEpic[sd.EpicID], it)
				if l := len(byEpic[sd.EpicID]); l > len(byEpic[epic]) || (l == len(byEpic[epic]) && sd.EpicID < epic) {
					epic = sd.EpicID
				}
			}
		}
		open := byEpic[epic]
		block := func(src, dst *core.Item, ago time.Duration) {
			var sd core.StoryData
			_ = json.Unmarshal(dst.Data, &sd)
			sd.Blocked = true
			dst.Data = mustData(sd)
			f.links = append(f.links, core.Link{Workspace: ws.ID, Src: src.ID, Dst: dst.ID, Kind: core.LinkBlocks, Origin: core.OriginProvider,
				Evidence: "Shortcut story link: blocks", CreatedAt: now.Add(-ago)})
		}
		if len(open) >= 4 {
			block(open[1], open[2], 26*time.Hour)
			block(open[2], open[3], 5*time.Hour)
			n := offset + 900
			ext := core.Item{ID: sid(n), Workspace: ws.ID, Provider: "shortcut", Kind: core.KindStory, NativeID: fmt.Sprint(n), Ref: fmt.Sprintf("sc-%d", n),
				Title: "Fraud rules API", State: "In Review", StateType: core.StateStarted, Owners: []string{demoPeople[2]},
				URL: fmt.Sprintf("https://app.shortcut.com/demo/story/%d", n), UpdatedAt: now.Add(-4 * time.Hour),
				Data: mustData(core.StoryData{External: true, StoryType: "feature", LatestComment: "PR approved; deploying Thursday after the risk review.",
					LatestCommentBy: demoPeople[2], LatestCommentAt: now.Add(-4 * time.Hour)})}
			block(&ext, open[0], 72*time.Hour) // before the append moves f.items
			f.items = append(f.items, ext)
		}
	}
	kinds := []core.PRData{
		{MergeableState: "dirty", Checks: core.Checks{Total: 6, Passed: 6}},
		{Checks: core.Checks{Total: 8, Passed: 6, Failed: 2, Failing: []string{"build", "unit"}}},
		{Draft: true, Checks: core.Checks{Total: 8, Passed: 3, Pending: 5}},
		{Reviews: []core.Review{{User: "lena", State: "APPROVED"}}, MergeableState: "clean", Checks: core.Checks{Total: 8, Passed: 8}},
		{RequestedReviewers: []string{"tomasz"}, MergeableState: "clean", Checks: core.Checks{Total: 8, Passed: 8}},
		{MergeableState: "clean", Checks: core.Checks{Total: 8, Passed: 8}},
	}
	for len(f.items) > 0 && countKind(f.items, core.KindPR) < sc.PRs {
		i := countKind(f.items, core.KindPR)
		pd := kinds[i%len(kinds)]
		var it *core.Item
		if len(started) > 0 && i < len(started)*2 {
			s := started[i%len(started)]
			it = &s
		}
		if it == nil {
			pd.Author = demoPeople[r.Intn(len(demoPeople))]
			pd.HeadRef = fmt.Sprintf("%s/misc-%d", pd.Author, i)
			addPR(nil, pd, title(), now.Add(-time.Duration(r.Intn(300))*time.Hour))
			continue
		}
		var sd core.StoryData
		_ = json.Unmarshal(it.Data, &sd)
		pd.Author = it.Owners[0]
		pd.HeadRef = sd.Branches[0]
		if i >= len(started) {
			pd.HeadRef += "-part2"
		}
		addPR(it, pd, fmt.Sprintf("%s: %s", it.Ref, strings.ToLower(it.Title)), it.UpdatedAt)
	}
	// Stacked-on links for PRs whose base is another PR's head.
	heads := map[string]string{}
	for _, it := range f.items {
		if it.Kind == core.KindPR {
			var pd core.PRData
			_ = json.Unmarshal(it.Data, &pd)
			heads[pd.HeadRef] = it.ID
		}
	}
	for _, it := range f.items {
		if it.Kind == core.KindPR {
			var pd core.PRData
			_ = json.Unmarshal(it.Data, &pd)
			if base, ok := heads[pd.BaseRef]; ok && pd.BaseRef != pd.DefaultBranch {
				f.links = append(f.links, core.Link{Workspace: ws.ID, Src: it.ID, Dst: base, Kind: core.LinkStackedOn, Origin: core.OriginProvider, Evidence: "base branch " + pd.BaseRef})
			}
		}
	}
	return f
}

func findItem(items []core.Item, id string) *core.Item {
	for i := range items {
		if items[i].ID == id {
			return &items[i]
		}
	}
	return &core.Item{}
}

func countKind(items []core.Item, kind string) int {
	n := 0
	for _, it := range items {
		if it.Kind == kind {
			n++
		}
	}
	return n
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		n = n*10 + int(c-'0')
	}
	return n
}

// IsUnauthorized reports whether err means credentials were rejected.
func IsUnauthorized(err error) bool { return errors.Is(err, ErrUnauthorized) }
