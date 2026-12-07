package app

import "testing"

func TestEpicShort(t *testing.T) {
	cases := []struct {
		title   string
		stories []string
		want    string
	}{
		{"Exam template consistency", []string{"ETC: Exam settings routes", "ETC: Marking settings", "Fix a typo"}, "ETC"},
		{"Assessment attributes", []string{"[ETA] Enforce editPermission", "bugfix(ETA): server check", "ETA - client"}, "ETA"},
		{"Exam template consistency", nil, "ETC"},
		{"Express 5 migration", []string{"Bump express", "Fix routes"}, "E5M"},
		{"Performance", nil, "Perf"},
		{"[Ongoing] Bug Reporting", []string{"Crash on save"}, "BR"},
		{"The big plan for the year of growth and more", nil, "BPYG"},
		{"No epic", []string{"ABC: one"}, "ABC"},
		{"Payments", []string{"PAY: one", "Other thing", "More", "Yet more", "Again", "Still"}, "Paym"},
	}
	for _, c := range cases {
		if got := epicShort(c.title, c.stories); got != c.want {
			t.Errorf("epicShort(%q) = %q, want %q", c.title, got, c.want)
		}
		if n := len([]rune(epicShort(c.title, c.stories))); n > 4 {
			t.Errorf("%q: %d chars", c.title, n)
		}
	}
}
