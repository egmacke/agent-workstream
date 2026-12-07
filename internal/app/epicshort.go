package app

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/egmacke/agent-workstream/internal/core"
)

// storyPrefix matches the tag teams put in front of an epic's story titles:
// "ETC: …", "[ETC] …", "ETC - …", or a conventional-commit scope "feat(ETC): …".
var storyPrefix = regexp.MustCompile(`^\s*(?:[a-z]+\(([A-Za-z][A-Za-z0-9]{1,3})\)!?:|\[([A-Za-z][A-Za-z0-9]{1,3})\]|([A-Z][A-Z0-9]{1,3})\s*(?::|\s[-–|]\s))`)

var titleTag = regexp.MustCompile(`^\s*(\[[^\]]*\]\s*)+`)

var shortStop = map[string]bool{"a": true, "an": true, "and": true, "the": true, "of": true, "for": true, "to": true, "in": true, "on": true, "with": true, "by": true, "&": true, "-": true}

// epicShort is a label of at most four characters for an epic: the prefix
// most of its stories carry, else the initials of its title.
func epicShort(title string, stories []string) string {
	votes := map[string]int{}
	best, n := "", 0
	for _, t := range stories {
		m := storyPrefix.FindStringSubmatch(t)
		if m == nil {
			continue
		}
		p := strings.ToUpper(m[1] + m[2] + m[3])
		votes[p]++
		if votes[p] > n || votes[p] == n && p < best {
			best, n = p, votes[p]
		}
	}
	// One tagged story is enough only when it is the epic's only one.
	if best != "" && (n >= 2 || len(stories) == 1) && n*3 >= len(stories) {
		return best
	}
	// "[Ongoing] Bug Reporting": a bracketed tag says nothing about the epic.
	title = titleTag.ReplaceAllString(title, "")
	var words []string
	for _, w := range strings.FieldsFunc(title, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if !shortStop[strings.ToLower(w)] {
			words = append(words, w)
		}
	}
	switch {
	case len(words) == 0:
		return "—"
	case len(words) == 1:
		r := []rune(words[0])
		if len(r) > 4 {
			r = r[:4]
		}
		s := string(r)
		return strings.ToUpper(s[:1]) + s[1:]
	}
	var b strings.Builder
	for _, w := range words {
		if b.Len() == 4 {
			break
		}
		b.WriteRune(unicode.ToUpper([]rune(w)[0]))
	}
	return b.String()
}

// epicStoryTitles lists the titles of an epic's stories.
func (d *dataset) epicStoryTitles(epic string) []string {
	var out []string
	for _, l := range d.in[epic] {
		if l.Kind != core.LinkEpic {
			continue
		}
		if it, ok := d.items[l.Src]; ok && it.Kind == core.KindStory {
			out = append(out, it.Title)
		}
	}
	return out
}
