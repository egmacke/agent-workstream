package core

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Actor attributes an action to me, another person, or an unknown owner.
type Actor struct {
	Who   string   `json:"who"` // me | other | unknown
	Names []string `json:"names,omitempty"`
}

// Action is a next required action derived from evidence.
type Action struct {
	Code     string `json:"code"` // blocked, open_pr, request_review, respond_changes, fix_ci, resolve_conflicts, ready_to_merge, ...
	Label    string `json:"label"`
	Actor    Actor  `json:"actor"`
	Evidence string `json:"evidence"`
	URL      string `json:"url,omitempty"`
	Basis    string `json:"basis"` // confirmed | inferred | stale
	rank     int
}

// Me resolves "me" for a workspace across providers.
type Me struct {
	Shortcut map[string]bool
	GitHub   map[string]bool
	Notion   map[string]bool
}

func MeFor(ws Workspace) Me {
	m := Me{Shortcut: map[string]bool{}, GitHub: map[string]bool{}, Notion: map[string]bool{}}
	add := func(set map[string]bool, v string) {
		if v != "" {
			set[strings.ToLower(v)] = true
		}
	}
	add(m.Shortcut, ws.Shortcut.Owner)
	add(m.GitHub, ws.GitHub.Login)
	for _, id := range ws.Identities {
		if id.Me {
			add(m.Shortcut, id.Shortcut)
			add(m.GitHub, id.GitHub)
			add(m.Notion, id.Notion)
		}
	}
	return m
}

func (m Me) Is(provider, name string) bool {
	n := strings.ToLower(name)
	switch provider {
	case "shortcut", "demo":
		return m.Shortcut[n] || (provider == "demo" && m.GitHub[n])
	case "github":
		return m.GitHub[n]
	case "notion":
		return m.Notion[n]
	}
	return false
}

func (m Me) Attribute(provider string, names []string) Actor {
	if len(names) == 0 {
		return Actor{Who: "unknown"}
	}
	for _, n := range names {
		if m.Is(provider, n) {
			return Actor{Who: "me", Names: names}
		}
	}
	return Actor{Who: "other", Names: names}
}

// ---- reference resolution ----

var storyRefRE = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:sc|ch|story)[-_/ ]?(\d{2,7})(?:[^0-9]|$)`)

// StoryRefs extracts candidate Shortcut story numbers from free text.
func StoryRefs(texts ...string) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range texts {
		for _, m := range storyRefRE.FindAllStringSubmatch(t, -1) {
			if !seen[m[1]] {
				seen[m[1]] = true
				out = append(out, m[1])
			}
		}
	}
	return out
}

// ResolveLinks derives story<->PR links from explicit Shortcut branch data
// and verified story references in branch names and PR titles/bodies.
// Ambiguous matches become suggestions.
func ResolveLinks(ws string, items []Item) []Link {
	stories := map[string]Item{} // native id -> story
	branchToStory := map[string][]string{}
	for _, it := range items {
		if it.Kind != KindStory {
			continue
		}
		stories[it.NativeID] = it
		var sd StoryData
		_ = json.Unmarshal(it.Data, &sd)
		for _, b := range sd.Branches {
			branchToStory[b] = append(branchToStory[b], it.ID)
		}
	}
	var out []Link
	for _, it := range items {
		if it.Kind != KindPR {
			continue
		}
		var pd PRData
		_ = json.Unmarshal(it.Data, &pd)
		if ids := branchToStory[pd.HeadRef]; len(ids) == 1 {
			out = append(out, Link{Workspace: ws, Src: ids[0], Dst: it.ID, Kind: LinkPR, Origin: OriginReference, Evidence: "Shortcut branch " + pd.HeadRef})
			continue
		}
		// Branch refs are strong; title refs next; body refs weakest.
		branchRefs := verified(StoryRefs(pd.HeadRef), stories)
		titleRefs := verified(StoryRefs(it.Title), stories)
		bodyRefs := verified(StoryRefs(pd.Body), stories)
		var refs []string
		var where string
		switch {
		case len(branchRefs) > 0:
			refs, where = branchRefs, "branch "+pd.HeadRef
		case len(titleRefs) > 0:
			refs, where = titleRefs, "PR title"
		default:
			refs, where = bodyRefs, "PR description"
		}
		origin := OriginReference
		if len(refs) > 1 || (where == "PR description" && len(refs) > 0) {
			origin = OriginSuggested
		}
		for _, r := range refs {
			out = append(out, Link{Workspace: ws, Src: stories[r].ID, Dst: it.ID, Kind: LinkPR, Origin: origin, Evidence: "sc-" + r + " in " + where})
		}
	}
	return out
}

func verified(refs []string, stories map[string]Item) []string {
	var out []string
	for _, r := range refs {
		if _, ok := stories[r]; ok {
			out = append(out, r)
		}
	}
	return out
}

// ---- next action ----

// PRAction derives the next action for one open PR.
func PRAction(pr Item, me Me, basis string) Action {
	var pd PRData
	_ = json.Unmarshal(pr.Data, &pd)
	author := me.Attribute("github", []string{pd.Author})
	a := Action{URL: pr.URL, Basis: basis, Actor: author}
	approvals := 0
	var changers []string
	for _, r := range pd.Reviews {
		switch r.State {
		case "APPROVED":
			approvals++
		case "CHANGES_REQUESTED":
			changers = append(changers, r.User)
		}
	}
	required := pd.RequiredApprovals
	if required == 0 {
		required = 1
	}
	headNote := ""
	if pd.Checks.SHA != "" && pd.HeadSHA != "" && pd.Checks.SHA != pd.HeadSHA {
		headNote = " (checks from older commit)"
		a.Basis = Stale
	}
	switch {
	case pd.Merged:
		a.Code, a.Label, a.rank, a.Actor = "merged", "Merged", 90, Actor{Who: "unknown"}
	case pd.MergeableState == "dirty":
		a.Code, a.Label, a.rank = "resolve_conflicts", "Resolve merge conflicts", 10
		a.Evidence = fmt.Sprintf("%s has conflicts with %s", pd.HeadRef, pd.BaseRef)
	case pd.Checks.Failed > 0:
		a.Code, a.Label, a.rank = "fix_ci", "Fix CI", 20
		a.Evidence = fmt.Sprintf("%d failing check(s) on %s%s: %s", pd.Checks.Failed, short(pd.HeadSHA), headNote, strings.Join(firstN(pd.Checks.Failing, 3), ", "))
		if pd.Checks.URL != "" {
			a.URL = pd.Checks.URL
		}
	case len(changers) > 0:
		a.Code, a.Label, a.rank = "respond_changes", "Respond to change requests", 30
		a.Evidence = "Changes requested by " + strings.Join(changers, ", ")
	case pd.Draft:
		a.Code, a.Label, a.rank = "mark_ready", "Mark ready for review", 50
		a.Evidence = "PR is a draft"
	case approvals >= required && pd.Checks.Pending > 0:
		a.Code, a.Label, a.rank, a.Actor = "wait_ci", "Waiting for CI", 70, Actor{Who: "unknown", Names: []string{"CI"}}
		a.Evidence = fmt.Sprintf("Approved; %d check(s) pending", pd.Checks.Pending)
	case approvals >= required && pd.MergeableState == "blocked":
		a.Code, a.Label, a.rank, a.Actor = "merge_blocked", "Merge blocked by branch rules", 45, Actor{Who: "unknown"}
		a.Evidence = "Approved but mergeable_state=blocked"
	case approvals >= required:
		a.Code, a.Label, a.rank = "ready_to_merge", "Ready to merge", 60
		a.Evidence = fmt.Sprintf("%d approval(s), checks passing", approvals)
	case len(pd.RequestedReviewers) > 0:
		rev := me.Attribute("github", pd.RequestedReviewers)
		if rev.Who == "me" {
			a.Code, a.Label, a.rank, a.Actor = "review_requested", "Review requested from you", 15, Actor{Who: "me", Names: pd.RequestedReviewers}
		} else {
			a.Code, a.Label, a.rank, a.Actor = "await_review", "Awaiting review", 65, rev
		}
		a.Evidence = "Requested: " + strings.Join(pd.RequestedReviewers, ", ")
	default:
		a.Code, a.Label, a.rank = "request_review", "Request a review", 40
		a.Evidence = fmt.Sprintf("No reviewer requested; %d/%d approvals", approvals, required)
	}
	if pd.BaseRef != "" && pd.DefaultBranch != "" && pd.BaseRef != pd.DefaultBranch {
		a.Evidence += " · stacked on " + pd.BaseRef
	}
	return a
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func firstN(s []string, n int) []string {
	if len(s) > n {
		return append(s[:n:n], fmt.Sprintf("+%d more", len(s)-n))
	}
	return s
}

// StoryAction derives the ticket's next required action.
func StoryAction(story Item, blockers []Item, prs []Item, prBasis map[string]string, me Me, basis string) Action {
	var sd StoryData
	_ = json.Unmarshal(story.Data, &sd)
	owner := me.Attribute("shortcut", story.Owners)
	if story.StateType == StateDone || story.StateType == StateCancelled {
		return Action{Code: "done", Label: "Done", Actor: Actor{Who: "unknown"}, Basis: basis}
	}
	var open []Item
	for _, b := range blockers {
		if b.StateType != StateDone && b.StateType != StateCancelled {
			open = append(open, b)
		}
	}
	if len(open) > 0 {
		b := open[0]
		names := []string{}
		for _, o := range open {
			names = append(names, o.Ref)
		}
		return Action{Code: "blocked", Label: "Blocked by " + strings.Join(names, ", "), Actor: me.Attribute("shortcut", b.Owners),
			Evidence: fmt.Sprintf("%s “%s” is %s", b.Ref, b.Title, b.State), URL: b.URL, Basis: basis, rank: 0}
	}
	if sd.Blocked {
		return Action{Code: "blocked", Label: "Marked blocked", Actor: owner, Evidence: "Story flagged blocked in Shortcut; no blocking story linked", URL: story.URL, Basis: basis}
	}
	var best *Action
	for _, pr := range prs {
		var pd PRData
		_ = json.Unmarshal(pr.Data, &pd)
		if pd.Merged {
			continue
		}
		b := prBasis[pr.ID]
		if b == "" {
			b = basis
		}
		a := PRAction(pr, me, b)
		a.Label = a.Label + " · " + pr.Ref
		if best == nil || a.rank < best.rank {
			aa := a
			best = &aa
		}
	}
	if best != nil {
		return *best
	}
	if story.StateType == StateStarted {
		return Action{Code: "open_pr", Label: "Open a PR", Actor: owner, Evidence: "In progress with no linked open PR", URL: story.URL, Basis: Inferred}
	}
	return Action{Code: "start", Label: "Start work", Actor: owner, Evidence: "Ready: " + story.State, URL: story.URL, Basis: basis}
}

// ---- queue ordering ----

// QueueEntry mirrors the store's queue preferences.
type QueuePref struct {
	Rank          *float64
	Pinned        bool
	DeferredUntil time.Time
}

// SeedScore ranks ready work: priority, then my ownership, then recency.
func SeedLess(a, b Item, me Me) bool {
	pa, pb := prio(a.Priority), prio(b.Priority)
	if pa != pb {
		return pa < pb
	}
	ma, mb := ownRank(a, me), ownRank(b, me)
	if ma != mb {
		return ma < mb
	}
	if !a.UpdatedAt.Equal(b.UpdatedAt) {
		return a.UpdatedAt.After(b.UpdatedAt)
	}
	return a.ID < b.ID
}

func prio(p int) int {
	if p <= 0 {
		return 99
	}
	return p
}

func ownRank(it Item, me Me) int {
	if len(it.Owners) == 0 {
		return 1
	}
	for _, o := range it.Owners {
		if me.Is(it.Provider, o) {
			return 0
		}
	}
	return 2
}

// OrderQueue sorts items: pinned first, then user rank, then seed order.
// Deferred items (until > now) are returned separately.
func OrderQueue(items []Item, prefs map[string]QueuePref, me Me, now time.Time) (ordered, deferred []Item) {
	for _, it := range items {
		if p, ok := prefs[it.ID]; ok && p.DeferredUntil.After(now) {
			deferred = append(deferred, it)
		} else {
			ordered = append(ordered, it)
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		pa, pb := prefs[a.ID], prefs[b.ID]
		if pa.Pinned != pb.Pinned {
			return pa.Pinned
		}
		if pa.Rank != nil && pb.Rank != nil && *pa.Rank != *pb.Rank {
			return *pa.Rank < *pb.Rank
		}
		if (pa.Rank != nil) != (pb.Rank != nil) {
			return pa.Rank != nil
		}
		return SeedLess(a, b, me)
	})
	sort.SliceStable(deferred, func(i, j int) bool {
		return prefs[deferred[i].ID].DeferredUntil.Before(prefs[deferred[j].ID].DeferredUntil)
	})
	return
}
