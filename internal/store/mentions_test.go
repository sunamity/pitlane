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
		{name: "colon", body: "closes: WEB-12\nResolves:WEB-13\nfixes :  WEB-14", want: []m{{12, true}, {13, true}, {14, true}}},
		{name: "keyword per id", body: "Fixes WEB-12, WEB-13", want: []m{{12, true}, {13, false}}},
		{name: "closing later wins", title: "WEB-12 dark mode", body: "Closes WEB-12", want: []m{{12, true}}},
		{name: "a longer word is no keyword", body: "prefixes WEB-1, unresolved WEB-2, v2fix WEB-3, fixes-WEB-4, fixes(WEB-5)",
			want: []m{{1, false}, {2, false}, {3, false}, {4, false}, {5, false}}},
		{name: "keyword elsewhere", body: "fixes the bug in WEB-12", want: []m{{12, false}}},
		{name: "key with its case", title: "fixes web-12 and Web-13", body: "WEBAPP-1 XWEB-2 WEB-3x WEB_5"},
		{name: "longer number", title: "WEB-123", want: []m{{123, false}}},
		{name: "no number", title: "WEB- WEB-x WEB-0 WEB-012 WEB-1234567890"},
		{name: "punctuation around", body: "[WEB-1](link) `WEB-2` **WEB-3** WEB-4.", want: []m{{1, false}, {2, false}, {3, false}, {4, false}}},
		{name: "branch", branch: "feat/WEB-12-login", want: []m{{12, true}}},
		{name: "branch without case", branch: "web-12_login", want: []m{{12, true}}},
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
