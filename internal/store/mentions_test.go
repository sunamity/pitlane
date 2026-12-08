package store

import (
	"reflect"
	"testing"
)

func TestIssueMentions(t *testing.T) {
	type m = IssueMention
	for _, c := range []struct {
		name                string
		title, body, branch string
		want                []m
	}{
		{name: "none", title: "feat: dark mode", body: "no ids here", branch: "feat/dark"},
		{name: "plain mention", title: "WEB-12: dark mode", want: []m{{12, false}}},
		{name: "in the body", body: "See WEB-12 and (WEB-7).\nAlso WEB-3, WEB-12.", want: []m{{12, false}, {7, false}, {3, false}}},
		{name: "fixes", title: "Fixes WEB-12", want: []m{{12, true}}},
		{name: "keywords without case", body: "FIXED WEB-1\nfix WEB-2\ncloses WEB-3\nClose WEB-4\nclosed WEB-5\nresolve WEB-6\nResolves WEB-7\nresolved WEB-8",
			want: []m{{1, true}, {2, true}, {3, true}, {4, true}, {5, true}, {6, true}, {7, true}, {8, true}}},
		{name: "colon", body: "closes: WEB-12\nResolves:WEB-13\nfixes :  WEB-14\n- Fixes WEB-15\n(fixes WEB-16)", want: []m{{12, true}, {13, true}, {14, true}, {15, true}, {16, true}}},
		{name: "keyword per id", body: "Fixes WEB-12, WEB-13", want: []m{{12, true}, {13, false}}},
		{name: "closing later wins", title: "WEB-12 dark mode", body: "Closes WEB-12", want: []m{{12, true}}},
		{name: "a longer word is no keyword", body: "prefixes WEB-1, unresolved WEB-2, v2fix WEB-3, fixes-WEB-4, fixes(WEB-5)",
			want: []m{{1, false}, {2, false}, {3, false}, {5, false}}},
		{name: "keyword elsewhere", body: "fixes the bug in WEB-12", want: []m{{12, false}}},
		{name: "negations", body: "This doesn't fix WEB-1.\nIt does not close WEB-2, won't fix WEB-3, not fixing WEB-4.\nDoesn’t resolve WEB-5. Never fixed: WEB-6",
			want: []m{{1, false}, {2, false}, {3, false}, {4, false}, {5, false}, {6, false}}},
		{name: "a negation on the line before", body: "not\nfixes WEB-1", want: []m{{1, true}}},
		{name: "keyword and id on one line", body: "Fixes\nWEB-1\ncloses:\nWEB-2", want: []m{{1, false}, {2, false}}},
		{name: "key with its case", title: "fixes web-12 and Web-13", body: "WEBAPP-1 XWEB-2 WEB-3x WEB_5"},
		{name: "not after a letter, digit, - or _", body: "PRE-WEB-1 X_WEB-2 9WEB-3 aWEB-4 /WEB-5", want: []m{{5, false}}},
		{name: "longer number", title: "WEB-123", want: []m{{123, false}}},
		{name: "no number", title: "WEB- WEB-x WEB-0 WEB-012 WEB-1234567890"},
		{name: "punctuation around", body: "[WEB-1](link) **WEB-3** WEB-4. WEB-5_", want: []m{{1, false}, {3, false}, {4, false}, {5, false}}},
		{name: "not in URLs", body: "See https://tracker.example.com/browse/WEB-1 and HTTP://x/WEB-2?a=WEB-3 but [WEB-4](https://x/WEB-5).",
			want: []m{{4, false}}},
		{name: "not in inline code", body: "Run `fix WEB-1` or ``Fixes WEB-2 `x` `` then WEB-3; a lone ` WEB-4",
			want: []m{{3, false}, {4, false}}},
		{name: "not in fenced code", body: "Fixes WEB-1\n```go\n// Fixes WEB-2\n```\n~~~\nWEB-3\n~~~~\nafter WEB-4\n   ```\nFixes WEB-5",
			want: []m{{1, true}, {4, false}}},
		{name: "not in HTML comments", body: "<!-- Closes WEB-1 -->\nFixes WEB-2 <!--\nTemplate: Fixes WEB-3\n-->\nsee WEB-4 <!-- open WEB-5",
			want: []m{{2, true}, {4, false}, {5, false}}},
		{name: "a backtick in a comment", body: "<!-- Closes WEB-1 it's `x -->\nSee `y` here, fixes WEB-2 `WEB-3`", want: []m{{2, true}}},
		{name: "a comment in a code span, then a comment", body: "Use `<!--` and `-->`: fixes WEB-1 <!-- WEB-2 --> closes WEB-3",
			want: []m{{1, true}, {3, true}}},
		{name: "an unclosed comment hides nothing", body: "<!-- describe the change\nFixes WEB-1", want: []m{{1, true}}},
		{name: "a comment opener in code hides nothing", body: "Templates start with `<!--`.\nFixes WEB-1\n```html\n<!--\n```\ncloses WEB-2 <!-- WEB-3 -->",
			want: []m{{1, true}, {2, true}}},
		{name: "not in indented code", body: "    Fixes WEB-1\n\nText:\n\n\tcloses WEB-2\n\n    WEB-3\nFixes WEB-4",
			want: []m{{4, true}}},
		{name: "indented lines that are no code", body: "A paragraph\n    Fixes WEB-1\n\n- a list item\n\n    Fixes WEB-2\n\n1. another\n    closes WEB-3\n   Fixes WEB-4",
			want: []m{{1, true}, {2, true}, {3, true}, {4, true}}},
		{name: "after a list, a paragraph then code", body: "- item\n\nParagraph.\n\n    Fixes WEB-1\n\nFixes WEB-2", want: []m{{2, true}}},
		{name: "a negation earlier in the clause", body: "I don't think this fixes WEB-1\nThis is not what closes WEB-2!\nIt never really resolves WEB-3; " +
			"No change here fixes WEB-4\nWon’t be closing so this fixes: WEB-5\nIt doesn't. Fixes WEB-6",
			want: []m{{1, false}, {2, false}, {3, false}, {4, false}, {5, false}, {6, true}}},
		{name: "a negation in an earlier clause", body: "Can't reproduce locally, but fixes WEB-1\nno, this fixes WEB-2\nNot sure; closes WEB-3",
			want: []m{{1, true}, {2, true}, {3, true}}},
		{name: "negations are whole words", body: "The no-op path closes WEB-1\nThe not-yet-merged part closes WEB-2\nNotes fix WEB-3\nKnot fixes WEB-4\n" +
			"Fixes the no-op bug, closes WEB-5",
			want: []m{{1, true}, {2, true}, {3, true}, {4, true}, {5, true}}},
		{name: "a negation after the clause", body: "Fixes WEB-1. Not related: WEB-2\nCloses WEB-3; not WEB-4\nresolves WEB-5 (not a refactor)",
			want: []m{{1, true}, {2, false}, {3, true}, {4, false}, {5, true}}},
		{name: "a fence of the other kind does not close", body: "```\n~~~\nWEB-1\n```\nWEB-2", want: []m{{2, false}}},
		{name: "branch", branch: "feat/WEB-12-login", want: []m{{12, true}}},
		{name: "branch without case", branch: "web-12_login", want: []m{{12, true}}},
		{name: "branch separators", branch: "fix-web-12_x", want: []m{{12, true}}},
		{name: "branch is no word", branch: "feat/webweb-12"},
		{name: "branch and plain title", title: "WEB-12: login", branch: "agent/web-12", want: []m{{12, true}}},
		{name: "non-ASCII around", body: "voir «WEB-9» é", want: []m{{9, false}}},
	} {
		got := IssueMentions("WEB", c.title, c.body, c.branch)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
	if got := IssueMentions("", "Fixes WEB-1", "", ""); got != nil {
		t.Errorf("no key: %+v", got)
	}
	if got := IssueMentions("WEB2", "Fixes WEB2-5, WEB-6", "", ""); !reflect.DeepEqual(got, []m{{5, true}}) {
		t.Errorf("a key with a digit: %+v", got)
	}
}
