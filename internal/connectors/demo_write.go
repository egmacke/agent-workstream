package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

// Demo writes change nothing outside the process: they are kept in memory
// and applied over the fixtures on the next sync.

type demoEdit struct {
	State    string
	Owners   []string
	Draft    *bool
	Gone     bool // merged
	Comments int
	At       time.Time
}

var demoEdits = struct {
	sync.Mutex
	m map[string]*demoEdit
}{m: map[string]*demoEdit{}}

func (d *demo) Whoami(ctx context.Context, token string) (WhoAmI, error) {
	return WhoAmI{ID: "demo", Login: "demo", Name: "Demo user"}, nil
}

func (d *demo) current(ws core.Workspace, id string) (core.Item, []string, bool) {
	data := demoData(ws, d.scale(ws.ID))
	var it core.Item
	found := false
	states := map[string]bool{}
	for _, x := range data.items {
		if x.ID == id {
			it, found = x, true
		}
	}
	for _, x := range data.items {
		if x.Provider == it.Provider && x.Kind == it.Kind && x.State != "" {
			states[x.State] = true
		}
	}
	states["Done"] = true
	var names []string
	for s := range states {
		names = append(names, s)
	}
	sort.Strings(names)
	if found {
		applyDemoEdit(&it)
	}
	return it, names, found
}

func applyDemoEdit(it *core.Item) bool {
	demoEdits.Lock()
	defer demoEdits.Unlock()
	e := demoEdits.m[it.ID]
	if e == nil {
		return true
	}
	if e.Gone {
		return false
	}
	if e.State != "" {
		it.State = e.State
		if e.State == "Done" {
			it.StateType = "done"
		}
	}
	if e.Owners != nil {
		it.Owners = append([]string(nil), e.Owners...)
	}
	if e.Draft != nil && it.Kind == core.KindPR {
		var pd core.PRData
		if json.Unmarshal(it.Data, &pd) == nil {
			pd.Draft = *e.Draft
			it.Data = mustData(pd)
		}
	}
	if e.Comments > 0 {
		it.Activity = fmt.Sprintf("%d comment(s) added from the dashboard", e.Comments)
	}
	if e.At.After(it.UpdatedAt) {
		it.UpdatedAt = e.At
	}
	return true
}

func (d *demo) Actions(ctx context.Context, ws core.Workspace, token string, it core.Item) ([]ActionSpec, error) {
	cur, states, ok := d.current(ws, it.ID)
	if !ok {
		return nil, fmt.Errorf("%w: unknown demo item", ErrInvalid)
	}
	out := []ActionSpec{}
	switch cur.Kind {
	case core.KindStory:
		out = append(out, ActionSpec{Kind: "set_state", Label: "Move to state", Input: "choice", Choices: states, Default: cur.State, Expect: cur.State, Hint: "Currently " + cur.State})
		if contains(cur.Owners, "demo") {
			out = append(out, ActionSpec{Kind: "unassign_me", Label: "Remove me as owner", Expect: strings.Join(cur.Owners, ",")})
		} else {
			out = append(out, ActionSpec{Kind: "assign_me", Label: "Make me an owner", Expect: strings.Join(cur.Owners, ",")})
		}
	case core.KindProject:
		out = append(out, ActionSpec{Kind: "set_status", Label: "Set status", Input: "choice", Choices: states, Default: cur.State, Expect: cur.State, Hint: "Currently " + cur.State})
	case core.KindPR:
		var pd core.PRData
		_ = json.Unmarshal(cur.Data, &pd)
		out = append(out, ActionSpec{Kind: "approve", Label: "Approve", Input: "text", Expect: pd.HeadSHA, Hint: "Optional review comment"},
			ActionSpec{Kind: "request_review", Label: "Request review", Input: "logins", Hint: "GitHub logins, comma separated"})
		if pd.Draft {
			out = append(out, ActionSpec{Kind: "ready_for_review", Label: "Mark ready for review", Expect: pd.HeadSHA})
		} else {
			out = append(out, ActionSpec{Kind: "merge", Label: "Merge", Input: "choice", Choices: []string{"squash", "merge", "rebase"}, Default: "squash", Danger: true, Expect: pd.HeadSHA})
		}
	}
	return append(out, ActionSpec{Kind: "comment", Label: "Comment", Input: "text"}), nil
}

func (d *demo) Write(ctx context.Context, ws core.Workspace, token string, it core.Item, a Action) (Result, error) {
	cur, states, ok := d.current(ws, it.ID)
	if !ok {
		return Result{}, fmt.Errorf("%w: unknown demo item", ErrInvalid)
	}
	demoEdits.Lock()
	defer demoEdits.Unlock()
	e := demoEdits.m[it.ID]
	if e == nil {
		e = &demoEdit{}
	}
	msg := ""
	switch a.Kind {
	case "comment":
		if _, err := checkComment(a.Value); err != nil {
			return Result{}, err
		}
		e.Comments++
		msg = "Comment added to " + cur.Ref
	case "set_state", "set_status":
		if a.Expect != "" && a.Expect != cur.State {
			return Result{}, fmt.Errorf("%w: %s is now %q", ErrConflict, cur.Ref, cur.State)
		}
		if !contains(states, a.Value) {
			return Result{}, fmt.Errorf("%w: %q is not a state", ErrInvalid, a.Value)
		}
		e.State = a.Value
		msg = fmt.Sprintf("%s moved from %q to %q", cur.Ref, cur.State, a.Value)
	case "assign_me", "unassign_me":
		if a.Expect != "" && a.Expect != strings.Join(cur.Owners, ",") {
			return Result{}, fmt.Errorf("%w: owners changed", ErrConflict)
		}
		var owners []string
		for _, o := range cur.Owners {
			if o != "demo" {
				owners = append(owners, o)
			}
		}
		if a.Kind == "assign_me" {
			owners = append(owners, "demo")
		}
		e.Owners = append([]string{}, owners...)
		msg = "Owners of " + cur.Ref + " updated"
	case "approve", "request_review":
		msg = "Done (demo): " + a.Kind + " on " + cur.Ref
	case "ready_for_review":
		f := false
		e.Draft = &f
		msg = cur.Ref + " is ready for review"
	case "merge":
		e.Gone = true
		msg = cur.Ref + " merged (demo)"
	default:
		return Result{}, fmt.Errorf("%w: unknown action %q", ErrInvalid, a.Kind)
	}
	e.At = time.Now()
	demoEdits.m[it.ID] = e
	return Result{Message: msg, URL: cur.URL}, nil
}

// ResetDemoEdits forgets every demo write. The edits live in process memory
// and are keyed by item id, so tests that each build a fresh demo app call
// this to start from the plain fixtures.
func ResetDemoEdits() {
	demoEdits.Lock()
	demoEdits.m = map[string]*demoEdit{}
	demoEdits.Unlock()
}
