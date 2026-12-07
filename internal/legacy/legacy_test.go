package legacy

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestMigrate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
		t.Setenv(k, "")
	}
	write := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, ".config/agent-tracker/env"), "x")
	write(filepath.Join(home, ".local/share/agent-tracker/agent-tracker.db"), "db")
	write(filepath.Join(home, ".local/share/agent-tracker/agent-tracker.db-wal"), "wal")
	oldKey := projectKey(filepath.Join(home, ".local/share/agent-tracker/assistant"))
	write(filepath.Join(home, ".claude/projects", oldKey, "s.jsonl"), "{}")
	t.Setenv("AGENT_TRACKER_ADDR", "127.0.0.1:1")

	done, errs := Migrate()
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	for _, p := range []string{".config/agent-workstream/env", ".local/share/agent-workstream/agent-workstream.db", ".local/share/agent-workstream/agent-workstream.db-wal",
		filepath.Join(".claude/projects", projectKey(filepath.Join(home, ".local/share/agent-workstream/assistant")), "s.jsonl")} {
		if _, err := os.Stat(filepath.Join(home, p)); err != nil {
			t.Errorf("%s missing after %v", p, done)
		}
	}
	if l, err := os.Readlink(filepath.Join(home, ".config/agent-tracker")); err != nil || l != filepath.Join(home, ".config/agent-workstream") {
		t.Errorf("no link at the old config path: %q %v", l, err)
	}
	if os.Getenv("AGENT_WORKSTREAM_ADDR") != "127.0.0.1:1" {
		t.Error("old environment variable not mapped")
	}
	if again, errs := Migrate(); len(again) != 0 || len(errs) != 0 {
		t.Errorf("second run did %v %v", again, errs)
	}
}

func TestHeaderFallsBack(t *testing.T) {
	h := http.Header{}
	h.Set("X-Agent-Tracker-Token", "old")
	if Header(h, "X-Agent-Workstream-Token") != "old" {
		t.Fatal("old header not read")
	}
	h.Set("X-Agent-Workstream-Token", "new")
	if Header(h, "X-Agent-Workstream-Token") != "new" {
		t.Fatal("new header not preferred")
	}
}
