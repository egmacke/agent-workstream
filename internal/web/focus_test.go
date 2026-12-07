package web

import "testing"

func TestFocusRoutes(t *testing.T) {
	h := testServer(t)
	ok := map[string]string{"X-Agent-Workstream": "1"}
	origin := "http://127.0.0.1:7788"
	cases := []struct {
		name, method, path, origin, body string
		hdr                              map[string]string
		want                             int
	}{
		{"read focus", "GET", "/api/focus", "", "", nil, 200},
		{"save priority", "POST", "/api/focus/priority", origin, `{"ids":["shortcut:w:epic:1","shortcut:w:epic:2"]}`, ok, 200},
		{"priority cross origin", "POST", "/api/focus/priority", "http://evil.example", `{"ids":[]}`, ok, 403},
		{"bad priority", "POST", "/api/focus/priority", origin, `{"ids":[""]}`, ok, 400},
		{"save limits", "POST", "/api/focus/limits", origin, `{"wip":6,"agents":2}`, ok, 200},
		{"bad limits", "POST", "/api/focus/limits", origin, `{"wip":-1}`, ok, 400},
		{"read checkouts", "GET", "/api/checkouts?item=x", "", "", nil, 200},
		{"save no checkouts", "POST", "/api/checkouts", origin, `{"checkouts":[]}`, ok, 200},
		{"checkout outside roots", "POST", "/api/checkouts", origin, `{"checkouts":[{"env":"nope","path":"/etc"}]}`, ok, 400},
		{"checkouts cross origin", "POST", "/api/checkouts", "http://evil.example", `{"checkouts":[]}`, ok, 403},
		{"read workenvs", "GET", "/api/workenvs", "", "", nil, 200},
		{"remove unknown workenv", "POST", "/api/workenvs", origin, `{"action":"remove","env":"local","path":"/etc"}`, ok, 400},
		{"workenvs cross origin", "POST", "/api/workenvs", "http://evil.example", `{"action":"dismiss"}`, ok, 403},
		{"rc link unknown session", "POST", "/api/sessions/remote-control", origin, `{"id":"nope","link":"session_01abcdef"}`, ok, 400},
		{"rc link cross origin", "POST", "/api/sessions/remote-control", "http://evil.example", `{"id":"nope","link":""}`, ok, 403},
		{"rc link no header", "POST", "/api/sessions/remote-control", origin, `{"id":"nope","link":""}`, nil, 403},
		{"discover unknown env", "POST", "/api/checkouts/discover", origin, `{"env":"nope"}`, ok, 400},
	}
	for _, c := range cases {
		if got := do(h, c.method, "127.0.0.1:7788", c.path, c.origin, c.hdr, c.body); got != c.want {
			t.Errorf("%s: got %d want %d", c.name, got, c.want)
		}
	}
}
