package app

import (
	"errors"
	"sort"
	"strings"

	"github.com/egmacke/agent-workstream/internal/claude"
	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/store"
)

type LinkRow struct {
	core.Link
	Other Ref `json:"other"`
}

type ItemDetail struct {
	Row       TicketRow    `json:"row"`
	Item      core.Item    `json:"item"`
	BlockedBy []TicketRow  `json:"blocked_by"`
	Blocks    []Ref        `json:"blocks"`
	Related   []Ref        `json:"related"`
	Notes     []Ref        `json:"notes"`
	Stories   []TicketRow  `json:"stories,omitempty"` // for epics/projects
	Sessions  []SessionRow `json:"sessions"`
	Suggested []LinkRow    `json:"suggested"`
	Links     []LinkRow    `json:"links"`
}

func (a *App) ItemDetail(id string) (*ItemDetail, error) {
	it, ok := a.Store.Item(id)
	if !ok {
		return nil, errors.New("not found")
	}
	d, err := a.load(it.Workspace, "")
	if err != nil {
		return nil, err
	}
	det := &ItemDetail{Item: it, Row: d.ticketRow(it)}
	for _, b := range d.blockers(id) {
		if _, ok := d.items[b.ID]; ok {
			det.BlockedBy = append(det.BlockedBy, d.ticketRow(b))
		} else {
			det.BlockedBy = append(det.BlockedBy, TicketRow{ID: b.ID, Ref: b.Ref, Title: b.Title, State: "unknown", StateType: core.StateUnknown, Basis: core.Stale})
		}
	}
	for _, l := range d.out[id] {
		switch l.Kind {
		case core.LinkBlocks:
			det.Blocks = append(det.Blocks, d.ref(l.Dst))
		case core.LinkRelates:
			det.Related = append(det.Related, d.ref(l.Dst))
		case core.LinkNote:
			det.Notes = append(det.Notes, d.ref(l.Dst))
		}
	}
	for _, l := range d.in[id] {
		if l.Kind == core.LinkRelates {
			det.Related = append(det.Related, d.ref(l.Src))
		}
		if (it.Kind == core.KindEpic) && l.Kind == core.LinkEpic {
			if s, ok := d.items[l.Src]; ok {
				det.Stories = append(det.Stories, d.ticketRow(s))
			}
		}
	}
	// Notion pages mapped to the story's epic are shown as linked notes.
	if det.Row.Epic != nil {
		for _, l := range append(append([]core.Link{}, d.in[det.Row.Epic.ID]...), d.out[det.Row.Epic.ID]...) {
			if l.Kind == core.LinkProject {
				other := l.Src
				if other == det.Row.Epic.ID {
					other = l.Dst
				}
				det.Notes = append(det.Notes, d.ref(other))
			}
		}
	}
	sort.Slice(det.Stories, func(i, j int) bool { return det.Stories[i].StateType > det.Stories[j].StateType })
	// Sessions linked explicitly or via branch evidence.
	prIDs := map[string]bool{id: true}
	for _, p := range det.Row.PRs {
		prIDs[p.ID] = true
	}
	for _, s := range d.sessions {
		linked, _ := d.sessionLinks(s)
		for _, r := range linked {
			if prIDs[r.ID] {
				det.Sessions = append(det.Sessions, SessionRow{Session: s, Pending: len(d.pending[s.ID]), LinkedTo: linked, EnvReach: a.envReach(s)})
				break
			}
		}
	}
	for _, l := range a.allLinksFor(id) {
		other := l.Dst
		if other == id {
			other = l.Src
		}
		lr := LinkRow{Link: l, Other: d.ref(other)}
		if l.Origin == core.OriginSuggested {
			det.Suggested = append(det.Suggested, lr)
		}
		det.Links = append(det.Links, lr)
	}
	return det, nil
}

func (a *App) allLinksFor(id string) []core.Link {
	rows, err := a.Store.DB.Query(`SELECT workspace,src,dst,kind,origin,evidence FROM links WHERE src=? OR dst=?`, id, id)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []core.Link
	for rows.Next() {
		var l core.Link
		if rows.Scan(&l.Workspace, &l.Src, &l.Dst, &l.Kind, &l.Origin, &l.Evidence) == nil {
			out = append(out, l)
		}
	}
	return out
}

type SessionDetail struct {
	Row        SessionRow              `json:"row"`
	Requests   []core.Request          `json:"requests"`
	Transcript []store.TranscriptEntry `json:"transcript"`
	// RemoteControl says how to reach the session from claude.ai/code.
	RemoteControl *RemoteControl `json:"remote_control,omitempty"`
}

func (a *App) SessionDetail(id string, after int64) (*SessionDetail, error) {
	id = a.Claude.Resolve(id)
	if claude.IsPeerID(id) {
		// Live detail from the peer that owns the session; fall back to the mirror.
		if s, reqs, tx, err := a.Claude.PeerSession(id, after); err == nil {
			return a.peerDetail(s, reqs, tx)
		}
	}
	s, ok := a.Store.Session(id)
	if !ok {
		return nil, errors.New("not found")
	}
	d, err := a.load(AllWorkspaces, "")
	if err != nil {
		return nil, err
	}
	s = d.sessByID[id]
	linked, suggested := d.sessionLinks(s)
	det := &SessionDetail{Row: SessionRow{Session: s, Pending: len(d.pending[id]), LinkedTo: linked, Suggested: suggested, EnvReach: a.envReach(s)}}
	for _, c := range d.sessions {
		if c.ParentID == id {
			det.Row.Children = append(det.Row.Children, SessionRow{Session: c})
		}
	}
	det.Requests, _ = a.Store.Requests(id, false, 30)
	det.Transcript, _ = a.Store.Transcript(id, after, 200)
	if det.Requests == nil {
		det.Requests = []core.Request{}
	}
	if det.Transcript == nil {
		det.Transcript = []store.TranscriptEntry{}
	}
	det.RemoteControl = a.remoteControl(det.Row.Session)
	return det, nil
}

func (a *App) peerDetail(s core.Session, reqs []core.Request, tx []store.TranscriptEntry) (*SessionDetail, error) {
	d, err := a.load(AllWorkspaces, "")
	if err != nil {
		return nil, err
	}
	pending := 0
	for _, r := range reqs {
		if r.State == "pending" {
			pending++
		}
	}
	linked, suggested := d.sessionLinks(s)
	det := &SessionDetail{Row: SessionRow{Session: s, Pending: pending, LinkedTo: linked, Suggested: suggested, EnvReach: a.envReach(s)}, Requests: reqs, Transcript: tx}
	for _, c := range d.sessions {
		if c.ParentID == s.ID {
			det.Row.Children = append(det.Row.Children, SessionRow{Session: c})
		}
	}
	if det.Requests == nil {
		det.Requests = []core.Request{}
	}
	det.RemoteControl = a.remoteControl(s)
	return det, nil
}

type SearchHit struct {
	Type      string `json:"type"` // story | epic | project | pr | session
	ID        string `json:"id"`
	Ref       string `json:"ref"`
	Title     string `json:"title"`
	State     string `json:"state"`
	Workspace string `json:"workspace"`
}

// Search does an indexed-prefix-free LIKE over items and a scan over sessions (small).
func (a *App) Search(q, ws string, limit int) []SearchHit {
	q = strings.TrimSpace(q)
	if q == "" {
		return []SearchHit{}
	}
	like := "%" + strings.NewReplacer("%", `\%`, "_", `\_`).Replace(q) + "%"
	sqlq := `SELECT id, kind, ref, title, state, workspace FROM items WHERE retired=0 AND (title LIKE ? ESCAPE '\' OR ref LIKE ? ESCAPE '\' OR native_id LIKE ? ESCAPE '\' OR data LIKE ? ESCAPE '\')`
	args := []any{like, like, like, like}
	if ws != "" && ws != AllWorkspaces {
		sqlq += ` AND workspace=?`
		args = append(args, ws)
	}
	sqlq += ` ORDER BY CASE WHEN ref LIKE ? ESCAPE '\' THEN 0 ELSE 1 END, state_type='done', updated_at DESC LIMIT ?`
	args = append(args, like, limit)
	out := []SearchHit{}
	rows, err := a.Store.DB.Query(sqlq, args...)
	if err == nil {
		for rows.Next() {
			var h SearchHit
			if rows.Scan(&h.ID, &h.Type, &h.Ref, &h.Title, &h.State, &h.Workspace) == nil {
				out = append(out, h)
			}
		}
		rows.Close()
	}
	sessions := a.listedSessions()
	lq := strings.ToLower(q)
	for _, s := range sessions {
		if len(out) >= limit+10 {
			break
		}
		hay := strings.ToLower(s.Name + " " + s.Cwd + " " + s.Branch + " " + s.SessionID)
		if strings.Contains(hay, lq) {
			out = append(out, SearchHit{Type: "session", ID: s.ID, Ref: s.Kind, Title: firstNonEmpty(s.Name, s.SessionID), State: s.Status, Workspace: s.Workspace})
		}
	}
	return out
}
