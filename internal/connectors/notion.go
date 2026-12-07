package connectors

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

const (
	notionAPI            = "https://api.notion.com/v1"
	notionVersion        = "2025-09-03"
	notionMaxPagesPerSrc = 1000
)

// Notion reads project records from explicitly configured Notion data sources.
type Notion struct {
	h    *HTTP
	base string
}

func NewNotion(h *HTTP, baseURL string) *Notion {
	if baseURL == "" {
		baseURL = notionAPI
	}
	return &Notion{h: h, base: strings.TrimRight(baseURL, "/")}
}

func (n *Notion) Name() string { return "notion" }

type notionPage struct {
	ID             string                `json:"id"`
	URL            string                `json:"url"`
	LastEditedTime string                `json:"last_edited_time"`
	InTrash        bool                  `json:"in_trash"`
	Archived       bool                  `json:"archived"`
	Properties     map[string]notionProp `json:"properties"`
}

type notionText struct {
	PlainText string `json:"plain_text"`
}

type notionName struct {
	Name string `json:"name"`
}

type notionDate struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

type notionProp struct {
	Type        string       `json:"type"`
	Title       []notionText `json:"title"`
	RichText    []notionText `json:"rich_text"`
	Status      *notionName  `json:"status"`
	Select      *notionName  `json:"select"`
	MultiSelect []notionName `json:"multi_select"`
	People      []notionName `json:"people"`
	Date        *notionDate  `json:"date"`
	Number      *float64     `json:"number"`
	URL         *string      `json:"url"`
	Email       *string      `json:"email"`
	Checkbox    bool         `json:"checkbox"`
	Relation    []struct {
		ID string `json:"id"`
	} `json:"relation"`
	Formula *struct {
		Type    string      `json:"type"`
		String  *string     `json:"string"`
		Number  *float64    `json:"number"`
		Boolean *bool       `json:"boolean"`
		Date    *notionDate `json:"date"`
	} `json:"formula"`
	UniqueID *struct {
		Prefix *string `json:"prefix"`
		Number *int    `json:"number"`
	} `json:"unique_id"`
}

// text renders any supported property value as a plain string.
func (p notionProp) text() string {
	join := func(ts []notionText) string {
		var b strings.Builder
		for _, t := range ts {
			b.WriteString(t.PlainText)
		}
		return b.String()
	}
	names := func(ns []notionName) string {
		var out []string
		for _, x := range ns {
			if x.Name != "" {
				out = append(out, x.Name)
			}
		}
		return strings.Join(out, ", ")
	}
	num := func(f *float64) string {
		if f == nil {
			return ""
		}
		return strconv.FormatFloat(*f, 'f', -1, 64)
	}
	switch p.Type {
	case "title":
		return join(p.Title)
	case "rich_text":
		return join(p.RichText)
	case "status":
		if p.Status != nil {
			return p.Status.Name
		}
	case "select":
		if p.Select != nil {
			return p.Select.Name
		}
	case "multi_select":
		return names(p.MultiSelect)
	case "people":
		return names(p.People)
	case "date":
		if p.Date != nil {
			return p.Date.Start
		}
	case "number":
		return num(p.Number)
	case "url":
		if p.URL != nil {
			return *p.URL
		}
	case "email":
		if p.Email != nil {
			return *p.Email
		}
	case "checkbox":
		return strconv.FormatBool(p.Checkbox)
	case "relation":
		var ids []string
		for _, r := range p.Relation {
			ids = append(ids, r.ID)
		}
		return strings.Join(ids, ", ")
	case "formula":
		if f := p.Formula; f != nil {
			switch {
			case f.String != nil:
				return *f.String
			case f.Number != nil:
				return num(f.Number)
			case f.Boolean != nil:
				return strconv.FormatBool(*f.Boolean)
			case f.Date != nil:
				return f.Date.Start
			}
		}
	case "unique_id":
		if u := p.UniqueID; u != nil && u.Number != nil {
			s := strconv.Itoa(*u.Number)
			if u.Prefix != nil && *u.Prefix != "" {
				s = *u.Prefix + "-" + s
			}
			return s
		}
	}
	return ""
}

func (p notionProp) people() []string {
	var out []string
	for _, x := range p.People {
		if x.Name != "" {
			out = append(out, x.Name)
		}
	}
	return out
}

func (p notionProp) date() string {
	switch {
	case p.Date != nil:
		return p.Date.Start
	case p.Formula != nil && p.Formula.Date != nil:
		return p.Formula.Date.Start
	}
	return p.text()
}

func (p notionProp) priority() int {
	if p.Number != nil {
		return int(*p.Number)
	}
	if p.Formula != nil && p.Formula.Number != nil {
		return int(*p.Formula.Number)
	}
	return notionPriorityRank(p.text())
}

func notionPriorityRank(name string) int {
	l := strings.ToLower(strings.TrimSpace(name))
	switch {
	case l == "":
		return 0
	case strings.HasPrefix(l, "p0") || strings.Contains(l, "urgent"):
		return 1
	case strings.HasPrefix(l, "p1") || strings.Contains(l, "high"):
		return 2
	case strings.HasPrefix(l, "p2") || strings.Contains(l, "medium"):
		return 3
	case strings.HasPrefix(l, "p3") || strings.Contains(l, "low"):
		return 4
	}
	return 0
}

var (
	epicURLRe  = regexp.MustCompile(`/epic/(\d+)`)
	bareNumRe  = regexp.MustCompile(`^\s*(?:epic-)?(\d+)\s*$`)
	doneWordRe = regexp.MustCompile(`(?i)done|complete|cancel`)
)

// shortcutEpicIDs extracts Shortcut epic ids from a URL list or a bare number.
func shortcutEpicIDs(v string) []string {
	var out []string
	for _, m := range epicURLRe.FindAllStringSubmatch(v, -1) {
		out = append(out, m[1])
	}
	if len(out) == 0 {
		if m := bareNumRe.FindStringSubmatch(v); m != nil {
			out = append(out, m[1])
		}
	}
	return out
}

func (n *Notion) Sync(ctx context.Context, ws core.Workspace, token, cursor string) (core.Snapshot, error) {
	if token == "" {
		return core.Snapshot{}, ErrUnauthorized
	}
	now := time.Now()
	snap := core.Snapshot{Kinds: []string{core.KindProject}, Full: cursor == ""}
	var maxEdited time.Time
	for _, src := range ws.Notion.Sources {
		if src.ID == "" {
			continue
		}
		pages, err := n.query(ctx, token, src.ID, cursor)
		if err != nil {
			return core.Snapshot{}, err
		}
		if len(pages) >= notionMaxPagesPerSrc {
			snap.Full = false
		}
		for _, p := range pages {
			if p.InTrash || p.Archived {
				continue
			}
			it, links := notionItem(ws, src, p, now)
			snap.Items = append(snap.Items, it)
			snap.Links = append(snap.Links, links...)
			if it.UpdatedAt.After(maxEdited) {
				maxEdited = it.UpdatedAt
			}
		}
	}
	snap.Cursor = cursorOf(maxEdited)
	if snap.Cursor == "" {
		snap.Cursor = cursor
	}
	return snap, nil
}

func (n *Notion) query(ctx context.Context, token, sourceID, since string) ([]notionPage, error) {
	headers := map[string]string{
		"Authorization":  "Bearer " + token,
		"Notion-Version": notionVersion,
	}
	u := n.base + "/data_sources/" + url.PathEscape(sourceID) + "/query"
	var out []notionPage
	start := ""
	for len(out) < notionMaxPagesPerSrc {
		body := map[string]any{"page_size": 100}
		if start != "" {
			body["start_cursor"] = start
		}
		if since != "" {
			body["filter"] = map[string]any{
				"timestamp":        "last_edited_time",
				"last_edited_time": map[string]string{"on_or_after": since},
			}
		}
		var resp struct {
			Results    []notionPage `json:"results"`
			HasMore    bool         `json:"has_more"`
			NextCursor *string      `json:"next_cursor"`
		}
		if _, err := n.h.Do(ctx, request("POST", u, headers, body), &resp); err != nil {
			return nil, fmt.Errorf("notion query %s: %w", sourceID, err)
		}
		out = append(out, resp.Results...)
		if !resp.HasMore || resp.NextCursor == nil || *resp.NextCursor == "" {
			break
		}
		start = *resp.NextCursor
	}
	if len(out) > notionMaxPagesPerSrc {
		out = out[:notionMaxPagesPerSrc]
	}
	return out, nil
}

func notionItem(ws core.Workspace, src core.NotionSource, p notionPage, now time.Time) (core.Item, []core.Link) {
	prop := func(name string) (notionProp, bool) {
		if name == "" {
			return notionProp{}, false
		}
		v, ok := p.Properties[name]
		return v, ok
	}
	fields := map[string]string{}
	for _, name := range []string{src.TitleProp, src.StatusProp, src.OwnerProp, src.PriorityProp, src.EpicProp, src.DateProp} {
		if v, ok := prop(name); ok {
			if s := v.text(); s != "" {
				fields[name] = s
			}
		}
	}

	title := ""
	if v, ok := prop(src.TitleProp); ok {
		title = v.text()
	} else {
		for _, v := range p.Properties {
			if v.Type == "title" {
				title = v.text()
				break
			}
		}
	}

	status := ""
	if v, ok := prop(src.StatusProp); ok {
		status = v.text()
	}
	stateType := core.StateBacklog
	switch {
	case status != "" && core.ContainsFold(src.ActiveValues, status):
		stateType = core.StateStarted
	case status != "" && core.ContainsFold(src.NextValues, status):
		stateType = core.StateUnstarted
	case doneWordRe.MatchString(status):
		stateType = core.StateDone
	}

	var owners []string
	if v, ok := prop(src.OwnerProp); ok {
		owners = v.people()
	}
	prio := 0
	if v, ok := prop(src.PriorityProp); ok {
		prio = v.priority()
	}
	d := core.ProjectData{Source: src.ID, Status: status, Fields: fields}
	if v, ok := prop(src.DateProp); ok {
		d.TargetDate = v.date()
	}
	if len(d.Fields) == 0 {
		d.Fields = nil
	}

	id := core.ItemID("notion", ws.ID, core.KindProject, p.ID)
	it := core.Item{
		ID:        id,
		Workspace: ws.ID,
		Provider:  "notion",
		Kind:      core.KindProject,
		NativeID:  p.ID,
		Ref:       "notion",
		Title:     title,
		State:     status,
		StateType: stateType,
		Owners:    owners,
		URL:       p.URL,
		Priority:  prio,
		UpdatedAt: parseTime(p.LastEditedTime),
		Data:      mustJSON(d),
		SyncedAt:  now,
	}

	var links []core.Link
	if v, ok := prop(src.EpicProp); ok {
		for _, epic := range shortcutEpicIDs(v.text()) {
			links = append(links, core.Link{
				Workspace: ws.ID,
				Src:       id,
				Dst:       core.ItemID("shortcut", ws.ID, core.KindEpic, epic),
				Kind:      core.LinkProject,
				Origin:    core.OriginProvider,
				Evidence:  "Notion property " + src.EpicProp,
				CreatedAt: now,
			})
		}
	}
	return it, links
}
