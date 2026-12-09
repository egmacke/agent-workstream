package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/store"
)

func TestFocusTiersAndPriority(t *testing.T) {
	a := demoApp(t)
	f, err := a.BuildFocus("synap-demo", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Steps) == 0 || len(f.Epics) == 0 {
		t.Fatalf("steps=%d epics=%d", len(f.Steps), len(f.Epics))
	}
	tier := func(s FocusStep) int {
		switch {
		case s.Starts:
			return 3
		case s.Kind == "need":
			return 0
		case s.Kind == "progress":
			return 1
		}
		return 2
	}
	keys := map[string]bool{}
	for i, s := range f.Steps {
		if keys[s.Key] {
			t.Fatalf("duplicate step key %s", s.Key)
		}
		keys[s.Key] = true
		if i > 0 && tier(f.Steps[i-1]) > tier(s) {
			t.Fatalf("step %d (%s) out of tier order", i, s.Title)
		}
		if len(s.Epics) == 0 && s.Code != "answer" {
			t.Fatalf("step %q has no epic", s.Title)
		}
	}
	if sm := f.Summary; sm.InFlight > sm.InFlightStory || (sm.Stacks > 0 && sm.InFlight >= sm.InFlightStory) {
		t.Fatalf("a stack must count once toward WIP: %+v", sm)
	}
	if f.Summary.Limit != defaultWIPLimit || f.Summary.AgentSlots != defaultAgentSlot {
		t.Fatalf("limits %+v", f.Summary)
	}

	// Make the last epic primary: its starting steps come first below the line.
	last := f.Epics[len(f.Epics)-1].ID
	order := []string{last}
	for _, e := range f.Epics[:len(f.Epics)-1] {
		order = append(order, e.ID)
	}
	if err := a.SetEpicPriority(order); err != nil {
		t.Fatal(err)
	}
	g, _ := a.BuildFocus("synap-demo", false)
	if g.Epics[0].ID != last || !g.Epics[0].Ranked {
		t.Fatalf("primary epic = %s, want %s", g.Epics[0].ID, last)
	}
	sawOther := false
	for _, s := range g.Steps {
		if !s.Starts {
			continue
		}
		in := false
		for _, e := range s.Epics {
			in = in || e == last
		}
		if in && sawOther {
			t.Fatalf("step %q from the primary epic sits after other new work", s.Title)
		}
		if !in {
			sawOther = true
		}
	}
	if err := a.SetFocusLimits(5, 2); err != nil {
		t.Fatal(err)
	}
	if w, ag := a.FocusLimits(); w != 5 || ag != 2 {
		t.Fatalf("limits = %d %d", w, ag)
	}
}

// TestFocusRealData prints the focus list for a copy of a real database.
// Opt in with AT_FOCUS_DB=/path/to/copy.db; it never syncs.
func TestFocusRealData(t *testing.T) {
	p := os.Getenv("AT_FOCUS_DB")
	if p == "" {
		t.Skip("set AT_FOCUS_DB to a database copy")
	}
	st, err := store.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := New(Config{}, st, claude.New(claude.Config{Host: "h"}, st, log), log)
	_ = context.Background()
	f, err := a.BuildFocus(AllWorkspaces, os.Getenv("AT_UNASSIGNED") == "1")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("summary %+v", f.Summary)
	for _, e := range f.Epics {
		t.Logf("epic #%d %s %q %+v open=%d steps=%d", e.Rank, e.Ref, e.Title, e.Counts, e.Open, e.Steps)
	}
	for i, s := range f.Steps {
		refs := ""
		for _, r := range s.Items {
			refs += r.Ref + " "
		}
		t.Logf("%2d [%s/%s starts=%v] %s | %s | %s| epics=%v", i+1, s.Kind, s.Code, s.Starts, s.Title, s.Why, refs, s.Epics)
	}
}

// TestFocusStackCountsOnce builds three started stories whose PRs form one
// stack, plus one story on its own: two units of work in flight.
func TestFocusStackCountsOnce(t *testing.T) {
	fc := &focusCtx{d: &dataset{items: map[string]core.Item{}, out: map[string][]core.Link{}, in: map[string][]core.Link{}},
		mine: map[string]bool{}, prs: map[string][]core.Item{}}
	var stories []core.Item
	pr := func(n string) core.Item {
		b, _ := json.Marshal(core.PRData{Number: 1})
		return core.Item{ID: "github:w:pr:" + n, Kind: core.KindPR, StateType: core.StateStarted, Data: b}
	}
	for i, n := range []string{"1", "2", "3", "4"} {
		st := core.Item{ID: "shortcut:w:story:" + n, Kind: core.KindStory, StateType: core.StateStarted}
		stories = append(stories, st)
		fc.mine[st.ID] = true
		p := pr(n)
		fc.prs[st.ID] = []core.Item{p}
		if i > 0 && i < 3 {
			base := "github:w:pr:" + []string{"1", "2", "3"}[i-1]
			fc.d.out[p.ID] = append(fc.d.out[p.ID], core.Link{Src: p.ID, Dst: base, Kind: core.LinkStackedOn})
		}
	}
	units, stacks := fc.inFlightUnits(stories)
	if units != 2 || stacks != 1 {
		t.Fatalf("units=%d stacks=%d, want 2 and 1", units, stacks)
	}
}

func TestFocusSuspend(t *testing.T) {
	a := demoApp(t)
	f, err := a.BuildFocus("synap-demo", false)
	if err != nil {
		t.Fatal(err)
	}
	// Suspend the stories of the first step that has any.
	var st FocusStep
	for _, s := range f.Steps {
		if len(s.Items) > 0 {
			st = s
			break
		}
	}
	if st.Key == "" {
		t.Fatal("no step with items")
	}
	var ids []string
	for _, r := range st.Items {
		ids = append(ids, r.ID)
	}
	before := f.Summary.InFlightStory
	if err := a.SuspendFocus(ids, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	g, _ := a.BuildFocus("synap-demo", false)
	for _, s := range g.Steps {
		if s.Key == st.Key {
			t.Fatalf("suspended step %q still listed", s.Title)
		}
	}
	if len(g.Suspended) == 0 || g.Suspended[0].Until.Before(time.Now()) {
		t.Fatalf("suspended = %+v", g.Suspended)
	}
	if g.Summary.InFlightStory > before || g.Summary.InFlight > f.Summary.InFlight {
		t.Fatalf("WIP grew: %+v, was %+v", g.Summary, f.Summary)
	}
	// Bring them back.
	if err := a.SuspendFocus(ids, time.Time{}); err != nil {
		t.Fatal(err)
	}
	h, _ := a.BuildFocus("synap-demo", false)
	if len(h.Suspended) != 0 || len(h.Steps) != len(f.Steps) || h.Summary != f.Summary {
		t.Fatalf("not restored: %d suspended, %d vs %d steps, %+v vs %+v", len(h.Suspended), len(h.Steps), len(f.Steps), h.Summary, f.Summary)
	}
	// A step without stories is suspended by its key.
	if err := a.SuspendFocus([]string{f.Steps[0].Key}, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	k, _ := a.BuildFocus("synap-demo", false)
	if len(k.Steps) != len(f.Steps)-1 || k.Suspended[0].ID != f.Steps[0].Key {
		t.Fatalf("key suspend: %d steps, %+v", len(k.Steps), k.Suspended)
	}
}

// Every started story of mine is a step: one another step does not cover
// becomes "Continue", and putting it on hold takes it out of work in
// progress until it is resumed.
func TestFocusInProgressStepsAndHold(t *testing.T) {
	a := demoApp(t)
	f, err := a.BuildFocus("synap-demo", false)
	if err != nil {
		t.Fatal(err)
	}
	covered := map[string]bool{}
	var cont *FocusStep
	for i, s := range f.Steps {
		for _, r := range s.Items {
			covered[r.ID] = true
		}
		if s.Kind == "progress" {
			if s.Code != "continue" || len(s.Items) != 1 || s.Prompt == "" {
				t.Fatalf("progress step %+v", s)
			}
			if cont == nil {
				cont = &f.Steps[i]
			}
		}
	}
	for _, m := range f.Moving {
		if !covered[m.ID] {
			t.Fatalf("started story %s is not in any step", m.Ref)
		}
	}
	if cont == nil {
		t.Fatal("the demo has no in-progress step")
	}
	id := cont.Items[0].ID
	if err := a.SuspendFocus([]string{id}, FocusHoldUntil); err != nil {
		t.Fatal(err)
	}
	g, _ := a.BuildFocus("synap-demo", false)
	for _, s := range g.Steps {
		if s.Key == cont.Key {
			t.Fatal("on-hold step still listed")
		}
	}
	if len(g.Suspended) != 1 || !g.Suspended[0].Hold || g.Suspended[0].ID != id {
		t.Fatalf("suspended = %+v", g.Suspended)
	}
	if g.Summary.InFlightStory != f.Summary.InFlightStory-1 || g.Summary.InFlight > f.Summary.InFlight {
		t.Fatalf("on hold must leave WIP: %+v, was %+v", g.Summary, f.Summary)
	}
	if err := a.SuspendFocus([]string{id}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	h, _ := a.BuildFocus("synap-demo", false)
	if len(h.Suspended) != 0 || h.Summary != f.Summary {
		t.Fatalf("not resumed: %+v", h.Summary)
	}
}

// Putting an epic on hold hides all my stories in it: its steps leave the
// list, it leaves the epic sidebar and work in progress, and it is listed
// once among what is on hold until it is resumed.
func TestFocusHideEpic(t *testing.T) {
	a := demoApp(t)
	f, err := a.BuildFocus("synap-demo", false)
	if err != nil {
		t.Fatal(err)
	}
	var e FocusEpic
	for _, x := range f.Epics {
		if x.ID != noEpic && x.Steps > 0 && x.Open > e.Open {
			e = x
		}
	}
	if e.ID == "" {
		t.Fatal("the demo has no epic with steps")
	}
	if err := a.SuspendFocus([]string{e.ID}, FocusHoldUntil); err != nil {
		t.Fatal(err)
	}
	g, _ := a.BuildFocus("synap-demo", false)
	for _, x := range g.Epics {
		if x.ID == e.ID {
			t.Fatal("hidden epic still in the sidebar")
		}
	}
	for _, s := range g.Steps {
		for _, x := range s.Epics {
			if x == e.ID {
				t.Fatalf("step %q still lists the hidden epic", s.Title)
			}
		}
	}
	if len(g.Steps) >= len(f.Steps) {
		t.Fatalf("steps %d, was %d", len(g.Steps), len(f.Steps))
	}
	if len(g.Suspended) != 1 || !g.Suspended[0].Epic || !g.Suspended[0].Hold || g.Suspended[0].ID != e.ID || g.Suspended[0].Stories != e.Open || g.Suspended[0].Title != e.Title {
		t.Fatalf("suspended = %+v", g.Suspended)
	}
	if g.Summary.InFlightStory > f.Summary.InFlightStory || g.Summary.InFlight > f.Summary.InFlight {
		t.Fatalf("hidden epic must leave WIP: %+v, was %+v", g.Summary, f.Summary)
	}
	if err := a.SuspendFocus([]string{e.ID}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	h, _ := a.BuildFocus("synap-demo", false)
	if len(h.Suspended) != 0 || len(h.Steps) != len(f.Steps) || len(h.Epics) != len(f.Epics) {
		t.Fatalf("not resumed: %d steps, %d epics", len(h.Steps), len(h.Epics))
	}
}
