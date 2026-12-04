package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client/clienttest"
)

func TestImagesCommand(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Token = "test-token"
	ta := newTestApp(t, f)
	key := strings.Repeat("a", 32)
	built := time.Now().Add(-3 * time.Hour)
	f.Canned["images.list"] = []api.Image{
		{Project: "app", Key: key, Platform: "linux/amd64", Tag: "pitlane.local/app:" + key, State: api.ImageBuilt, Size: 3 << 20, BuiltBy: "box", BuiltAt: &built, LastUsed: built},
		{Project: "app", Key: strings.Repeat("b", 32), Platform: "linux/arm64", State: api.ImageBuilding, BuildingOn: "mac", LastUsed: time.Now()},
	}
	if code := ta.run("images", "--project", "app"); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.errb.String())
	}
	out := ta.out.String()
	for _, want := range []string{key, "built", "3MiB", "3h ago on box", "building on mac"} {
		if !strings.Contains(out, want) {
			t.Errorf("images output lacks %q:\n%s", want, out)
		}
	}
	if calls := f.CallsOf("images.list"); len(calls) != 1 || calls[0].Query["project"][0] != "app" {
		t.Fatalf("images.list calls: %+v", calls)
	}

	f.Canned["images.delete"] = []api.Image{{Tag: "pitlane.local/app:" + key, Platform: "linux/amd64", Size: 3 << 20}}
	ta.out.b.Reset()
	if code := ta.run("images", "delete", key, "--platform", "linux-amd64"); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.errb.String())
	}
	calls := f.CallsOf("images.delete")
	if len(calls) != 1 || calls[0].Path["key"] != key || calls[0].Query["platform"][0] != "linux-amd64" || !strings.Contains(ta.out.String(), "deleted pitlane.local/app:"+key) {
		t.Fatalf("images delete: %+v %s", calls, ta.out.String())
	}
}
