package vcs

import (
	"testing"

	"github.com/sunamity/pitlane/internal/api"
)

func mergedPR(n int, opts ...func(*api.PullRequest)) api.PullRequest {
	p := api.PullRequest{Number: n, HeadSHA: sha(n), BaseRef: "main", State: api.PRMerged, UpdatedAt: now0}
	for _, o := range opts {
		o(&p)
	}
	return p
}

func TestNextRelease(t *testing.T) {
	merged := func(title string, sha string, tag string) func(*api.PullRequest) {
		return func(p *api.PullRequest) { p.Title, p.MergeSHA, p.ReleasedIn = title, sha, tag }
	}
	prs := []api.PullRequest{
		mergedPR(20, merged("feat(api): export CSV", "m20", "")),
		mergedPR(21, merged("fix: empty state", "m21", "")),
		mergedPR(22, merged("docs: readme", "m22", "")),
		mergedPR(23, merged("feat: login", "m23", "v1.3.0")),
		mergedPR(24, merged("fix: crash", "m24", "v1.2.1")),
		mergedPR(25, merged("chore(main): release 1.4.0", "m25", "")), // the release PR itself
		mergedPR(26, merged("feat: on another branch", "m26", ""), func(p *api.PullRequest) { p.BaseRef = "next" }),
		mergedPR(27, func(p *api.PullRequest) { p.State = api.PROpen }),
	}
	st := api.ReleaseState{LatestTag: "v1.3.0", Current: "1.3.0", Commits: []api.Change{
		{Type: "feat", SHA: "m20", Title: "feat(api): export CSV (#20)"},
		{Type: "fix", SHA: "x1", Title: "fix: empty state (#21)"}, // squash commit of PR 21 by number
		{Type: "perf", SHA: "x2", Title: "perf: faster list"},     // a direct commit
		{Type: "", SHA: "x3", Title: "Update README"},
	}}
	conv := api.VCSSpec{Release: &api.ReleaseSpec{Convention: api.ReleaseConventional}}
	r := NextRelease(conv, st, prs)
	if r.Next != "1.4.0" || r.Current != "1.3.0" || r.LatestTag != "v1.3.0" || r.Convention != api.ReleaseConventional {
		t.Fatalf("versions: %+v", r)
	}
	if len(r.Waiting.Feat) != 1 || r.Waiting.Feat[0].Number != 20 || len(r.Waiting.Fix) != 1 || r.Waiting.Fix[0].Number != 21 {
		t.Errorf("waiting feat/fix: %+v", r.Waiting)
	}
	// docs PR, the release PR (not excluded without a ReleasePR), perf and README commits
	if len(r.Waiting.Other) != 4 {
		t.Errorf("waiting other: %+v", r.Waiting.Other)
	}
	if len(r.Released) != 2 || r.Released[0].Tag != "v1.3.0" || r.Released[1].Tag != "v1.2.1" || r.Released[0].PRs[0].Number != 23 {
		t.Errorf("released: %+v", r.Released)
	}

	st.ReleasePR = &api.ReleasePR{Number: 25, Title: "chore(main): release 1.4.0", Version: "1.4.0"}
	rp := NextRelease(api.VCSSpec{Release: &api.ReleaseSpec{Convention: api.ReleasePlease}}, st, prs)
	if rp.Next != "1.4.0" || len(rp.Waiting.Other) != 3 || rp.ReleasePR == nil {
		t.Errorf("release-please: %+v", rp)
	}
	tags := NextRelease(api.VCSSpec{}, st, prs)
	if tags.Next != "" || tags.Convention != api.ReleaseTags {
		t.Errorf("tags: %+v", tags)
	}
	if !tagMatches("web-v*", "web-v1.2.0") || tagMatches("v*", "web-v1.2.0") {
		t.Error("TagMatches")
	}
}

func TestBranchURL(t *testing.T) {
	if got := BranchURL("", "example-org/app", "agent/login"); got != "https://github.com/example-org/app/tree/agent%2Flogin" {
		t.Error(got)
	}
	if got := BranchURL("https://github.example.com/api/v3/", "example-org/app", "main"); got != "https://github.example.com/example-org/app/tree/main" {
		t.Error(got)
	}
}
