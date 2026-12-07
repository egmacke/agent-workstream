// Package store persists configuration, provider snapshots, local
// preferences, links, queue ordering and Claude session state in SQLite.
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/vault"
	_ "modernc.org/sqlite"
)

type Store struct {
	DB *sql.DB
	// Vault seals provider credentials (keyring or encrypted). Nil keeps
	// the legacy plain-text behaviour (tests only).
	Vault vault.Vault
	// Version increments on every write that can change the overview.
	version atomic.Int64
}

const schema = `
CREATE TABLE IF NOT EXISTS workspaces (id TEXT PRIMARY KEY, sort INTEGER NOT NULL DEFAULT 0, config TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS workstreams (id TEXT PRIMARY KEY, workspace TEXT NOT NULL, sort INTEGER NOT NULL DEFAULT 0, config TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS secrets (workspace TEXT NOT NULL, provider TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY (workspace, provider));
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS items (
  id TEXT PRIMARY KEY, workspace TEXT NOT NULL, provider TEXT NOT NULL, kind TEXT NOT NULL,
  native_id TEXT NOT NULL, ref TEXT NOT NULL, title TEXT NOT NULL, state TEXT NOT NULL, state_type TEXT NOT NULL,
  owners TEXT NOT NULL, url TEXT NOT NULL, priority INTEGER NOT NULL, updated_at INTEGER NOT NULL,
  activity TEXT NOT NULL DEFAULT '', data TEXT, synced_at INTEGER NOT NULL, retired INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS items_ws_kind ON items(workspace, kind, retired);
CREATE TABLE IF NOT EXISTS links (
  workspace TEXT NOT NULL, src TEXT NOT NULL, dst TEXT NOT NULL, kind TEXT NOT NULL, origin TEXT NOT NULL,
  evidence TEXT NOT NULL DEFAULT '', provider TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL,
  PRIMARY KEY (src, dst, kind));
CREATE INDEX IF NOT EXISTS links_ws ON links(workspace);
CREATE INDEX IF NOT EXISTS links_dst ON links(dst);
CREATE TABLE IF NOT EXISTS queue (
  queue TEXT NOT NULL, item_id TEXT NOT NULL, workspace TEXT NOT NULL, rank REAL, pinned INTEGER NOT NULL DEFAULT 0,
  deferred_until INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (queue, item_id));
CREATE TABLE IF NOT EXISTS sync_status (
  workspace TEXT NOT NULL, source TEXT NOT NULL, last_attempt INTEGER, last_success INTEGER, error TEXT NOT NULL DEFAULT '',
  items INTEGER NOT NULL DEFAULT 0, cursor TEXT NOT NULL DEFAULT '', PRIMARY KEY (workspace, source));
CREATE TABLE IF NOT EXISTS sessions (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, updated INTEGER NOT NULL, data TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS sessions_sid ON sessions(session_id);
CREATE TABLE IF NOT EXISTS requests (
  id TEXT PRIMARY KEY, session TEXT NOT NULL, state TEXT NOT NULL, created_at INTEGER NOT NULL, data TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS requests_session ON requests(session, state);
CREATE TABLE IF NOT EXISTS transcript (
  session TEXT NOT NULL, seq INTEGER NOT NULL, ts INTEGER NOT NULL, kind TEXT NOT NULL, text TEXT NOT NULL,
  PRIMARY KEY (session, seq));
CREATE TABLE IF NOT EXISTS audit (ts INTEGER NOT NULL, action TEXT NOT NULL, detail TEXT NOT NULL);
`

// Open opens (and migrates) the database at path.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=cache_size(-4000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // single writer; reads are cheap and indexed
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	_ = os.Chmod(path, 0o600)
	return &Store{DB: db}, nil
}

func (s *Store) Close() error { return s.DB.Close() }

func (s *Store) Version() int64 { return s.version.Load() }
func (s *Store) Bump()          { s.version.Add(1) }

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}
func fromMS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v)
}

// ---- settings ----

func (s *Store) Setting(key string) string {
	var v string
	_ = s.DB.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v)
	return v
}

func (s *Store) SetSetting(key, value string) error {
	_, err := s.DB.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// Peers returns the outbound peer list.
func (s *Store) Peers() []core.Peer {
	var out []core.Peer
	_ = json.Unmarshal([]byte(s.Setting("peers")), &out)
	return out
}

func (s *Store) SavePeers(p []core.Peer) error {
	b, _ := json.Marshal(p)
	s.Bump()
	return s.SetSetting("peers", string(b))
}

// PeerGrants returns the instances allowed to connect to this one.
func (s *Store) PeerGrants() []core.PeerGrant {
	var out []core.PeerGrant
	_ = json.Unmarshal([]byte(s.Setting("peer_grants")), &out)
	return out
}

func (s *Store) SavePeerGrants(g []core.PeerGrant) error {
	b, _ := json.Marshal(g)
	return s.SetSetting("peer_grants", string(b))
}

// PeerGrant looks up a grant by certificate fingerprint.
func (s *Store) PeerGrant(fp string) (core.PeerGrant, bool) {
	for _, g := range s.PeerGrants() {
		if g.Fingerprint == fp {
			return g, true
		}
	}
	return core.PeerGrant{}, false
}

func (s *Store) Audit(action, detail string) {
	_, _ = s.DB.Exec(`INSERT INTO audit(ts,action,detail) VALUES(?,?,?)`, time.Now().UnixMilli(), action, detail)
	_, _ = s.DB.Exec(`DELETE FROM audit WHERE ts < ?`, time.Now().Add(-30*24*time.Hour).UnixMilli())
}

// ---- workspaces / workstreams ----

func (s *Store) Workspaces() ([]core.Workspace, error) {
	rows, err := s.DB.Query(`SELECT config FROM workspaces ORDER BY sort, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Workspace
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		var w core.Workspace
		if json.Unmarshal([]byte(c), &w) == nil {
			out = append(out, w)
		}
	}
	return out, rows.Err()
}

func (s *Store) Workspace(id string) (core.Workspace, bool) {
	var c string
	if s.DB.QueryRow(`SELECT config FROM workspaces WHERE id=?`, id).Scan(&c) != nil {
		return core.Workspace{}, false
	}
	var w core.Workspace
	return w, json.Unmarshal([]byte(c), &w) == nil
}

func (s *Store) SaveWorkspace(w core.Workspace) error {
	b, _ := json.Marshal(w)
	_, err := s.DB.Exec(`INSERT INTO workspaces(id,sort,config) VALUES(?,(SELECT COALESCE(MAX(sort),0)+1 FROM workspaces),?)
		ON CONFLICT(id) DO UPDATE SET config=excluded.config`, w.ID, string(b))
	s.Bump()
	return err
}

// DeleteWorkspace removes a workspace and all of its local data.
func (s *Store) DeleteWorkspace(id string) error {
	// Remove keyring entries first; the rows are what point at them.
	for p := range s.SecretSet(id) {
		_ = s.SetSecret(id, p, "")
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM workspaces WHERE id=?`, `DELETE FROM workstreams WHERE workspace=?`, `DELETE FROM secrets WHERE workspace=?`,
		`DELETE FROM items WHERE workspace=?`, `DELETE FROM links WHERE workspace=?`, `DELETE FROM queue WHERE workspace=?`,
		`DELETE FROM sync_status WHERE workspace=?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	s.Bump()
	return tx.Commit()
}

func (s *Store) Workstreams(ws string) ([]core.Workstream, error) {
	q := `SELECT config FROM workstreams WHERE workspace=? ORDER BY sort, id`
	args := []any{ws}
	if ws == "" {
		q = `SELECT config FROM workstreams ORDER BY workspace, sort, id`
		args = nil
	}
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.Workstream{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		var w core.Workstream
		if json.Unmarshal([]byte(c), &w) == nil {
			out = append(out, w)
		}
	}
	return out, rows.Err()
}

func (s *Store) SaveWorkstream(w core.Workstream) error {
	b, _ := json.Marshal(w)
	_, err := s.DB.Exec(`INSERT INTO workstreams(id,workspace,sort,config) VALUES(?,?,(SELECT COALESCE(MAX(sort),0)+1 FROM workstreams),?)
		ON CONFLICT(id) DO UPDATE SET config=excluded.config, workspace=excluded.workspace`, w.ID, w.Workspace, string(b))
	s.Bump()
	return err
}

func (s *Store) DeleteWorkstream(id string) error {
	_, err := s.DB.Exec(`DELETE FROM workstreams WHERE id=?`, id)
	s.Bump()
	return err
}

// ---- secrets (never returned to the browser) ----

func secretName(ws, provider string) string { return ws + "/" + provider }

// Secret returns a provider credential, unsealed.
func (s *Store) Secret(ws, provider string) string {
	v, _ := s.SecretErr(ws, provider)
	return v
}

// SecretErr is Secret with the reason a sealed value could not be read.
func (s *Store) SecretErr(ws, provider string) (string, error) {
	var v string
	_ = s.DB.QueryRow(`SELECT value FROM secrets WHERE workspace=? AND provider=?`, ws, provider).Scan(&v)
	if s.Vault == nil || v == "" {
		return v, nil
	}
	out, err := s.Vault.Open(secretName(ws, provider), v)
	if errors.Is(err, vault.ErrLegacy) {
		return out, nil
	}
	return out, err
}

// SetSecret seals and stores a credential; an empty value deletes it.
func (s *Store) SetSecret(ws, provider, value string) error {
	var old string
	_ = s.DB.QueryRow(`SELECT value FROM secrets WHERE workspace=? AND provider=?`, ws, provider).Scan(&old)
	if value == "" {
		if s.Vault != nil && old != "" {
			_ = s.Vault.Delete(secretName(ws, provider), old)
		}
		_, err := s.DB.Exec(`DELETE FROM secrets WHERE workspace=? AND provider=?`, ws, provider)
		return err
	}
	stored := value
	if s.Vault != nil {
		var err error
		if stored, err = s.Vault.Seal(secretName(ws, provider), value); err != nil {
			return err
		}
	}
	_, err := s.DB.Exec(`INSERT INTO secrets(workspace,provider,value) VALUES(?,?,?) ON CONFLICT(workspace,provider) DO UPDATE SET value=excluded.value`, ws, provider, stored)
	return err
}

// MigrateSecrets seals credentials stored in plain text by older versions.
func (s *Store) MigrateSecrets() (int, error) {
	if s.Vault == nil {
		return 0, nil
	}
	rows, err := s.DB.Query(`SELECT workspace, provider, value FROM secrets`)
	if err != nil {
		return 0, err
	}
	type row struct{ ws, p, v string }
	var legacy []row
	for rows.Next() {
		var r row
		if rows.Scan(&r.ws, &r.p, &r.v) == nil && r.v != "" && !vault.IsSealed(r.v) {
			legacy = append(legacy, r)
		}
	}
	rows.Close()
	for _, r := range legacy {
		if err := s.SetSecret(r.ws, r.p, r.v); err != nil {
			return 0, err
		}
	}
	return len(legacy), nil
}

// SecretBackend describes where credentials are kept.
func (s *Store) SecretBackend() string {
	if s.Vault == nil {
		return "plain text in the database (no secret store configured)"
	}
	return s.Vault.Backend()
}

func (s *Store) SecretSet(ws string) map[string]bool {
	out := map[string]bool{}
	rows, err := s.DB.Query(`SELECT provider FROM secrets WHERE workspace=?`, ws)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		_ = rows.Scan(&p)
		out[p] = true
	}
	return out
}

// ---- items ----

const itemCols = `id,workspace,provider,kind,native_id,ref,title,state,state_type,owners,url,priority,updated_at,activity,data,synced_at`

func scanItem(sc interface{ Scan(...any) error }) (core.Item, error) {
	var it core.Item
	var owners, data sql.NullString
	var upd, syn int64
	err := sc.Scan(&it.ID, &it.Workspace, &it.Provider, &it.Kind, &it.NativeID, &it.Ref, &it.Title, &it.State, &it.StateType,
		&owners, &it.URL, &it.Priority, &upd, &it.Activity, &data, &syn)
	if err != nil {
		return it, err
	}
	_ = json.Unmarshal([]byte(owners.String), &it.Owners)
	if data.Valid && data.String != "" {
		it.Data = json.RawMessage(data.String)
	}
	it.UpdatedAt, it.SyncedAt = fromMS(upd), fromMS(syn)
	return it, nil
}

// Items returns active items for the given workspaces ("" = all).
func (s *Store) Items(workspace string) ([]core.Item, error) {
	q := `SELECT ` + itemCols + ` FROM items WHERE retired=0`
	var args []any
	if workspace != "" {
		q += ` AND workspace=?`
		args = append(args, workspace)
	}
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) Item(id string) (core.Item, bool) {
	it, err := scanItem(s.DB.QueryRow(`SELECT `+itemCols+` FROM items WHERE id=?`, id))
	return it, err == nil
}

// ApplySnapshot upserts a provider snapshot in one transaction. Manual and
// rejected links are never touched; provider/reference links for the
// provider are replaced when the snapshot is full.
func (s *Store) ApplySnapshot(ws, provider string, snap core.Snapshot) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	up, err := tx.Prepare(`INSERT INTO items(` + itemCols + `,retired) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,0)
		ON CONFLICT(id) DO UPDATE SET ref=excluded.ref,title=excluded.title,state=excluded.state,state_type=excluded.state_type,
		owners=excluded.owners,url=excluded.url,priority=excluded.priority,updated_at=excluded.updated_at,activity=excluded.activity,
		data=excluded.data,synced_at=excluded.synced_at,retired=0`)
	if err != nil {
		return err
	}
	defer up.Close()
	if snap.Full {
		for _, k := range snap.Kinds {
			if _, err := tx.Exec(`UPDATE items SET retired=1 WHERE workspace=? AND provider=? AND kind=?`, ws, provider, k); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`DELETE FROM links WHERE workspace=? AND provider=? AND origin=?`, ws, provider, core.OriginProvider); err != nil {
			return err
		}
	}
	for _, it := range snap.Items {
		owners, _ := json.Marshal(it.Owners)
		var data any
		if len(it.Data) > 0 {
			data = string(it.Data)
		}
		if _, err := up.Exec(it.ID, ws, provider, it.Kind, it.NativeID, it.Ref, it.Title, it.State, it.StateType, string(owners),
			it.URL, it.Priority, ms(it.UpdatedAt), it.Activity, data, now); err != nil {
			return err
		}
	}
	for _, l := range snap.Links {
		if err := insertLink(tx, ws, provider, l, now); err != nil {
			return err
		}
	}
	s.Bump()
	return tx.Commit()
}

func insertLink(tx interface {
	Exec(string, ...any) (sql.Result, error)
}, ws, provider string, l core.Link, now int64) error {
	// The provider's own creation time (e.g. when a Shortcut "blocks" link
	// was made) wins; otherwise the first time the link was seen stays.
	created, fromProvider := now, false
	if !l.CreatedAt.IsZero() && l.CreatedAt.UnixMilli() < now {
		created, fromProvider = ms(l.CreatedAt), true
	}
	// Never overwrite a manual or rejected decision.
	_, err := tx.Exec(`INSERT INTO links(workspace,src,dst,kind,origin,evidence,provider,created_at) VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(src,dst,kind) DO UPDATE SET origin=excluded.origin, evidence=excluded.evidence, provider=excluded.provider,
		created_at=CASE WHEN ? THEN excluded.created_at ELSE links.created_at END
		WHERE links.origin NOT IN ('manual','rejected')`, ws, l.Src, l.Dst, l.Kind, l.Origin, l.Evidence, provider, created, fromProvider)
	return err
}

// ReplaceDerivedLinks replaces reference/suggested links computed by the resolver.
func (s *Store) ReplaceDerivedLinks(ws string, links []core.Link) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM links WHERE workspace=? AND provider='resolver' AND origin IN ('reference','suggested')`, ws); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	for _, l := range links {
		if err := insertLink(tx, ws, "resolver", l, now); err != nil {
			return err
		}
	}
	s.Bump()
	return tx.Commit()
}

func (s *Store) Links(workspace string) ([]core.Link, error) {
	q := `SELECT workspace,src,dst,kind,origin,evidence,created_at FROM links`
	var args []any
	if workspace != "" {
		q += ` WHERE workspace=?`
		args = append(args, workspace)
	}
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Link
	for rows.Next() {
		var l core.Link
		var c int64
		if err := rows.Scan(&l.Workspace, &l.Src, &l.Dst, &l.Kind, &l.Origin, &l.Evidence, &c); err != nil {
			return nil, err
		}
		l.CreatedAt = fromMS(c)
		out = append(out, l)
	}
	return out, rows.Err()
}

// SetManualLink creates (origin=manual), rejects (origin=rejected) or
// removes (origin="") a link. Manual decisions survive syncs.
func (s *Store) SetManualLink(ws string, l core.Link, origin string) error {
	if origin == "" {
		_, err := s.DB.Exec(`DELETE FROM links WHERE src=? AND dst=? AND kind=?`, l.Src, l.Dst, l.Kind)
		s.Bump()
		return err
	}
	_, err := s.DB.Exec(`INSERT INTO links(workspace,src,dst,kind,origin,evidence,provider,created_at) VALUES(?,?,?,?,?,?, 'user', ?)
		ON CONFLICT(src,dst,kind) DO UPDATE SET origin=excluded.origin, evidence=excluded.evidence, provider='user'`,
		ws, l.Src, l.Dst, l.Kind, origin, l.Evidence, time.Now().UnixMilli())
	s.Bump()
	return err
}

// ---- queue ----

type QueueEntry struct {
	ItemID        string    `json:"item_id"`
	Rank          *float64  `json:"rank,omitempty"`
	Pinned        bool      `json:"pinned"`
	DeferredUntil time.Time `json:"deferred_until,omitempty"`
}

func (s *Store) Queue(queue string) (map[string]QueueEntry, error) {
	rows, err := s.DB.Query(`SELECT item_id, rank, pinned, deferred_until FROM queue WHERE queue=?`, queue)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]QueueEntry{}
	for rows.Next() {
		var e QueueEntry
		var r sql.NullFloat64
		var p int
		var d int64
		if err := rows.Scan(&e.ItemID, &r, &p, &d); err != nil {
			return nil, err
		}
		if r.Valid {
			v := r.Float64
			e.Rank = &v
		}
		e.Pinned, e.DeferredUntil = p == 1, fromMS(d)
		out[e.ItemID] = e
	}
	return out, rows.Err()
}

// ClearQueue removes every entry of a queue.
func (s *Store) ClearQueue(queue string) error {
	_, err := s.DB.Exec(`DELETE FROM queue WHERE queue=?`, queue)
	s.Bump()
	return err
}

// SetQueueOrder stores an explicit order for the given items (rank = index).
func (s *Store) SetQueueOrder(queue, ws string, ids []string) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, id := range ids {
		w := ws
		if w == "" {
			w = workspaceOf(id)
		}
		if _, err := tx.Exec(`INSERT INTO queue(queue,item_id,workspace,rank) VALUES(?,?,?,?)
			ON CONFLICT(queue,item_id) DO UPDATE SET rank=excluded.rank`, queue, id, w, float64(i)); err != nil {
			return err
		}
	}
	s.Bump()
	return tx.Commit()
}

func (s *Store) SetQueueFlags(queue, id string, pinned *bool, deferUntil *time.Time, resetRank bool) error {
	if _, err := s.DB.Exec(`INSERT INTO queue(queue,item_id,workspace) VALUES(?,?,?) ON CONFLICT DO NOTHING`, queue, id, workspaceOf(id)); err != nil {
		return err
	}
	if pinned != nil {
		p := 0
		if *pinned {
			p = 1
		}
		if _, err := s.DB.Exec(`UPDATE queue SET pinned=? WHERE queue=? AND item_id=?`, p, queue, id); err != nil {
			return err
		}
	}
	if deferUntil != nil {
		if _, err := s.DB.Exec(`UPDATE queue SET deferred_until=? WHERE queue=? AND item_id=?`, ms(*deferUntil), queue, id); err != nil {
			return err
		}
	}
	if resetRank {
		if _, err := s.DB.Exec(`UPDATE queue SET rank=NULL WHERE queue=? AND item_id=?`, queue, id); err != nil {
			return err
		}
	}
	s.Bump()
	return nil
}

func workspaceOf(id string) string {
	parts := strings.SplitN(id, ":", 3)
	if len(parts) >= 2 {
		return parts[1]
	}
	return ""
}

// ---- sync status ----

func (s *Store) SyncStatuses() ([]core.SyncStatus, error) {
	rows, err := s.DB.Query(`SELECT workspace,source,last_attempt,last_success,error,items,cursor FROM sync_status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.SyncStatus
	for rows.Next() {
		var st core.SyncStatus
		var a, su sql.NullInt64
		if err := rows.Scan(&st.Workspace, &st.Source, &a, &su, &st.Error, &st.Items, &st.Cursor); err != nil {
			return nil, err
		}
		if a.Valid {
			t := fromMS(a.Int64)
			st.LastAttempt = &t
		}
		if su.Valid {
			t := fromMS(su.Int64)
			st.LastSuccess = &t
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

func (s *Store) SyncCursor(ws, source string) string {
	var c string
	_ = s.DB.QueryRow(`SELECT cursor FROM sync_status WHERE workspace=? AND source=?`, ws, source).Scan(&c)
	return c
}

func (s *Store) RecordSync(ws, source string, at time.Time, err error, items int, cursor string) {
	if err != nil {
		_, _ = s.DB.Exec(`INSERT INTO sync_status(workspace,source,last_attempt,error) VALUES(?,?,?,?)
			ON CONFLICT(workspace,source) DO UPDATE SET last_attempt=excluded.last_attempt, error=excluded.error`,
			ws, source, ms(at), err.Error())
	} else {
		_, _ = s.DB.Exec(`INSERT INTO sync_status(workspace,source,last_attempt,last_success,error,items,cursor) VALUES(?,?,?,?, '', ?, ?)
			ON CONFLICT(workspace,source) DO UPDATE SET last_attempt=excluded.last_attempt, last_success=excluded.last_success,
			error='', items=excluded.items, cursor=excluded.cursor`, ws, source, ms(at), ms(at), items, cursor)
	}
	s.Bump()
}

// ---- sessions ----

func (s *Store) SaveSession(sess core.Session) error {
	sess.Confidence, sess.Links = "", nil
	b, _ := json.Marshal(sess)
	_, err := s.DB.Exec(`INSERT INTO sessions(id,session_id,updated,data) VALUES(?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET session_id=excluded.session_id, updated=excluded.updated, data=excluded.data`,
		sess.ID, sess.SessionID, time.Now().UnixMilli(), string(b))
	s.Bump()
	return err
}

func (s *Store) Sessions() ([]core.Session, error) {
	rows, err := s.DB.Query(`SELECT data FROM sessions`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Session
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		var ss core.Session
		if json.Unmarshal([]byte(d), &ss) == nil {
			out = append(out, ss)
		}
	}
	return out, rows.Err()
}

func (s *Store) Session(id string) (core.Session, bool) {
	var d string
	if s.DB.QueryRow(`SELECT data FROM sessions WHERE id=?`, id).Scan(&d) != nil {
		return core.Session{}, false
	}
	var ss core.Session
	return ss, json.Unmarshal([]byte(d), &ss) == nil
}

func (s *Store) DeleteSession(id string) {
	_, _ = s.DB.Exec(`DELETE FROM sessions WHERE id=?`, id)
	_, _ = s.DB.Exec(`DELETE FROM transcript WHERE session=?`, id)
	s.Bump()
}

// PruneSessions removes non-live sessions not updated since cutoff.
func (s *Store) PruneSessions(cutoff time.Time) {
	_, _ = s.DB.Exec(`DELETE FROM sessions WHERE updated < ?`, ms(cutoff))
}

// Prune drops history older than cutoff so the database does not grow
// without bound: sessions without live evidence that nothing has updated
// since (with their requests and transcript), and records a provider
// retired that no sync has seen since (with their queue entries). Their
// derived links go too; links the user made or rejected are kept.
// It returns the number of rows removed.
func (s *Store) Prune(cutoff time.Time) (int64, error) {
	const oldSessions = `SELECT id FROM sessions WHERE updated < ?1 AND COALESCE(json_extract(data,'$.live'),0) = 0`
	const oldItems = `SELECT id FROM items WHERE retired = 1 AND synced_at < ?1`
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var n int64
	for _, q := range []string{
		`DELETE FROM requests WHERE session IN (` + oldSessions + `)`,
		`DELETE FROM transcript WHERE session IN (` + oldSessions + `)`,
		`DELETE FROM links WHERE origin NOT IN ('manual','rejected') AND (src IN (` + oldSessions + `) OR dst IN (` + oldSessions + `))`,
		`DELETE FROM sessions WHERE id IN (` + oldSessions + `)`,
		`DELETE FROM queue WHERE item_id IN (` + oldItems + `)`,
		`DELETE FROM links WHERE origin NOT IN ('manual','rejected') AND (src IN (` + oldItems + `) OR dst IN (` + oldItems + `))`,
		`DELETE FROM items WHERE id IN (` + oldItems + `)`,
	} {
		r, err := tx.Exec(q, ms(cutoff))
		if err != nil {
			return n, err
		}
		c, _ := r.RowsAffected()
		n += c
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if n > 0 {
		s.Bump()
	}
	return n, nil
}

// ---- requests ----

func (s *Store) SaveRequest(r core.Request) error {
	b, _ := json.Marshal(r)
	_, err := s.DB.Exec(`INSERT INTO requests(id,session,state,created_at,data) VALUES(?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET state=excluded.state, data=excluded.data`, r.ID, r.SessionID, r.State, ms(r.CreatedAt), string(b))
	s.Bump()
	return err
}

func (s *Store) Request(id string) (core.Request, bool) {
	var d string
	if s.DB.QueryRow(`SELECT data FROM requests WHERE id=?`, id).Scan(&d) != nil {
		return core.Request{}, false
	}
	var r core.Request
	return r, json.Unmarshal([]byte(d), &r) == nil
}

// Requests returns requests, optionally only pending ones, newest first.
func (s *Store) Requests(session string, pendingOnly bool, limit int) ([]core.Request, error) {
	q := `SELECT data FROM requests WHERE 1=1`
	var args []any
	if session != "" {
		q += ` AND session=?`
		args = append(args, session)
	}
	if pendingOnly {
		q += ` AND state='pending'`
	}
	q += ` ORDER BY created_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Request
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		var r core.Request
		if json.Unmarshal([]byte(d), &r) == nil {
			out = append(out, r)
		}
	}
	return out, rows.Err()
}

// ---- transcript (bounded, lazily read, clearable) ----

const transcriptKeep = 400

func (s *Store) AppendTranscript(session, kind, text string) {
	if len(text) > 8000 {
		text = text[:8000] + "…"
	}
	var seq int64
	_ = s.DB.QueryRow(`SELECT COALESCE(MAX(seq),0)+1 FROM transcript WHERE session=?`, session).Scan(&seq)
	_, _ = s.DB.Exec(`INSERT INTO transcript(session,seq,ts,kind,text) VALUES(?,?,?,?,?)`, session, seq, time.Now().UnixMilli(), kind, text)
	if seq%50 == 0 {
		_, _ = s.DB.Exec(`DELETE FROM transcript WHERE session=? AND seq <= ?`, session, seq-transcriptKeep)
	}
}

type TranscriptEntry struct {
	Seq  int64     `json:"seq"`
	TS   time.Time `json:"ts"`
	Kind string    `json:"kind"`
	Text string    `json:"text"`
}

// Transcript returns entries with seq > after (at most limit, oldest first).
func (s *Store) Transcript(session string, after int64, limit int) ([]TranscriptEntry, error) {
	rows, err := s.DB.Query(`SELECT seq,ts,kind,text FROM (SELECT * FROM transcript WHERE session=? AND seq>? ORDER BY seq DESC LIMIT ?) ORDER BY seq`, session, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TranscriptEntry
	for rows.Next() {
		var e TranscriptEntry
		var ts int64
		if err := rows.Scan(&e.Seq, &ts, &e.Kind, &e.Text); err != nil {
			return nil, err
		}
		e.TS = fromMS(ts)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ClearSessionContent removes cached transcript text and last outputs.
func (s *Store) ClearSessionContent() error {
	if _, err := s.DB.Exec(`DELETE FROM transcript`); err != nil {
		return err
	}
	sessions, err := s.Sessions()
	if err != nil {
		return err
	}
	for _, ss := range sessions {
		ss.LastOutput = ""
		_ = s.SaveSession(ss)
	}
	_, err = s.DB.Exec(`UPDATE requests SET data=json_remove(data,'$.input') WHERE state!='pending'`)
	_, _ = s.DB.Exec(`VACUUM`)
	return err
}
