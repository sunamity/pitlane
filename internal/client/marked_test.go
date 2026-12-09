package client_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
	"github.com/sunamity/pitlane/internal/client/clienttest"
)

// Marked screenshots are saved in the user's cache directory, private to the user: each file is
// new (0600) and renamed into place, so a link planted at its name is replaced, not written
// through; a directory that is a link, or open to others, is not used as it is.
func TestSaveMarked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix modes")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	f := clienttest.New()
	defer f.Close()
	f.Canned["attachments.marked"] = []byte("\x89PNG\r\n\x1a\nmarked")
	c := client.New(client.Config{Server: f.URL, Token: "secret"})
	ctx := context.Background()
	a := api.Approval{Project: "app", Subject: "pr:7"}
	d := &api.ApprovalEntry{Seq: 2, Round: 1, Marked: []api.MarkedImage{{Attachment: "at0000000000000001", Screenshot: `"Inbox"`, Marks: []int{1}}}}

	dir, err := client.MarkedDir()
	if err != nil {
		t.Fatal(err)
	}
	cache, _ := os.UserCacheDir()
	if dir != filepath.Join(cache, "pitlane", "marked") {
		t.Fatalf("dir %s", dir)
	}
	// A link planted where the file goes, at a file of the user's: replaced, the file untouched.
	victim := filepath.Join(home, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, "app-pr-7-r1-at0000000000000001-marked.png")); err != nil {
		t.Fatal(err)
	}
	files, err := c.SaveMarked(ctx, a, d, "")
	if err != nil || len(files) != 1 {
		t.Fatalf("saved %v: %v", files, err)
	}
	fi, err := os.Lstat(files[0].Path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 || filepath.Dir(files[0].Path) != dir {
		t.Fatalf("the saved file: %v %v", fi, err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("written through the link: %q", b)
	}
	if di, _ := os.Stat(dir); di.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", di.Mode())
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".marked-*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}

	// Opened to others: made private again.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SaveMarked(ctx, a, d, ""); err != nil {
		t.Fatal(err)
	}
	if di, _ := os.Stat(dir); di.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v after saving", di.Mode())
	}

	// A link for the directory: refused.
	elsewhere := t.TempDir()
	link := filepath.Join(home, "linked")
	if err := os.Symlink(elsewhere, link); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SaveMarked(ctx, a, d, link); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("a linked directory: %v", err)
	}
	if left, _ := os.ReadDir(elsewhere); len(left) != 0 {
		t.Fatalf("saved through the link: %v", left)
	}
}

// File names stay under 200 bytes, a long branch's shortened with a hash that keeps two long
// branches apart.
func TestMarkedName(t *testing.T) {
	if n := client.MarkedName("app", "branch:agent/inbox", 2, "at01"); n != "app-branch-agent-inbox-r2-at01-marked.png" {
		t.Fatalf("name %s", n)
	}
	long := "branch:agent/" + strings.Repeat("ünïcode-", 40)
	a := client.MarkedName("app", long+"a", 12, "at0000000000000001")
	b := client.MarkedName("app", long+"b", 12, "at0000000000000001")
	if len(a) > 200 || a == b || !strings.HasPrefix(a, "app-branch-agent-ünïcode-") || !strings.HasSuffix(a, "-r12-at0000000000000001-marked.png") {
		t.Fatalf("names %s (%d) and %s", a, len(a), b)
	}
	if !strings.Contains(a, "ünïcode") || strings.ToValidUTF8(a, "?") != a {
		t.Fatalf("not valid UTF-8: %q", a)
	}
}
