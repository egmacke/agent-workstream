package connectors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// descLimit bounds descriptions/bodies stored in Item.Data.
const descLimit = 600

// request returns a request factory for HTTP.Do. body (if non-nil) is
// JSON-encoded once and replayed on retries.
func request(method, u string, headers map[string]string, body any) func() (*http.Request, error) {
	var payload []byte
	var encErr error
	if body != nil {
		payload, encErr = json.Marshal(body)
	}
	return func() (*http.Request, error) {
		if encErr != nil {
			return nil, encErr
		}
		var r *bytes.Reader
		if payload != nil {
			r = bytes.NewReader(payload)
		}
		var req *http.Request
		var err error
		if r != nil {
			req, err = http.NewRequest(method, u, r)
		} else {
			req, err = http.NewRequest(method, u, nil)
		}
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		return req, nil
	}
}

// resolveURL resolves ref (absolute URL or absolute/relative path) against base.
func resolveURL(base, ref string) (string, error) {
	b, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	r, err := url.Parse(ref)
	if err != nil {
		return "", err
	}
	return b.ResolveReference(r).String(), nil
}

// forEach runs fn(i) for i in [0,n) with at most limit concurrent calls.
// It returns the first error; remaining work is skipped once one occurs.
func forEach(ctx context.Context, n, limit int, fn func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	sem := make(chan struct{}, limit)
	for i := 0; i < n; i++ {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := fn(ctx, i); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// parseTime accepts RFC3339 (with or without fractional seconds); zero on failure.
func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(s))
	if err != nil {
		return time.Time{}
	}
	return t
}

func cursorOf(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// fatal reports whether a secondary-endpoint error must abort the sync:
// rejected credentials (401) or cancellation. 403/404 on optional data is not.
func fatal(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return true
	}
	return errors.Is(err, ErrUnauthorized) && !strings.Contains(err.Error(), "HTTP 403")
}
