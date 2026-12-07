package claude

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

// Sessions cut off mid-task by a dashboard (or host) restart are noted
// here, and resumed the next time someone opens the dashboard, so a
// person is around when agents start spending again.

const (
	resumePendingKey   = "resume_pending"
	resumePendingTTL   = 24 * time.Hour
	dashboardResumeMsg = "The agent-workstream dashboard restarted, which stopped this session mid-task. " +
		"Check the current state of the work (files, git status, anything you were running) and continue where you left off."
)

type pendingResume struct {
	ID        string    `json:"id"`
	Env       string    `json:"env"`
	Cwd       string    `json:"cwd"`
	SessionID string    `json:"session_id"`
	Workspace string    `json:"workspace"`
	Why       string    `json:"why"`
	At        time.Time `json:"at"`
}

func wasWorking(s core.Session) bool {
	return s.Status == core.SRunning || s.Status == core.SWaitingApproval || s.Status == core.SWaitingInput
}

// notePendingResume records a session to resume on the next page load.
func (m *Manager) notePendingResume(s core.Session, why string) {
	if s.SessionID == "" || s.Cwd == "" {
		return
	}
	m.resumeMu.Lock()
	defer m.resumeMu.Unlock()
	list := m.loadPendingResumes()
	for _, p := range list {
		if p.ID == s.ID {
			return
		}
	}
	list = append(list, pendingResume{ID: s.ID, Env: s.Env, Cwd: s.Cwd, SessionID: s.SessionID, Workspace: s.Workspace, Why: why, At: time.Now()})
	b, _ := json.Marshal(list)
	_ = m.st.SetSetting(resumePendingKey, string(b))
}

func (m *Manager) loadPendingResumes() []pendingResume {
	var list []pendingResume
	_ = json.Unmarshal([]byte(m.st.Setting(resumePendingKey)), &list)
	return list
}

// ResumeResult reports what ResumePending did.
type ResumeResult struct {
	Resumed []string `json:"resumed"` // session ids
	Failed  []string `json:"failed"`
}

// ResumePending resumes the sessions noted as cut off mid-task (once each,
// at most 3 automatic resumes per session a day) and clears the list.
func (m *Manager) ResumePending() ResumeResult {
	m.resumeMu.Lock()
	list := m.loadPendingResumes()
	_ = m.st.SetSetting(resumePendingKey, "[]")
	m.resumeMu.Unlock()
	res := ResumeResult{Resumed: []string{}, Failed: []string{}}
	for _, p := range list {
		if time.Since(p.At) > resumePendingTTL || !m.mayAutoResume(p.ID) {
			continue
		}
		s, err := m.Start(StartOpts{Env: p.Env, Cwd: p.Cwd, Resume: p.SessionID, Prompt: dashboardResumeMsg, PermissionMode: "auto", Workspace: p.Workspace})
		if err != nil {
			m.log.Warn("auto-resume failed", "session", p.ID, "err", err)
			m.st.AppendTranscript(p.ID, "error", "Automatic resume failed: "+err.Error())
			res.Failed = append(res.Failed, p.ID)
			continue
		}
		m.st.Audit("session.autoresume", fmt.Sprintf("%s env=%s after %s", s.ID, p.Env, p.Why))
		res.Resumed = append(res.Resumed, s.ID)
	}
	if len(list) > 0 {
		m.Notify()
	}
	return res
}
