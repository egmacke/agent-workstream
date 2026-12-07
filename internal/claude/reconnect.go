package claude

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

// Reconnecting to SSH hosts. A persistent node keeps SDK sessions running
// while the connection is down; when it comes back the node replays the
// events the dashboard missed, and the dashboard re-attaches to sessions
// it controlled (also after the dashboard itself restarted). If the node
// restarted (the host rebooted, or the node was killed), its sessions are
// gone: they are marked interrupted and, if the environment asks for it,
// resumed.

const autoResumePrompt = "The machine running this session restarted, which interrupted you. " +
	"Check the current state of the work (files, git status, anything you were running) and continue where you left off."

// nodeState is what the dashboard remembers about an SSH host's node
// between its own restarts.
type nodeState struct {
	Instance string `json:"instance"`
	Seq      uint64 `json:"seq"`
}

func nodeStateKey(envID string) string { return "node." + envID }

func (m *Manager) loadNodeState(envID string) nodeState {
	var ns nodeState
	_ = json.Unmarshal([]byte(m.st.Setting(nodeStateKey(envID))), &ns)
	return ns
}

// persistNodeStates saves each runner's instance and last event number
// when they changed, so a restarted dashboard asks for the right replay.
func (m *Manager) persistNodeStates() {
	m.mu.Lock()
	runners := make([]*sshRunner, 0, len(m.runners))
	for _, r := range m.runners {
		runners = append(runners, r)
	}
	m.mu.Unlock()
	for _, r := range runners {
		r.mu.Lock()
		ns := nodeState{Instance: r.instance, Seq: r.lastSeq}
		r.mu.Unlock()
		if ns.Instance == "" {
			continue
		}
		b, _ := json.Marshal(ns)
		if m.st.Setting(nodeStateKey(r.envID)) != string(b) {
			_ = m.st.SetSetting(nodeStateKey(r.envID), string(b))
		}
	}
}

// remoteUp runs after each (re)connect to an SSH host.
// remoteHello runs on the connection's reader, before the events the
// node replays: sessions it still runs are re-adopted first, so their
// replayed requests and output are not dropped.
func (m *Manager) remoteHello(envID, prev string, h NodeHello) {
	env, ok := m.envByID(envID)
	if !ok {
		return
	}
	if prev != "" && prev != h.Instance {
		// A new node runs none of our sessions: they were interrupted.
		m.hostRestarted(env)
	} else {
		m.adoptHosted(env, h.Hosted)
	}
}

func (m *Manager) remoteUp(envID string, r *sshRunner, prev string, h NodeHello) {
	env, ok := m.envByID(envID)
	if !ok {
		return
	}
	if h.Gap {
		m.log.Warn("events from the host were dropped while disconnected; re-reading state", "env", envID)
	}
	m.persistNodeStates()
	r.mu.Lock()
	r.load = h.Load
	r.mu.Unlock()
	m.remoteVersionCheck(envID, r, h)
	m.requestHistoryOn(envID, r)
	m.pollRemote(m.runCtx, env, r)
	m.Notify()
}

// hostRestarted ends dashboard control of the sessions a restarted node
// ran, and resumes those that were working if the environment asks for it.
func (m *Manager) hostRestarted(env core.Environment) {
	m.mu.Lock()
	var ids []string
	for id, key := range m.controlled {
		if m.keyEnv[key] == env.ID {
			ids = append(ids, id)
			delete(m.controlled, id)
			delete(m.keyToSess, key)
			delete(m.keyEnv, key)
		}
	}
	m.mu.Unlock()
	// Sessions controlled before this dashboard started are not in the map.
	sessions, _ := m.st.Sessions()
	seen := map[string]bool{}
	for _, id := range ids {
		seen[id] = true
	}
	for _, s := range sessions {
		if s.Env == env.ID && s.Provider == "bridge" && s.Kind == "app" && !seen[s.ID] {
			ids = append(ids, s.ID)
		}
	}
	var resume []core.Session
	for _, id := range ids {
		s, ok := m.st.Session(id)
		if !ok {
			continue
		}
		working := s.Status == core.SRunning || s.Status == core.SWaitingApproval || s.Status == core.SWaitingInput
		m.markInterrupted(id, "the host restarted")
		if working && s.SessionID != "" && env.SSH != nil && env.SSH.AutoResume && m.mayAutoResume(id) {
			resume = append(resume, s)
		} else if working {
			m.notePendingResume(s, "the host restarted")
		}
	}
	m.log.Warn("remote host restarted; its dashboard sessions ended", "env", env.ID, "sessions", len(ids), "auto_resume", len(resume))
	// Started apart from the connection's reader, which runs this before
	// the connection is up: a start waits for it.
	go m.autoResume(env, resume)
	m.Notify()
}

func (m *Manager) autoResume(env core.Environment, resume []core.Session) {
	for _, s := range resume {
		ns, err := m.Start(StartOpts{Env: env.ID, Cwd: s.Cwd, Resume: s.SessionID, Prompt: autoResumePrompt, Workspace: s.Workspace})
		if err != nil {
			m.log.Warn("auto-resume failed", "session", s.ID, "err", err)
			m.st.AppendTranscript(s.ID, "error", "Automatic resume after the host restarted failed: "+err.Error())
			continue
		}
		m.st.Audit("session.autoresume", fmt.Sprintf("%s env=%s after host restart", ns.ID, env.ID))
	}
	if len(resume) > 0 {
		m.Notify()
	}
}

func (m *Manager) markInterrupted(id, why string) {
	s, ok := m.st.Session(id)
	if !ok {
		return
	}
	if strings.Contains(id, ":starting-") {
		m.st.DeleteSession(id)
		return
	}
	s.Status, s.RawStatus = core.SFailed, "interrupted: "+why
	s.Kind, s.Controllable = "history", false
	s.ControlReason = "Interrupted: " + why + ". Resume to continue."
	s.ObservedAt = time.Now()
	m.st.AppendTranscript(id, "error", "Interrupted: "+why+".")
	_ = m.st.SaveSession(s)
	m.mu.Lock()
	m.ended[id] = true
	m.mu.Unlock()
	m.resolveBridgeRequestsWith(id, "Interrupted ("+why+") before a decision")
}

// mayAutoResume limits automatic resumes to 3 per session a day, so a
// host that keeps crashing does not restart an agent in a loop.
func (m *Manager) mayAutoResume(id string) bool {
	key := "autoresume." + id
	var at []time.Time
	_ = json.Unmarshal([]byte(m.st.Setting(key)), &at)
	now := time.Now()
	var keep []time.Time
	for _, t := range at {
		if now.Sub(t) < 24*time.Hour {
			keep = append(keep, t)
		}
	}
	if len(keep) >= 3 {
		return false
	}
	b, _ := json.Marshal(append(keep, now))
	_ = m.st.SetSetting(key, string(b))
	return true
}

// adoptHosted re-attaches to SDK sessions a node still runs (after the
// connection or the dashboard restarted) and ends the dashboard's claim
// on sessions it no longer runs.
func (m *Manager) adoptHosted(env core.Environment, hosted []Hosted) {
	running := map[string]bool{}
	for _, h := range hosted {
		native := h.SessionID
		if native == "" {
			native = "starting-" + h.Key
		}
		id := m.idFor(env, native)
		running[id] = true
		m.mu.Lock()
		_, known := m.keyToSess[h.Key]
		m.mu.Unlock()
		if known {
			continue
		}
		s, ok := m.st.Session(id)
		if !ok {
			continue // started by another dashboard
		}
		m.mu.Lock()
		m.controlled[id], m.keyToSess[h.Key], m.keyEnv[h.Key] = h.Key, id, env.ID
		delete(m.ended, id)
		m.mu.Unlock()
		s.Kind, s.Controllable, s.ControlReason, s.ObservedAt = "app", true, "", time.Now()
		_ = m.st.SaveSession(s)
		m.log.Info("re-attached to a session on the host", "env", env.ID, "session", id)
	}
	// Claimed by this dashboard but no longer running there.
	m.mu.Lock()
	var gone []string
	for id, key := range m.controlled {
		if m.keyEnv[key] == env.ID && !running[id] {
			gone = append(gone, id)
			delete(m.controlled, id)
			delete(m.keyToSess, key)
			delete(m.keyEnv, key)
		}
	}
	m.mu.Unlock()
	sessions, _ := m.st.Sessions()
	for _, s := range sessions {
		if s.Env == env.ID && s.Provider == "bridge" && s.Kind == "app" && !running[s.ID] {
			gone = append(gone, s.ID)
		}
	}
	for _, id := range gone {
		m.markInterrupted(id, "the session ended on the host while the dashboard was disconnected")
	}
}

// remoteControlReason explains a controlled remote session whose host is
// unreachable right now, or "" if it is reachable.
func (m *Manager) remoteControlReasonLocked(key string) string {
	env := m.keyEnv[key]
	if env == "" {
		return ""
	}
	r := m.runners[env]
	if r == nil {
		return "Environment removed or disabled."
	}
	st := r.Status()
	if st.Connected {
		return ""
	}
	if !st.Persistent {
		return "Host unreachable."
	}
	msg := "Host unreachable"
	if st.DownSince != nil {
		msg += " since " + st.DownSince.Format("15:04")
	}
	msg += "; reconnecting"
	if st.RetryAt != nil {
		msg += " (next attempt " + st.RetryAt.Format("15:04:05") + ")"
	}
	return msg + ". The session keeps running on the host."
}
