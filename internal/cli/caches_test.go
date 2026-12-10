package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client/clienttest"
)

func TestCachesCommand(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Token = "test-token"
	ta := newTestApp(t, f)

	f.Canned["caches.list"] = []api.CacheSummary{}
	if code := ta.run("caches"); code != 0 || !strings.Contains(ta.out.String(), "no synced caches") {
		t.Fatalf("empty: exit %d: %s %s", code, ta.out.String(), ta.errb.String())
	}

	ta.out.b.Reset()
	f.Canned["caches.list"] = []api.CacheSummary{
		{Project: "app", Cache: "turbo", Entries: 42, Bytes: 3 << 20, LastUsed: time.Now().Add(-3 * time.Hour)},
	}
	if code := ta.run("caches", "--project", "app"); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.errb.String())
	}
	for _, want := range []string{"PROJECT", "app", "turbo", "42", "3MiB", "3h"} {
		if !strings.Contains(ta.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, ta.out.String())
		}
	}
	if calls := f.CallsOf("caches.list"); len(calls) != 2 || calls[1].Query["project"][0] != "app" {
		t.Fatalf("caches.list calls: %+v", calls)
	}

	ta.out.b.Reset()
	if code := ta.run("caches", "--json"); code != 0 || !strings.Contains(ta.out.String(), `"entries": 42`) {
		t.Fatalf("json: exit %d: %s", code, ta.out.String())
	}
}
