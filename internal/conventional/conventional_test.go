package conventional

import (
	"testing"

	"github.com/sunamity/pitlane/internal/api"
)

func TestParse(t *testing.T) {
	for _, c := range []struct {
		msg      string
		typ      string
		breaking bool
	}{
		{"feat: add export", "feat", false},
		{"fix(api): handle empty body (#12)", "fix", false},
		{"feat(ui)!: drop the old theme", "feat", true},
		{"refactor: split store\n\nBREAKING CHANGE: the table moved", "refactor", true},
		{"Merge pull request #3 from example/x", "", false},
		{"Feat: capitalised", "feat", false},
		{"chore(main): release 1.4.0", "chore", false},
	} {
		typ, br := Parse(c.msg)
		if typ != c.typ || br != c.breaking {
			t.Errorf("Parse(%q) = %q %v, want %q %v", c.msg, typ, br, c.typ, c.breaking)
		}
	}
	if Group("feat") != "feat" || Group("fix") != "fix" || Group("docs") != "other" || Group("") != "other" {
		t.Error("Group")
	}
}

func TestVersions(t *testing.T) {
	for in, want := range map[string]string{"v1.4.0": "1.4.0", "web-v2.0.1-rc.1": "2.0.1-rc.1", "chore(main): release 1.4.0": "1.4.0"} {
		v, ok := ParseVersion(in)
		if !ok || v.String() != want {
			t.Errorf("ParseVersion(%q) = %v %v", in, v, ok)
		}
	}
	if _, ok := ParseVersion("latest"); ok {
		t.Error("latest parsed")
	}
	a, _ := ParseVersion("1.2.0-rc.1")
	b, _ := ParseVersion("1.2.0")
	c, _ := ParseVersion("1.10.0")
	if Compare(a, b) >= 0 || Compare(c, b) <= 0 || Compare(b, b) != 0 {
		t.Error("Compare")
	}
}

func TestNext(t *testing.T) {
	ch := func(typ string, breaking bool) api.Change { return api.Change{Type: typ, Breaking: breaking} }
	for _, c := range []struct {
		current string
		changes []api.Change
		want    string
	}{
		{"1.3.2", []api.Change{ch("fix", false), ch("docs", false)}, "1.3.3"},
		{"1.3.2", []api.Change{ch("fix", false), ch("feat", false)}, "1.4.0"},
		{"1.3.2", []api.Change{ch("feat", false), ch("refactor", true)}, "2.0.0"},
		{"1.3.2", []api.Change{ch("docs", false), ch("", false)}, ""},
		{"", []api.Change{ch("feat", false)}, "0.1.0"},
		{"2.0.0-rc.1", []api.Change{ch("perf", false)}, "2.0.0"},
	} {
		if got := Next(c.current, c.changes); got != c.want {
			t.Errorf("Next(%q, %v) = %q, want %q", c.current, c.changes, got, c.want)
		}
	}
}
