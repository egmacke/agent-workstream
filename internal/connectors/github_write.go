package connectors

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/egmacke/agent-workstream/internal/core"
)

func (g *GitHub) Whoami(ctx context.Context, token string) (WhoAmI, error) {
	var me struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Name  string `json:"name"`
	}
	hdr, err := g.get(ctx, token, "/user", &me)
	if err != nil {
		return WhoAmI{}, err
	}
	// Classic tokens report their scopes; fine-grained tokens do not.
	return WhoAmI{ID: strconv.FormatInt(me.ID, 10), Login: me.Login, Name: me.Name, Scopes: hdr.Get("X-OAuth-Scopes")}, nil
}

type ghPRNow struct {
	NodeID string `json:"node_id"`
	State  string `json:"state"`
	Draft  bool   `json:"draft"`
	Merged bool   `json:"merged"`
	User   ghUser `json:"user"`
	Head   struct {
		SHA string `json:"sha"`
	} `json:"head"`
	HTMLURL string `json:"html_url"`
}

var ghRepoRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// prRef splits an item's native id ("owner/repo#12") and checks the repo
// is one this workspace is configured for.
func prRef(ws core.Workspace, it core.Item) (repo string, num int, err error) {
	full, n, ok := strings.Cut(it.NativeID, "#")
	num, convErr := strconv.Atoi(n)
	if !ok || convErr != nil || num <= 0 || !ghRepoRe.MatchString(full) {
		return "", 0, fmt.Errorf("%w: not a pull request id", ErrInvalid)
	}
	for _, r := range ws.GitHub.Repos {
		if strings.EqualFold(strings.TrimSpace(r), full) {
			return full, num, nil
		}
	}
	return "", 0, fmt.Errorf("%w: %s is not one of this workspace's repositories", ErrInvalid, full)
}

func (g *GitHub) prNow(ctx context.Context, token, repo string, num int) (ghPRNow, error) {
	var pr ghPRNow
	_, err := g.get(ctx, token, fmt.Sprintf("/repos/%s/pulls/%d", repo, num), &pr)
	return pr, err
}

func (g *GitHub) send(ctx context.Context, token, method, path string, body, out any) error {
	if _, err := g.h.Send(ctx, request(method, g.base+path, g.headers(token), body), out); err != nil {
		return fmt.Errorf("github %s %s: %w", method, path, err)
	}
	return nil
}

func (g *GitHub) failedRuns(ctx context.Context, token, repo, sha string) ([]int64, error) {
	var resp struct {
		Runs []struct {
			ID         int64  `json:"id"`
			Conclusion string `json:"conclusion"`
		} `json:"workflow_runs"`
	}
	if _, err := g.get(ctx, token, fmt.Sprintf("/repos/%s/actions/runs?head_sha=%s&per_page=50", repo, sha), &resp); err != nil {
		return nil, err
	}
	var ids []int64
	for _, r := range resp.Runs {
		switch r.Conclusion {
		case "failure", "timed_out", "cancelled", "startup_failure":
			ids = append(ids, r.ID)
		}
	}
	return ids, nil
}

func (g *GitHub) Actions(ctx context.Context, ws core.Workspace, token string, it core.Item) ([]ActionSpec, error) {
	if it.Kind != core.KindPR {
		return nil, nil
	}
	repo, num, err := prRef(ws, it)
	if err != nil {
		return nil, err
	}
	pr, err := g.prNow(ctx, token, repo, num)
	if err != nil {
		return nil, err
	}
	me, err := g.Whoami(ctx, token)
	if err != nil {
		return nil, err
	}
	out := []ActionSpec{{Kind: "comment", Label: "Comment", Input: "text"}}
	if pr.State != "open" || pr.Merged {
		return out, nil
	}
	sha := pr.Head.SHA
	if !strings.EqualFold(pr.User.Login, me.Login) {
		out = append(out,
			ActionSpec{Kind: "approve", Label: "Approve", Input: "text", Expect: sha, Hint: "Optional review comment"},
			ActionSpec{Kind: "request_changes", Label: "Request changes", Input: "text", Expect: sha, Hint: "Say what needs to change"})
	}
	out = append(out, ActionSpec{Kind: "request_review", Label: "Request review", Input: "logins", Hint: "GitHub logins, comma separated"})
	if pr.Draft {
		out = append(out, ActionSpec{Kind: "ready_for_review", Label: "Mark ready for review", Expect: sha})
	}
	if runs, err := g.failedRuns(ctx, token, repo, sha); err == nil && len(runs) > 0 {
		out = append(out, ActionSpec{Kind: "rerun_failed", Label: fmt.Sprintf("Re-run failed jobs (%d runs)", len(runs)), Expect: sha})
	}
	if !pr.Draft {
		out = append(out, ActionSpec{Kind: "merge", Label: "Merge", Input: "choice", Choices: []string{"squash", "merge", "rebase"}, Default: "squash",
			Danger: true, Expect: sha, Hint: "Merges head " + shortSHA(sha) + "; refused if new commits were pushed"})
	}
	return out, nil
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

var ghLoginRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)

func (g *GitHub) Write(ctx context.Context, ws core.Workspace, token string, it core.Item, a Action) (Result, error) {
	if it.Kind != core.KindPR {
		return Result{}, fmt.Errorf("%w: not a pull request", ErrInvalid)
	}
	repo, num, err := prRef(ws, it)
	if err != nil {
		return Result{}, err
	}
	base := fmt.Sprintf("/repos/%s/pulls/%d", repo, num)
	if a.Kind == "comment" {
		text, err := checkComment(a.Value)
		if err != nil {
			return Result{}, err
		}
		var c struct {
			HTMLURL string `json:"html_url"`
		}
		if err := g.send(ctx, token, "POST", fmt.Sprintf("/repos/%s/issues/%d/comments", repo, num), map[string]string{"body": text}, &c); err != nil {
			return Result{}, err
		}
		return Result{Message: "Comment added to " + it.Ref, URL: firstNonEmpty(c.HTMLURL, it.URL)}, nil
	}
	pr, err := g.prNow(ctx, token, repo, num)
	if err != nil {
		return Result{}, err
	}
	if pr.State != "open" || pr.Merged {
		return Result{}, fmt.Errorf("%w: %s is no longer open", ErrConflict, it.Ref)
	}
	if a.Expect != "" && a.Expect != pr.Head.SHA {
		return Result{}, fmt.Errorf("%w: new commits were pushed to %s (head is now %s); refresh and review again", ErrConflict, it.Ref, shortSHA(pr.Head.SHA))
	}
	switch a.Kind {
	case "approve", "request_changes":
		body := strings.TrimSpace(a.Value)
		event := "APPROVE"
		if a.Kind == "request_changes" {
			event = "REQUEST_CHANGES"
			if body == "" {
				return Result{}, fmt.Errorf("%w: say what needs to change", ErrInvalid)
			}
		}
		if len(body) > 10000 {
			return Result{}, fmt.Errorf("%w: review is longer than 10,000 characters", ErrInvalid)
		}
		req := map[string]string{"event": event, "commit_id": pr.Head.SHA}
		if body != "" {
			req["body"] = body
		}
		if err := g.send(ctx, token, "POST", base+"/reviews", req, nil); err != nil {
			return Result{}, err
		}
		verb := "Approved"
		if event == "REQUEST_CHANGES" {
			verb = "Requested changes on"
		}
		return Result{Message: verb + " " + it.Ref, URL: it.URL}, nil
	case "request_review":
		var logins []string
		for _, l := range strings.FieldsFunc(a.Value, func(r rune) bool { return r == ',' || r == ' ' }) {
			l = strings.TrimPrefix(strings.TrimSpace(l), "@")
			if !ghLoginRe.MatchString(l) {
				return Result{}, fmt.Errorf("%w: %q is not a GitHub login", ErrInvalid, l)
			}
			logins = append(logins, l)
		}
		if len(logins) == 0 || len(logins) > 15 {
			return Result{}, fmt.Errorf("%w: give between 1 and 15 logins", ErrInvalid)
		}
		if err := g.send(ctx, token, "POST", base+"/requested_reviewers", map[string][]string{"reviewers": logins}, nil); err != nil {
			return Result{}, err
		}
		return Result{Message: "Review requested from " + strings.Join(logins, ", "), URL: it.URL}, nil
	case "ready_for_review":
		if !pr.Draft {
			return Result{Message: it.Ref + " is already ready for review", URL: it.URL}, nil
		}
		var resp struct {
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		q := map[string]any{
			"query":     "mutation($id:ID!){markPullRequestReadyForReview(input:{pullRequestId:$id}){pullRequest{isDraft}}}",
			"variables": map[string]string{"id": pr.NodeID},
		}
		if err := g.send(ctx, token, "POST", "/graphql", q, &resp); err != nil {
			return Result{}, err
		}
		if len(resp.Errors) > 0 {
			return Result{}, fmt.Errorf("github: %s", resp.Errors[0].Message)
		}
		return Result{Message: it.Ref + " is ready for review", URL: it.URL}, nil
	case "rerun_failed":
		runs, err := g.failedRuns(ctx, token, repo, pr.Head.SHA)
		if err != nil {
			return Result{}, err
		}
		if len(runs) == 0 {
			return Result{}, fmt.Errorf("%w: no failed workflow runs for %s", ErrConflict, shortSHA(pr.Head.SHA))
		}
		for _, id := range runs {
			if err := g.send(ctx, token, "POST", fmt.Sprintf("/repos/%s/actions/runs/%d/rerun-failed-jobs", repo, id), nil, nil); err != nil {
				return Result{}, err
			}
		}
		return Result{Message: fmt.Sprintf("Re-running failed jobs in %d workflow runs", len(runs)), URL: it.URL}, nil
	case "merge":
		method := a.Value
		if method != "merge" && method != "squash" && method != "rebase" {
			return Result{}, fmt.Errorf("%w: merge method must be merge, squash or rebase", ErrInvalid)
		}
		if a.Expect == "" {
			return Result{}, fmt.Errorf("%w: a merge must name the head commit it was reviewed at", ErrInvalid)
		}
		// sha makes GitHub refuse (409) if the head moved after our check.
		var resp struct {
			Merged  bool   `json:"merged"`
			Message string `json:"message"`
		}
		err := g.send(ctx, token, "PUT", base+"/merge", map[string]string{"merge_method": method, "sha": a.Expect}, &resp)
		if he, ok := asHTTPError(err); ok && he.Status == 405 {
			return Result{}, fmt.Errorf("%w: GitHub will not merge %s now: %s", ErrConflict, it.Ref, he.Body)
		}
		if err != nil {
			return Result{}, err
		}
		return Result{Message: fmt.Sprintf("%s merged (%s)", it.Ref, method), URL: it.URL}, nil
	}
	return Result{}, fmt.Errorf("%w: unknown GitHub action %q", ErrInvalid, a.Kind)
}
