package web

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A stand-in gh: logged out until `gh auth login` runs, which prints a
// device code the way gh does without a terminal and then succeeds.
const fakeGH = `#!/bin/sh
state="$(dirname "$0")/logged-in"
case "$1 $2" in
"auth status")
  if [ -f "$state" ]; then echo "github.com"; echo "  ✓ Logged in to github.com account octo (/x/hosts.yml)"; exit 0; fi
  echo "You are not logged into any GitHub hosts. To log in, run: gh auth login" >&2; exit 1 ;;
"auth login")
  echo "! First copy your one-time code: ABCD-1234" >&2
  echo "Open this URL to continue in your web browser: https://github.com/login/device" >&2
  sleep 0.3; touch "$state"; exit 0 ;;
esac
exit 2
`

func TestGHLoginDeviceFlow(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(fakeGH), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var g ghLogin
	st := g.check(true)
	if !st.Installed || st.LoggedIn || st.Detail == "" {
		t.Fatalf("before login: %+v", st)
	}
	done := make(chan struct{})
	g.start(func() { close(done) })
	var f ghFlow
	for i := 0; i < 50; i++ {
		if f = g.check(false).Login; f.State == "waiting" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if f.State != "waiting" || f.Code != "ABCD-1234" || f.URL != "https://github.com/login/device" {
		t.Fatalf("waiting: %+v", f)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("login did not finish")
	}
	st = g.check(false)
	if !st.LoggedIn || st.Account != "octo" || st.Login.State != "done" {
		t.Fatalf("after login: %+v", st)
	}
}
