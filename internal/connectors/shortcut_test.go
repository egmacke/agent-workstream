package connectors

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/egmacke/agent-workstream/internal/core"
)

func shortcutRoutes(t *testing.T) map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"GET /api/v3/member": func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Shortcut-Token") != "tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			jsonResp(`{"id":"u1","profile":{"mention_name":"me"}}`)(w, r)
		},
		"GET /api/v3/members": jsonResp(`[
			{"id":"u1","profile":{"mention_name":"me"}},
			{"id":"u2","profile":{"mention_name":"bob"}}]`),
		"GET /api/v3/workflows": jsonResp(`[{"id":500,"name":"Development","states":[
			{"id":1,"name":"Backlog","type":"unstarted"},
			{"id":2,"name":"Ready","type":"unstarted"},
			{"id":3,"name":"In Progress","type":"started"},
			{"id":4,"name":"Done","type":"done"}]}]`),
		"GET /api/v3/epic-workflow": jsonResp(`{"epic_states":[
			{"id":10,"name":"To Do","type":"unstarted"},
			{"id":11,"name":"In Progress","type":"started"},
			{"id":12,"name":"Done","type":"done"}]}`),
		"GET /api/v3/custom-fields": jsonResp(`[{"id":"cf1","name":"Priority","values":[{"id":"v1","value":"High"},{"id":"v2","value":"Low"}]}]`),
		"GET /api/v3/epics": jsonResp(`[
			{"id":100,"name":"Epic A","app_url":"https://app.shortcut.com/o/epic/100","epic_state_id":11,"owner_ids":["u1"],
			 "deadline":"2026-12-31T00:00:00Z","updated_at":"2026-11-01T00:00:00Z","stats":{"num_stories_total":5,"num_stories_done":2}},
			{"id":101,"name":"Old","epic_state_id":12,"updated_at":"2025-01-01T00:00:00Z"},
			{"id":102,"name":"Next","epic_state_id":10,"updated_at":"2026-10-01T00:00:00Z"}]`),
		"GET /api/v3/search/stories": func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			switch {
			case q.Get("query") == "owner:me !is:done !is:archived" && q.Get("next") == "":
				jsonResp(`{"data":[{"id":1,"name":"First","app_url":"https://app.shortcut.com/o/story/1","workflow_id":500,
					"workflow_state_id":3,"owner_ids":["u1"],"epic_id":100,"labels":[{"name":"backend"}],"estimate":3,
					"story_type":"feature","updated_at":"2026-11-20T10:00:00Z","description":"`+strings.Repeat("x", 700)+`",
					"branches":[{"name":"me/sc-1-first"}],"pull_requests":[{"branch_name":"me/sc-1-alt"}],
					"story_links":[{"verb":"blocks","subject_id":1,"object_id":2},{"verb":"relates to","subject_id":1,"object_id":999}],
					"custom_fields":[{"field_id":"cf1","value_id":"v1"}]}],
					"next":"/api/v3/search/stories?query=owner%3Ame+%21is%3Adone+%21is%3Aarchived&page_size=25&next=abc"}`)(w, r)
			case q.Get("next") == "abc":
				// Slim result: no story_links/branches -> detail fetch.
				jsonResp(`{"data":[{"id":2,"name":"Second","workflow_state_id":2,"owner_ids":["u1"],"updated_at":"2026-11-21T10:00:00Z"}],"next":null}`)(w, r)
			case q.Get("query") == "epic:100 !is:done !is:archived":
				jsonResp(`{"data":[
					{"id":1,"name":"First","workflow_state_id":3,"owner_ids":["u1"],"epic_id":100,"branches":[],"story_links":[]},
					{"id":3,"name":"Team","workflow_state_id":1,"owner_ids":["u2"],"epic_id":100,"updated_at":"2026-11-02T00:00:00Z","branches":[],"story_links":[]}],
					"next":null}`)(w, r)
			default:
				t.Errorf("unexpected search %q", r.URL.RawQuery)
				jsonResp(`{"data":[]}`)(w, r)
			}
		},
		"GET /api/v3/stories/2": jsonResp(`{"id":2,"name":"Second","workflow_state_id":2,"owner_ids":["u1"],
			"updated_at":"2026-11-21T10:00:00Z","branches":[{"name":"me/sc-2-fix"}],"story_links":[{"verb":"blocks","subject_id":1,"object_id":2},
			{"verb":"blocks","subject_id":77,"object_id":2,"created_at":"2026-11-18T09:00:00Z"}]}`),
		// Another team's story blocking sc-2: fetched for its details.
		"GET /api/v3/stories/77": jsonResp(`{"id":77,"name":"Fraud rules API","workflow_state_id":3,"owner_ids":["u2"],"updated_at":"2026-11-22T10:00:00Z",
			"comments":[{"text":"old","author_id":"u2","created_at":"2026-11-19T10:00:00Z"},
			{"text":"Deploying   Thursday","author_id":"u2","created_at":"2026-11-22T09:00:00Z"},
			{"text":"gone","author_id":"u1","created_at":"2026-11-23T09:00:00Z","deleted":true}]}`),
	}
}

func TestShortcutSync(t *testing.T) {
	ws := core.Workspace{ID: "w1", Shortcut: core.ShortcutCfg{
		Workflow: "Development", ReadyStates: []string{"ready"}, IncludeTeam: true,
	}}
	tests := []struct {
		name       string
		failures   map[string][]int
		wantErr    error
		wantSleeps bool
	}{
		{name: "full sync with pagination"},
		{name: "429 retry-after", failures: map[string][]int{"GET /api/v3/search/stories": {429}}, wantSleeps: true},
		{name: "401 unauthorized", failures: map[string][]int{"GET /api/v3/members": {401}}, wantErr: ErrUnauthorized},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPI(t, shortcutRoutes(t), tc.failures)
			var sleeps atomic.Int32
			c := NewShortcut(testHTTP(&sleeps), api.srv.URL+"/api/v3")
			snap, err := c.Sync(context.Background(), ws, "tok", "")
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantSleeps != (sleeps.Load() > 0) {
				t.Errorf("sleeps = %d, wantSleeps %v", sleeps.Load(), tc.wantSleeps)
			}
			if !snap.Full || snap.Cursor != "2026-11-21T10:00:00Z" {
				t.Errorf("full=%v cursor=%q", snap.Full, snap.Cursor)
			}
			if len(snap.Kinds) != 2 {
				t.Errorf("kinds = %v", snap.Kinds)
			}
			// 3 stories, 1 outside blocker + epics 100 (started) and 102 (unstarted); 101 is done.
			if len(snap.Items) != 6 {
				t.Fatalf("items = %d, want 6: %+v", len(snap.Items), snap.Items)
			}
			x := itemByRef(t, snap, "sc-77")
			if xd := decodeData[core.StoryData](t, x); !xd.External || xd.LatestComment != "Deploying Thursday" || xd.LatestCommentBy != "bob" {
				t.Errorf("outside blocker = %+v", xd)
			}
			if d1 := decodeData[core.StoryData](t, itemByRef(t, snap, "sc-1")); d1.External {
				t.Error("a synced story is not external")
			}
			for _, l := range snap.Links {
				if l.Src == "shortcut:w1:story:77" && l.CreatedAt.Format("2006-01-02") != "2026-11-18" {
					t.Errorf("blocks link time = %v", l.CreatedAt)
				}
			}

			s1 := itemByRef(t, snap, "sc-1")
			if s1.ID != "shortcut:w1:story:1" || s1.StateType != core.StateStarted || s1.State != "In Progress" ||
				s1.Priority != 2 || len(s1.Owners) != 1 || s1.Owners[0] != "me" {
				t.Errorf("sc-1 = %+v", s1)
			}
			d1 := decodeData[core.StoryData](t, s1)
			if d1.PriorityName != "High" || d1.EpicID != "100" || len(d1.Branches) != 2 || d1.Estimate != 3 ||
				len([]rune(d1.Description)) > 601 || d1.WorkflowID != "500" {
				t.Errorf("sc-1 data = %+v", d1)
			}

			s2 := itemByRef(t, snap, "sc-2")
			if s2.StateType != core.StateUnstarted {
				t.Errorf("sc-2 state type = %q", s2.StateType)
			}
			if d2 := decodeData[core.StoryData](t, s2); len(d2.Branches) != 1 || d2.Branches[0] != "me/sc-2-fix" {
				t.Errorf("sc-2 branches = %v (detail fetch)", d2.Branches)
			}
			s3 := itemByRef(t, snap, "sc-3")
			if s3.StateType != core.StateBacklog || s3.Owners[0] != "bob" {
				t.Errorf("sc-3 = %+v", s3)
			}

			e := itemByRef(t, snap, "epic-100")
			ed := decodeData[core.ProjectData](t, e)
			if e.StateType != core.StateStarted || ed.StoryCount != 5 || ed.DoneCount != 2 || ed.TargetDate != "2026-12-31" {
				t.Errorf("epic-100 = %+v %+v", e, ed)
			}

			for _, l := range []struct{ src, dst, kind string }{
				{"shortcut:w1:story:1", "shortcut:w1:epic:100", core.LinkEpic},
				{"shortcut:w1:story:3", "shortcut:w1:epic:100", core.LinkEpic},
				{"shortcut:w1:story:1", "shortcut:w1:story:2", core.LinkBlocks},
				{"shortcut:w1:story:1", "shortcut:w1:story:999", core.LinkRelates},
				{"shortcut:w1:story:77", "shortcut:w1:story:2", core.LinkBlocks},
			} {
				if !hasLink(snap, l.src, l.dst, l.kind) {
					t.Errorf("missing link %v", l)
				}
			}
			if len(snap.Links) != 5 {
				t.Errorf("links = %d, want 5 (deduped)", len(snap.Links))
			}
		})
	}
}
