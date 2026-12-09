package web

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// GitHub CLI login for this host. Agents the dashboard starts inherit the
// service's environment, which does not read shell profiles: a GH_TOKEN
// exported in ~/.bashrc, or a keyring only a desktop session unlocks, is
// invisible to them. These endpoints show what the service sees and run
// `gh auth login --web` (GitHub's device flow) from it, so the one-time code
// can be entered in any browser and the credential lands where agents find it.

type ghStatus struct {
	Installed bool   `json:"installed"`
	LoggedIn  bool   `json:"logged_in"`
	Account   string `json:"account,omitempty"`
	Source    string `json:"source,omitempty"` // where gh found the token
	Detail    string `json:"detail,omitempty"` // gh's message when not logged in
	Login     ghFlow `json:"login"`
}

type ghFlow struct {
	State string `json:"state"` // "" | starting | waiting | done | failed
	Code  string `json:"code,omitempty"`
	URL   string `json:"url,omitempty"`
	Error string `json:"error,omitempty"`
}

type ghLogin struct {
	mu     sync.Mutex
	flow   ghFlow
	cancel context.CancelFunc
	at     time.Time
	status *ghStatus
}

var (
	ghAccountRe = regexp.MustCompile(`Logged in to \S+ (?:account|as) (\S+)(?: \(([^)]*)\))?`)
	ghCodeRe    = regexp.MustCompile(`one-time code: ([A-Z0-9]{4}-[A-Z0-9]{4})`)
	ghURLRe     = regexp.MustCompile(`https://\S+/login/device`)
)

func (g *ghLogin) check(force bool) ghStatus {
	g.mu.Lock()
	if !force && g.status != nil && time.Since(g.at) < time.Minute {
		st := *g.status
		st.Login = g.flow
		g.mu.Unlock()
		return st
	}
	g.mu.Unlock()
	st := ghStatus{}
	if _, err := exec.LookPath("gh"); err == nil {
		st.Installed = true
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		out, err := exec.CommandContext(ctx, "gh", "auth", "status", "--hostname", "github.com").CombinedOutput()
		cancel()
		text := string(out)
		if m := ghAccountRe.FindStringSubmatch(text); m != nil && err == nil {
			st.LoggedIn, st.Account, st.Source = true, m[1], m[2]
		} else {
			st.Detail = firstLine(text)
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.status, g.at = &st, time.Now()
	st.Login = g.flow
	return st
}

func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(strings.TrimLeft(l, "X!✓- ")); l != "" && !strings.EqualFold(l, "github.com") {
			return l
		}
	}
	return ""
}

// start runs `gh auth login --web` in the background. Without a terminal gh
// prints the one-time code and URL instead of opening a browser, then waits
// until the code is entered (GitHub expires it after 15 minutes).
func (g *ghLogin) start(onDone func()) ghFlow {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.flow.State == "starting" || g.flow.State == "waiting" {
		return g.flow
	}
	ctx, cancel := context.WithTimeout(context.Background(), 16*time.Minute)
	cmd := exec.CommandContext(ctx, "gh", "auth", "login", "--hostname", "github.com", "--web")
	cmd.Env = append(os.Environ(), "NO_COLOR=1")
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		cancel()
		g.flow = ghFlow{State: "failed", Error: err.Error()}
		return g.flow
	}
	g.flow, g.cancel = ghFlow{State: "starting"}, cancel
	var tail []string
	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			l := sc.Text()
			g.mu.Lock()
			if m := ghCodeRe.FindStringSubmatch(l); m != nil {
				g.flow.Code = m[1]
			}
			if u := ghURLRe.FindString(l); u != "" {
				g.flow.URL = u
			}
			if g.flow.Code != "" && g.flow.State == "starting" {
				if g.flow.URL == "" {
					g.flow.URL = "https://github.com/login/device"
				}
				g.flow.State = "waiting"
			}
			g.mu.Unlock()
			if l = strings.TrimSpace(l); l != "" && !ghCodeRe.MatchString(l) {
				tail = append(tail, l)
			}
		}
	}()
	go func() {
		err := cmd.Wait()
		pw.Close()
		<-scanned
		cancel()
		g.mu.Lock()
		switch {
		case err == nil:
			g.flow = ghFlow{State: "done"}
		case ctx.Err() == context.Canceled:
			g.flow = ghFlow{State: ""}
		default:
			msg := err.Error()
			if len(tail) > 0 {
				msg = tail[len(tail)-1]
			}
			g.flow = ghFlow{State: "failed", Error: msg}
		}
		g.status = nil
		g.mu.Unlock()
		if err == nil {
			onDone()
		}
	}()
	return g.flow
}

func (g *ghLogin) stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cancel != nil {
		g.cancel()
	}
}

func (s *Server) ghStatusGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.gh.check(r.URL.Query().Get("fresh") == "1"))
}

func (s *Server) ghLoginStart(w http.ResponseWriter, r *http.Request) {
	if st := s.gh.check(true); !st.Installed {
		http.Error(w, "the GitHub CLI (gh) is not installed on this host", http.StatusConflict)
		return
	}
	s.App.Store.Audit("gh.login", "started")
	f := s.gh.start(func() {
		s.App.ForgetGHToken()
		s.App.Store.Audit("gh.login", "done")
	})
	// Give gh a moment to print the code, so the first answer usually has it.
	for i := 0; i < 30 && f.State == "starting"; i++ {
		time.Sleep(100 * time.Millisecond)
		f = s.gh.check(false).Login
	}
	writeJSON(w, 200, s.gh.check(false))
}

func (s *Server) ghLoginCancel(w http.ResponseWriter, r *http.Request) {
	s.gh.stop()
	writeJSON(w, 200, map[string]bool{"ok": true})
}
