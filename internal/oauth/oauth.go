// Package oauth signs the dashboard in to GitHub (device flow) and Notion
// (authorization code flow) with apps the user registers, to Shortcut
// (authorization code flow with PKCE; the dashboard registers itself as a
// public client, so the user registers nothing), and keeps the resulting
// tokens fresh.
//
// Tokens are stored as a JSON bundle in the same sealed secret slot as a
// pasted token, so the vault protects both alike.
package oauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Token is a stored OAuth grant.
type Token struct {
	Type          string    `json:"type"` // always "oauth"
	Provider      string    `json:"provider"`
	App           string    `json:"app,omitempty"` // github: github-app | oauth-app
	ClientID      string    `json:"client_id"`
	Access        string    `json:"access_token"`
	Refresh       string    `json:"refresh_token,omitempty"`
	Expiry        time.Time `json:"expiry,omitzero"`
	RefreshExpiry time.Time `json:"refresh_expiry,omitzero"`
	Scope         string    `json:"scope,omitempty"`
	Account       string    `json:"account,omitempty"` // login / workspace name, for display
	DeviceFlow    bool      `json:"device_flow,omitempty"`
}

// Parse recognises a stored OAuth bundle; a plain token returns false.
func Parse(stored string) (Token, bool) {
	if !strings.HasPrefix(stored, `{"type":"oauth"`) {
		return Token{}, false
	}
	var t Token
	if json.Unmarshal([]byte(stored), &t) != nil || t.Access == "" {
		return Token{}, false
	}
	return t, true
}

// Encode returns the stored form.
func (t Token) Encode() string {
	t.Type = "oauth"
	b, _ := json.Marshal(t)
	return string(b)
}

// NeedsRefresh: expires within 5 minutes and can be refreshed.
func (t Token) NeedsRefresh(now time.Time) bool {
	return t.Refresh != "" && !t.Expiry.IsZero() && now.Add(5*time.Minute).After(t.Expiry)
}

// ErrReauth means the grant cannot be renewed: sign in again.
var ErrReauth = errors.New("the sign-in has expired or was revoked; sign in again")

// Client talks to the providers' OAuth endpoints.
type Client struct {
	HTTP       *http.Client
	GitHubBase string // https://github.com
	NotionBase string // https://api.notion.com/v1
	// ShortcutBase is Shortcut's authorization server (issuer), as its
	// /.well-known/oauth-authorization-server document names it.
	ShortcutBase string // https://api.app.shortcut.com
}

func NewClient() *Client {
	return &Client{HTTP: &http.Client{Timeout: 20 * time.Second}, GitHubBase: "https://github.com", NotionBase: "https://api.notion.com/v1",
		ShortcutBase: "https://api.app.shortcut.com"}
}

// Verifier returns a PKCE code verifier and its S256 challenge.
func Verifier() (verifier, challenge string) {
	verifier = RandomState()
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// RandomState returns an unguessable value for state parameters.
func RandomState() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (c *Client) post(ctx context.Context, u string, form url.Values, body any, hdr map[string]string, out any) (int, error) {
	var rd io.Reader
	ct := "application/x-www-form-urlencoded"
	if body != nil {
		b, _ := json.Marshal(body)
		rd, ct = bytes.NewReader(b), "application/json"
	} else {
		rd = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, "POST", u, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "agent-workstream/1 (local dashboard)")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	// A server error or a body that is not JSON (a proxy page, say) is
	// transient: it must not be read as a revoked grant.
	if resp.StatusCode >= 500 {
		return resp.StatusCode, fmt.Errorf("token endpoint: HTTP %d", resp.StatusCode)
	}
	if err := json.Unmarshal(b, out); err != nil {
		return resp.StatusCode, fmt.Errorf("unexpected response (HTTP %d): %w", resp.StatusCode, err)
	}
	return resp.StatusCode, nil
}

// ---- GitHub device flow ----

// Device is a pending GitHub device authorization.
type Device struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

// GitHubScope is what an OAuth App asks for (GitHub Apps use their
// configured permissions instead of scopes).
const GitHubScope = "repo"

// StartGitHub begins the device flow. app is github-app or oauth-app.
func (c *Client) StartGitHub(ctx context.Context, clientID, app string) (Device, error) {
	f := url.Values{"client_id": {clientID}}
	if app == "oauth-app" {
		f.Set("scope", GitHubScope)
	}
	var d struct {
		Device
		Error     string `json:"error"`
		ErrorDesc string `json:"error_description"`
	}
	code, err := c.post(ctx, c.GitHubBase+"/login/device/code", f, nil, nil, &d)
	if err != nil {
		return Device{}, err
	}
	if d.Error != "" || code >= 300 || d.DeviceCode == "" {
		return Device{}, githubErr(d.Error, d.ErrorDesc, code)
	}
	if d.Interval <= 0 {
		d.Interval = 5
	}
	return d.Device, nil
}

func githubErr(e, desc string, code int) error {
	switch e {
	case "device_flow_disabled":
		return errors.New("device flow is not enabled for this GitHub app (app settings → Enable Device Flow)")
	case "incorrect_client_credentials", "Not Found", "":
		if code == 404 || e != "" {
			return errors.New("GitHub does not recognise this client ID")
		}
	case "access_denied":
		return errors.New("authorization was declined on GitHub")
	case "expired_token":
		return errors.New("the code expired before it was entered; start again")
	}
	if desc != "" {
		return fmt.Errorf("github: %s (%s)", e, desc)
	}
	return fmt.Errorf("github: %s (HTTP %d)", firstNonEmpty(e, "error"), code)
}

type ghTokenResp struct {
	AccessToken           string `json:"access_token"`
	ExpiresIn             int    `json:"expires_in"`
	RefreshToken          string `json:"refresh_token"`
	RefreshTokenExpiresIn int    `json:"refresh_token_expires_in"`
	Scope                 string `json:"scope"`
	Error                 string `json:"error"`
	ErrorDesc             string `json:"error_description"`
	Interval              int    `json:"interval"`
}

func (r ghTokenResp) token(clientID, app string, now time.Time) Token {
	t := Token{Provider: "github", App: app, ClientID: clientID, Access: r.AccessToken, Refresh: r.RefreshToken, Scope: r.Scope, DeviceFlow: true}
	if r.ExpiresIn > 0 {
		t.Expiry = now.Add(time.Duration(r.ExpiresIn) * time.Second)
	}
	if r.RefreshTokenExpiresIn > 0 {
		t.RefreshExpiry = now.Add(time.Duration(r.RefreshTokenExpiresIn) * time.Second)
	}
	return t
}

// PollGitHub waits for the user to enter the code, following GitHub's
// interval and slow_down rules, until ctx ends or the code expires.
func (c *Client) PollGitHub(ctx context.Context, clientID, app string, d Device, sleep func(context.Context, time.Duration) error) (Token, error) {
	if sleep == nil {
		sleep = func(ctx context.Context, dur time.Duration) error {
			select {
			case <-time.After(dur):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	interval := time.Duration(d.Interval) * time.Second
	deadline := time.Now().Add(time.Duration(max(d.ExpiresIn, 60)) * time.Second)
	f := url.Values{"client_id": {clientID}, "device_code": {d.DeviceCode}, "grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}}
	for {
		if err := sleep(ctx, interval); err != nil {
			return Token{}, err
		}
		if time.Now().After(deadline) {
			return Token{}, errors.New("the code expired before it was entered; start again")
		}
		var r ghTokenResp
		code, err := c.post(ctx, c.GitHubBase+"/login/oauth/access_token", f, nil, nil, &r)
		if err != nil {
			continue // network blip: keep polling until the code expires
		}
		switch r.Error {
		case "":
			if r.AccessToken == "" {
				return Token{}, githubErr("", "no token in response", code)
			}
			return r.token(clientID, app, time.Now()), nil
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
			if r.Interval > 0 {
				interval = time.Duration(r.Interval) * time.Second
			}
		default:
			return Token{}, githubErr(r.Error, r.ErrorDesc, code)
		}
	}
}

// RefreshGitHub renews an expiring GitHub user token. Tokens from the
// device flow refresh without a client secret. The refresh token is
// single-use: store the returned bundle.
func (c *Client) RefreshGitHub(ctx context.Context, t Token) (Token, error) {
	if t.Refresh == "" || (!t.RefreshExpiry.IsZero() && time.Now().After(t.RefreshExpiry)) {
		return t, ErrReauth
	}
	var r ghTokenResp
	code, err := c.post(ctx, c.GitHubBase+"/login/oauth/access_token",
		url.Values{"client_id": {t.ClientID}, "grant_type": {"refresh_token"}, "refresh_token": {t.Refresh}}, nil, nil, &r)
	if err != nil {
		return t, err
	}
	if r.Error == "bad_refresh_token" || (r.Error == "" && r.AccessToken == "") {
		return t, ErrReauth
	}
	if r.Error != "" {
		return t, githubErr(r.Error, r.ErrorDesc, code)
	}
	n := r.token(t.ClientID, t.App, time.Now())
	n.Account, n.DeviceFlow = t.Account, t.DeviceFlow
	return n, nil
}

// ---- Notion authorization code flow ----

// NotionTokenVersion is sent to Notion's token endpoint.
const NotionTokenVersion = "2026-03-11"

// NotionAuthURL is where the browser goes to grant access (the user picks
// pages there).
func (c *Client) NotionAuthURL(clientID, redirectURI, state string) string {
	q := url.Values{"client_id": {clientID}, "response_type": {"code"}, "owner": {"user"}, "redirect_uri": {redirectURI}, "state": {state}}
	return c.NotionBase + "/oauth/authorize?" + q.Encode()
}

type notionTokenResp struct {
	AccessToken   string `json:"access_token"`
	RefreshToken  string `json:"refresh_token"`
	ExpiresIn     int    `json:"expires_in"`
	WorkspaceName string `json:"workspace_name"`
	Error         string `json:"error"`
	ErrorDesc     string `json:"error_description"`
	Message       string `json:"message"`
}

func (c *Client) notionToken(ctx context.Context, clientID, secret string, body map[string]string) (notionTokenResp, error) {
	var r notionTokenResp
	basic := base64.StdEncoding.EncodeToString([]byte(clientID + ":" + secret))
	code, err := c.post(ctx, c.NotionBase+"/oauth/token", nil, body, map[string]string{"Authorization": "Basic " + basic, "Notion-Version": NotionTokenVersion}, &r)
	if err != nil {
		return r, err
	}
	if code >= 300 || r.AccessToken == "" {
		msg := firstNonEmpty(r.ErrorDesc, r.Message, r.Error, fmt.Sprintf("HTTP %d", code))
		if r.Error == "invalid_grant" || code == 400 && body["grant_type"] == "refresh_token" {
			return r, fmt.Errorf("%w (%s)", ErrReauth, msg)
		}
		if code == 401 {
			return r, errors.New("Notion refused the client ID or secret")
		}
		return r, fmt.Errorf("notion: %s", msg)
	}
	return r, nil
}

func (r notionTokenResp) token(clientID string, now time.Time) Token {
	t := Token{Provider: "notion", ClientID: clientID, Access: r.AccessToken, Refresh: r.RefreshToken, Account: r.WorkspaceName}
	if r.ExpiresIn > 0 {
		t.Expiry = now.Add(time.Duration(r.ExpiresIn) * time.Second)
	}
	return t
}

// ExchangeNotion turns the callback's code into tokens.
func (c *Client) ExchangeNotion(ctx context.Context, clientID, secret, code, redirectURI string) (Token, error) {
	r, err := c.notionToken(ctx, clientID, secret, map[string]string{"grant_type": "authorization_code", "code": code, "redirect_uri": redirectURI})
	if err != nil {
		return Token{}, err
	}
	return r.token(clientID, time.Now()), nil
}

// RefreshNotion renews a Notion grant. Both tokens rotate.
func (c *Client) RefreshNotion(ctx context.Context, t Token, secret string) (Token, error) {
	if t.Refresh == "" {
		return t, ErrReauth
	}
	r, err := c.notionToken(ctx, t.ClientID, secret, map[string]string{"grant_type": "refresh_token", "refresh_token": t.Refresh})
	if err != nil {
		return t, err
	}
	n := r.token(t.ClientID, time.Now())
	n.Account = firstNonEmpty(n.Account, t.Account)
	return n, nil
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// ---- Shortcut authorization code flow with PKCE ----
//
// Shortcut's authorization server supports dynamic client registration
// (RFC 7591) for public clients: the dashboard registers itself once per
// redirect URI and keeps the client ID (not a secret). Tokens are bearer
// tokens with a refresh token.

// ShortcutScope is what the dashboard asks for: read, plus story and
// comment changes only when the user allows changes. Never write or admin.
func ShortcutScope(allowWrites bool) string {
	if allowWrites {
		return "read story-write comment-write"
	}
	return "read"
}

// RegisterShortcut registers the dashboard as a public client for one
// redirect URI and returns its client ID.
func (c *Client) RegisterShortcut(ctx context.Context, redirectURI string) (string, error) {
	var r struct {
		ClientID  string `json:"client_id"`
		Error     string `json:"error"`
		ErrorDesc string `json:"error_description"`
		Message   string `json:"message"`
	}
	body := map[string]any{
		"client_name":                "agent-workstream",
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
		"scope":                      ShortcutScope(true),
	}
	code, err := c.post(ctx, c.ShortcutBase+"/oauth-client-registration-flow/register", nil, body, nil, &r)
	if err != nil {
		return "", err
	}
	if code >= 300 || r.ClientID == "" {
		return "", fmt.Errorf("shortcut refused to register the dashboard: %s", firstNonEmpty(r.ErrorDesc, r.Message, r.Error, fmt.Sprintf("HTTP %d", code)))
	}
	return r.ClientID, nil
}

// ShortcutAuthURL is where the browser goes to grant access.
func (c *Client) ShortcutAuthURL(clientID, redirectURI, state, challenge, scope string) string {
	q := url.Values{"client_id": {clientID}, "response_type": {"code"}, "redirect_uri": {redirectURI}, "state": {state},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "scope": {scope}}
	return c.ShortcutBase + "/oauth-authorization-code-flow/code?" + q.Encode()
}

type stdTokenResp struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
	Message      string `json:"message"`
}

func (c *Client) shortcutToken(ctx context.Context, f url.Values) (stdTokenResp, error) {
	var r stdTokenResp
	code, err := c.post(ctx, c.ShortcutBase+"/oauth-authorization-code-flow/token", f, nil, nil, &r)
	if err != nil {
		return r, err
	}
	if code >= 300 || r.AccessToken == "" {
		msg := firstNonEmpty(r.ErrorDesc, r.Message, r.Error, fmt.Sprintf("HTTP %d", code))
		if r.Error == "invalid_grant" || r.Error == "invalid_client" || (code == 400 || code == 401) && f.Get("grant_type") == "refresh_token" {
			return r, fmt.Errorf("%w (%s)", ErrReauth, msg)
		}
		return r, fmt.Errorf("shortcut: %s", msg)
	}
	return r, nil
}

func (r stdTokenResp) token(provider, clientID string, now time.Time) Token {
	t := Token{Provider: provider, ClientID: clientID, Access: r.AccessToken, Refresh: r.RefreshToken, Scope: r.Scope}
	if r.ExpiresIn > 0 {
		t.Expiry = now.Add(time.Duration(r.ExpiresIn) * time.Second)
	}
	return t
}

// ExchangeShortcut turns the callback's code into tokens.
func (c *Client) ExchangeShortcut(ctx context.Context, clientID, code, redirectURI, verifier string) (Token, error) {
	r, err := c.shortcutToken(ctx, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirectURI},
		"client_id": {clientID}, "code_verifier": {verifier}})
	if err != nil {
		return Token{}, err
	}
	return r.token("shortcut", clientID, time.Now()), nil
}

// RefreshShortcut renews a Shortcut grant. A rotated refresh token
// replaces the old one; otherwise the old one is kept.
func (c *Client) RefreshShortcut(ctx context.Context, t Token) (Token, error) {
	if t.Refresh == "" {
		return t, ErrReauth
	}
	r, err := c.shortcutToken(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {t.Refresh}, "client_id": {t.ClientID}})
	if err != nil {
		return t, err
	}
	n := r.token("shortcut", t.ClientID, time.Now())
	n.Refresh = firstNonEmpty(n.Refresh, t.Refresh)
	n.Scope = firstNonEmpty(n.Scope, t.Scope)
	n.Account = t.Account
	return n, nil
}
