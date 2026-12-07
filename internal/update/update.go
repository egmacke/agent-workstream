// Package update watches for newer agent-workstream releases while the service
// runs.
//
// A check is one HEAD request to github.com, made shortly after start and then
// every Interval. Nothing here can fail the service: an unreachable release
// server only leaves the last answer in place and records the error.
package update

import (
	"context"
	"sync"
	"time"

	"github.com/egmacke/agent-workstream/internal/release"
)

const (
	// Interval is the quiet period between two checks.
	Interval = 6 * time.Hour
	// FirstDelay keeps the check out of the way of start-up.
	FirstDelay = time.Minute
	// EnvDisable turns the periodic check off.
	EnvDisable = "AGENT_WORKSTREAM_NO_UPDATE_CHECK"
	// EnvBaseURL points the check and upgrades at another release server,
	// for tests.
	EnvBaseURL = "AGENT_WORKSTREAM_UPDATE_BASE_URL"
)

// Status is what the dashboard shows about updates.
type Status struct {
	Current string `json:"current"`
	// Release is true when the running build is a published release. A source
	// build cannot be placed relative to one, so it is never offered an update.
	Release   bool      `json:"release"`
	Enabled   bool      `json:"enabled"`
	Latest    string    `json:"latest,omitempty"`
	Available bool      `json:"available"`
	URL       string    `json:"url,omitempty"`
	CheckedAt time.Time `json:"checked_at,omitzero"`
	Error     string    `json:"error,omitempty"`
	Checking  bool      `json:"checking,omitempty"`
}

// Checker holds the latest answer and refreshes it in the background.
type Checker struct {
	Current string
	Source  release.Source
	Enabled bool
	// OnChange is called after each check, for example to tell open tabs.
	OnChange func()
	Now      func() time.Time

	mu sync.Mutex
	st Status
}

// New returns a checker for the running version.
func New(current string, src release.Source, enabled bool) *Checker {
	return &Checker{Current: current, Source: src, Enabled: enabled, Now: time.Now}
}

// Status returns the latest answer.
func (c *Checker) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.st
	st.Current = c.Current
	st.Release = release.IsReleaseTag(c.Current)
	st.Enabled = c.Enabled
	return st
}

// Run checks after FirstDelay and then every Interval until ctx ends. It
// returns at once when checks are off or the build is not a release.
func (c *Checker) Run(ctx context.Context) {
	if !c.Enabled || !release.IsReleaseTag(c.Current) {
		return
	}
	t := time.NewTimer(FirstDelay)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		c.Check(ctx)
		t.Reset(Interval)
	}
}

// Check asks the release server now and returns the new status.
func (c *Checker) Check(ctx context.Context) Status {
	c.mu.Lock()
	c.st.Checking = true
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	tag, err := c.Source.Latest(ctx)

	c.mu.Lock()
	c.st.Checking = false
	if err != nil {
		c.st.Error = err.Error()
	} else {
		c.st.Error = ""
		c.st.CheckedAt = c.Now().UTC()
		c.st.Latest = tag
		c.st.URL = c.Source.PageURL(tag)
		order, ok := release.Compare(c.Current, tag)
		c.st.Available = ok && order < 0
	}
	c.mu.Unlock()
	if c.OnChange != nil {
		c.OnChange()
	}
	return c.Status()
}
