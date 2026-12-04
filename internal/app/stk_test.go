package app

import (
	"strings"
	"testing"
	"time"
)

func TestStkPrompts(t *testing.T) {
	a := demoApp(t)
	defer func(f func() bool) { lookStk = f; stkCache.at = time.Time{} }(lookStk)
	for _, have := range []bool{false, true} {
		lookStk = func() bool { return have }
		stkCache.at = time.Time{}
		f, err := a.BuildFocus(AllWorkspaces, false)
		if err != nil {
			t.Fatal(err)
		}
		prompts := 0
		for _, s := range f.Steps {
			if s.Prompt == "" {
				continue
			}
			prompts++
			if got := strings.Contains(s.Prompt, "stk"); got != have {
				t.Errorf("stk installed=%v, step %s prompt mentions stk=%v", have, s.Code, got)
			}
		}
		if prompts == 0 {
			t.Fatal("demo focus has no agent prompts")
		}
	}
}
