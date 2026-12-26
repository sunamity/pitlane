package server

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/vcs"
	"github.com/sunamity/pitlane/internal/vcs/vcstest"
)

// warmCommit end to end with the real vcs over a fake GitHub: the trusted ref's newest commits
// are read in one request, so a main commit behind more checks of other branches than the
// one-by-one window still wins; commits the host does not know (checked before a push) are
// skipped; a failure to ask the host ends the search.
func TestWarmCommitSearch(t *testing.T) {
	h, src, main, pr, own := newWarmHarnessRepo(t)
	ctx := context.Background()

	// More passed checks of unpushed branches than the window, all newer than main.
	var unknown []string
	for range warmCommits + 5 {
		unknown = append(unknown, src.Commit())
	}
	h.call("POST", "/v1/projects/web/git/upload", h.admin, src.Bundle("HEAD", pr), &api.UploadResult{})
	for _, c := range unknown {
		never := ""
		h.submitJob(h.admin, api.SubmitRequest{Project: "web", Scope: "unit", Commit: c, DedupeKey: &never})
		h.pass(h.leaseAny(own), own)
	}

	const token = "test-token-not-real"
	gh := vcstest.New("example/web", token)
	t.Cleanup(gh.Close)
	file := filepath.Join(t.TempDir(), "github.token")
	if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sy := vcs.New(h.srv.store, vcs.Options{TokenFile: file, APIURL: gh.URL, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	h.srv.onBranch, h.srv.branchCommits = sy.OnBranch, sy.BranchCommits
	proj, err := h.srv.store.Project(ctx, api.DefaultOrg, "web")
	if err != nil {
		t.Fatal(err)
	}
	search := func() (string, error) { h.t.Helper(); return h.srv.warmCommit(ctx, api.DefaultOrg, proj) }

	// main is in the ref's page: found behind 25 newer commits the host does not know.
	gh.Do(func(f *vcstest.Fake) { f.BranchCommits["main"] = []vcstest.Commit{{SHA: "f00d"}, {SHA: main}} })
	if c, err := search(); err != nil || c != main {
		t.Fatalf("search with main in the page = %.12s, %v; want %.12s", c, err, main)
	}

	// main is older than the page: the one-by-one window asks the newest 20 others. The 20 the
	// host does not know (404) are skipped, and the search ends without main, which is the 27th.
	gh.Do(func(f *vcstest.Fake) { f.BranchCommits["main"] = []vcstest.Commit{{SHA: "f00d"}} })
	gh.Log()
	if _, err := search(); err == nil || !strings.Contains(err.Error(), "no commit on main") {
		t.Fatalf("search with main out of reach: %v", err)
	}
	compares := 0
	for _, r := range gh.Log() {
		if strings.Contains(r.Path, "/compare/") {
			compares++
			if r.Status != 404 {
				t.Errorf("%s: %d, want the host's 404 for an unknown commit", r.Path, r.Status)
			}
		}
	}
	if compares != warmCommits {
		t.Errorf("%d compares, want the window's %d", compares, warmCommits)
	}

	// Within the window, an older commit the host answers "behind" for is on main.
	older := unknown[len(unknown)-3]
	gh.Do(func(f *vcstest.Fake) { f.Compares["main..."+older] = vcstest.Compare{Status: "behind"} })
	if c, err := search(); err != nil || c != older {
		t.Fatalf("search with one commit behind main = %.12s, %v; want %.12s", c, err, older)
	}

	// The host refuses (rate limit used up): the search ends with that error, not "not on main".
	gh.Do(func(f *vcstest.Fake) { f.Remaining = 0 })
	if _, err := search(); err == nil || !strings.Contains(err.Error(), "reading the newest commits of main") {
		t.Fatalf("search with the host refusing: %v", err)
	}
}
