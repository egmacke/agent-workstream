package web

import (
	"errors"
	"html/template"
	"net/http"
	"net/url"
)

// POST /api/oauth/github/start {workspace, client_id, app, allow_writes}
// starts a device-flow sign-in; the UI shows the code and polls status.
func (s *Server) githubLoginStart(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Workspace   string `json:"workspace"`
		ClientID    string `json:"client_id"`
		App         string `json:"app"`
		AllowWrites bool   `json:"allow_writes"`
	}
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	dl, err := s.App.StartGitHubLogin(r.Context(), b.Workspace, b.ClientID, b.App, b.AllowWrites)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, dl)
}

// GET /api/oauth/github/status?workspace=
func (s *Server) githubLoginStatus(w http.ResponseWriter, r *http.Request) {
	dl, ok := s.App.GitHubLogin(r.URL.Query().Get("workspace"))
	if !ok {
		fail(w, errors.New("no GitHub sign-in in progress"))
		return
	}
	writeJSON(w, 200, dl)
}

// callbackURL is a provider's callback address for the origin the
// browser uses. Notion's must be registered with the integration; the
// dashboard registers Shortcut's itself.
func callbackURL(r *http.Request, provider string) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/oauth/" + provider + "/callback"
}

func notionRedirect(r *http.Request) string { return callbackURL(r, "notion") }

// GET /api/oauth/notion/redirect-uri
func (s *Server) notionRedirectURI(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]string{"redirect_uri": notionRedirect(r)})
}

// POST /api/oauth/notion/start {workspace, client_id, client_secret, allow_writes}
func (s *Server) notionLoginStart(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Workspace    string `json:"workspace"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		AllowWrites  bool   `json:"allow_writes"`
	}
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	redirect := notionRedirect(r)
	u, err := s.App.StartNotionLogin(b.Workspace, b.ClientID, b.ClientSecret, redirect, b.AllowWrites)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"url": u, "redirect_uri": redirect})
}

var callbackPage = template.Must(template.New("cb").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta http-equiv="refresh" content="0;url={{.Next}}">
<title>agent-tracker: {{.Provider}}</title><link rel="stylesheet" href="/static/app.css"></head>
<body class="login"><main class="login-box"><h1>agent-tracker</h1>
{{if .Error}}<p class="err" role="alert">{{.Error}}</p>{{else}}<p>{{.Provider}} is connected.</p>{{end}}
<p><a href="{{.Next}}">Back to the dashboard</a></p></main></body></html>`))

// GET /oauth/notion/callback?code=&state=  Notion's redirect back. On the
// network listener it is served without a sign-in cookie (the cookie is
// SameSite=Strict, so a redirect from notion.com never carries it): the
// single-use state issued to a signed-in user is the authority. The page
// then moves to the dashboard with a same-site navigation, which does
// carry the cookie.
func (s *Server) notionCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	_, err := s.App.FinishNotionLogin(r.Context(), q.Get("state"), q.Get("code"), q.Get("error"))
	finishCallback(s, w, "notion", "Notion", err)
}

// POST /api/oauth/shortcut/start {workspace, allow_writes}
func (s *Server) shortcutLoginStart(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Workspace   string `json:"workspace"`
		AllowWrites bool   `json:"allow_writes"`
	}
	if err := decode(r, &b); err != nil {
		fail(w, err)
		return
	}
	redirect := callbackURL(r, "shortcut")
	u, err := s.App.StartShortcutLogin(r.Context(), b.Workspace, redirect, b.AllowWrites)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"url": u, "redirect_uri": redirect})
}

// GET /oauth/shortcut/callback?code=&state=  Shortcut's redirect back;
// authorised by its single-use state like notionCallback.
func (s *Server) shortcutCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	_, err := s.App.FinishShortcutLogin(r.Context(), q.Get("state"), q.Get("code"), q.Get("error"))
	finishCallback(s, w, "shortcut", "Shortcut", err)
}

func finishCallback(s *Server, w http.ResponseWriter, provider, name string, err error) {
	next := url.Values{"oauth": {provider}}
	data := struct{ Next, Error, Provider string }{Provider: name}
	if err != nil {
		s.App.Log.Warn(provider+" sign-in failed", "err", err)
		data.Error = err.Error()
		next.Set("error", err.Error())
	} else {
		next.Set("ok", "1")
	}
	data.Next = "/?" + next.Encode()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer") // the URL held the code
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
	}
	_ = callbackPage.Execute(w, data)
}
