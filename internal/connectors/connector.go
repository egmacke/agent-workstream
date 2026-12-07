// Package connectors implements read-only integrations with Shortcut, Notion
// and GitHub, plus the demo fixture source.
package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

// Connector reads one provider for one workspace.
type Connector interface {
	// Name is the provider key: shortcut | notion | github | demo.
	Name() string
	// Sync reads the provider. cursor is the value returned by the previous
	// successful sync ("" for a full sync). Implementations must respect ctx.
	Sync(ctx context.Context, ws core.Workspace, token string, cursor string) (core.Snapshot, error)
}

// ErrUnauthorized is returned when credentials are missing or rejected.
var ErrUnauthorized = errors.New("unauthorized: check token and scopes")

// HTTP is a small JSON client with timeouts, bounded retries and
// rate-limit backoff (Retry-After / X-RateLimit-Reset aware).
type HTTP struct {
	Client     *http.Client
	MaxRetries int
	// Sleep is replaceable in tests; nil waits on a timer that ctx cancels.
	Sleep func(time.Duration)
}

func NewHTTP() *HTTP {
	return &HTTP{
		Client:     &http.Client{Timeout: 20 * time.Second},
		MaxRetries: 4,
	}
}

// Do sends a request built by mk (called again on each retry) and decodes
// a JSON response into out (if non-nil). It returns the response headers.
func (h *HTTP) Do(ctx context.Context, mk func() (*http.Request, error), out any) (http.Header, error) {
	var lastErr error
	for attempt := 0; attempt <= h.MaxRetries; attempt++ {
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
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			if err := h.backoff(ctx, attempt, 0); err != nil {
				return nil, err
			}
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		switch {
		case resp.StatusCode == 401:
			return resp.Header, ErrUnauthorized
		case resp.StatusCode == 403 && !isRateLimited(resp):
			return resp.Header, fmt.Errorf("%w (HTTP 403: %s)", ErrUnauthorized, snippet(body))
		case resp.StatusCode == 429 || (resp.StatusCode == 403 && isRateLimited(resp)) || resp.StatusCode >= 500:
			lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet(body))
			if err := h.backoff(ctx, attempt, retryAfter(resp)); err != nil {
				return resp.Header, err
			}
			continue
		case resp.StatusCode >= 400:
			return resp.Header, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet(body))
		}
		if out != nil && len(body) > 0 {
			if err := json.Unmarshal(body, out); err != nil {
				return resp.Header, fmt.Errorf("decode: %w", err)
			}
		}
		return resp.Header, nil
	}
	return nil, fmt.Errorf("giving up after retries: %w", lastErr)
}

// backoff waits before a retry; it returns ctx's error if ctx ends first.
func (h *HTTP) backoff(ctx context.Context, attempt int, hint time.Duration) error {
	d := hint
	if d <= 0 {
		d = time.Duration(500*(1<<attempt)) * time.Millisecond
		d += time.Duration(rand.Intn(250)) * time.Millisecond
	}
	if d > 60*time.Second {
		d = 60 * time.Second
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if h.Sleep != nil {
		h.Sleep(d)
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func isRateLimited(resp *http.Response) bool {
	return resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != ""
}

func retryAfter(resp *http.Response) time.Duration {
	if v := resp.Header.Get("Retry-After"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return time.Duration(n) * time.Second
		}
	}
	if v := resp.Header.Get("X-RateLimit-Reset"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			d := time.Until(time.Unix(n, 0))
			if d > 0 {
				return d
			}
		}
	}
	return 0
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// Truncate shortens s to n runes.
func Truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
