package claude

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
)

// Claude Code keeps a small record for each running process in
// <profile>/sessions/<pid>.json. When the session has Remote Control on, the
// record carries the Remote Control session id (bridgeSessionId), which is
// the path segment of its claude.ai/code URL. The file is not a documented
// interface, so reading it is best effort: anything unexpected is ignored
// and the hook header remains the documented source.

var rcIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{6,128}$`)

// RCBase is the Remote Control URL prefix.
const RCBase = "https://claude.ai/code/"

const sessionRecordMax = 64 << 10

type sessionRecord struct {
	PID             int    `json:"pid"`
	SessionID       string `json:"sessionId"`
	BridgeSessionID string `json:"bridgeSessionId"`
}

// readBridgeID returns the Remote Control id recorded for a process, and
// whether the record was read and matched the session at all.
func readBridgeID(profileDir string, pid int, sessionID string) (string, bool) {
	if pid <= 0 || sessionID == "" {
		return "", false
	}
	f, err := os.Open(filepath.Join(profileDir, "sessions", strconv.Itoa(pid)+".json"))
	if err != nil {
		return "", false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, sessionRecordMax+1))
	if err != nil || len(b) > sessionRecordMax {
		return "", false
	}
	var r sessionRecord
	if json.Unmarshal(b, &r) != nil || r.PID != pid || r.SessionID != sessionID {
		// A reused pid, or a format this code does not know.
		return "", false
	}
	if r.BridgeSessionID != "" && !rcIDRe.MatchString(r.BridgeSessionID) {
		return "", false
	}
	return r.BridgeSessionID, true
}

// fillBridgeIDs adds Remote Control ids to agent entries from the profile's
// session records.
func fillBridgeIDs(entries []agentEntry, profile string) {
	dir := ClaudeHome()
	if profile != "" {
		dir = expandHome(profile)
	}
	for i := range entries {
		if entries[i].BridgeSessionID != "" {
			entries[i].BridgeChecked = true
			continue
		}
		id, ok := readBridgeID(dir, entries[i].PID, entries[i].SessionID)
		entries[i].BridgeSessionID, entries[i].BridgeChecked = id, ok
	}
}
