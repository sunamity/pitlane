package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/agent"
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

// doctor says which case of image builds applies on a machine.
func TestBuildsCheck(t *testing.T) {
	ta := newTestApp(t, nil)
	ta.GOOS = "darwin"
	if c := ta.buildsCheck(&agent.Config{}); !c.OK || c.Warn || !strings.Contains(c.Detail, "VM") {
		t.Errorf("macOS: %+v", c)
	}
	ta.GOOS = "linux"
	if c := ta.buildsCheck(&agent.Config{}); !c.Warn || !strings.Contains(c.Detail, "builds no images") {
		t.Errorf("Linux without cgroup_parent: %+v", c)
	}
	if c := ta.buildsCheck(&agent.Config{AllowUnboundedBuilds: true}); !c.Warn || !strings.Contains(c.Detail, "allow_unbounded_builds") {
		t.Errorf("allow_unbounded_builds: %+v", c)
	}
	root := t.TempDir()
	ta.CgroupRoot = root
	if c := ta.buildsCheck(&agent.Config{CgroupParent: "pitlane.slice"}); !c.Warn || !strings.Contains(c.Detail, "cannot be read") {
		t.Errorf("no slice: %+v", c)
	}
	os.MkdirAll(filepath.Join(root, "pitlane.slice"), 0o755)
	os.WriteFile(filepath.Join(root, "pitlane.slice", "pids.max"), []byte("max\n"), 0o644)
	if c := ta.buildsCheck(&agent.Config{CgroupParent: "pitlane.slice"}); !c.Warn || !strings.Contains(c.Detail, "no process limit") {
		t.Errorf("pids.max max: %+v", c)
	}
	os.WriteFile(filepath.Join(root, "pitlane.slice", "pids.max"), []byte("4096\n"), 0o644)
	if c := ta.buildsCheck(&agent.Config{CgroupParent: "pitlane.slice"}); c.Warn || !strings.Contains(c.Detail, "pids.max 4096") {
		t.Errorf("bounded: %+v", c)
	}
	// systemd nests a dash-named slice in its parent's directory.
	os.MkdirAll(filepath.Join(root, "pitlane.slice", "pitlane-jobs.slice"), 0o755)
	os.WriteFile(filepath.Join(root, "pitlane.slice", "pitlane-jobs.slice", "pids.max"), []byte("8192\n"), 0o644)
	if c := ta.buildsCheck(&agent.Config{CgroupParent: "pitlane-jobs.slice"}); c.Warn || !strings.Contains(c.Detail, "pids.max 8192") {
		t.Errorf("nested slice: %+v", c)
	}
}

func TestSlicePath(t *testing.T) {
	for in, want := range map[string]string{
		"pitlane.slice":        "pitlane.slice",
		"pitlane-jobs.slice":   "pitlane.slice/pitlane-jobs.slice",
		"a-b-c.slice":          "a.slice/a-b.slice/a-b-c.slice",
		"a--b.slice":           "",
		"-.slice":              "",
		"pitlane/jobs":         "",
		"system.slice/x.slice": "",
	} {
		if got := slicePath(in); got != want {
			t.Errorf("slicePath(%q) = %q, want %q", in, got, want)
		}
	}
}
