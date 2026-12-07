package update

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/egmacke/agent-workstream/internal/release"
)

func serving(t *testing.T, tag string) release.Source {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/releases/tag/"+tag, http.StatusFound)
	})
	mux.HandleFunc("/releases/tag/"+tag, func(w http.ResponseWriter, r *http.Request) {})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return release.Source{BaseURL: srv.URL}
}

func TestCheckOffersNewerRelease(t *testing.T) {
	changed := 0
	c := New("v0.2.0", serving(t, "v0.3.0"), true)
	c.OnChange = func() { changed++ }
	st := c.Check(context.Background())
	if !st.Available || st.Latest != "v0.3.0" || st.CheckedAt.IsZero() || !st.Release || changed != 1 {
		t.Fatalf("status = %+v, changed %d", st, changed)
	}
	if st := New("v0.3.0", serving(t, "v0.3.0"), true).Check(context.Background()); st.Available {
		t.Fatal("offered the running version")
	}
	if st := New("v0.4.0", serving(t, "v0.3.0"), true).Check(context.Background()); st.Available {
		t.Fatal("offered a downgrade")
	}
	if st := New("dev", serving(t, "v0.3.0"), true).Check(context.Background()); st.Available || st.Release {
		t.Fatal("offered a release to a source build")
	}
}

func TestFailedCheckKeepsLastAnswer(t *testing.T) {
	c := New("v0.2.0", serving(t, "v0.3.0"), true)
	c.Check(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "down", 500) }))
	defer srv.Close()
	c.Source = release.Source{BaseURL: srv.URL}
	st := c.Check(context.Background())
	if st.Error == "" || !st.Available || st.Latest != "v0.3.0" {
		t.Fatalf("status = %+v", st)
	}
}

func TestRunReturnsWhenOff(t *testing.T) {
	done := make(chan struct{})
	go func() {
		New("v0.2.0", release.Source{}, false).Run(context.Background())
		New("dev", release.Source{}, true).Run(context.Background())
		close(done)
	}()
	<-done
}
