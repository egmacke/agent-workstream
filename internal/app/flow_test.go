package app

import (
	"testing"
)

func TestConstellationTracesToEpic(t *testing.T) {
	a := demoApp(t)
	f, err := a.BuildFocus("synap-demo", true)
	if err != nil {
		t.Fatal(err)
	}
	var c *Constellation
	for _, e := range f.Epics {
		x, err := a.BuildConstellation(e.ID)
		if err != nil {
			continue // the "no epic" bucket
		}
		for _, n := range x.Nodes {
			if n.External {
				c = x
			}
		}
	}
	if c == nil {
		t.Fatal("no constellation with an outside blocker")
	}
	byID := map[string]ConstNode{}
	for _, n := range c.Nodes {
		byID[n.ID] = n
	}
	maxDepth := 0
	for _, n := range c.Nodes {
		// Every node traces back to the epic.
		p, hops := n.Parent, 0
		for p != c.Root.ID {
			x, ok := byID[p]
			if !ok || hops > len(c.Nodes) {
				t.Fatalf("%s (%s) does not trace back to the epic", n.Ref, n.ID)
			}
			p, hops = x.Parent, hops+1
		}
		switch {
		case n.External:
			if n.Via != "outside" || n.Depth != 0 || n.Parent != c.Root.ID || n.Latest == "" {
				t.Fatalf("outside blocker: %+v", n)
			}
		case n.Via == "blocks":
			b := byID[n.Parent]
			if n.Status != FBlocked || b.Depth != n.Depth-1 {
				t.Fatalf("blocked %s under %s: depth %d vs %d", n.Ref, b.Ref, n.Depth, b.Depth)
			}
		}
		maxDepth = max(maxDepth, n.Depth)
	}
	if maxDepth < 2 {
		t.Fatalf("the demo chain A blocks B blocks C should reach depth 2, got %d", maxDepth)
	}
	for _, b := range c.Blocks {
		if b.Since.IsZero() {
			t.Fatalf("block without a time: %+v", b)
		}
	}
	if _, err := a.BuildConstellation("shortcut:synap-demo:story:1000"); err == nil {
		t.Fatal("a story is not a constellation root")
	}
}

func TestOutsideBlockerNotInOverview(t *testing.T) {
	a := demoApp(t)
	ov, err := a.BuildOverview("synap-demo", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range append(ov.ActiveTickets, ov.NextTickets.Items...) {
		if r.Title == "Fraud rules API" {
			t.Fatal("outside blocker listed as the user's ticket")
		}
	}
}
