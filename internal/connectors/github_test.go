package connectors

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/egmacke/agent-workstream/internal/core"
)

func githubRoutes(t *testing.T, base func() string) map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"GET /user": func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-GitHub-Api-Version") == "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			jsonResp(`{"login":"me"}`)(w, r)
		},
		"GET /repos/acme/web": jsonResp(`{"default_branch":"main"}`),
		"GET /repos/acme/web/pulls": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "2" {
				jsonResp(`[{"number":2,"title":"Stacked","html_url":"https://github.com/acme/web/pull/2","user":{"login":"bob"},
					"draft":true,"updated_at":"2026-11-22T00:00:00Z","head":{"ref":"feat-b","sha":"bbb"},"base":{"ref":"feat-a"}}]`)(w, r)
				return
			}
			w.Header().Set("Link", `<`+base()+`/repos/acme/web/pulls?state=open&per_page=100&page=2>; rel="next", <`+base()+`/repos/acme/web/pulls?page=2>; rel="last"`)
			jsonResp(`[{"number":1,"title":"Base","html_url":"https://github.com/acme/web/pull/1","user":{"login":"me"},
				"updated_at":"2026-11-20T00:00:00Z","head":{"ref":"feat-a","sha":"aaa"},"base":{"ref":"main"}}]`)(w, r)
		},
		"GET /repos/acme/web/pulls/1": jsonResp(`{"number":1,"title":"Base","html_url":"https://github.com/acme/web/pull/1","user":{"login":"me"},
			"body":"hello","mergeable":true,"mergeable_state":"clean","head":{"ref":"feat-a","sha":"aaa"},"base":{"ref":"main"},
			"requested_reviewers":[{"login":"dave"}]}`),
		"GET /repos/acme/web/pulls/2": jsonResp(`{"number":2,"title":"Stacked","html_url":"https://github.com/acme/web/pull/2","user":{"login":"bob"},
			"draft":true,"mergeable":null,"mergeable_state":"unknown","head":{"ref":"feat-b","sha":"bbb"},"base":{"ref":"feat-a"},
			"requested_teams":[{"slug":"core"}]}`),
		"GET /repos/acme/web/pulls/1/reviews": jsonResp(`[
			{"user":{"login":"bob"},"state":"COMMENTED","submitted_at":"2026-11-20T01:00:00Z"},
			{"user":{"login":"bob"},"state":"APPROVED","submitted_at":"2026-11-20T02:00:00Z"},
			{"user":{"login":"bob"},"state":"COMMENTED","submitted_at":"2026-11-20T03:00:00Z"},
			{"user":{"login":"carol"},"state":"COMMENTED","submitted_at":"2026-11-20T04:00:00Z"}]`),
		"GET /repos/acme/web/pulls/2/reviews": jsonResp(`[
			{"user":{"login":"me"},"state":"APPROVED","submitted_at":"2026-11-21T01:00:00Z"},
			{"user":{"login":"me"},"state":"CHANGES_REQUESTED","submitted_at":"2026-11-21T02:00:00Z"}]`),
		"GET /repos/acme/web/commits/aaa/check-runs": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "2" { // later pages count too
				jsonResp(`{"total_count":3,"check_runs":[{"name":"e2e","status":"in_progress","conclusion":null}]}`)(w, r)
				return
			}
			w.Header().Set("Link", `<`+base()+`/repos/acme/web/commits/aaa/check-runs?per_page=100&page=2>; rel="next"`)
			jsonResp(`{"total_count":3,"check_runs":[
				{"name":"build","status":"completed","conclusion":"success"},
				{"name":"lint","status":"completed","conclusion":"failure"}]}`)(w, r)
		},
		"GET /repos/acme/web/commits/aaa/status":     jsonResp(`{"state":"failure","statuses":[{"context":"ci/legacy","state":"error"}]}`),
		"GET /repos/acme/web/commits/bbb/check-runs": jsonResp(`{"total_count":0,"check_runs":[]}`),
		// bbb/status missing -> 404, must not fail the sync.
		"GET /repos/acme/web/branches/main/protection/required_pull_request_reviews": jsonResp(`{"required_approving_review_count":2}`),
		"GET /repos/acme/web/branches/feat-a/protection/required_pull_request_reviews": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"message":"Must have admin rights"}`, http.StatusForbidden)
		},
	}
}

func TestGitHubSync(t *testing.T) {
	ws := core.Workspace{ID: "w1", GitHub: core.GitHubCfg{Repos: []string{"acme/web"}}}
	tests := []struct {
		name       string
		failures   map[string][]int
		wantErr    error
		wantSleeps bool
	}{
		{name: "full sync with link pagination"},
		{name: "429 retry-after", failures: map[string][]int{"GET /repos/acme/web/pulls": {429}}, wantSleeps: true},
		{name: "401 unauthorized", failures: map[string][]int{"GET /user": {401}}, wantErr: ErrUnauthorized},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var api *fakeAPI
			api = newFakeAPI(t, githubRoutes(t, func() string { return api.srv.URL }), tc.failures)
			var sleeps atomic.Int32
			c := NewGitHub(testHTTP(&sleeps), api.srv.URL)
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
			if !snap.Full || snap.Cursor != "2026-11-22T00:00:00Z" || len(snap.Items) != 2 {
				t.Fatalf("full=%v cursor=%q items=%d", snap.Full, snap.Cursor, len(snap.Items))
			}

			p1 := itemByRef(t, snap, "web#1")
			if p1.ID != "github:w1:pr:acme/web#1" || p1.NativeID != "acme/web#1" || p1.State != "open" ||
				p1.StateType != core.StateStarted || p1.Owners[0] != "me" {
				t.Errorf("pr1 = %+v", p1)
			}
			d1 := decodeData[core.PRData](t, p1)
			if d1.Mergeable == nil || !*d1.Mergeable || d1.DefaultBranch != "main" || d1.RequiredApprovals != 2 ||
				d1.ReviewDecision != "APPROVED" || len(d1.Reviews) != 2 || d1.Reviews[0].State != "APPROVED" {
				t.Errorf("pr1 data = %+v", d1)
			}
			if c := d1.Checks; c.Total != 4 || c.Passed != 1 || c.Failed != 2 || c.Pending != 1 || len(c.Failing) != 2 || c.SHA != "aaa" {
				t.Errorf("pr1 checks = %+v", c)
			}

			p2 := itemByRef(t, snap, "web#2")
			d2 := decodeData[core.PRData](t, p2)
			if p2.State != "draft" || d2.Mergeable != nil || d2.ReviewDecision != "CHANGES_REQUESTED" ||
				d2.RequiredApprovals != 0 || len(d2.RequestedReviewers) != 1 || d2.RequestedReviewers[0] != "team:core" {
				t.Errorf("pr2 = %+v data %+v", p2, d2)
			}
			if !hasLink(snap, p2.ID, p1.ID, core.LinkStackedOn) || len(snap.Links) != 1 {
				t.Errorf("links = %+v", snap.Links)
			}
		})
	}
}

func TestLatestReviewsAndDecision(t *testing.T) {
	tests := []struct {
		name string
		in   []ghReview
		want string
	}{
		{"none", nil, "REVIEW_REQUIRED"},
		{"comment only", []ghReview{{User: ghUser{"a"}, State: "COMMENTED"}}, "REVIEW_REQUIRED"},
		{"approval then dismissed", []ghReview{{User: ghUser{"a"}, State: "APPROVED"}, {User: ghUser{"a"}, State: "DISMISSED"}}, "REVIEW_REQUIRED"},
		{"one approves one blocks", []ghReview{{User: ghUser{"a"}, State: "APPROVED"}, {User: ghUser{"b"}, State: "CHANGES_REQUESTED"}}, "CHANGES_REQUESTED"},
		{"blocked then approved", []ghReview{{User: ghUser{"a"}, State: "CHANGES_REQUESTED"}, {User: ghUser{"a"}, State: "APPROVED"}}, "APPROVED"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := reviewDecision(latestReviews(tc.in)); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
