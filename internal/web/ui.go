package web

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// uiBus carries commands from the agent-workstream MCP server (the assistant,
// or any Claude Code session the user connected) to the open dashboard
// tabs, and keeps what the browser last said it shows.
type uiBus struct {
	mu      sync.Mutex
	subs    map[chan []byte]struct{}
	state   json.RawMessage
	stateAt time.Time
}

func (b *uiBus) subscribe() chan []byte {
	ch := make(chan []byte, 8)
	b.mu.Lock()
	if b.subs == nil {
		b.subs = map[chan []byte]struct{}{}
	}
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch
}

func (b *uiBus) unsubscribe(ch chan []byte) {
	b.mu.Lock()
	delete(b.subs, ch)
	b.mu.Unlock()
}

// send delivers a command to every open tab and reports how many got it.
func (b *uiBus) send(cmd []byte) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for ch := range b.subs {
		select {
		case ch <- cmd:
			n++
		default:
		}
	}
	return n
}

func (b *uiBus) tabs() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs)
}

// uiActions are the commands a tab carries out; anything else is refused.
var uiActions = map[string]bool{
	"open_item": true, "open_session": true, "open_epic": true, "show_focus": true, "close_panel": true,
	"select_workspace": true, "search": true, "notify": true, "open_settings": true, "new_session": true,
}

// POST /api/ui/command {action, ...}: drive the open dashboard tabs.
func (s *Server) uiCommand(w http.ResponseWriter, r *http.Request) {
	var cmd map[string]any
	if err := decode(r, &cmd); err != nil {
		fail(w, err)
		return
	}
	a, _ := cmd["action"].(string)
	if !uiActions[a] {
		fail(w, errors.New("unknown UI action "+a))
		return
	}
	b, _ := json.Marshal(cmd)
	n := s.ui.send(b)
	writeJSON(w, 200, map[string]any{"delivered": n})
}

// POST /api/ui/state: the browser reports what it shows.
func (s *Server) uiStatePost(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(io.LimitReader(r.Body, 16<<10))
	if err != nil || !json.Valid(b) {
		fail(w, errors.New("bad state"))
		return
	}
	s.ui.mu.Lock()
	s.ui.state, s.ui.stateAt = b, time.Now()
	s.ui.mu.Unlock()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// GET /api/ui/state: what the dashboard last showed, and how many tabs are open.
func (s *Server) uiStateGet(w http.ResponseWriter, r *http.Request) {
	s.ui.mu.Lock()
	st, at := s.ui.state, s.ui.stateAt
	s.ui.mu.Unlock()
	if st == nil {
		st = json.RawMessage("null")
	}
	writeJSON(w, 200, map[string]any{"state": st, "reported_at": at, "open_tabs": s.ui.tabs()})
}

// apiTokenOK reports whether a request carries the local API token, which
// the agent-workstream MCP server sends instead of browser headers.
func (s *Server) apiTokenOK(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(h, "Bearer ")
	return ok && s.APIToken != "" && !isLAN(r) && subtle.ConstantTimeCompare([]byte(tok), []byte(s.APIToken)) == 1
}
