package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/egmacke/agent-workstream/internal/core"
)

func notionRoutes(t *testing.T, wantFilter bool) map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"POST /v1/data_sources/ds1/query": func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Notion-Version") != notionVersion || r.Header.Get("Authorization") != "Bearer tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var body struct {
				PageSize    int             `json:"page_size"`
				StartCursor string          `json:"start_cursor"`
				Filter      json.RawMessage `json:"filter"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode body: %v", err)
			}
			if body.PageSize != 100 {
				t.Errorf("page_size = %d", body.PageSize)
			}
			if got := len(body.Filter) > 0; got != wantFilter {
				t.Errorf("filter present = %v, want %v (%s)", got, wantFilter, body.Filter)
			}
			if body.StartCursor == "c2" {
				jsonResp(`{"results":[{"id":"p2","url":"https://www.notion.so/p2","last_edited_time":"2026-11-25T08:00:00.000Z",
					"properties":{
						"Name":{"type":"title","title":[{"plain_text":"Project B"}]},
						"Status":{"type":"status","status":{"name":"Done"}},
						"Priority":{"type":"number","number":3},
						"Epic":{"type":"rich_text","rich_text":[{"plain_text":"456"}]}}},
					{"id":"p3","in_trash":true,"properties":{}}],
					"has_more":false,"next_cursor":null}`)(w, r)
				return
			}
			jsonResp(`{"results":[{"id":"p1","url":"https://www.notion.so/p1","last_edited_time":"2026-11-20T08:00:00.000Z",
				"properties":{
					"Name":{"type":"title","title":[{"plain_text":"Project "},{"plain_text":"A"}]},
					"Status":{"type":"status","status":{"name":"In progress"}},
					"Owner":{"type":"people","people":[{"name":"Eve"},{"name":"Finn"}]},
					"Priority":{"type":"select","select":{"name":"P1 - High"}},
					"Epic":{"type":"url","url":"https://app.shortcut.com/acme/epic/123/some-epic"},
					"Target":{"type":"date","date":{"start":"2027-01-15"}},
					"Score":{"type":"formula","formula":{"type":"number","number":7}}}}],
				"has_more":true,"next_cursor":"c2"}`)(w, r)
		},
	}
}

func TestNotionSync(t *testing.T) {
	ws := core.Workspace{ID: "w1", Notion: core.NotionCfg{Sources: []core.NotionSource{{
		ID: "ds1", TitleProp: "Name", StatusProp: "Status", OwnerProp: "Owner", PriorityProp: "Priority",
		EpicProp: "Epic", DateProp: "Target", ActiveValues: []string{"in progress"}, NextValues: []string{"Next up"},
	}}}}
	tests := []struct {
		name       string
		cursor     string
		failures   map[string][]int
		wantErr    error
		wantSleeps bool
		wantFull   bool
	}{
		{name: "full sync with pagination", wantFull: true},
		{name: "incremental adds filter", cursor: "2026-11-01T00:00:00Z", wantFull: false},
		{name: "429 retry-after", failures: map[string][]int{"POST /v1/data_sources/ds1/query": {429}}, wantSleeps: true, wantFull: true},
		{name: "401 unauthorized", failures: map[string][]int{"POST /v1/data_sources/ds1/query": {401}}, wantErr: ErrUnauthorized},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPI(t, notionRoutes(t, tc.cursor != ""), tc.failures)
			var sleeps atomic.Int32
			c := NewNotion(testHTTP(&sleeps), api.srv.URL+"/v1")
			snap, err := c.Sync(context.Background(), ws, "tok", tc.cursor)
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
			if snap.Full != tc.wantFull || snap.Cursor != "2026-11-25T08:00:00Z" || len(snap.Items) != 2 {
				t.Fatalf("full=%v cursor=%q items=%d", snap.Full, snap.Cursor, len(snap.Items))
			}

			var p1, p2 core.Item
			for _, it := range snap.Items {
				switch it.NativeID {
				case "p1":
					p1 = it
				case "p2":
					p2 = it
				}
			}
			if p1.ID != "notion:w1:project:p1" || p1.Ref != "notion" || p1.Title != "Project A" ||
				p1.StateType != core.StateStarted || p1.Priority != 2 || len(p1.Owners) != 2 || p1.Owners[0] != "Eve" {
				t.Errorf("p1 = %+v", p1)
			}
			d1 := decodeData[core.ProjectData](t, p1)
			if d1.Source != "ds1" || d1.TargetDate != "2027-01-15" || d1.Fields["Owner"] != "Eve, Finn" || d1.Status != "In progress" {
				t.Errorf("p1 data = %+v", d1)
			}
			if p2.StateType != core.StateDone || p2.Priority != 3 {
				t.Errorf("p2 = %+v", p2)
			}
			for _, epic := range []struct{ src, dst string }{
				{p1.ID, "shortcut:w1:epic:123"},
				{p2.ID, "shortcut:w1:epic:456"},
			} {
				if !hasLink(snap, epic.src, epic.dst, core.LinkProject) {
					t.Errorf("missing project link %v", epic)
				}
			}
		})
	}
}

func TestNotionPropText(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"multi_select", `{"type":"multi_select","multi_select":[{"name":"a"},{"name":"b"}]}`, "a, b"},
		{"relation", `{"type":"relation","relation":[{"id":"x"},{"id":"y"}]}`, "x, y"},
		{"formula string", `{"type":"formula","formula":{"type":"string","string":"hi"}}`, "hi"},
		{"formula number", `{"type":"formula","formula":{"type":"number","number":1.5}}`, "1.5"},
		{"select empty", `{"type":"select","select":null}`, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var p notionProp
			if err := json.Unmarshal([]byte(tc.raw), &p); err != nil {
				t.Fatal(err)
			}
			if got := p.text(); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
