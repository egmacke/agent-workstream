package core

import (
	"encoding/json"
	"testing"
	"time"
)

func raw(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

func TestStoryRefs(t *testing.T) {
	cases := map[string][]string{
		"egmacke/sc-1234-fix-thing": {"1234"},
		"SC-99 and sc_100":          {"99", "100"},
		"feature/story/4567":        {"4567"},
		"no refs here, v1.2.3":      nil,
		"discuss-1234":              nil,
	}
	for in, want := range cases {
		got := StoryRefs(in)
		if len(got) != len(want) {
			t.Errorf("%q: got %v want %v", in, got, want)
			continue
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("%q: got %v want %v", in, got, want)
			}
		}
	}
}

func TestResolveLinks(t *testing.T) {
	ws := "w"
	story := func(n string) Item {
		return Item{ID: ItemID("shortcut", ws, KindStory, n), Kind: KindStory, NativeID: n, Data: raw(StoryData{})}
	}
	pr := func(n, head, title, body string) Item {
		return Item{ID: ItemID("github", ws, KindPR, n), Kind: KindPR, Title: title, Data: raw(PRData{HeadRef: head, Body: body})}
	}
	items := []Item{story("10"), story("11"),
		pr("a", "me/sc-10-x", "", ""),            // branch -> reference
		pr("b", "misc", "sc-11: thing", ""),      // title -> reference
		pr("c", "misc2", "", "relates to sc-10"), // body only -> suggested
		pr("d", "me/sc-10-and-sc-11", "", ""),    // ambiguous -> suggested x2
		pr("e", "me/sc-999-unknown", "", ""),     // unverified -> none
	}
	links := ResolveLinks(ws, items)
	got := map[string]string{}
	for _, l := range links {
		got[l.Src+">"+l.Dst] = l.Origin
	}
	expect := map[string]string{
		story("10").ID + ">" + items[2].ID: OriginReference,
		story("11").ID + ">" + items[3].ID: OriginReference,
		story("10").ID + ">" + items[4].ID: OriginSuggested,
		story("10").ID + ">" + items[5].ID: OriginSuggested,
		story("11").ID + ">" + items[5].ID: OriginSuggested,
	}
	if len(got) != len(expect) {
		t.Fatalf("got %v", got)
	}
	for k, v := range expect {
		if got[k] != v {
			t.Errorf("%s: got %q want %q", k, got[k], v)
		}
	}
}

func me() Me {
	return MeFor(Workspace{Shortcut: ShortcutCfg{Owner: "egmacke"}, GitHub: GitHubCfg{Login: "egmacke"}})
}

func TestPRAction(t *testing.T) {
	mk := func(pd PRData) Item {
		if pd.Author == "" {
			pd.Author = "egmacke"
		}
		pd.HeadSHA, pd.Checks.SHA = "abc", "abc"
		return Item{Ref: "r#1", Data: raw(pd)}
	}
	cases := []struct {
		pd   PRData
		code string
		who  string
	}{
		{PRData{MergeableState: "dirty"}, "resolve_conflicts", "me"},
		{PRData{Checks: Checks{Failed: 1, Failing: []string{"lint"}}}, "fix_ci", "me"},
		{PRData{Reviews: []Review{{User: "sam", State: "CHANGES_REQUESTED"}}}, "respond_changes", "me"},
		{PRData{Draft: true}, "mark_ready", "me"},
		{PRData{}, "request_review", "me"},
		{PRData{RequestedReviewers: []string{"sam"}}, "await_review", "other"},
		{PRData{Author: "priya", RequestedReviewers: []string{"egmacke"}}, "review_requested", "me"},
		{PRData{Reviews: []Review{{User: "sam", State: "APPROVED"}}, MergeableState: "clean"}, "ready_to_merge", "me"},
		{PRData{Reviews: []Review{{User: "sam", State: "APPROVED"}}, Checks: Checks{Pending: 2}}, "wait_ci", "unknown"},
		{PRData{Author: "priya", Checks: Checks{Failed: 1}}, "fix_ci", "other"},
	}
	for _, c := range cases {
		a := PRAction(mk(c.pd), me(), Confirmed)
		if a.Code != c.code || a.Actor.Who != c.who {
			t.Errorf("%+v: got %s/%s want %s/%s", c.pd, a.Code, a.Actor.Who, c.code, c.who)
		}
	}
	// Checks from an older head commit are stale.
	old := PRData{Author: "egmacke", HeadSHA: "new", Checks: Checks{SHA: "old", Failed: 1}}
	if a := PRAction(Item{Data: raw(old)}, me(), Confirmed); a.Basis != Stale {
		t.Errorf("want stale basis for old-head checks, got %s", a.Basis)
	}
}

func TestStoryActionBlockedAndPRs(t *testing.T) {
	story := Item{Ref: "sc-1", StateType: StateStarted, Owners: []string{"egmacke"}, Data: raw(StoryData{})}
	blocker := Item{Ref: "sc-2", Title: "dep", State: "In Review", StateType: StateStarted, Owners: []string{"priya"}}
	a := StoryAction(story, []Item{blocker}, nil, nil, me(), Confirmed)
	if a.Code != "blocked" || a.Actor.Who != "other" || a.Actor.Names[0] != "priya" {
		t.Fatalf("blocked: %+v", a)
	}
	done := blocker
	done.StateType = StateDone
	ci := Item{ID: "p1", Ref: "r#1", Data: raw(PRData{Author: "egmacke", Checks: Checks{Failed: 1}})}
	changes := Item{ID: "p2", Ref: "r#2", Data: raw(PRData{Author: "egmacke", Reviews: []Review{{User: "sam", State: "CHANGES_REQUESTED"}}})}
	a = StoryAction(story, []Item{done}, []Item{changes, ci}, nil, me(), Confirmed)
	if a.Code != "fix_ci" {
		t.Fatalf("want most urgent PR action fix_ci, got %+v", a)
	}
	a = StoryAction(story, nil, nil, nil, me(), Confirmed)
	if a.Code != "open_pr" || a.Basis != Inferred {
		t.Fatalf("want open_pr inferred, got %+v", a)
	}
}

func TestOrderQueue(t *testing.T) {
	now := time.Now()
	items := []Item{
		{ID: "a", Priority: 3, Owners: []string{"egmacke"}, Provider: "shortcut"},
		{ID: "b", Priority: 1, Owners: []string{"sam"}, Provider: "shortcut"},
		{ID: "c", Priority: 1, Owners: []string{"egmacke"}, Provider: "shortcut"},
		{ID: "d", Priority: 2},
		{ID: "e", Priority: 1},
	}
	ordered, deferred := OrderQueue(items, nil, me(), now)
	if ids(ordered) != "cebda" || len(deferred) != 0 {
		t.Fatalf("seed order: %s", ids(ordered))
	}
	r0, r1 := 0.0, 1.0
	prefs := map[string]QueuePref{
		"a": {Rank: &r0}, "d": {Rank: &r1}, "b": {Pinned: true}, "e": {DeferredUntil: now.Add(time.Hour)},
	}
	ordered, deferred = OrderQueue(items, prefs, me(), now)
	if ids(ordered) != "badc" || ids(deferred) != "e" {
		t.Fatalf("with prefs: %s / %s", ids(ordered), ids(deferred))
	}
}

func ids(items []Item) string {
	s := ""
	for _, it := range items {
		s += it.ID
	}
	return s
}
