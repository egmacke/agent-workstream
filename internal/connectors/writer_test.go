package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/egmacke/agent-workstream/internal/core"
)

// recorder keeps the bodies of write requests per route.
type recorder struct {
	mu   sync.Mutex
	hits map[string][]map[string]any
}

func (r *recorder) h(key string, status int, resp string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		var body map[string]any
		b, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(b, &body)
		r.mu.Lock()
		if r.hits == nil {
			r.hits = map[string][]map[string]any{}
		}
		r.hits[key] = append(r.hits[key], body)
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, resp)
	}
}

func (r *recorder) n(key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.hits[key])
}

func (r *recorder) last(key string) map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.hits[key]) == 0 {
		return nil
	}
	return r.hits[key][len(r.hits[key])-1]
}

func TestShortcutWrites(t *testing.T) {
	var rec recorder
	var sleeps atomic.Int32
	f := newFakeAPI(t, map[string]http.HandlerFunc{
		"GET /member":               jsonResp(`{"id":"u-me","mention_name":"me","name":"Me"}`),
		"GET /stories/42":           jsonResp(`{"id":42,"workflow_id":7,"workflow_state_id":100,"owner_ids":["u-bob"]}`),
		"GET /workflows/7":          jsonResp(`{"id":7,"states":[{"id":100,"name":"Ready"},{"id":200,"name":"In Development"}]}`),
		"PUT /stories/42":           rec.h("put", 200, `{}`),
		"POST /stories/42/comments": rec.h("comment", 502, `{"message":"bad gateway"}`),
	}, nil)
	s := NewShortcut(testHTTP(&sleeps), f.srv.URL)
	ctx := context.Background()
	it := core.Item{Kind: core.KindStory, NativeID: "42", Ref: "sc-42"}

	specs, err := s.Actions(ctx, core.Workspace{}, "tok", it)
	if err != nil || len(specs) != 3 || specs[0].Kind != "set_state" || specs[0].Expect != "100" || specs[0].Default != "Ready" || specs[1].Kind != "assign_me" {
		t.Fatalf("actions: %v %+v", err, specs)
	}
	// The story moved after the user looked: refused, nothing written.
	if _, err := s.Write(ctx, core.Workspace{}, "tok", it, Action{Kind: "set_state", Value: "In Development", Expect: "999"}); !errors.Is(err, ErrConflict) || rec.n("put") != 0 {
		t.Fatalf("stale state: %v, puts=%d", err, rec.n("put"))
	}
	if _, err := s.Write(ctx, core.Workspace{}, "tok", it, Action{Kind: "set_state", Value: "Nope", Expect: "100"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown state: %v", err)
	}
	res, err := s.Write(ctx, core.Workspace{}, "tok", it, Action{Kind: "set_state", Value: "In Development", Expect: "100"})
	if err != nil || rec.last("put")["workflow_state_id"] != float64(200) || !strings.Contains(res.Message, `"In Development"`) {
		t.Fatalf("set_state: %v %v %+v", err, rec.last("put"), res)
	}
	if _, err := s.Write(ctx, core.Workspace{}, "tok", it, Action{Kind: "assign_me", Expect: "u-bob"}); err != nil {
		t.Fatal(err)
	}
	if got := rec.last("put")["owner_ids"]; len(got.([]any)) != 2 {
		t.Fatalf("assign_me owners: %v", got)
	}
	// A failed write is reported, never retried (it may have been applied).
	if _, err := s.Write(ctx, core.Workspace{}, "tok", it, Action{Kind: "comment", Value: "hi"}); err == nil || rec.n("comment") != 1 || sleeps.Load() != 0 {
		t.Fatalf("comment 502: %v hits=%d sleeps=%d", err, rec.n("comment"), sleeps.Load())
	}
	if _, err := s.Write(ctx, core.Workspace{}, "tok", core.Item{Kind: core.KindStory, NativeID: "../x"}, Action{Kind: "comment", Value: "hi"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("path in id: %v", err)
	}
}

func TestSendRetriesOnlyRateLimits(t *testing.T) {
	var rec recorder
	var sleeps atomic.Int32
	f := newFakeAPI(t, map[string]http.HandlerFunc{"POST /x": rec.h("x", 201, `{}`)}, map[string][]int{"POST /x": {429}})
	h := testHTTP(&sleeps)
	if _, err := h.Send(context.Background(), request("POST", f.srv.URL+"/x", nil, map[string]int{"a": 1}), nil); err != nil || rec.n("x") != 1 || sleeps.Load() != 1 {
		t.Fatalf("429 then ok: %v hits=%d sleeps=%d", err, rec.n("x"), sleeps.Load())
	}
	f2 := newFakeAPI(t, nil, map[string][]int{"POST /y": {401}})
	if _, err := h.Send(context.Background(), request("POST", f2.srv.URL+"/y", nil, nil), nil); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("401: %v", err)
	}
}

func TestGitHubWrites(t *testing.T) {
	var rec recorder
	var sleeps atomic.Int32
	f := newFakeAPI(t, map[string]http.HandlerFunc{
		"GET /user":                                              jsonResp(`{"id":1,"login":"me"}`),
		"GET /repos/acme/web/pulls/5":                            jsonResp(`{"node_id":"PR_5","state":"open","draft":false,"user":{"login":"bob"},"head":{"sha":"abc1234567"}}`),
		"GET /repos/acme/web/pulls/6":                            jsonResp(`{"node_id":"PR_6","state":"open","draft":true,"user":{"login":"me"},"head":{"sha":"fff"}}`),
		"GET /repos/acme/web/actions/runs":                       jsonResp(`{"workflow_runs":[{"id":11,"conclusion":"failure"},{"id":12,"conclusion":"success"}]}`),
		"PUT /repos/acme/web/pulls/5/merge":                      rec.h("merge", 409, `{"message":"Head branch was modified"}`),
		"POST /repos/acme/web/pulls/5/reviews":                   rec.h("review", 200, `{}`),
		"POST /repos/acme/web/actions/runs/11/rerun-failed-jobs": rec.h("rerun", 201, ``),
		"POST /graphql":                                          rec.h("gql", 200, `{"data":{}}`),
		"POST /repos/acme/web/pulls/5/requested_reviewers":       rec.h("rr", 201, `{}`),
	}, nil)
	g := NewGitHub(testHTTP(&sleeps), f.srv.URL)
	ctx := context.Background()
	ws := core.Workspace{GitHub: core.GitHubCfg{Repos: []string{"Acme/Web"}}}
	pr := core.Item{Kind: core.KindPR, NativeID: "acme/web#5", Ref: "web#5"}

	specs, err := g.Actions(ctx, ws, "tok", pr)
	kinds := map[string]ActionSpec{}
	for _, s := range specs {
		kinds[s.Kind] = s
	}
	if err != nil || !kinds["merge"].Danger || kinds["merge"].Expect != "abc1234567" || kinds["approve"].Kind == "" || kinds["rerun_failed"].Kind == "" {
		t.Fatalf("actions: %v %+v", err, specs)
	}
	own, _ := g.Actions(ctx, ws, "tok", core.Item{Kind: core.KindPR, NativeID: "acme/web#6"})
	for _, s := range own {
		if s.Kind == "approve" || s.Kind == "merge" {
			t.Fatalf("own draft PR offered %s", s.Kind)
		}
	}
	// Repositories outside the workspace are refused before any request.
	if _, err := g.Write(ctx, ws, "tok", core.Item{Kind: core.KindPR, NativeID: "other/repo#5"}, Action{Kind: "comment", Value: "x"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("foreign repo: %v", err)
	}
	// New commits since the user looked: refused locally.
	if _, err := g.Write(ctx, ws, "tok", pr, Action{Kind: "merge", Value: "squash", Expect: "old"}); !errors.Is(err, ErrConflict) || rec.n("merge") != 0 {
		t.Fatalf("stale merge: %v", err)
	}
	// GitHub's own sha check (409) is a conflict too, and the sha is sent.
	if _, err := g.Write(ctx, ws, "tok", pr, Action{Kind: "merge", Value: "squash", Expect: "abc1234567"}); !errors.Is(err, ErrConflict) || rec.last("merge")["sha"] != "abc1234567" {
		t.Fatalf("merge 409: %v %v", err, rec.last("merge"))
	}
	if _, err := g.Write(ctx, ws, "tok", pr, Action{Kind: "merge", Value: "fast-forward", Expect: "abc1234567"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad merge method: %v", err)
	}
	if _, err := g.Write(ctx, ws, "tok", pr, Action{Kind: "request_changes", Expect: "abc1234567"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("request changes without text: %v", err)
	}
	if _, err := g.Write(ctx, ws, "tok", pr, Action{Kind: "approve", Value: "lgtm", Expect: "abc1234567"}); err != nil || rec.last("review")["event"] != "APPROVE" || rec.last("review")["commit_id"] != "abc1234567" {
		t.Fatalf("approve: %v %v", err, rec.last("review"))
	}
	if _, err := g.Write(ctx, ws, "tok", pr, Action{Kind: "rerun_failed", Expect: "abc1234567"}); err != nil || rec.n("rerun") != 1 {
		t.Fatalf("rerun: %v %d", err, rec.n("rerun"))
	}
	if _, err := g.Write(ctx, ws, "tok", pr, Action{Kind: "request_review", Value: "@alice, bob"}); err != nil {
		t.Fatal(err)
	}
	if got := rec.last("rr")["reviewers"].([]any); len(got) != 2 || got[0] != "alice" {
		t.Fatalf("reviewers: %v", got)
	}
	if _, err := g.Write(ctx, ws, "tok", pr, Action{Kind: "request_review", Value: "bad/login"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad login: %v", err)
	}
	if _, err := g.Write(ctx, ws, "tok", core.Item{Kind: core.KindPR, NativeID: "acme/web#6"}, Action{Kind: "ready_for_review", Expect: "fff"}); err != nil ||
		rec.last("gql")["variables"].(map[string]any)["id"] != "PR_6" {
		t.Fatalf("ready: %v %v", err, rec.last("gql"))
	}
}

func TestNotionWrites(t *testing.T) {
	var rec recorder
	var sleeps atomic.Int32
	page := `{"id":"11111111-2222-3333-4444-555555555555","last_edited_time":"2026-12-01T10:00:00.000Z",
		"parent":{"type":"data_source_id","data_source_id":"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"},
		"properties":{"Status":{"type":"select","select":{"name":"Next"}}}}`
	f := newFakeAPI(t, map[string]http.HandlerFunc{
		"GET /users/me": jsonResp(`{"id":"bot","name":"Tracker"}`),
		"GET /pages/11111111222233334444555555555555":        jsonResp(page),
		"GET /data_sources/aaaaaaaabbbbccccddddeeeeeeeeeeee": jsonResp(`{"properties":{"Status":{"type":"select","select":{"options":[{"name":"Next"},{"name":"Active"}]}}}}`),
		"PATCH /pages/11111111-2222-3333-4444-555555555555":  rec.h("patch", 200, `{}`),
		"POST /comments": rec.h("comment", 200, `{}`),
	}, nil)
	n := NewNotion(testHTTP(&sleeps), f.srv.URL)
	ctx := context.Background()
	src := core.NotionSource{ID: "aaaaaaaabbbbccccddddeeeeeeeeeeee", StatusProp: "Status"}
	ws := core.Workspace{Notion: core.NotionCfg{Sources: []core.NotionSource{src}}}
	it := core.Item{Kind: core.KindProject, NativeID: "11111111222233334444555555555555", Title: "Proj"}

	specs, err := n.Actions(ctx, ws, "tok", it)
	if err != nil || len(specs) != 2 || specs[0].Default != "Next" || specs[0].Expect != "2026-12-01T10:00:00.000Z" {
		t.Fatalf("actions: %v %+v", err, specs)
	}
	if _, err := n.Write(ctx, core.Workspace{}, "tok", it, Action{Kind: "comment", Value: "x"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("page outside configured sources: %v", err)
	}
	if _, err := n.Write(ctx, ws, "tok", it, Action{Kind: "set_status", Value: "Active", Expect: "2026-11-01T00:00:00.000Z"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("edited since: %v", err)
	}
	if _, err := n.Write(ctx, ws, "tok", it, Action{Kind: "set_status", Value: "Done", Expect: "2026-12-01T10:00:00.000Z"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown option: %v", err)
	}
	if _, err := n.Write(ctx, ws, "tok", it, Action{Kind: "set_status", Value: "Active", Expect: "2026-12-01T10:00:00.000Z"}); err != nil {
		t.Fatal(err)
	}
	if got := rec.last("patch")["properties"].(map[string]any)["Status"].(map[string]any)["select"].(map[string]any)["name"]; got != "Active" {
		t.Fatalf("patch body: %v", rec.last("patch"))
	}
	if _, err := n.Write(ctx, ws, "tok", it, Action{Kind: "comment", Value: "looks good"}); err != nil || rec.last("comment")["parent"].(map[string]any)["page_id"] == "" {
		t.Fatalf("comment: %v %v", err, rec.last("comment"))
	}
}
