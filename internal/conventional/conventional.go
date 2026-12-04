// Package conventional reads Conventional Commits subjects ("feat(api)!: …") and semantic
// versions, for the next release of the Work view: what type a change is, and which version the
// changes since the last release lead to.
package conventional

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
)

var subjectRE = regexp.MustCompile(`^([a-zA-Z]+)(\([^)]*\))?(!)?:\s`)

// Parse returns a commit message's conventional type (lowercase; "" when its subject has none)
// and whether it is a breaking change: a "!" before the colon, or a BREAKING CHANGE footer.
func Parse(message string) (typ string, breaking bool) {
	subject, body, _ := strings.Cut(message, "\n")
	m := subjectRE.FindStringSubmatch(strings.TrimSpace(subject))
	if m == nil {
		return "", false
	}
	return strings.ToLower(m[1]), m[3] == "!" || strings.Contains(body, "BREAKING CHANGE:") || strings.Contains(body, "BREAKING-CHANGE:")
}

// Group is the release notes group of a type: feat, fix, or other.
func Group(typ string) string {
	switch typ {
	case "feat", "fix":
		return typ
	}
	return "other"
}

// Version is a semantic version.
type Version struct {
	Major, Minor, Patch int
	Pre                 string // pre-release, without the "-"
}

var versionRE = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?`)

// ParseVersion finds the first semantic version in s, so "v1.4.0", "web-v1.4.0" and
// "chore(main): release 1.4.0" all give 1.4.0.
func ParseVersion(s string) (Version, bool) {
	m := versionRE.FindStringSubmatch(s)
	if m == nil {
		return Version{}, false
	}
	var v Version
	v.Major, _ = strconv.Atoi(m[1])
	v.Minor, _ = strconv.Atoi(m[2])
	v.Patch, _ = strconv.Atoi(m[3])
	v.Pre = m[4]
	return v, true
}

func (v Version) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if v.Pre != "" {
		s += "-" + v.Pre
	}
	return s
}

// Compare orders versions; a pre-release sorts before its release.
func Compare(a, b Version) int {
	for _, d := range []int{a.Major - b.Major, a.Minor - b.Minor, a.Patch - b.Patch} {
		if d != 0 {
			return d
		}
	}
	switch {
	case a.Pre == b.Pre:
		return 0
	case a.Pre == "":
		return 1
	case b.Pre == "":
		return -1
	}
	return strings.Compare(a.Pre, b.Pre)
}

// Next is the version the changes lead to from current ("" when there is no release yet: from
// 0.0.0): a breaking change bumps the major version, a feat the minor, a fix or perf the patch.
// From a pre-release, a fix releases it (2.0.0-rc.1 → 2.0.0). It returns "" when no change calls
// for a release.
func Next(current string, changes []api.Change) string {
	v, _ := ParseVersion(current)
	bump := 0 // 1 patch, 2 minor, 3 major
	for _, c := range changes {
		switch {
		case c.Breaking:
			bump = 3
		case c.Type == "feat":
			bump = max(bump, 2)
		case c.Type == "fix" || c.Type == "perf":
			bump = max(bump, 1)
		}
	}
	pre := v.Pre != ""
	v.Pre = ""
	switch bump {
	case 3:
		v = Version{Major: v.Major + 1}
	case 2:
		v = Version{Major: v.Major, Minor: v.Minor + 1}
	case 1:
		if !pre {
			v.Patch++
		}
	default:
		return ""
	}
	return v.String()
}
