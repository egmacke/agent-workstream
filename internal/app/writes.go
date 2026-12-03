package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/egmacke/agent-tracker/internal/connectors"
	"github.com/egmacke/agent-tracker/internal/core"
)

// ErrWritesOff: the workspace has not enabled changes for this provider.
var ErrWritesOff = errors.New("changes to this provider are turned off for this workspace (Settings, or agent-tracker setup)")

// WritesAllowed reports the per-provider opt-in. Demo workspaces only
// change in-memory fixtures, so they always allow it.
func WritesAllowed(ws core.Workspace, source string) bool {
	if ws.Demo {
		return true
	}
	switch source {
	case "shortcut":
		return ws.Shortcut.AllowWrites
	case "github":
		return ws.GitHub.AllowWrites
	case "notion":
		return ws.Notion.AllowWrites
	}
	return false
}

func (a *App) writer(ws core.Workspace, source string) (connectors.Writer, error) {
	w, ok := a.connector(ws, source).(connectors.Writer)
	if !ok {
		return nil, fmt.Errorf("%s cannot be changed from the dashboard", source)
	}
	return w, nil
}

// itemFor loads an item and everything needed to change it.
func (a *App) itemFor(id string) (core.Item, core.Workspace, connectors.Writer, string, error) {
	it, ok := a.Store.Item(id)
	if !ok {
		return it, core.Workspace{}, nil, "", errors.New("unknown item")
	}
	ws, ok := a.Store.Workspace(it.Workspace)
	if !ok {
		return it, ws, nil, "", errors.New("unknown workspace")
	}
	if !enabled(ws, it.Provider) {
		return it, ws, nil, "", fmt.Errorf("%s is not enabled for this workspace", it.Provider)
	}
	w, err := a.writer(ws, it.Provider)
	if err != nil {
		return it, ws, nil, "", err
	}
	tok := a.token(ws, it.Provider)
	if tok == "" {
		return it, ws, nil, "", errors.New("no credentials configured for " + it.Provider)
	}
	return it, ws, w, tok, nil
}

// ItemActions lists what the user can change on an item now. When writes
// are off it returns none, with the reason.
func (a *App) ItemActions(ctx context.Context, id string) ([]connectors.ActionSpec, string, error) {
	it, ws, w, tok, err := a.itemFor(id)
	if err != nil {
		return nil, "", err
	}
	if !WritesAllowed(ws, it.Provider) {
		return nil, ErrWritesOff.Error(), nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	specs, err := w.Actions(ctx, ws, tok, it)
	if err != nil {
		return nil, "", errors.New(redact(err.Error(), tok))
	}
	return specs, "", nil
}

// ItemAction applies one change, records it in the audit log and resyncs
// the provider so the dashboard shows the result.
func (a *App) ItemAction(ctx context.Context, id string, act connectors.Action) (connectors.Result, error) {
	it, ws, w, tok, err := a.itemFor(id)
	if err != nil {
		return connectors.Result{}, err
	}
	if !WritesAllowed(ws, it.Provider) {
		return connectors.Result{}, ErrWritesOff
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := w.Write(ctx, ws, tok, it, act)
	detail := fmt.Sprintf("%s %s %s %s", ws.ID, it.Provider, it.Ref, act.Kind)
	switch act.Kind {
	case "comment", "approve", "request_changes":
		detail += fmt.Sprintf(" (%d chars)", len(act.Value))
	default:
		if act.Value != "" {
			detail += " " + Truncate(act.Value, 80)
		}
	}
	if err != nil {
		a.Store.Audit("item.write.failed", detail+": "+Truncate(redact(err.Error(), tok), 200))
		return res, unredacted(err, tok)
	}
	a.Store.Audit("item.write", detail)
	a.Log.Info("item changed", "workspace", ws.ID, "provider", it.Provider, "ref", it.Ref, "action", act.Kind)
	go func() {
		if err := a.SyncNow(context.Background(), ws.ID, it.Provider); err != nil {
			a.Log.Warn("resync after write failed", "err", err)
		}
	}()
	return res, nil
}

// unredacted keeps the error's class but never its token.
func unredacted(err error, tok string) error {
	msg := redact(err.Error(), tok)
	if msg == err.Error() {
		return err
	}
	for _, e := range []error{connectors.ErrConflict, connectors.ErrForbidden, connectors.ErrInvalid, connectors.ErrUnauthorized} {
		if errors.Is(err, e) {
			return fmt.Errorf("%w: %s", e, msg)
		}
	}
	return errors.New(msg)
}

func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// ---- first-run setup ----

// SetupInput is one provider's credential and choices.
type SetupInput struct {
	Token       string `json:"token"`
	AllowWrites bool   `json:"allow_writes"`
}

// SetupResult reports who each token acts as.
type SetupResult struct {
	Provider string            `json:"provider"`
	Who      connectors.WhoAmI `json:"who"`
	Error    string            `json:"error,omitempty"`
}

// SetupNeeded is true until setup has been completed or dismissed once,
// while some real workspace has an enabled provider without a credential.
func (a *App) SetupNeeded() bool {
	if a.Store.Setting("setup.done") == "1" {
		return false
	}
	wss, _ := a.Store.Workspaces()
	for _, w := range wss {
		if w.Demo {
			continue
		}
		have := a.Store.SecretSet(w.ID)
		if (w.Shortcut.Enabled && !have["shortcut"]) || (w.Notion.Enabled && !have["notion"]) ||
			(w.GitHub.Enabled && !have["github"] && !w.GitHub.UseGH) {
			return true
		}
	}
	return false
}

// Setup validates each token against its provider, stores it sealed and
// fills in the workspace's identity. Nothing is stored for a provider
// whose token is refused.
func (a *App) Setup(ctx context.Context, wsID string, in map[string]SetupInput) ([]SetupResult, error) {
	ws, ok := a.Store.Workspace(wsID)
	if !ok {
		return nil, errors.New("unknown workspace")
	}
	if ws.Demo && len(in) > 0 {
		return nil, errors.New("demo workspaces use fixtures and take no credentials")
	}
	var out []SetupResult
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
	for _, src := range Sources {
		x, ok := in[src]
		if !ok {
			continue
		}
		x.Token = strings.TrimSpace(x.Token)
		r := SetupResult{Provider: src}
		if x.Token != "" {
			if strings.ContainsAny(x.Token, " \t\r\n") || len(x.Token) > 512 {
				r.Error = "that does not look like a token"
				out = append(out, r)
				continue
			}
			w, err := a.writer(core.Workspace{}, src)
			if err != nil {
				return nil, err
			}
			cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			who, err := w.Whoami(cctx, x.Token)
			cancel()
			if err != nil {
				if errors.Is(err, connectors.ErrUnauthorized) {
					r.Error = "the provider refused this token"
				} else {
					r.Error = redact(err.Error(), x.Token)
				}
				out = append(out, r)
				continue
			}
			if err := a.Store.SetSecret(ws.ID, src, x.Token); err != nil {
				return nil, fmt.Errorf("storing the %s token: %w", src, err)
			}
			a.Store.Audit("secret.set", ws.ID+"/"+src+" as "+who.Login+" (setup)")
			r.Who = who
		} else if a.Store.SecretSet(ws.ID)[src] {
			r.Who.Login = "(unchanged)"
		} else if src == "github" && ws.GitHub.UseGH {
			r.Who.Login = "(GitHub CLI token)"
		} else {
			r.Error = "no token given"
			out = append(out, r)
			continue
		}
		switch src {
		case "shortcut":
			ws.Shortcut.Enabled, ws.Shortcut.AllowWrites = true, x.AllowWrites
			if r.Who.ID != "" {
				ws.Shortcut.Owner, me.Shortcut = r.Who.Login, r.Who.Login
			}
		case "github":
			ws.GitHub.Enabled, ws.GitHub.AllowWrites = true, x.AllowWrites
			if r.Who.ID != "" {
				ws.GitHub.Login, me.GitHub = r.Who.Login, r.Who.Login
			}
		case "notion":
			ws.Notion.Enabled, ws.Notion.AllowWrites = true, x.AllowWrites
		}
		a.Store.Audit("setup.writes", fmt.Sprintf("%s/%s allow_writes=%v", ws.ID, src, x.AllowWrites))
		out = append(out, r)
	}
	if err := a.Store.SaveWorkspace(ws); err != nil {
		return out, err
	}
	_ = a.Store.SetSetting("setup.done", "1")
	a.Changed()
	return out, nil
}
