package claude

import (
	"strings"
	"testing"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

func TestResumeAfterDashboardRestart(t *testing.T) {
	m := newTestManager(t)
	now := time.Now()
	save := func(id, status string) {
		_ = m.st.SaveSession(core.Session{ID: id, Provider: "bridge", Kind: "app", Controllable: true, Env: "demo", Cwd: "/demo/x",
			SessionID: strings.TrimPrefix(id, "local:"), Status: status, StartedAt: now, ObservedAt: now})
	}
	save("local:working", core.SRunning)
	save("local:asking", core.SWaitingApproval)
	save("local:done", core.SIdle)
	save("ssh:box:remote", core.SRunning) // a persistent node may still run it

	m.cleanupOrphans() // what a restart does

	var ids []string
	for _, p := range m.loadPendingResumes() {
		ids = append(ids, p.ID)
	}
	if strings.Join(ids, ",") != "local:working,local:asking" && strings.Join(ids, ",") != "local:asking,local:working" {
		t.Fatalf("pending = %v, want the two working sessions", ids)
	}
	if s, _ := m.st.Session("local:working"); s.Controllable || s.Kind != "history" {
		t.Errorf("interrupted session still controllable: %+v", s)
	}

	r := m.ResumePending()
	if len(r.Resumed) != 2 || len(r.Failed) != 0 {
		t.Fatalf("resume result %+v", r)
	}
	if again := m.ResumePending(); len(again.Resumed)+len(again.Failed) != 0 {
		t.Errorf("second page load resumed again: %+v", again)
	}

	// At most 3 automatic resumes per session a day.
	for i := 0; i < 3; i++ {
		save("local:loop", core.SRunning)
		m.cleanupOrphans()
		m.ResumePending()
	}
	save("local:loop", core.SRunning)
	m.cleanupOrphans()
	if r := m.ResumePending(); len(r.Resumed) != 0 {
		t.Errorf("fourth automatic resume in a day: %+v", r)
	}
}
