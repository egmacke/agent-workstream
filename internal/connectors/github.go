package connectors

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

const (
	githubAPI           = "https://api.github.com"
	githubMaxPRsPerRepo = 500
	githubKeepAllLimit  = 250
	githubDetailWorkers = 6
)

// GitHub reads open pull requests from the GitHub REST API.
type GitHub struct {
	h    *HTTP
	base string
}

func NewGitHub(h *HTTP, baseURL string) *GitHub {
	if baseURL == "" {
		baseURL = githubAPI
	}
	return &GitHub{h: h, base: strings.TrimRight(baseURL, "/")}
}

func (g *GitHub) Name() string { return "github" }

type ghUser struct {
	Login string `json:"login"`
}

type ghPR struct {
	Number             int      `json:"number"`
	Title              string   `json:"title"`
	HTMLURL            string   `json:"html_url"`
	Body               string   `json:"body"`
	Draft              bool     `json:"draft"`
	UpdatedAt          string   `json:"updated_at"`
	User               ghUser   `json:"user"`
	RequestedReviewers []ghUser `json:"requested_reviewers"`
	RequestedTeams     []struct {
		Slug string `json:"slug"`
	} `json:"requested_teams"`
	Head struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
	// Only present on the single-PR endpoint.
	Mergeable      *bool  `json:"mergeable"`
	MergeableState string `json:"mergeable_state"`
	Merged         bool   `json:"merged"`
}

type ghReview struct {
	User        ghUser `json:"user"`
	State       string `json:"state"`
	SubmittedAt string `json:"submitted_at"`
}

func (g *GitHub) headers(token string) map[string]string {
	return map[string]string{
		"Authorization":        "Bearer " + token,
		"Accept":               "application/vnd.github+json",
		"X-GitHub-Api-Version": "2022-11-28",
	}
}

func (g *GitHub) get(ctx context.Context, token, path string, out any) (http.Header, error) {
	u := path
	if !strings.HasPrefix(path, "http") {
		u = g.base + path
	}
	hdr, err := g.h.Do(ctx, request("GET", u, g.headers(token), nil), out)
	if err != nil {
		return hdr, fmt.Errorf("github GET %s: %w", path, err)
	}
	return hdr, nil
}

func (g *GitHub) Sync(ctx context.Context, ws core.Workspace, token, cursor string) (core.Snapshot, error) {
	if token == "" {
		return core.Snapshot{}, ErrUnauthorized
	}
	login := ws.GitHub.Login
	if login == "" {
		var me ghUser
		if _, err := g.get(ctx, token, "/user", &me); err != nil {
			return core.Snapshot{}, err
		}
		login = me.Login
	}

	now := time.Now()
	snap := core.Snapshot{Kinds: []string{core.KindPR}, Full: true}
	var maxUpdated time.Time
	for _, full := range ws.GitHub.Repos {
		full = strings.TrimSpace(full)
		if full == "" {
			continue
		}
		items, links, err := g.syncRepo(ctx, ws, token, login, full, now)
		if err != nil {
			return core.Snapshot{}, err
		}
		for _, it := range items {
			if it.UpdatedAt.After(maxUpdated) {
				maxUpdated = it.UpdatedAt
			}
		}
		snap.Items = append(snap.Items, items...)
		snap.Links = append(snap.Links, links...)
	}
	snap.Cursor = cursorOf(maxUpdated)
	if snap.Cursor == "" {
		snap.Cursor = cursor
	}
	return snap, nil
}

func (g *GitHub) syncRepo(ctx context.Context, ws core.Workspace, token, login, full string, now time.Time) ([]core.Item, []core.Link, error) {
	owner, name, ok := strings.Cut(full, "/")
	if !ok || owner == "" || name == "" {
		return nil, nil, fmt.Errorf("github: invalid repo %q (want owner/name)", full)
	}
	repoPath := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)

	var repo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if _, err := g.get(ctx, token, repoPath, &repo); err != nil {
		return nil, nil, err
	}

	var open []ghPR
	next := repoPath + "/pulls?state=open&per_page=100"
	for next != "" && len(open) < githubMaxPRsPerRepo {
		var page []ghPR
		hdr, err := g.get(ctx, token, next, &page)
		if err != nil {
			return nil, nil, err
		}
		open = append(open, page...)
		next = linkNext(hdr.Get("Link"))
	}
	if len(open) > githubMaxPRsPerRepo {
		open = open[:githubMaxPRsPerRepo]
	}

	kept := open
	if len(open) > githubKeepAllLimit {
		kept = nil
		for _, pr := range open {
			if relevantTo(pr, login) {
				kept = append(kept, pr)
			}
		}
	}

	// Required approvals per base branch; needs admin rights, so any error
	// just means "unknown" (0).
	required := map[string]int{}
	for _, pr := range kept {
		if _, done := required[pr.Base.Ref]; done {
			continue
		}
		var prot struct {
			Count int `json:"required_approving_review_count"`
		}
		_, err := g.get(ctx, token, repoPath+"/branches/"+url.PathEscape(pr.Base.Ref)+"/protection/required_pull_request_reviews", &prot)
		if err != nil && ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		required[pr.Base.Ref] = prot.Count
	}

	datas := make([]core.PRData, len(kept))
	err := forEach(ctx, len(kept), githubDetailWorkers, func(ctx context.Context, i int) error {
		d, err := g.prDetail(ctx, token, repoPath, full, kept[i])
		if err != nil {
			return err
		}
		d.DefaultBranch = repo.DefaultBranch
		d.RequiredApprovals = required[kept[i].Base.Ref] // read-only here
		datas[i] = d
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	items := make([]core.Item, len(kept))
	byHead := map[string]string{}
	for i, pr := range kept {
		native := fmt.Sprintf("%s#%d", full, pr.Number)
		state := "open"
		if datas[i].Draft {
			state = "draft"
		}
		items[i] = core.Item{
			ID:        core.ItemID("github", ws.ID, core.KindPR, native),
			Workspace: ws.ID,
			Provider:  "github",
			Kind:      core.KindPR,
			NativeID:  native,
			Ref:       fmt.Sprintf("%s#%d", name, pr.Number),
			Title:     pr.Title,
			State:     state,
			StateType: core.StateStarted,
			Owners:    []string{pr.User.Login},
			URL:       pr.HTMLURL,
			UpdatedAt: parseTime(pr.UpdatedAt),
			Data:      mustJSON(datas[i]),
			SyncedAt:  now,
		}
		byHead[pr.Head.Ref] = items[i].ID
	}

	var links []core.Link
	for i, pr := range kept {
		if dst, ok := byHead[pr.Base.Ref]; ok && dst != items[i].ID {
			links = append(links, core.Link{
				Workspace: ws.ID,
				Src:       items[i].ID,
				Dst:       dst,
				Kind:      core.LinkStackedOn,
				Origin:    core.OriginProvider,
				Evidence:  "base branch " + pr.Base.Ref + " is head of another PR",
				CreatedAt: now,
			})
		}
	}
	return items, links, nil
}

func relevantTo(pr ghPR, login string) bool {
	if strings.EqualFold(pr.User.Login, login) {
		return true
	}
	for _, r := range pr.RequestedReviewers {
		if strings.EqualFold(r.Login, login) {
			return true
		}
	}
	return false
}

func (g *GitHub) prDetail(ctx context.Context, token, repoPath, full string, pr ghPR) (core.PRData, error) {
	prPath := fmt.Sprintf("%s/pulls/%d", repoPath, pr.Number)
	var det ghPR
	if _, err := g.get(ctx, token, prPath, &det); err != nil {
		return core.PRData{}, err
	}
	if det.Number == 0 {
		det = pr
	}
	d := core.PRData{
		Repo:           full,
		Number:         det.Number,
		Author:         det.User.Login,
		Draft:          det.Draft,
		Merged:         det.Merged,
		HeadRef:        det.Head.Ref,
		HeadSHA:        det.Head.SHA,
		BaseRef:        det.Base.Ref,
		Mergeable:      det.Mergeable,
		MergeableState: det.MergeableState,
		Body:           Truncate(det.Body, descLimit),
	}
	for _, r := range det.RequestedReviewers {
		d.RequestedReviewers = append(d.RequestedReviewers, r.Login)
	}
	for _, t := range det.RequestedTeams {
		d.RequestedReviewers = append(d.RequestedReviewers, "team:"+t.Slug)
	}

	var reviews []ghReview
	if err := ghPages(ctx, g, token, prPath+"/reviews?per_page=100", func(p []ghReview) { reviews = append(reviews, p...) }); err != nil && fatal(ctx, err) {
		return d, err
	}
	d.Reviews = latestReviews(reviews)
	d.ReviewDecision = reviewDecision(d.Reviews)

	d.Checks = core.Checks{SHA: det.Head.SHA, URL: strings.TrimRight(det.HTMLURL, "/") + "/checks"}
	if det.HTMLURL == "" {
		d.Checks.URL = ""
	}
	if det.Head.SHA == "" {
		return d, nil
	}
	shaPath := repoPath + "/commits/" + url.PathEscape(det.Head.SHA)

	type checkRun struct {
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
	}
	var runs []checkRun
	if err := ghPages(ctx, g, token, shaPath+"/check-runs?per_page=100", func(p struct {
		CheckRuns []checkRun `json:"check_runs"`
	}) {
		runs = append(runs, p.CheckRuns...)
	}); err != nil && fatal(ctx, err) {
		return d, err
	}
	for _, r := range runs {
		d.Checks.Total++
		switch {
		case r.Status != "completed":
			d.Checks.Pending++
		case r.Conclusion == "failure" || r.Conclusion == "timed_out" || r.Conclusion == "cancelled" || r.Conclusion == "action_required":
			d.Checks.Failed++
			d.Checks.Failing = append(d.Checks.Failing, r.Name)
		default: // success, neutral, skipped, stale
			d.Checks.Passed++
		}
	}

	var status struct {
		Statuses []struct {
			Context string `json:"context"`
			State   string `json:"state"`
		} `json:"statuses"`
	}
	if _, err := g.get(ctx, token, shaPath+"/status", &status); err != nil && fatal(ctx, err) {
		return d, err
	}
	for _, s := range status.Statuses {
		d.Checks.Total++
		switch s.State {
		case "failure", "error":
			d.Checks.Failed++
			d.Checks.Failing = append(d.Checks.Failing, s.Context)
		case "pending":
			d.Checks.Pending++
		default:
			d.Checks.Passed++
		}
	}
	return d, nil
}

// latestReviews keeps each reviewer's latest decisive review; a COMMENTED
// review is kept only if the reviewer has nothing else. Input is chronological.
func latestReviews(in []ghReview) []core.Review {
	idx := map[string]int{}
	var out []core.Review
	for _, r := range in {
		if r.User.Login == "" || r.State == "PENDING" {
			continue
		}
		rv := core.Review{User: r.User.Login, State: r.State, At: parseTime(r.SubmittedAt)}
		i, ok := idx[rv.User]
		switch {
		case !ok:
			idx[rv.User] = len(out)
			out = append(out, rv)
		case rv.State != "COMMENTED" || out[i].State == "COMMENTED":
			out[i] = rv
		}
	}
	return out
}

func reviewDecision(reviews []core.Review) string {
	approved := 0
	for _, r := range reviews {
		switch r.State {
		case "CHANGES_REQUESTED":
			return "CHANGES_REQUESTED"
		case "APPROVED":
			approved++
		}
	}
	if approved > 0 {
		return "APPROVED"
	}
	return "REVIEW_REQUIRED"
}

// githubMaxPages caps how many pages ghPages follows for one list.
const githubMaxPages = 10

// ghPages GETs path and follows its Link rel="next" pages (at most
// githubMaxPages), handing each decoded page to add. Pages read before an
// error are kept.
func ghPages[T any](ctx context.Context, g *GitHub, token, path string, add func(T)) error {
	for n := 0; path != "" && n < githubMaxPages; n++ {
		var page T
		hdr, err := g.get(ctx, token, path, &page)
		if err != nil {
			return err
		}
		add(page)
		path = linkNext(hdr.Get("Link"))
	}
	return nil
}

// linkNext extracts the rel="next" URL from a GitHub Link header.
func linkNext(h string) string {
	for _, part := range strings.Split(h, ",") {
		seg := strings.Split(part, ";")
		if len(seg) < 2 {
			continue
		}
		u := strings.Trim(strings.TrimSpace(seg[0]), "<>")
		for _, p := range seg[1:] {
			if strings.TrimSpace(p) == `rel="next"` {
				return u
			}
		}
	}
	return ""
}
