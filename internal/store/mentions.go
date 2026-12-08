package store

import (
	"strconv"
	"strings"
	"unicode"
)

// Issue ids in pull requests (architecture, "Issues"): the VCS sync links a project's issues to
// the pull requests that mention them, and closes those a merged pull request says it closes.

// IssueMention is an issue a pull request mentions, by number; Closes says the pull request
// closes it when merged.
type IssueMention struct {
	Number int
	Closes bool
}

// closingWords, before an issue id, make a merged pull request close it: "Fixes WEB-12",
// "closes: WEB-12" (without case).
var closingWords = map[string]bool{
	"fix": true, "fixes": true, "fixed": true,
	"close": true, "closes": true, "closed": true,
	"resolve": true, "resolves": true, "resolved": true,
}

// IssueMentions finds the ids of a project's issues (its key) in a pull request's title, body
// and head branch, in the order first mentioned. In the title and body the key is matched with
// its case and the id must stand apart (no letter or digit on either side); it closes the issue
// when a closing word, an optional colon and spaces come right before it. In the head branch the
// key is matched without case and always closes (feat/WEB-12-login).
func IssueMentions(key, title, body, branch string) []IssueMention {
	var out []IssueMention
	at := map[int]int{}
	add := func(n int, closes bool) {
		if i, ok := at[n]; ok {
			out[i].Closes = out[i].Closes || closes
			return
		}
		at[n] = len(out)
		out = append(out, IssueMention{Number: n, Closes: closes})
	}
	for _, text := range []string{title, body} {
		for _, id := range findIssueIDs(text, key) {
			add(id.number, closingBefore(text[:id.start]))
		}
	}
	for _, id := range findIssueIDs(strings.ToUpper(branch), key) {
		add(id.number, true)
	}
	return out
}

type issueIDAt struct{ start, number int }

func alnum(b byte) bool { return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' }

// findIssueIDs finds "<key>-<number>" in text with no letter or digit on either side; the
// number has no leading zero and at most 9 digits.
func findIssueIDs(text, key string) []issueIDAt {
	if key == "" {
		return nil
	}
	var out []issueIDAt
	prefix := key + "-"
	for from := 0; ; {
		i := strings.Index(text[from:], prefix)
		if i < 0 {
			return out
		}
		start := from + i
		end := start + len(prefix)
		for end < len(text) && text[end] >= '0' && text[end] <= '9' {
			end++
		}
		from = max(end, start+1)
		digits := text[start+len(prefix) : end]
		if start > 0 && alnum(text[start-1]) || end < len(text) && alnum(text[end]) ||
			digits == "" || digits[0] == '0' || len(digits) > 9 {
			continue
		}
		n, _ := strconv.Atoi(digits)
		out = append(out, issueIDAt{start: start, number: n})
	}
}

// closingBefore reports whether text (what comes before an id) ends with a closing word, then
// an optional colon, then spaces: "Fixes ", "closes: ", "Resolved:".
func closingBefore(text string) bool {
	t := strings.TrimRightFunc(text, unicode.IsSpace)
	spaced := len(t) < len(text)
	if c, ok := strings.CutSuffix(t, ":"); ok {
		t, spaced = strings.TrimRightFunc(c, unicode.IsSpace), true
	}
	if !spaced {
		return false
	}
	i := len(t)
	for i > 0 && (t[i-1] >= 'a' && t[i-1] <= 'z' || t[i-1] >= 'A' && t[i-1] <= 'Z') {
		i--
	}
	if i > 0 && alnum(t[i-1]) {
		return false // part of a longer word: "prefixes", "v2fix"
	}
	return closingWords[strings.ToLower(t[i:])]
}
