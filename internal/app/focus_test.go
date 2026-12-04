package app

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"

	"github.com/egmacke/agent-tracker/internal/claude"
	"github.com/egmacke/agent-tracker/internal/store"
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
			return 2
		case s.Kind == "need":
			return 0
		}
		return 1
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
