package connectors

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/egmacke/agent-workstream/internal/core"
)

type scMe struct {
	ID          string `json:"id"`
	MentionName string `json:"mention_name"`
	Name        string `json:"name"`
}

func (s *Shortcut) Whoami(ctx context.Context, token string) (WhoAmI, error) {
	var me scMe
	if err := s.get(ctx, token, "/member", &me); err != nil {
		return WhoAmI{}, err
	}
	return WhoAmI{ID: me.ID, Login: me.MentionName, Name: me.Name}, nil
}

type scWorkflow struct {
	ID     int64     `json:"id"`
	States []scState `json:"states"`
}

func ownersKey(ids []string) string {
	c := append([]string(nil), ids...)
	sort.Strings(c)
	return strings.Join(c, ",")
}

func (s *Shortcut) storyNow(ctx context.Context, token string, it core.Item) (*scStory, *scWorkflow, error) {
	if _, err := strconv.ParseInt(it.NativeID, 10, 64); err != nil {
		return nil, nil, fmt.Errorf("%w: not a Shortcut story id", ErrInvalid)
	}
	var st scStory
	if err := s.get(ctx, token, "/stories/"+it.NativeID, &st); err != nil {
		return nil, nil, err
	}
	var wf scWorkflow
	if err := s.get(ctx, token, fmt.Sprintf("/workflows/%d", st.WorkflowID), &wf); err != nil {
		return nil, nil, err
	}
	return &st, &wf, nil
}

func (s *Shortcut) Actions(ctx context.Context, ws core.Workspace, token string, it core.Item) ([]ActionSpec, error) {
	if it.Kind == core.KindEpic {
		return []ActionSpec{{Kind: "comment", Label: "Comment on epic", Input: "text"}}, nil
	}
	if it.Kind != core.KindStory {
		return nil, nil
	}
	st, wf, err := s.storyNow(ctx, token, it)
	if err != nil {
		return nil, err
	}
	me, err := s.Whoami(ctx, token)
	if err != nil {
		return nil, err
	}
	var names []string
	cur := ""
	for _, x := range wf.States {
		names = append(names, x.Name)
		if x.ID == st.WorkflowStateID {
			cur = x.Name
		}
	}
	out := []ActionSpec{{Kind: "set_state", Label: "Move to state", Input: "choice", Choices: names, Default: cur, Expect: strconv.FormatInt(st.WorkflowStateID, 10),
		Hint: "Currently " + cur}}
	if contains(st.OwnerIDs, me.ID) {
		out = append(out, ActionSpec{Kind: "unassign_me", Label: "Remove me as owner", Expect: ownersKey(st.OwnerIDs)})
	} else {
		out = append(out, ActionSpec{Kind: "assign_me", Label: "Make me an owner", Expect: ownersKey(st.OwnerIDs)})
	}
	return append(out, ActionSpec{Kind: "comment", Label: "Comment", Input: "text"}), nil
}

func (s *Shortcut) send(ctx context.Context, token, method, path string, body, out any) error {
	if _, err := s.h.Send(ctx, request(method, s.base+path, s.headers(token), body), out); err != nil {
		return fmt.Errorf("shortcut %s %s: %w", method, path, err)
	}
	return nil
}

func (s *Shortcut) Write(ctx context.Context, ws core.Workspace, token string, it core.Item, a Action) (Result, error) {
	if a.Kind == "comment" {
		text, err := checkComment(a.Value)
		if err != nil {
			return Result{}, err
		}
		if _, err := strconv.ParseInt(it.NativeID, 10, 64); err != nil {
			return Result{}, fmt.Errorf("%w: not a Shortcut id", ErrInvalid)
		}
		path := "/stories/" + it.NativeID + "/comments"
		if it.Kind == core.KindEpic {
			path = "/epics/" + it.NativeID + "/comments"
		}
		if err := s.send(ctx, token, "POST", path, map[string]string{"text": text}, nil); err != nil {
			return Result{}, err
		}
		return Result{Message: "Comment added to " + it.Ref, URL: it.URL}, nil
	}
	if it.Kind != core.KindStory {
		return Result{}, fmt.Errorf("%w: %s is not available for this item", ErrInvalid, a.Kind)
	}
	st, wf, err := s.storyNow(ctx, token, it)
	if err != nil {
		return Result{}, err
	}
	stateName := func(id int64) string {
		for _, x := range wf.States {
			if x.ID == id {
				return x.Name
			}
		}
		return strconv.FormatInt(id, 10)
	}
	switch a.Kind {
	case "set_state":
		if a.Expect != "" && a.Expect != strconv.FormatInt(st.WorkflowStateID, 10) {
			return Result{}, fmt.Errorf("%w: %s is now in %q; refresh and try again", ErrConflict, it.Ref, stateName(st.WorkflowStateID))
		}
		var target int64
		for _, x := range wf.States {
			if x.Name == a.Value || strconv.FormatInt(x.ID, 10) == a.Value {
				target = x.ID
			}
		}
		if target == 0 {
			return Result{}, fmt.Errorf("%w: %q is not a state in this story's workflow", ErrInvalid, a.Value)
		}
		if err := s.send(ctx, token, "PUT", "/stories/"+it.NativeID, map[string]int64{"workflow_state_id": target}, nil); err != nil {
			return Result{}, err
		}
		return Result{Message: fmt.Sprintf("%s moved from %q to %q", it.Ref, stateName(st.WorkflowStateID), stateName(target)), URL: it.URL}, nil
	case "assign_me", "unassign_me":
		if a.Expect != "" && a.Expect != ownersKey(st.OwnerIDs) {
			return Result{}, fmt.Errorf("%w: the owners of %s changed; refresh and try again", ErrConflict, it.Ref)
		}
		me, err := s.Whoami(ctx, token)
		if err != nil {
			return Result{}, err
		}
		owners := []string{}
		for _, o := range st.OwnerIDs {
			if o != me.ID {
				owners = append(owners, o)
			}
		}
		msg := "You were removed as an owner of " + it.Ref
		if a.Kind == "assign_me" {
			owners = append(owners, me.ID)
			msg = "You are now an owner of " + it.Ref
		}
		if err := s.send(ctx, token, "PUT", "/stories/"+it.NativeID, map[string][]string{"owner_ids": owners}, nil); err != nil {
			return Result{}, err
		}
		return Result{Message: msg, URL: it.URL}, nil
	}
	return Result{}, fmt.Errorf("%w: unknown Shortcut action %q", ErrInvalid, a.Kind)
}
