package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/egmacke/agent-workstream/internal/connectors"
	"github.com/egmacke/agent-workstream/internal/core"
	"github.com/egmacke/agent-workstream/internal/oauth"
)

// Signing in with OAuth. GitHub uses the device flow (the user enters a
// short code on github.com; nothing has to reach this machine), Notion the
// authorization code flow (Notion redirects the browser back to the
// dashboard), and Shortcut the authorization code flow with PKCE as a
// public client the dashboard registers itself. API tokens still work for
// all three.
//
// The grant is stored as a JSON bundle in the provider's sealed secret
// slot. Access tokens are refreshed shortly before they expire, and once
// more if a provider refuses one; a rotated refresh token is saved at once
// because the old one stops working.

// NotionSecretKey is the vault slot holding a workspace's Notion client
// secret (needed for every token refresh).
const NotionSecretKey = "notion-client-secret"

type oauthState struct {
	mu      sync.Mutex
	refresh map[string]*sync.Mutex // ws/source: one refresh at a time
	github  map[string]*DeviceLogin
	pending map[string]codePending // state -> pending Notion or Shortcut sign-in
}

// DeviceLogin is the state of a GitHub device-flow sign-in.
type DeviceLogin struct {
	Status    string    `json:"status"` // pending | done | failed
	UserCode  string    `json:"user_code,omitempty"`
	VerifyURL string    `json:"verification_uri,omitempty"`
	Expires   time.Time `json:"expires"`
	Login     string    `json:"login,omitempty"`
	Error     string    `json:"error,omitempty"`
	cancel    context.CancelFunc
}

type codePending struct {
	provider, ws, clientID, redirect, verifier string
	allowWrites                                bool
	expires                                    time.Time
}

func (a *App) oauthInit() {
	a.oauth.refresh = map[string]*sync.Mutex{}
	a.oauth.github = map[string]*DeviceLogin{}
	a.oauth.pending = map[string]codePending{}
}

// credential returns the token to send to a provider, refreshing an OAuth
// grant that is about to expire (or, with force, regardless).
func (a *App) credential(ctx context.Context, ws core.Workspace, source string, force bool) (string, error) {
	if ws.Demo {
		return "demo", nil
	}
	stored, err := a.Store.SecretErr(ws.ID, source)
	if err != nil {
		return "", err
	}
	if stored == "" {
		if source == "github" && ws.GitHub.UseGH {
			if t := a.ghToken(); t != "" {
				return t, nil
			}
		}
		return "", errors.New("no credentials configured for " + source)
	}
	t, ok := oauth.Parse(stored)
	if !ok {
		return stored, nil
	}
	send := func(tok string) string { return bearer(source, tok) }
	if !force && !t.NeedsRefresh(time.Now()) {
		return send(t.Access), nil
	}
	key := ws.ID + "/" + source
	a.oauth.mu.Lock()
	m := a.oauth.refresh[key]
	if m == nil {
		m = &sync.Mutex{}
		a.oauth.refresh[key] = m
	}
	a.oauth.mu.Unlock()
	m.Lock()
	defer m.Unlock()
	// Another caller may have refreshed while we waited.
	if cur, ok := oauth.Parse(a.Store.Secret(ws.ID, source)); ok && cur.Access != t.Access {
		return send(cur.Access), nil
	}
	if t.Refresh == "" {
		if force {
			return "", fmt.Errorf("%s: %w", source, oauth.ErrReauth)
		}
		return send(t.Access), nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var n oauth.Token
	switch source {
	case "github":
		n, err = a.OAuth.RefreshGitHub(ctx, t)
	case "notion":
		n, err = a.OAuth.RefreshNotion(ctx, t, a.Store.Secret(ws.ID, NotionSecretKey))
	case "shortcut":
		n, err = a.OAuth.RefreshShortcut(ctx, t)
	default:
		return send(t.Access), nil
	}
	if err != nil {
		if errors.Is(err, oauth.ErrReauth) {
			a.Store.Audit("oauth.refresh.failed", key+": sign-in expired")
			return "", fmt.Errorf("%s: %w", source, oauth.ErrReauth)
		}
		// Provider unreachable: keep using the current token until it fails.
		a.Log.Warn("token refresh failed", "workspace", ws.ID, "source", source, "err", err)
		if force || time.Now().After(t.Expiry) {
			return "", fmt.Errorf("renewing the %s sign-in: %w", source, err)
		}
		return send(t.Access), nil
	}
	if err := a.Store.SetSecret(ws.ID, source, n.Encode()); err != nil {
		return "", fmt.Errorf("storing the renewed %s token: %w", source, err)
	}
	a.Log.Info("token refreshed", "workspace", ws.ID, "source", source, "expires", n.Expiry.Format(time.RFC3339))
	return send(n.Access), nil
}

// bearer marks a Shortcut OAuth access token so the connector sends it
// as "Authorization: Bearer" instead of the API-token header. Other
// providers take OAuth tokens where they take personal tokens.
func bearer(source, tok string) string {
	if source == "shortcut" {
		return "Bearer " + tok
	}
	return tok
}

// isOAuth reports whether the stored credential is an OAuth grant.
func (a *App) isOAuth(ws core.Workspace, source string) bool {
	_, ok := oauth.Parse(a.Store.Secret(ws.ID, source))
	return ok
}

// withCredential runs fn with a token; if the provider refuses an OAuth
// token it refreshes once and tries again.
func (a *App) withCredential(ctx context.Context, ws core.Workspace, source string, fn func(tok string) error) (string, error) {
	tok, err := a.credential(ctx, ws, source, false)
	if err != nil {
		return "", err
	}
	err = fn(tok)
	if errors.Is(err, connectors.ErrUnauthorized) && !ws.Demo && a.isOAuth(ws, source) {
		ntok, rerr := a.credential(ctx, ws, source, true)
		if rerr != nil {
			return tok, rerr
		}
		return ntok, fn(ntok)
	}
	return tok, err
}

// OAuthInfo is what the UI shows about a provider's sign-in.
type OAuthInfo struct {
	Kind     string    `json:"kind"` // token | oauth | none
	Account  string    `json:"account,omitempty"`
	Expiry   time.Time `json:"expiry,omitzero"`
	ClientID string    `json:"client_id,omitempty"`
	App      string    `json:"app,omitempty"`
}

// CredentialInfo describes a workspace's credentials without revealing them.
func (a *App) CredentialInfo(ws core.Workspace) map[string]OAuthInfo {
	out := map[string]OAuthInfo{}
	for _, src := range Sources {
		v := a.Store.Secret(ws.ID, src)
		switch t, ok := oauth.Parse(v); {
		case ok:
			out[src] = OAuthInfo{Kind: "oauth", Account: t.Account, Expiry: t.RefreshExpiry, ClientID: t.ClientID, App: t.App}
		case v != "":
			out[src] = OAuthInfo{Kind: "token"}
		default:
			out[src] = OAuthInfo{Kind: "none"}
		}
	}
	return out
}

// adoptCredential records what a validated credential acts as and turns
// the provider on, keeping the user's write choice.
func adoptCredential(ws *core.Workspace, src string, who connectors.WhoAmI, allowWrites bool) {
	var me *core.Identity
	for i := range ws.Identities {
		if ws.Identities[i].Me {
			me = &ws.Identities[i]
		}
	}
	if me == nil {
		ws.Identities = append(ws.Identities, core.Identity{Name: "Me", Me: true})
		me = &ws.Identities[len(ws.Identities)-1]
	}
	switch src {
	case "shortcut":
		ws.Shortcut.Enabled, ws.Shortcut.AllowWrites = true, allowWrites
		if who.ID != "" {
			ws.Shortcut.Owner, me.Shortcut = who.Login, who.Login
		}
	case "github":
		ws.GitHub.Enabled, ws.GitHub.AllowWrites = true, allowWrites
		if who.ID != "" {
			ws.GitHub.Login, me.GitHub = who.Login, who.Login
		}
	case "notion":
		ws.Notion.Enabled, ws.Notion.AllowWrites = true, allowWrites
	}
}

// storeGrant validates a new OAuth grant, stores it sealed and updates the
// workspace.
func (a *App) storeGrant(ctx context.Context, wsID, src string, t oauth.Token, allowWrites bool) (connectors.WhoAmI, error) {
	ws, ok := a.Store.Workspace(wsID)
	if !ok {
		return connectors.WhoAmI{}, errors.New("unknown workspace")
	}
	w, err := a.writer(core.Workspace{}, src)
	if err != nil {
		return connectors.WhoAmI{}, err
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	who, err := w.Whoami(cctx, bearer(src, t.Access))
	cancel()
	if err != nil {
		return who, fmt.Errorf("checking the new %s sign-in: %s", src, redact(err.Error(), t.Access))
	}
	t.Account = firstNonEmpty(t.Account, who.Name, who.Login)
	if src == "github" {
		t.Account = firstNonEmpty(who.Login, t.Account)
	}
	if err := a.Store.SetSecret(ws.ID, src, t.Encode()); err != nil {
		return who, fmt.Errorf("storing the %s sign-in: %w", src, err)
	}
	adoptCredential(&ws, src, who, allowWrites)
	if err := a.Store.SaveWorkspace(ws); err != nil {
		return who, err
	}
	a.Store.Audit("oauth.signin", fmt.Sprintf("%s/%s as %s allow_writes=%v", ws.ID, src, t.Account, allowWrites))
	_ = a.Store.SetSetting("setup.done", "1")
	a.Changed()
	go func() { _ = a.SyncNow(context.Background(), ws.ID, src) }()
	return who, nil
}

// ---- GitHub device flow ----

// StartGitHubLogin begins a device-flow sign-in and polls GitHub in the
// background; GitHubLogin reports progress.
func (a *App) StartGitHubLogin(ctx context.Context, wsID, clientID, appKind string, allowWrites bool) (DeviceLogin, error) {
	ws, ok := a.Store.Workspace(wsID)
	if !ok {
		return DeviceLogin{}, errors.New("unknown workspace")
	}
	if ws.Demo {
		return DeviceLogin{}, errors.New("demo workspaces use fixtures and take no credentials")
	}
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		clientID = ws.GitHub.OAuthClientID
	}
	if !validClientID(clientID) {
		return DeviceLogin{}, errors.New("enter the client ID of your GitHub App or OAuth App")
	}
	if appKind != "oauth-app" {
		appKind = "github-app"
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	d, err := a.OAuth.StartGitHub(cctx, clientID, appKind)
	cancel()
	if err != nil {
		return DeviceLogin{}, err
	}
	ws.GitHub.OAuthClientID, ws.GitHub.OAuthApp = clientID, appKind
	if err := a.Store.SaveWorkspace(ws); err != nil {
		return DeviceLogin{}, err
	}
	pctx, pcancel := context.WithTimeout(context.Background(), time.Duration(max(d.ExpiresIn, 60))*time.Second)
	dl := &DeviceLogin{Status: "pending", UserCode: d.UserCode, VerifyURL: d.VerificationURI, Expires: time.Now().Add(time.Duration(d.ExpiresIn) * time.Second), cancel: pcancel}
	a.oauth.mu.Lock()
	if old := a.oauth.github[wsID]; old != nil && old.cancel != nil {
		old.cancel()
	}
	a.oauth.github[wsID] = dl
	a.oauth.mu.Unlock()
	go func() {
		defer pcancel()
		t, err := a.OAuth.PollGitHub(pctx, clientID, appKind, d, nil)
		if err == nil {
			var who connectors.WhoAmI
			who, err = a.storeGrant(context.Background(), wsID, "github", t, allowWrites)
			if err == nil {
				a.setDevice(wsID, dl, func(x *DeviceLogin) { x.Status, x.Login, x.UserCode = "done", who.Login, "" })
				return
			}
		}
		if errors.Is(err, context.Canceled) {
			return // replaced by a newer sign-in
		}
		if errors.Is(err, context.DeadlineExceeded) {
			err = errors.New("the code expired before it was entered; start again")
		}
		a.Log.Warn("github sign-in failed", "workspace", wsID, "err", err)
		a.setDevice(wsID, dl, func(x *DeviceLogin) { x.Status, x.Error, x.UserCode = "failed", err.Error(), "" })
	}()
	return *dl, nil
}

func (a *App) setDevice(wsID string, dl *DeviceLogin, f func(*DeviceLogin)) {
	a.oauth.mu.Lock()
	if a.oauth.github[wsID] == dl {
		f(dl)
	}
	a.oauth.mu.Unlock()
	a.Changed()
}

// GitHubLogin reports the latest device-flow sign-in for a workspace.
func (a *App) GitHubLogin(wsID string) (DeviceLogin, bool) {
	a.oauth.mu.Lock()
	defer a.oauth.mu.Unlock()
	dl := a.oauth.github[wsID]
	if dl == nil {
		return DeviceLogin{}, false
	}
	return *dl, true
}

func validClientID(s string) bool {
	if s == "" || len(s) > 100 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// ---- Notion authorization code flow ----

// StartNotionLogin returns the Notion URL to send the browser to. The
// client secret is sealed in the vault (needed again for each refresh);
// an empty secret keeps the stored one. redirectURI must be registered
// with the integration exactly.
func (a *App) StartNotionLogin(wsID, clientID, secret, redirectURI string, allowWrites bool) (string, error) {
	ws, ok := a.Store.Workspace(wsID)
	if !ok {
		return "", errors.New("unknown workspace")
	}
	if ws.Demo {
		return "", errors.New("demo workspaces use fixtures and take no credentials")
	}
	clientID, secret = strings.TrimSpace(clientID), strings.TrimSpace(secret)
	if clientID == "" {
		clientID = ws.Notion.OAuthClientID
	}
	if !validClientID(clientID) {
		return "", errors.New("enter the OAuth client ID of your Notion integration")
	}
	if secret != "" {
		if strings.ContainsAny(secret, " \t\r\n") || len(secret) > 512 {
			return "", errors.New("that does not look like a client secret")
		}
		if err := a.Store.SetSecret(ws.ID, NotionSecretKey, secret); err != nil {
			return "", fmt.Errorf("storing the client secret: %w", err)
		}
		a.Store.Audit("secret.set", ws.ID+"/"+NotionSecretKey)
	} else if a.Store.Secret(ws.ID, NotionSecretKey) == "" {
		return "", errors.New("enter the OAuth client secret of your Notion integration")
	}
	if ws.Notion.OAuthClientID != clientID {
		ws.Notion.OAuthClientID = clientID
		if err := a.Store.SaveWorkspace(ws); err != nil {
			return "", err
		}
	}
	state, err := a.addPending(codePending{provider: "notion", ws: ws.ID, clientID: clientID, redirect: redirectURI, allowWrites: allowWrites})
	if err != nil {
		return "", err
	}
	return a.OAuth.NotionAuthURL(clientID, redirectURI, state), nil
}

// addPending records a sign-in awaiting its redirect and returns its
// single-use state.
func (a *App) addPending(p codePending) (string, error) {
	state := oauth.RandomState()
	a.oauth.mu.Lock()
	defer a.oauth.mu.Unlock()
	now := time.Now()
	for k, x := range a.oauth.pending {
		if now.After(x.expires) {
			delete(a.oauth.pending, k)
		}
	}
	if len(a.oauth.pending) >= 20 {
		return "", errors.New("too many sign-ins in progress; try again in a few minutes")
	}
	p.expires = now.Add(10 * time.Minute)
	a.oauth.pending[state] = p
	return state, nil
}

// takePending consumes a state issued for provider.
func (a *App) takePending(provider, state string) (codePending, error) {
	a.oauth.mu.Lock()
	p, ok := a.oauth.pending[state]
	if ok && p.provider == provider {
		delete(a.oauth.pending, state)
	}
	a.oauth.mu.Unlock()
	if !ok || state == "" || p.provider != provider || time.Now().After(p.expires) {
		return codePending{}, errors.New("this sign-in link is unknown or expired; start again from the dashboard")
	}
	return p, nil
}

// FinishNotionLogin handles Notion's redirect back. The state is single
// use and names the workspace; it is the only authority for the request.
func (a *App) FinishNotionLogin(ctx context.Context, state, code, providerErr string) (string, error) {
	p, err := a.takePending("notion", state)
	if err != nil {
		return "", err
	}
	if providerErr != "" {
		if providerErr == "access_denied" {
			return p.ws, errors.New("access was not granted in Notion")
		}
		return p.ws, errors.New("Notion returned an error: " + Truncate(providerErr, 80))
	}
	if code == "" {
		return p.ws, errors.New("Notion did not return a code")
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	t, err := a.OAuth.ExchangeNotion(cctx, p.clientID, a.Store.Secret(p.ws, NotionSecretKey), code, p.redirect)
	cancel()
	if err != nil {
		return p.ws, err
	}
	if _, err := a.storeGrant(ctx, p.ws, "notion", t, p.allowWrites); err != nil {
		return p.ws, err
	}
	return p.ws, nil
}

// ---- Shortcut authorization code flow with PKCE ----

// StartShortcutLogin returns the Shortcut URL to send the browser to. The
// dashboard registers itself with Shortcut as a public client the first
// time (and again if the address it is reached at changes); there is no
// client secret. redirectURI is this dashboard's callback address.
func (a *App) StartShortcutLogin(ctx context.Context, wsID, redirectURI string, allowWrites bool) (string, error) {
	ws, ok := a.Store.Workspace(wsID)
	if !ok {
		return "", errors.New("unknown workspace")
	}
	if ws.Demo {
		return "", errors.New("demo workspaces use fixtures and take no credentials")
	}
	clientID := ws.Shortcut.OAuthClientID
	if clientID == "" || ws.Shortcut.OAuthRedirect != redirectURI {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		id, err := a.OAuth.RegisterShortcut(cctx, redirectURI)
		cancel()
		if err != nil {
			return "", err
		}
		if !validClientID(id) {
			return "", errors.New("shortcut returned an unexpected client ID")
		}
		clientID = id
		ws.Shortcut.OAuthClientID, ws.Shortcut.OAuthRedirect = id, redirectURI
		if err := a.Store.SaveWorkspace(ws); err != nil {
			return "", err
		}
		a.Store.Audit("oauth.register", ws.ID+"/shortcut client "+id+" for "+redirectURI)
	}
	verifier, challenge := oauth.Verifier()
	state, err := a.addPending(codePending{provider: "shortcut", ws: ws.ID, clientID: clientID, redirect: redirectURI, verifier: verifier, allowWrites: allowWrites})
	if err != nil {
		return "", err
	}
	return a.OAuth.ShortcutAuthURL(clientID, redirectURI, state, challenge, oauth.ShortcutScope(allowWrites)), nil
}

// FinishShortcutLogin handles Shortcut's redirect back. As for Notion,
// the single-use state is the only authority for the request; the PKCE
// verifier never leaves the server.
func (a *App) FinishShortcutLogin(ctx context.Context, state, code, providerErr string) (string, error) {
	p, err := a.takePending("shortcut", state)
	if err != nil {
		return "", err
	}
	if providerErr != "" {
		switch providerErr {
		case "access_denied":
			return p.ws, errors.New("access was not granted in Shortcut")
		case "invalid_client", "unauthorized_client":
			a.forgetShortcutClient(p.ws)
			return p.ws, errors.New("Shortcut no longer knows this dashboard; start again to register it anew")
		}
		return p.ws, errors.New("Shortcut returned an error: " + Truncate(providerErr, 80))
	}
	if code == "" {
		return p.ws, errors.New("Shortcut did not return a code")
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	t, err := a.OAuth.ExchangeShortcut(cctx, p.clientID, code, p.redirect, p.verifier)
	cancel()
	if err != nil {
		if strings.Contains(err.Error(), "invalid_client") {
			a.forgetShortcutClient(p.ws)
		}
		return p.ws, err
	}
	if _, err := a.storeGrant(ctx, p.ws, "shortcut", t, p.allowWrites); err != nil {
		return p.ws, err
	}
	return p.ws, nil
}

func (a *App) forgetShortcutClient(wsID string) {
	if ws, ok := a.Store.Workspace(wsID); ok {
		ws.Shortcut.OAuthClientID, ws.Shortcut.OAuthRedirect = "", ""
		_ = a.Store.SaveWorkspace(ws)
	}
}
