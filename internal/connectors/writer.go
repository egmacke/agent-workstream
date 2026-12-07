package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/egmacke/agent-workstream/internal/core"
)

// Writes are explicit, user-initiated changes from the browser. Each one
// carries the state the user saw (Expect) so a change made elsewhere in
// the meantime is refused instead of overwritten.

// ActionSpec describes an action available on an item.
type ActionSpec struct {
	Kind    string   `json:"kind"`
	Label   string   `json:"label"`
	Input   string   `json:"input,omitempty"` // "" | text | choice | logins
	Choices []string `json:"choices,omitempty"`
	Default string   `json:"default,omitempty"`
	Danger  bool     `json:"danger,omitempty"` // needs a second confirmation
	Expect  string   `json:"expect,omitempty"` // current state token to send back
	Hint    string   `json:"hint,omitempty"`
}

// Action is one requested change.
type Action struct {
	Kind   string `json:"kind"`
	Value  string `json:"value,omitempty"`
	Expect string `json:"expect,omitempty"`
}

// Result reports what the provider did.
type Result struct {
	Message string `json:"message"`
	URL     string `json:"url,omitempty"`
}

// Writer is implemented by connectors that can change their provider.
type Writer interface {
	// Whoami validates a token and returns the identity it acts as.
	Whoami(ctx context.Context, token string) (WhoAmI, error)
	// Actions lists what can be done to an item now (may call the provider).
	Actions(ctx context.Context, ws core.Workspace, token string, it core.Item) ([]ActionSpec, error)
	// Write applies one action.
	Write(ctx context.Context, ws core.Workspace, token string, it core.Item, a Action) (Result, error)
}

// WhoAmI is the account behind a token.
type WhoAmI struct {
	ID     string `json:"id,omitempty"`
	Login  string `json:"login"` // GitHub login / Shortcut mention name / Notion bot name
	Name   string `json:"name,omitempty"`
	Scopes string `json:"scopes,omitempty"`
}

var (
	// ErrConflict: the item changed since the user looked at it.
	ErrConflict = errors.New("conflict")
	// ErrForbidden: the token is valid but lacks the permission for this change.
	ErrForbidden = errors.New("forbidden: the token lacks permission for this change")
	// ErrInvalid: the action or its value is not acceptable.
	ErrInvalid = errors.New("invalid")
)

// HTTPError keeps the status of a failed write.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Body) }

// Send performs a write. Unlike Do it never retries a request the
// provider may have applied: only rate-limit refusals are retried.
func (h *HTTP) Send(ctx context.Context, mk func() (*http.Request, error), out any) (http.Header, error) {
	for attempt := 0; attempt <= 2; attempt++ {
		req, err := mk()
		if err != nil {
			return nil, err
		}
		req = req.WithContext(ctx)
		if req.Header.Get("Accept") == "" {
			req.Header.Set("Accept", "application/json")
		}
		req.Header.Set("User-Agent", "agent-workstream/1 (local dashboard)")
		resp, err := h.Client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("request not confirmed (it may or may not have been applied; refresh to check): %w", err)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		switch {
		case resp.StatusCode == 429 || (resp.StatusCode == 403 && isRateLimited(resp)):
			h.backoff(ctx, attempt, retryAfter(resp))
			continue
		case resp.StatusCode == 401:
			return resp.Header, ErrUnauthorized
		case resp.StatusCode == 403:
			return resp.Header, fmt.Errorf("%w (%s)", ErrForbidden, snippet(body))
		case resp.StatusCode == 409 || resp.StatusCode == 412:
			return resp.Header, fmt.Errorf("%w: %s", ErrConflict, snippet(body))
		case resp.StatusCode >= 400:
			return resp.Header, &HTTPError{Status: resp.StatusCode, Body: snippet(body)}
		}
		if out != nil && len(body) > 0 {
			if err := json.Unmarshal(body, out); err != nil {
				return resp.Header, fmt.Errorf("decode: %w", err)
			}
		}
		return resp.Header, nil
	}
	return nil, errors.New("rate limited by the provider; try again shortly")
}

func checkComment(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("%w: comment is empty", ErrInvalid)
	}
	if len(s) > 10000 {
		return "", fmt.Errorf("%w: comment is longer than 10,000 characters", ErrInvalid)
	}
	return s, nil
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func asHTTPError(err error) (*HTTPError, bool) {
	var he *HTTPError
	if errors.As(err, &he) {
		return he, true
	}
	return nil, false
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
