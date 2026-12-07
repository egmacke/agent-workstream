package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

// fakeAPI is an httptest server routing on "METHOD /path". failures holds
// status codes served (with Retry-After) before the real handler for a key.
type fakeAPI struct {
	t        *testing.T
	routes   map[string]http.HandlerFunc
	mu       sync.Mutex
	failures map[string][]int
	srv      *httptest.Server
}

func newFakeAPI(t *testing.T, routes map[string]http.HandlerFunc, failures map[string][]int) *fakeAPI {
	f := &fakeAPI{t: t, routes: routes, failures: map[string][]int{}}
	for k, v := range failures {
		f.failures[k] = append([]int(nil), v...)
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	key := r.Method + " " + r.URL.Path
	f.mu.Lock()
	if q := f.failures[key]; len(q) > 0 {
		code := q[0]
		f.failures[key] = q[1:]
		f.mu.Unlock()
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, `{"message":"injected"}`)
		return
	}
	f.mu.Unlock()
	h, ok := f.routes[key]
	if !ok {
		http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
		return
	}
	h(w, r)
}

// jsonResp returns a handler writing body verbatim as JSON.
func jsonResp(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}
}

func testHTTP(sleeps *atomic.Int32) *HTTP {
	h := NewHTTP()
	h.Sleep = func(time.Duration) { sleeps.Add(1) }
	return h
}

func itemByRef(t *testing.T, snap core.Snapshot, ref string) core.Item {
	t.Helper()
	for _, it := range snap.Items {
		if it.Ref == ref {
			return it
		}
	}
	t.Fatalf("item %q not found", ref)
	return core.Item{}
}

func hasLink(snap core.Snapshot, src, dst, kind string) bool {
	for _, l := range snap.Links {
		if l.Src == src && l.Dst == dst && l.Kind == kind {
			return true
		}
	}
	return false
}

func decodeData[T any](t *testing.T, it core.Item) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(it.Data, &v); err != nil {
		t.Fatalf("decode data for %s: %v", it.Ref, err)
	}
	return v
}

// A cancelled context ends a retry wait at once.
func TestHTTPBackoffHonoursContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := NewHTTP().Do(ctx, request("GET", srv.URL, nil, nil), nil)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Fatalf("err = %v after %v", err, time.Since(start))
	}
}
