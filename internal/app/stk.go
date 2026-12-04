package app

import (
	"os/exec"
	"sync"
	"time"
)

// stk (github.com/egmacke/stk) records parent/child links between git
// branches. When it is installed, agent prompts ask agents to manage
// branches and PR stacks with it instead of raw git, so the stack
// metadata stays right.
var stkCache struct {
	mu sync.Mutex
	at time.Time
	ok bool
}

var lookStk = func() bool { _, err := exec.LookPath("stk"); return err == nil }

func stkInstalled() bool {
	stkCache.mu.Lock()
	defer stkCache.mu.Unlock()
	if time.Since(stkCache.at) > time.Minute {
		stkCache.ok, stkCache.at = lookStk(), time.Now()
	}
	return stkCache.ok
}

const stkGeneral = "Use stk, not raw git, to manage branches and the PR stack (stk passes any command it does not have through to git). Push with `stk submit --no-prompt` when the work is ready."

func stkHint(code string) string {
	switch code {
	case "rebase":
		return "Use stk, not raw git, for this: `stk checkout <branch>`, then `stk restack` rebases it and every branch stacked above onto their parents. On a conflict, resolve it, `git add` the files and run `stk continue` (or `stk abort` to back out). Push the rewritten branches with `stk submit --no-prompt`."
	case "fix_ci":
		return "Use stk, not raw git, to manage branches: after committing a fix on a branch, run `stk restack` so the branches stacked above it pick it up, then push with `stk submit --no-prompt`."
	case "start", "finish":
		return "Use stk, not raw git, to manage branches: create the branch with `stk create <name>` (it stacks on the current branch, or starts from trunk) and push with `stk submit --no-prompt --pull` to open the pull request."
	case "answer", "cleanup", "":
		return ""
	}
	return stkGeneral
}
