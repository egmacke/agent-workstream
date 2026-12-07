package app

import (
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/core"
)

// Remote Control (claude.ai/code and the Claude apps) can drive a session
// that runs in a Claude Code process. The dashboard never speaks the Remote
// Control protocol itself. It shows the link when it knows it (from the
// process's session record, the hook header, or one the user pasted) and
// otherwise says how to turn it on for this particular session.

const rcSetting = "rc_links"
const rcBase = "https://claude.ai/code/"
const rcKeep = 200

var rcIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{6,128}$`)

// RCStep is one thing to do to connect a session to Remote Control.
type RCStep struct {
	Text string `json:"text"`
	Cmd  string `json:"cmd,omitempty"`
	// Act names a dashboard action the UI offers as a button (end_control).
	Act string `json:"act,omitempty"`
}

// RemoteControl tells the session panel how to reach the session from
// claude.ai/code or the Claude apps.
type RemoteControl struct {
	URL    string   `json:"url,omitempty"`
	Source string   `json:"source,omitempty"` // auto | pasted
	Steps  []RCStep `json:"steps,omitempty"`
	// CanPaste is true when a pasted link can be attached to this session.
	CanPaste bool `json:"can_paste"`
}

type rcLink struct {
	ID string    `json:"id"`
	At time.Time `json:"at"`
}

func (a *App) rcLinks() map[string]rcLink {
	out := map[string]rcLink{}
	if s := a.Store.Setting(rcSetting); s != "" {
		_ = json.Unmarshal([]byte(s), &out)
	}
	return out
}

// ParseRemoteControl accepts a Remote Control session URL or a bare session
// id and returns the id. Only claude.ai/code URLs are accepted.
func ParseRemoteControl(in string) (string, error) {
	in = strings.TrimSpace(in)
	if in == "" {
		return "", nil
	}
	id := in
	if strings.Contains(in, "/") {
		u, err := url.Parse(in)
		if err != nil || u.Scheme != "https" || u.Host != "claude.ai" || !strings.HasPrefix(u.Path, "/code/") {
			return "", errors.New("paste a https://claude.ai/code/… link or the session id")
		}
		id = strings.TrimSuffix(strings.TrimPrefix(u.Path, "/code/"), "/")
	}
	if !rcIDPattern.MatchString(id) {
		return "", errors.New("that does not look like a Remote Control session id")
	}
	return id, nil
}

// SetRemoteControl attaches a pasted Remote Control link to a session, or
// removes it when link is empty.
func (a *App) SetRemoteControl(sessionID, link string) (string, error) {
	sessionID = a.Claude.Resolve(sessionID)
	if _, ok := a.Store.Session(sessionID); !ok {
		return "", errors.New("session not found")
	}
	if claude.IsPeerID(sessionID) {
		return "", errors.New("set the link on the dashboard that runs this session")
	}
	id, err := ParseRemoteControl(link)
	if err != nil {
		return "", err
	}
	links := a.rcLinks()
	if id == "" {
		delete(links, sessionID)
	} else {
		links[sessionID] = rcLink{ID: id, At: time.Now().UTC()}
	}
	if len(links) > rcKeep {
		keys := make([]string, 0, len(links))
		for k := range links {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return links[keys[i]].At.After(links[keys[j]].At) })
		for _, k := range keys[rcKeep:] {
			delete(links, k)
		}
	}
	b, _ := json.Marshal(links)
	if err := a.Store.SetSetting(rcSetting, string(b)); err != nil {
		return "", err
	}
	a.Changed()
	if id == "" {
		return "", nil
	}
	return rcBase + id, nil
}

// applyRCLinks fills HandoffURL from pasted links where hooks gave none.
func (a *App) applyRCLinks(sessions []core.Session) {
	links := a.rcLinks()
	if len(links) == 0 {
		return
	}
	for i := range sessions {
		if l, ok := links[sessions[i].ID]; ok && sessions[i].HandoffURL == "" {
			sessions[i].HandoffURL = rcBase + l.ID
		}
	}
}

// remoteControl explains how to reach s from Remote Control.
func (a *App) remoteControl(s core.Session) *RemoteControl {
	rc := &RemoteControl{CanPaste: !claude.IsPeerID(s.ID)}
	if s.HandoffURL != "" && strings.HasPrefix(s.HandoffURL, rcBase) {
		rc.URL = s.HandoffURL
		rc.Source = "auto"
		if l, ok := a.rcLinks()[s.ID]; ok && rcBase+l.ID == s.HandoffURL {
			rc.Source = "pasted"
		}
		return rc
	}
	if claude.IsPeerID(s.ID) || s.Kind == "cloud" {
		return rc
	}
	if s.ParentID != "" || s.Kind == "subagent" {
		rc.CanPaste = false
		rc.Steps = []RCStep{{Text: "Subagents run inside their parent session. Connect the parent session to Remote Control instead."}}
		return rc
	}
	env, _ := a.envByID(s.Env)
	ssh := claude.SSHPrefix(env)
	name := firstNonEmptyStr(s.Name, s.Repo, s.SessionID)
	resume := ""
	if s.SessionID != "" {
		resume = "claude --resume " + shq(s.SessionID) + " --remote-control " + shq(name)
		if s.Cwd != "" {
			resume = "cd " + shq(s.Cwd) + " && " + resume
		}
		if ssh != "" {
			resume = ssh + shq(resume)
		}
	}
	const slash = "In that Claude session, type /remote-control (or /rc). It shows the link and a QR code."
	switch {
	case s.Controllable && s.Live:
		rc.Steps = append(rc.Steps,
			RCStep{Text: "The dashboard is driving this session. End dashboard control first, so two programs do not write to one conversation.", Act: "end_control"})
		if resume != "" {
			rc.Steps = append(rc.Steps, RCStep{Text: "Then resume it in a terminal with Remote Control on:", Cmd: resume})
		}
	case s.Live && s.Kind == "background":
		rc.Steps = append(rc.Steps, RCStep{Text: "Attach to the background session:", Cmd: firstNonEmptyStr(s.HandoffCmd, ssh+"claude attach "+shq(name))},
			RCStep{Text: slash})
	case s.Live && (s.Kind == "interactive" || s.Kind == ""):
		where := "In the terminal running this session"
		if ssh != "" {
			where += " on " + s.Host
		}
		rc.Steps = append(rc.Steps, RCStep{Text: where + ", type /remote-control (or /rc). It shows the link and a QR code."})
	case s.Live:
		rc.Steps = append(rc.Steps, RCStep{Text: "Remote Control is turned on from inside the Claude session. " + slash})
	case resume != "":
		rc.Steps = append(rc.Steps, RCStep{Text: "The session is not running. Resume it in a terminal with Remote Control on:", Cmd: resume},
			RCStep{Text: "Keep that terminal open: the session goes offline when the process stops."})
	}
	return rc
}

// shq quotes a string for a POSIX shell.
func shq(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:@=+") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func firstNonEmptyStr(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
