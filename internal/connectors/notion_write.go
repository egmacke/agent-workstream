package connectors

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/egmacke/agent-workstream/internal/core"
)

func (n *Notion) headers(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token, "Notion-Version": notionVersion, "Content-Type": "application/json"}
}

func (n *Notion) call(ctx context.Context, token, method, path string, body, out any, write bool) error {
	mk := request(method, n.base+path, n.headers(token), body)
	var err error
	if write {
		_, err = n.h.Send(ctx, mk, out)
	} else {
		_, err = n.h.Do(ctx, mk, out)
	}
	if err != nil {
		return fmt.Errorf("notion %s %s: %w", method, path, err)
	}
	return nil
}

func (n *Notion) Whoami(ctx context.Context, token string) (WhoAmI, error) {
	var me struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Type string `json:"type"`
	}
	if err := n.call(ctx, token, "GET", "/users/me", nil, &me, false); err != nil {
		return WhoAmI{}, err
	}
	return WhoAmI{ID: me.ID, Login: firstNonEmpty(me.Name, me.ID), Name: me.Name}, nil
}

var notionIDRe = regexp.MustCompile(`^[0-9a-fA-F-]{32,36}$`)

type notionPageNow struct {
	notionPage
	Parent struct {
		Type         string `json:"type"`
		DataSourceID string `json:"data_source_id"`
		DatabaseID   string `json:"database_id"`
	} `json:"parent"`
}

func normID(s string) string { return strings.ToLower(strings.ReplaceAll(s, "-", "")) }

// pageNow loads the page and its configured source, refusing pages that
// are not in one of this workspace's data sources.
func (n *Notion) pageNow(ctx context.Context, ws core.Workspace, token string, it core.Item) (notionPageNow, core.NotionSource, error) {
	var p notionPageNow
	if it.Kind != core.KindProject || !notionIDRe.MatchString(it.NativeID) {
		return p, core.NotionSource{}, fmt.Errorf("%w: not a Notion page id", ErrInvalid)
	}
	if err := n.call(ctx, token, "GET", "/pages/"+url.PathEscape(it.NativeID), nil, &p, false); err != nil {
		return p, core.NotionSource{}, err
	}
	for _, src := range ws.Notion.Sources {
		if src.ID != "" && normID(src.ID) == normID(p.Parent.DataSourceID) {
			return p, src, nil
		}
	}
	return p, core.NotionSource{}, fmt.Errorf("%w: page is not in one of this workspace's Notion data sources", ErrInvalid)
}

// statusOptions reads the allowed values of the source's status property.
func (n *Notion) statusOptions(ctx context.Context, token string, src core.NotionSource) (kind string, opts []string, err error) {
	var ds struct {
		Properties map[string]struct {
			Type   string `json:"type"`
			Status *struct {
				Options []notionName `json:"options"`
			} `json:"status"`
			Select *struct {
				Options []notionName `json:"options"`
			} `json:"select"`
		} `json:"properties"`
	}
	if err := n.call(ctx, token, "GET", "/data_sources/"+url.PathEscape(src.ID), nil, &ds, false); err != nil {
		return "", nil, err
	}
	p, ok := ds.Properties[src.StatusProp]
	if !ok {
		return "", nil, fmt.Errorf("%w: status property %q not found", ErrInvalid, src.StatusProp)
	}
	switch {
	case p.Type == "status" && p.Status != nil:
		for _, o := range p.Status.Options {
			opts = append(opts, o.Name)
		}
	case p.Type == "select" && p.Select != nil:
		for _, o := range p.Select.Options {
			opts = append(opts, o.Name)
		}
	default:
		return "", nil, fmt.Errorf("%w: %q is a %s property; only status and select can be set", ErrInvalid, src.StatusProp, p.Type)
	}
	return p.Type, opts, nil
}

func (n *Notion) Actions(ctx context.Context, ws core.Workspace, token string, it core.Item) ([]ActionSpec, error) {
	p, src, err := n.pageNow(ctx, ws, token, it)
	if err != nil {
		return nil, err
	}
	out := []ActionSpec{}
	if src.StatusProp != "" {
		if _, opts, err := n.statusOptions(ctx, token, src); err == nil && len(opts) > 0 {
			cur := p.Properties[src.StatusProp].text()
			out = append(out, ActionSpec{Kind: "set_status", Label: "Set " + src.StatusProp, Input: "choice", Choices: opts, Default: cur,
				Expect: p.LastEditedTime, Hint: "Currently " + firstNonEmpty(cur, "empty")})
		}
	}
	return append(out, ActionSpec{Kind: "comment", Label: "Comment", Input: "text"}), nil
}

func (n *Notion) Write(ctx context.Context, ws core.Workspace, token string, it core.Item, a Action) (Result, error) {
	p, src, err := n.pageNow(ctx, ws, token, it)
	if err != nil {
		return Result{}, err
	}
	switch a.Kind {
	case "comment":
		text, err := checkComment(a.Value)
		if err != nil {
			return Result{}, err
		}
		if len(text) > 2000 {
			return Result{}, fmt.Errorf("%w: Notion comments are limited to 2,000 characters", ErrInvalid)
		}
		body := map[string]any{
			"parent":    map[string]string{"page_id": p.ID},
			"rich_text": []map[string]any{{"type": "text", "text": map[string]string{"content": text}}},
		}
		if err := n.call(ctx, token, "POST", "/comments", body, nil, true); err != nil {
			return Result{}, err
		}
		return Result{Message: "Comment added to " + it.Title, URL: it.URL}, nil
	case "set_status":
		// Notion has no conditional update; comparing last_edited_time just
		// before the write narrows the window to a few hundred milliseconds.
		if a.Expect != "" && a.Expect != p.LastEditedTime {
			return Result{}, fmt.Errorf("%w: the page was edited at %s since you loaded it; refresh and try again", ErrConflict, p.LastEditedTime)
		}
		kind, opts, err := n.statusOptions(ctx, token, src)
		if err != nil {
			return Result{}, err
		}
		if !contains(opts, a.Value) {
			return Result{}, fmt.Errorf("%w: %q is not an option of %s", ErrInvalid, a.Value, src.StatusProp)
		}
		prev := p.Properties[src.StatusProp].text()
		body := map[string]any{"properties": map[string]any{src.StatusProp: map[string]any{kind: map[string]string{"name": a.Value}}}}
		if err := n.call(ctx, token, "PATCH", "/pages/"+url.PathEscape(p.ID), body, nil, true); err != nil {
			return Result{}, err
		}
		return Result{Message: fmt.Sprintf("%s: %s changed from %q to %q", it.Title, src.StatusProp, prev, a.Value), URL: it.URL}, nil
	}
	return Result{}, fmt.Errorf("%w: unknown Notion action %q", ErrInvalid, a.Kind)
}
