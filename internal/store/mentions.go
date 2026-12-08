package store

import (
	"bytes"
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

// negations, as whole words earlier in a closing word's clause, make it no closing: "doesn't
// fix WEB-12", "won't fix", "does not close", "I don't think this fixes". Any word ending in
// "n't" is one too; a hyphenated compound ("no-op") is none.
var negations = map[string]bool{
	"not": true, "no": true, "never": true, "cannot": true,
	"don't": true, "doesn't": true, "didn't": true, "won't": true, "wouldn't": true, "can't": true, "couldn't": true,
	"shouldn't": true, "isn't": true, "wasn't": true, "aren't": true,
	"dont": true, "doesnt": true, "didnt": true, "wont": true, "cant": true,
}

// IssueMentions finds the ids of a project's issues (its key) in a pull request's title, body
// and head branch, in the order first mentioned. In the title and body the key is matched with
// its case, outside URLs, HTML comments and code (inline, fenced or indented); it closes the
// issue when a closing word (not negated in its clause), an optional colon and spaces come
// right before it on its line. In the head branch the key is matched without case and always
// closes (feat/WEB-12-login). The id must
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

// maskMarkdown hides the URLs, HTML comments, inline code spans and fenced and indented code
// blocks of markdown, keeping every other byte where it was: ids in them are no mentions.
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
	maskIndentedCode(b, hide)
	// Inline code spans and HTML comments, left to right outside code blocks: whichever opens
	// first wins (as in CommonMark), so a backtick inside a comment pairs with nothing past its
	// "-->", and a "<!--" inside a code span opens no comment. A span is a run of backticks to the
	// next run of as many; a comment "<!--" to the next "-->", also over several lines (a pull
	// request template's "<!-- Closes WEB-123 -->" is no closing). An unclosed one hides nothing.
	for i := 0; i < len(b); {
		switch {
		case b[i] == '`':
			j := i
			for j < len(b) && b[j] == '`' {
				j++
			}
			if closeAt := closingRun(b, j, j-i); closeAt >= 0 {
				hide(i, closeAt)
				i = closeAt
			} else {
				i = j
			}
		case b[i] == '<' && bytes.HasPrefix(b[i:], []byte("<!--")):
			if e := bytes.Index(b[i+4:], []byte("-->")); e >= 0 {
				end := i + 4 + e + 3
				hide(i, end)
				i = end
			} else {
				i += 4
			}
		default:
			i++
		}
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

// closingRun is the end of the first run of exactly n backticks in b from i, or -1.
func closingRun(b []byte, i, n int) int {
	for i < len(b) {
		if b[i] != '`' {
			i++
			continue
		}
		m := i
		for m < len(b) && b[m] == '`' {
			m++
		}
		if m-i == n {
			return m
		}
		i = m
	}
	return -1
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

// lastWord splits off the letters that text ends with.
func lastWord(text string) (rest, word string) {
	i := len(text)
	for i > 0 && letter(text[i-1]) {
		i--
	}
	return text[:i], text[i:]
}

// closingBefore reports whether text (what comes before an id) ends, on the id's line, with a
// closing word, then an optional colon, then spaces: "Fixes ", "closes: ", "Resolved:"; not when
// a negation comes earlier in the word's clause (bounded by . ! ? ; , or a line break): "doesn't
// fix ", "I don't think this fixes "; not "Can't reproduce, but fixes ".
func closingBefore(text string) bool {
	t := trimBlank(text)
	spaced := len(t) < len(text)
	if c, ok := strings.CutSuffix(t, ":"); ok {
		t, spaced = trimBlank(c), true
	}
	if !spaced {
		return false
	}
	rest, word := lastWord(t)
	if !closingWords[strings.ToLower(word)] || rest != "" && (alnum(rest[len(rest)-1]) || rest[len(rest)-1] == '\'') {
		return false // no closing word, or part of a longer one: "prefixes", "v2fix"
	}
	return !negated(rest)
}

// negated reports whether the clause text ends in (since the last . ! ? ; , or line break) has a
// negation, as a whole word: a hyphenated compound ("no-op", "not-yet-merged") is none.
func negated(text string) bool {
	clause := text[strings.LastIndexAny(text, ".!?;,\n")+1:]
	clause = strings.ToLower(strings.ReplaceAll(clause, "\u2019", "'"))
	words := strings.FieldsFunc(clause, func(r rune) bool { return !(r >= 'a' && r <= 'z' || r == '\'' || r == '-') })
	for _, w := range words {
		if w = strings.Trim(w, "'-"); negations[w] || strings.HasSuffix(w, "n't") && !strings.Contains(w, "-") {
			return true
		}
	}
	return false
}

// maskIndentedCode hides indented code blocks (CommonMark, for the common cases): lines indented
// by 4 spaces or a tab, after a blank line or at the start, that do not continue a list item; the
// block runs on over blank lines while lines stay indented.
func maskIndentedCode(b []byte, hide func(from, to int)) {
	prevBlank, inCode, inList := true, false, false
	for start := 0; start < len(b); {
		end := start
		for end < len(b) && b[end] != '\n' {
			end++
		}
		line := string(b[start:end])
		trimmed := strings.TrimLeft(line, " \t")
		blankLine := trimmed == ""
		indented := !blankLine && codeIndent(line)
		switch {
		case blankLine:
		case inCode && indented:
			hide(start, end)
		case indented && prevBlank && !inList:
			inCode = true
			hide(start, end)
		case indented: // a list item's continuation, or a paragraph's
		default:
			inCode = false
			inList = listItem(trimmed) && len(line)-len(trimmed) < 4 || inList && !prevBlank
		}
		prevBlank = blankLine
		start = end + 1
	}
}

// codeIndent reports whether a line is indented as code: 4 spaces, or a tab after up to 3.
func codeIndent(line string) bool {
	for i := 0; i < len(line) && i < 4; i++ {
		switch line[i] {
		case '\t':
			return true
		case ' ':
		default:
			return false
		}
	}
	return len(line) >= 4
}

// listItem reports whether a line (without its indent) starts a list item: "- ", "* ", "+ ",
// "1. " or "1) ".
func listItem(line string) bool {
	if len(line) >= 2 && strings.ContainsRune("-*+", rune(line[0])) && (line[1] == ' ' || line[1] == '\t') {
		return true
	}
	i := 0
	for i < len(line) && i < 9 && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	return i > 0 && i+1 < len(line) && (line[i] == '.' || line[i] == ')') && (line[i+1] == ' ' || line[i+1] == '\t')
}
