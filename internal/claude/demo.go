package claude

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

// demoDriver simulates controllable sessions so the approval, question and
// follow-up flows can be explored without Claude credentials. Demo sessions
// are labelled provider=demo everywhere they appear.
type demoDriver struct {
	m  *Manager
	mu sync.Mutex
	n  int
}

func newDemoDriver(m *Manager) *demoDriver { return &demoDriver{m: m} }

const demoEnv = "demo"

// seed creates a fixed set of demo sessions covering every status.
func (d *demoDriver) seed() {
	now := time.Now()
	type spec struct {
		native, name, kind, status, cwd, branch, ws, parent, output, waiting string
		age                                                                  time.Duration
	}
	specs := []spec{
		{"demo-a1", "sc-1042 retry webhook delivery", "app", core.SWaitingApproval, "/demo/synap/worktrees/sc-1042", "egmacke/sc-1042-retry-webhooks", "synap-demo", "", "I need to run the integration tests.", "", 2 * time.Minute},
		{"demo-a2", "sc-1007 dashboard filters", "interactive", core.SRunning, "/demo/synap/worktrees/sc-1007", "egmacke/sc-1007-filters", "synap-demo", "", "Refactoring filter state into a reducer…", "", 30 * time.Second},
		{"demo-a2s", "Explore", "subagent", core.SRunning, "/demo/synap/worktrees/sc-1007", "egmacke/sc-1007-filters", "synap-demo", "demo-a2", "Searching for filter usages", "", 20 * time.Second},
		{"demo-a3", "sc-1015 flaky e2e", "background", core.SWaitingInput, "/demo/synap/main", "egmacke/sc-1015-flaky-e2e", "synap-demo", "", "Should I quarantine the test or fix the race?", "input needed", 5 * time.Minute},
		{"demo-a4", "scratch: jq one-liners", "interactive", core.SIdle, "/demo/home/scratch", "", "", "", "Here is the jq filter you asked for.", "", 12 * time.Minute},
		{"demo-a5", "dotfiles cleanup", "background", core.SCompleted, "/demo/home/dotfiles", "main", "personal-demo", "", "Done. 14 files changed.", "", 3 * time.Hour},
		{"demo-a6", "old investigation (last seen running)", "interactive", core.SRunning, "/demo/synap/worktrees/sc-990", "egmacke/sc-990-perf", "synap-demo", "", "Profiling the query planner…", "", 26 * time.Hour},
	}
	for _, sp := range specs {
		id := "demo:" + d.m.cfg.Host + ":" + sp.native
		if _, ok := d.m.st.Session(id); ok {
			continue
		}
		s := core.Session{ID: id, Provider: "demo", Host: "demo-host", Env: demoEnv, Kind: sp.kind, SessionID: sp.native, Name: sp.name,
			Cwd: sp.cwd, Repo: "SynapLearning/synap", Branch: sp.branch, Worktree: sp.cwd, Status: sp.status, RawStatus: sp.status,
			StatusSource: "demo fixture", ObservedAt: now.Add(-sp.age), LastActivity: now.Add(-sp.age), StartedAt: now.Add(-sp.age - time.Hour),
			LastOutput: sp.output, WaitingFor: sp.waiting, Workspace: sp.ws}
		if sp.parent != "" {
			s.ParentID = "demo:" + d.m.cfg.Host + ":" + sp.parent
		}
		if sp.ws == "personal-demo" {
			s.Repo = "egmacke/dotfiles"
		}
		if sp.cwd == "/demo/home/scratch" {
			s.Repo = ""
		}
		if sp.native == "demo-a6" {
			s.Provider, s.StatusSource = "demo-stale", "demo fixture (no live evidence for 26h)"
		}
		_ = d.m.st.SaveSession(s)
	}
	// The first demo session is controllable and has a pending approval.
	id := "demo:" + d.m.cfg.Host + ":demo-a1"
	d.m.mu.Lock()
	d.m.controlled[id] = "demo:" + id
	d.m.mu.Unlock()
	if reqs, _ := d.m.st.Requests(id, true, 1); len(reqs) == 0 {
		d.request(id, "Bash", map[string]any{"command": "npm run test:integration -- webhooks", "description": "Run webhook integration tests"})
	}
	d.m.st.AppendTranscript(id, "user", "Make webhook delivery retry with backoff (sc-1042).")
	d.m.st.AppendTranscript(id, "assistant", "I added exponential backoff to WebhookSender and need to run the integration tests.")
}

func (d *demoDriver) request(id, tool string, input map[string]any) core.Request {
	b, _ := json.Marshal(input)
	now := time.Now()
	kind := "approval"
	if tool == "AskUserQuestion" {
		kind = "question"
	}
	r := core.Request{ID: newID(), SessionID: id, Kind: kind, Tool: tool, Input: b, Summary: summarizeTool(tool, b), Origin: "demo",
		CreatedAt: now, ExpiresAt: now.Add(d.m.cfg.RequestTTL), State: "pending"}
	_ = d.m.st.SaveRequest(r)
	s, _ := d.m.st.Session(id)
	if kind == "question" {
		s.Status = core.SWaitingInput
	} else {
		s.Status = core.SWaitingApproval
	}
	s.WaitingFor, s.ObservedAt = r.Summary, now
	_ = d.m.st.SaveSession(s)
	d.m.st.AppendTranscript(id, "request", kind+": "+r.Summary)
	return r
}

func (d *demoDriver) update(id string, f func(*core.Session)) {
	s, ok := d.m.st.Session(id)
	if !ok {
		return
	}
	f(&s)
	s.ObservedAt, s.LastActivity = time.Now(), time.Now()
	_ = d.m.st.SaveSession(s)
	d.m.Notify()
}

func (d *demoDriver) start(o StartOpts) (core.Session, error) {
	d.mu.Lock()
	d.n++
	n := d.n
	d.mu.Unlock()
	native := fmt.Sprintf("demo-new-%d", n)
	id := "demo:" + d.m.cfg.Host + ":" + native
	s := core.Session{ID: id, Provider: "demo", Host: "demo-host", Env: demoEnv, Kind: "app", SessionID: native, Name: d.m.sessionName(o), NamePinned: true,
		Cwd: o.Cwd, Status: core.SRunning, StatusSource: "demo simulator", ObservedAt: time.Now(), StartedAt: time.Now(), LastActivity: time.Now(),
		Controllable: true, Workspace: o.Workspace}
	_ = d.m.st.SaveSession(s)
	d.m.mu.Lock()
	d.m.controlled[id] = "demo:" + id
	d.m.mu.Unlock()
	d.m.st.AppendTranscript(id, "user", o.Prompt)
	if o.LinkItem != "" {
		_ = d.m.st.SetManualLink(o.Workspace, core.Link{Src: o.LinkItem, Dst: id, Kind: core.LinkSession, Evidence: "started from dashboard"}, core.OriginManual)
	}
	go func() {
		time.Sleep(800 * time.Millisecond)
		d.m.st.AppendTranscript(id, "assistant", "Before I change anything: which approach do you prefer?")
		d.request(id, "AskUserQuestion", map[string]any{"questions": []any{map[string]any{
			"question": "Which approach should I take?", "header": "Approach", "multiSelect": false,
			"options": []any{map[string]any{"label": "Minimal fix", "description": "Smallest change that passes tests"}, map[string]any{"label": "Refactor", "description": "Restructure the module first"}},
		}}})
		d.m.Notify()
	}()
	d.m.Notify()
	return s, nil
}

func (d *demoDriver) send(id, text string) error {
	d.update(id, func(s *core.Session) { s.Status, s.WaitingFor = core.SRunning, "" })
	go func() {
		time.Sleep(700 * time.Millisecond)
		if strings.Contains(strings.ToLower(text), "test") || strings.Contains(strings.ToLower(text), "run") {
			d.m.st.AppendTranscript(id, "assistant", "I'll run the checks.")
			d.request(id, "Bash", map[string]any{"command": "make test", "description": "Run tests"})
			d.m.Notify()
			return
		}
		out := "(demo) Acknowledged: " + Truncate(text, 200)
		d.m.st.AppendTranscript(id, "assistant", out)
		d.update(id, func(s *core.Session) { s.Status, s.LastOutput = core.SIdle, out })
	}()
	return nil
}

func (d *demoDriver) decide(r core.Request, behavior, msg string) {
	time.Sleep(150 * time.Millisecond)
	d.m.mu.Lock()
	ch := d.m.acks[r.ID]
	d.m.mu.Unlock()
	if ch != nil {
		ch <- BridgeEvent{Ev: "decision_ack", RequestID: r.ID, OK: true}
	}
	var out string
	switch {
	case r.Tool == "AskUserQuestion" && behavior == "allow":
		out = "(demo) Thanks, going with your choice."
	case behavior == "allow":
		out = "(demo) Ran `" + summarizeTool(r.Tool, r.Input) + "`: 42 passed."
	default:
		out = "(demo) Understood, I won't run that. " + msg
	}
	d.m.st.AppendTranscript(r.SessionID, "assistant", out)
	d.update(r.SessionID, func(s *core.Session) { s.Status, s.WaitingFor, s.LastOutput = core.SIdle, "", out })
}

func (d *demoDriver) interrupt(id string) error {
	d.m.st.AppendTranscript(id, "result", "interrupted")
	d.m.resolveBridgeRequests(id)
	d.update(id, func(s *core.Session) { s.Status, s.WaitingFor = core.SIdle, "" })
	return nil
}

func (d *demoDriver) close(id string) error {
	d.m.mu.Lock()
	delete(d.m.controlled, id)
	d.m.mu.Unlock()
	d.m.resolveBridgeRequests(id)
	d.update(id, func(s *core.Session) {
		s.Status, s.Controllable, s.ControlReason = core.SStopped, false, "Demo session closed."
	})
	return nil
}
