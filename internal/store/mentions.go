package store

import (
	"strconv"
	"strings"
)

// Issue ids in pull requests (architecture, "Issues"): the VCS sync links a project's issues to
// the pull requests that mention them, and closes those a merged pull request says it closes.

// IssueMention is an issue a pull request mentions, by number; Closes says the pull request
// closes it when merged (into the default branch).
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

// negations, right before a closing word, make it no closing: "doesn't fix WEB-12", "won't fix",
// "does not close".
var negations = map[string]bool{
	"not": true, "no": true, "never": true, "cannot": true,
	"don't": true, "doesn't": true, "didn't": true, "won't": true, "wouldn't": true, "can't": true, "couldn't": true,
	"shouldn't": true, "isn't": true, "wasn't": true, "aren't": true,
	"dont": true, "doesnt": true, "didnt": true, "wont": true, "cant": true,
}

// IssueMentions finds the ids of a project's issues (its key) in a pull request's title, body
// and head branch, in the order first mentioned. In the title and body the key is matched with
// its case, outside URLs, inline code and fenced code blocks; it closes the issue when a closing
// word (not negated), an optional colon and spaces come right before it on its line. In the head
// branch the key is matched without case and always closes (feat/WEB-12-login). The id must
// stand apart: no letter or digit right before or after it, and in the title and body no "-"
// or "_" right before it either (PRE-WEB-12); in a branch those separate (fix-web-12-login).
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
		text = maskMarkdown(text)
		for _, id := range findIssueIDs(text, key, true) {
			add(id.number, closingBefore(text[:id.start]))
		}
	}
	for _, id := range findIssueIDs(strings.ToUpper(branch), key, false) {
		add(id.number, true)
	}
	return out
}

type issueIDAt struct{ start, number int }

func alnum(b byte) bool { return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' }

func letter(b byte) bool { return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' }

// findIssueIDs finds "<key>-<number>" in text with no letter or digit right before it (with
// strict, no "-" or "_" either) and no letter or digit right after; the number has no leading
// zero and at most 9 digits.
func findIssueIDs(text, key string, strict bool) []issueIDAt {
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
		if start > 0 && (alnum(text[start-1]) || strict && (text[start-1] == '-' || text[start-1] == '_')) || end < len(text) && alnum(text[end]) ||
			digits == "" || digits[0] == '0' || len(digits) > 9 {
			continue
		}
		n, _ := strconv.Atoi(digits)
		out = append(out, issueIDAt{start: start, number: n})
	}
}

// masked replaces what maskMarkdown hides: neither a separator nor part of a word.
const masked = '\x00'

// maskMarkdown hides the URLs, inline code spans and fenced code blocks of markdown, keeping
// every other byte where it was: ids in them are no mentions.
func maskMarkdown(s string) string {
	b := []byte(s)
	hide := func(from, to int) {
		for i := from; i < to; i++ {
			if b[i] != '\n' {
				b[i] = masked
			}
		}
	}
	// Fenced code blocks: from a line starting (after up to 3 spaces) with ``` or ~~~ to the
	// line closing it with at least as many of the same, or to the end.
	var fence string
	fenceFrom := 0
	for lineStart := 0; lineStart < len(b); {
		lineEnd := strings.IndexByte(s[lineStart:], '\n')
		if lineEnd < 0 {
			lineEnd = len(s)
		} else {
			lineEnd += lineStart
		}
		line := strings.TrimLeft(s[lineStart:lineEnd], " ")
		indent := lineEnd - lineStart - len(line)
		run := ""
		if indent <= 3 && (strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~")) {
			run = line[:len(line)-len(strings.TrimLeft(line, line[:1]))]
		}
		switch {
		case fence == "" && run != "":
			fence, fenceFrom = run, lineStart
		case fence != "" && run != "" && run[0] == fence[0] && len(run) >= len(fence) && strings.TrimSpace(line[len(run):]) == "":
			hide(fenceFrom, lineEnd)
			fence = ""
		}
		lineStart = lineEnd + 1
	}
	if fence != "" {
		hide(fenceFrom, len(b))
	}
	// Inline code: a run of backticks to the next run of as many.
	for i := 0; i < len(b); {
		if b[i] != '`' {
			i++
			continue
		}
		j := i
		for j < len(b) && b[j] == '`' {
			j++
		}
		n := j - i
		closeAt := -1
		for k := j; k < len(b); {
			if b[k] != '`' {
				k++
				continue
			}
			m := k
			for m < len(b) && b[m] == '`' {
				m++
			}
			if m-k == n {
				closeAt = m
				break
			}
			k = m
		}
		if closeAt < 0 {
			i = j
			continue
		}
		hide(i, closeAt)
		i = closeAt
	}
	// URLs: http:// or https:// to the next space.
	lower := strings.ToLower(string(b))
	for i := 0; i < len(b); {
		k := strings.Index(lower[i:], "http")
		if k < 0 {
			break
		}
		k += i
		rest := lower[k:]
		if !strings.HasPrefix(rest, "http://") && !strings.HasPrefix(rest, "https://") || k > 0 && alnum(b[k-1]) {
			i = k + 4
			continue
		}
		end := k
		for end < len(b) && b[end] > ' ' {
			end++
		}
		hide(k, end)
		i = end
	}
	return string(b)
}

// blank reports a space or tab: what may stand between a closing word and its id (not a line
// break).
func blank(r byte) bool { return r == ' ' || r == '\t' }

func trimBlank(s string) string {
	for s != "" && blank(s[len(s)-1]) {
		s = s[:len(s)-1]
	}
	return s
}

// lastWord splits off the letters (and apostrophes, for negations) that text ends with.
func lastWord(text string, apostrophes bool) (rest, word string) {
	i := len(text)
	for i > 0 && (letter(text[i-1]) || apostrophes && text[i-1] == '\'') {
		i--
	}
	return text[:i], text[i:]
}

// closingBefore reports whether text (what comes before an id) ends, on the id's line, with a
// closing word that no negation precedes, then an optional colon, then spaces: "Fixes ",
// "closes: ", "Resolved:"; not "doesn't fix ", "won't fix ".
func closingBefore(text string) bool {
	t := trimBlank(text)
	spaced := len(t) < len(text)
	if c, ok := strings.CutSuffix(t, ":"); ok {
		t, spaced = trimBlank(c), true
	}
	if !spaced {
		return false
	}
	rest, word := lastWord(t, false)
	if !closingWords[strings.ToLower(word)] || rest != "" && (alnum(rest[len(rest)-1]) || rest[len(rest)-1] == '\'') {
		return false // no closing word, or part of a longer one: "prefixes", "v2fix"
	}
	// A negation right before it, on the same line: "doesn't fix", "does not close".
	before := trimBlank(rest)
	if len(before) == len(rest) && rest != "" {
		return true // no space before the word: "(fixes WEB-1" or the start of a line
	}
	before = strings.ReplaceAll(before, "’", "'")
	_, prev := lastWord(before, true)
	return !negations[strings.ToLower(prev)]
}
