// Package core holds the shared data model used by the store, the
// connectors, the Claude integration and the web layer.
package core

import (
	"encoding/json"
	"strings"
	"time"
)

// Item kinds.
const (
	KindStory   = "story"
	KindEpic    = "epic"
	KindProject = "project" // Notion project page or configured project record
	KindPR      = "pr"
)

// Normalised state types used across providers.
const (
	StateBacklog   = "backlog"
	StateUnstarted = "unstarted" // ready / to do
	StateStarted   = "started"
	StateDone      = "done"
	StateCancelled = "cancelled"
	StateUnknown   = "unknown"
)

// Link kinds and origins.
const (
	LinkEpic      = "epic"       // story -> epic
	LinkPR        = "pr"         // story -> pr
	LinkBlocks    = "blocks"     // src blocks dst
	LinkRelates   = "relates"    // generic relation
	LinkProject   = "project"    // epic <-> notion project (same project)
	LinkSession   = "session"    // story/project -> claude session
	LinkNote      = "note"       // story -> notion page
	LinkStackedOn = "stacked_on" // pr -> pr (base branch is head of other pr)

	OriginProvider  = "provider"  // explicit provider relationship
	OriginReference = "reference" // verified story reference in branch/PR/notes
	OriginSuggested = "suggested" // ambiguous; shown as suggestion only
	OriginManual    = "manual"    // user-created; preserved across syncs
	OriginRejected  = "rejected"  // user rejected a suggestion; preserved
)

// Item is a provider record (story, epic, project page, pull request).
// ID is scoped: provider:workspace:kind:native.
type Item struct {
	ID        string          `json:"id"`
	Workspace string          `json:"workspace"`
	Provider  string          `json:"provider"`
	Kind      string          `json:"kind"`
	NativeID  string          `json:"native_id"`
	Ref       string          `json:"ref"` // human ref, e.g. sc-1234, #42
	Title     string          `json:"title"`
	State     string          `json:"state"`      // provider state name
	StateType string          `json:"state_type"` // normalised
	Owners    []string        `json:"owners"`     // provider identities (mention names / logins)
	URL       string          `json:"url"`
	Priority  int             `json:"priority"` // lower = more important; 0 = none
	UpdatedAt time.Time       `json:"updated_at"`
	Activity  string          `json:"activity,omitempty"` // recent meaningful activity summary
	Data      json.RawMessage `json:"data,omitempty"`     // provider-specific detail (see StoryData, PRData...)
	SyncedAt  time.Time       `json:"synced_at"`
}

// ItemID builds a scoped identity.
func ItemID(provider, workspace, kind, native string) string {
	return provider + ":" + workspace + ":" + kind + ":" + native
}

// StoryData is the Data payload for Shortcut stories.
type StoryData struct {
	EpicID       string   `json:"epic_id,omitempty"`
	Blocked      bool     `json:"blocked,omitempty"`
	Blocker      bool     `json:"blocker,omitempty"`
	Labels       []string `json:"labels,omitempty"`
	Estimate     int      `json:"estimate,omitempty"`
	StoryType    string   `json:"story_type,omitempty"`
	Branches     []string `json:"branches,omitempty"`
	WorkflowID   string   `json:"workflow_id,omitempty"`
	Description  string   `json:"description,omitempty"` // truncated
	PriorityName string   `json:"priority_name,omitempty"`
	// External: synced only because it blocks a synced story (another
	// team's work); shown as a blocker, never in the user's own lists.
	External        bool      `json:"external,omitempty"`
	LatestComment   string    `json:"latest_comment,omitempty"`
	LatestCommentBy string    `json:"latest_comment_by,omitempty"`
	LatestCommentAt time.Time `json:"latest_comment_at,omitzero"`
}

// PRData is the Data payload for GitHub pull requests.
type PRData struct {
	Repo               string   `json:"repo"`
	Number             int      `json:"number"`
	Author             string   `json:"author"`
	Draft              bool     `json:"draft"`
	Merged             bool     `json:"merged"`
	HeadRef            string   `json:"head_ref"`
	HeadSHA            string   `json:"head_sha"`
	BaseRef            string   `json:"base_ref"`
	DefaultBranch      string   `json:"default_branch"`
	Mergeable          *bool    `json:"mergeable,omitempty"`
	MergeableState     string   `json:"mergeable_state,omitempty"` // clean|dirty|blocked|behind|unstable|unknown
	ReviewDecision     string   `json:"review_decision,omitempty"` // APPROVED|CHANGES_REQUESTED|REVIEW_REQUIRED|""
	RequestedReviewers []string `json:"requested_reviewers,omitempty"`
	Reviews            []Review `json:"reviews,omitempty"` // latest per reviewer
	Checks             Checks   `json:"checks"`
	RequiredApprovals  int      `json:"required_approvals,omitempty"`
	Body               string   `json:"body,omitempty"` // truncated
}

type Review struct {
	User  string    `json:"user"`
	State string    `json:"state"` // APPROVED|CHANGES_REQUESTED|COMMENTED|DISMISSED
	At    time.Time `json:"at"`
}

type Checks struct {
	SHA     string   `json:"sha"`
	Total   int      `json:"total"`
	Passed  int      `json:"passed"`
	Failed  int      `json:"failed"`
	Pending int      `json:"pending"`
	Failing []string `json:"failing,omitempty"`
	URL     string   `json:"url,omitempty"`
}

// ProjectData is the Data payload for Notion project records and Shortcut epics.
type ProjectData struct {
	Source     string            `json:"source,omitempty"` // notion data source id
	Status     string            `json:"status,omitempty"`
	Fields     map[string]string `json:"fields,omitempty"`
	StoryCount int               `json:"story_count,omitempty"`
	DoneCount  int               `json:"done_count,omitempty"`
	TargetDate string            `json:"target_date,omitempty"`
}

// Link is a relationship between two records (items or sessions).
type Link struct {
	Workspace string    `json:"workspace"`
	Src       string    `json:"src"`
	Dst       string    `json:"dst"`
	Kind      string    `json:"kind"`
	Origin    string    `json:"origin"`
	Evidence  string    `json:"evidence,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Snapshot is the result of one connector sync.
type Snapshot struct {
	Items []Item
	Links []Link
	// Full means Items is the complete active set for this provider/workspace,
	// so missing items may be retired. Incremental syncs set Full=false.
	Full   bool
	Cursor string
	// Kinds lists the item kinds this sync is authoritative for.
	Kinds []string
}

// Session status values.
const (
	SRunning         = "running"
	SWaitingInput    = "waiting_input"
	SWaitingApproval = "waiting_approval"
	SIdle            = "idle"
	SCompleted       = "completed"
	SFailed          = "failed"
	SStopped         = "stopped"
	SUnknown         = "unknown"
)

// Confidence values for displayed status.
const (
	Confirmed = "confirmed"
	Inferred  = "inferred"
	Stale     = "stale"
)

// Session is a discovered or app-controlled Claude session.
type Session struct {
	ID            string          `json:"id"`       // provider:host:native
	Provider      string          `json:"provider"` // local | bridge | cloud | managed | demo
	Host          string          `json:"host"`
	Env           string          `json:"env"`     // execution environment id
	Profile       string          `json:"profile"` // claude config dir / profile
	Kind          string          `json:"kind"`    // interactive | background | app | subagent | cloud | history
	ParentID      string          `json:"parent_id,omitempty"`
	SessionID     string          `json:"session_id"` // Claude session UUID
	Name          string          `json:"name"`
	NamePinned    bool            `json:"name_pinned,omitempty"` // named in the dashboard; Claude's own titles do not replace it
	Cwd           string          `json:"cwd"`
	Repo          string          `json:"repo,omitempty"`
	Branch        string          `json:"branch,omitempty"`
	Worktree      string          `json:"worktree,omitempty"`
	Status        string          `json:"status"`
	RawStatus     string          `json:"raw_status,omitempty"` // provider's original status text
	StatusSource  string          `json:"status_source"`
	ObservedAt    time.Time       `json:"observed_at"`
	Live          bool            `json:"live"` // positive live evidence at ObservedAt
	WaitingFor    string          `json:"waiting_for,omitempty"`
	LastOutput    string          `json:"last_output,omitempty"`
	StartedAt     time.Time       `json:"started_at"`
	LastActivity  time.Time       `json:"last_activity"`
	PID           int             `json:"pid,omitempty"`
	Controllable  bool            `json:"controllable"`
	ControlReason string          `json:"control_reason,omitempty"`
	HandoffURL    string          `json:"handoff_url,omitempty"`
	HandoffCmd    string          `json:"handoff_cmd,omitempty"`
	Workspace     string          `json:"workspace,omitempty"`
	Data          json.RawMessage `json:"data,omitempty"`
	// Derived for display.
	Confidence string `json:"confidence,omitempty"`
	Links      []Link `json:"links,omitempty"`
}

// Request is a pending question/approval/input for a session.
type Request struct {
	ID        string          `json:"id"`
	SessionID string          `json:"session_id"` // Session.ID
	Kind      string          `json:"kind"`       // approval | question | input
	Tool      string          `json:"tool,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	Summary   string          `json:"summary"`
	Origin    string          `json:"origin"` // bridge (controllable) | hook | agents (observe-only) | demo
	CreatedAt time.Time       `json:"created_at"`
	ExpiresAt time.Time       `json:"expires_at"`
	State     string          `json:"state"` // pending | allowed | denied | answered | expired | cancelled
	DecidedAt *time.Time      `json:"decided_at,omitempty"`
	Outcome   string          `json:"outcome,omitempty"`
}

// Workspace configuration (editable in the browser). Secrets are stored separately.
type Workspace struct {
	ID           string        `json:"id"`
	Name         string        `json:"name"`
	Demo         bool          `json:"demo,omitempty"`
	Shortcut     ShortcutCfg   `json:"shortcut"`
	GitHub       GitHubCfg     `json:"github"`
	Notion       NotionCfg     `json:"notion"`
	Environments []Environment `json:"environments"`
	Identities   []Identity    `json:"identities"` // who "me" is across providers
	SyncMinutes  int           `json:"sync_minutes"`
}

type ShortcutCfg struct {
	Enabled      bool     `json:"enabled"`
	Owner        string   `json:"owner"`    // mention name, e.g. egmacke
	Workflow     string   `json:"workflow"` // workflow name, e.g. Development
	ReadyStates  []string `json:"ready_states"`
	ActiveStates []string `json:"active_states"`
	EpicStates   []string `json:"epic_states"`            // epic states considered "upcoming"
	IncludeTeam  bool     `json:"include_team"`           // include stories owned by others in active epics
	AllowWrites  bool     `json:"allow_writes,omitempty"` // let the dashboard change stories (off: read-only)
	// OAuthClientID is the public client the dashboard registered with
	// Shortcut for OAuthRedirect (registered again if the address changes).
	OAuthClientID string `json:"oauth_client_id,omitempty"`
	OAuthRedirect string `json:"oauth_redirect,omitempty"`
}

type GitHubCfg struct {
	Enabled bool     `json:"enabled"`
	Repos   []string `json:"repos"`  // owner/name
	Login   string   `json:"login"`  // my login; resolved from token if empty
	UseGH   bool     `json:"use_gh"` // read token via `gh auth token` if no token stored
	// AllowWrites lets the dashboard comment, review, request reviewers,
	// re-run checks and merge (off: read-only).
	AllowWrites bool `json:"allow_writes,omitempty"`
	// OAuthClientID / OAuthApp: the GitHub App (github-app) or OAuth App
	// (oauth-app) used to sign in with the device flow. Not secret.
	OAuthClientID string `json:"oauth_client_id,omitempty"`
	OAuthApp      string `json:"oauth_app,omitempty"`
}

type NotionCfg struct {
	Enabled     bool           `json:"enabled"`
	Sources     []NotionSource `json:"sources"`
	AllowWrites bool           `json:"allow_writes,omitempty"` // let the dashboard set status and comment
	// OAuthClientID of the user's public Notion integration; its secret
	// is kept in the vault.
	OAuthClientID string `json:"oauth_client_id,omitempty"`
}

// NotionSource maps a Notion data source's properties explicitly.
type NotionSource struct {
	ID           string   `json:"id"` // data source id
	Name         string   `json:"name"`
	TitleProp    string   `json:"title_prop"`
	StatusProp   string   `json:"status_prop"`
	OwnerProp    string   `json:"owner_prop"`
	PriorityProp string   `json:"priority_prop"`
	EpicProp     string   `json:"epic_prop"` // property holding Shortcut epic URL/ID (optional)
	DateProp     string   `json:"date_prop"`
	ActiveValues []string `json:"active_values"` // status values considered active
	NextValues   []string `json:"next_values"`   // status values considered upcoming
}

// Environment identifies a host/runner, Claude profile and allowed roots.
type Environment struct {
	ID      string   `json:"id"`
	Host    string   `json:"host"`    // "local" for the primary host
	Profile string   `json:"profile"` // CLAUDE_CONFIG_DIR; empty = default ~/.claude
	Roots   []string `json:"roots"`   // allowed checkout roots
	Enabled bool     `json:"enabled"`
	Kind    string   `json:"kind"` // local | ssh
	// SSH is set for Kind "ssh": the host runs `agent-workstream node`, reached
	// over an SSH connection (all traffic encrypted and authenticated by SSH).
	SSH *SSHTarget `json:"ssh,omitempty"`
}

// SSHTarget describes how to reach a remote host. Anything beyond these
// fields belongs in ~/.ssh/config under a Host alias.
type SSHTarget struct {
	Host          string `json:"host"`                      // destination or ~/.ssh/config alias
	User          string `json:"user,omitempty"`            // optional login name
	Port          int    `json:"port,omitempty"`            // optional port
	IdentityFile  string `json:"identity_file,omitempty"`   // optional private key path on this machine
	ProxyJump     string `json:"proxy_jump,omitempty"`      // optional jump host(s): [user@]host[:port][,...]
	HostKeyPolicy string `json:"host_key_policy,omitempty"` // strict (default: host must be in known_hosts) | accept-new
	Command       string `json:"command,omitempty"`         // remote agent-workstream path (default ~/.local/bin/agent-workstream)
	HookPort      int    `json:"hook_port,omitempty"`       // >0: node relays Claude hooks received on the remote's 127.0.0.1:<port>
	// NoPersist runs the node per connection: its sessions stop when the
	// connection drops. By default a per-user node on the host keeps them
	// running and the dashboard re-attaches when the host is reachable again.
	NoPersist bool `json:"no_persist,omitempty"`
	// AutoResume resumes sessions that were working when the host restarted
	// (at most 3 times per session a day). Off: they wait for Resume.
	AutoResume bool `json:"auto_resume,omitempty"`
	// NoAutoInstall stops the dashboard installing and updating
	// agent-workstream on the host by itself (Settings → Remote → Install
	// still works).
	NoAutoInstall bool `json:"no_auto_install,omitempty"`
}

// Peer is another agent-workstream instance whose Claude sessions this
// dashboard mirrors and, if that instance grants it, controls. Traffic is
// mutual TLS 1.3 with the peer's certificate pinned.
type Peer struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Addr        string `json:"addr"`        // host:port of the peer's --peer-listen address
	Fingerprint string `json:"fingerprint"` // the peer's certificate SHA-256
	Enabled     bool   `json:"enabled"`
	Workspace   string `json:"workspace,omitempty"` // optional: show its sessions in this workspace
}

// PeerGrant lets another instance connect to this one's peer listener.
type PeerGrant struct {
	Name        string    `json:"name"`
	Fingerprint string    `json:"fingerprint"`
	Control     bool      `json:"control"` // may start sessions, send messages and answer prompts here
	Added       time.Time `json:"added"`
}

// Identity maps a person across providers.
type Identity struct {
	Name     string `json:"name"`
	Me       bool   `json:"me"`
	Shortcut string `json:"shortcut,omitempty"`
	GitHub   string `json:"github,omitempty"`
	Notion   string `json:"notion,omitempty"`
}

// Workstream is a project or ongoing area within a workspace.
type Workstream struct {
	ID        string   `json:"id"`
	Workspace string   `json:"workspace"`
	Name      string   `json:"name"`
	EpicIDs   []string `json:"epic_ids"` // shortcut native epic ids
	Labels    []string `json:"labels"`
	Repos     []string `json:"repos"`
	Paths     []string `json:"paths"`    // worktree path prefixes
	ItemIDs   []string `json:"item_ids"` // explicit membership
}

// SyncStatus per workspace + source.
type SyncStatus struct {
	Workspace   string     `json:"workspace"`
	Source      string     `json:"source"`
	LastAttempt *time.Time `json:"last_attempt,omitempty"`
	LastSuccess *time.Time `json:"last_success,omitempty"`
	Error       string     `json:"error,omitempty"`
	Running     bool       `json:"running"`
	Items       int        `json:"items"`
	Cursor      string     `json:"-"`
}

// ContainsFold reports whether list contains s, case-insensitively.
func ContainsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(strings.TrimSpace(x), strings.TrimSpace(s)) {
			return true
		}
	}
	return false
}
