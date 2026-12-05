package api

import (
	"strings"
	"unicode"
)

// SameSubmitter reports whether caller is who submitted a job. Names compare without regard to
// case: a person logged in through a proxy is named by an email, and emails are not case
// sensitive in practice (Alice@example.com and alice@example.com are one person).
func SameSubmitter(submittedBy, caller string) bool { return strings.EqualFold(submittedBy, caller) }

// FoldName is name in a form that compares as SameSubmitter does: SameSubmitter(a, b) exactly
// when FoldName(a) == FoldName(b). Stores keep it to find a name's rows by an index.
func FoldName(name string) string {
	return strings.Map(func(r rune) rune {
		// The smallest rune of r's simple case folding orbit, the folding EqualFold uses.
		m := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			m = min(m, f)
		}
		return m
	}, name)
}
