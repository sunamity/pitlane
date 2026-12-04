package vcs

import (
	"cmp"
	"fmt"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/conventional"
)

// Releases: the latest release tag, release-please's release PR, and the next release from what
// the sync stored.

// tagMatches reports whether a tag matches a release tag pattern (a path.Match glob).
func tagMatches(pattern, tag string) bool {
	ok, err := path.Match(pattern, tag)
	return ok && err == nil
}

// latestTag is the highest version among the tags matching pattern; when none has a version,
// the first matching one (the host lists the newest first); "" when none matches.
func latestTag(tags []string, pattern string) string {
	best := ""
	var bestV conventional.Version
	bestOK := false
	for _, t := range tags {
		if !tagMatches(pattern, t) {
			continue
		}
		v, ok := conventional.ParseVersion(t)
		switch {
		case best == "", ok && !bestOK, ok && conventional.Compare(v, bestV) > 0:
			best, bestV, bestOK = t, v, ok
		}
	}
	return best
}

// releasePRLabel and releasePRBranch mark release-please's release pull request.
const (
	releasePRLabel  = "autorelease: pending"
	releasePRBranch = "release-please--"
)

// releasePR finds release-please's open release pull request. With several (a monorepo), it
// prefers the one of the component the tag pattern names (pattern "web-v*": component web).
func releasePR(open []api.PullRequest, pattern string) *api.ReleasePR {
	component := strings.TrimSuffix(strings.TrimSuffix(strings.TrimRight(pattern, "*"), "v"), "-")
	var found []api.PullRequest
	for _, pr := range open {
		if slices.Contains(pr.Labels, releasePRLabel) || strings.HasPrefix(pr.HeadRef, releasePRBranch) {
			found = append(found, pr)
		}
	}
	if len(found) == 0 {
		return nil
	}
	pick := found[0]
	if component != "" {
		for _, pr := range found {
			if strings.HasSuffix(pr.HeadRef, "--components--"+component) || strings.Contains(pr.Title, " "+component+" ") {
				pick = pr
				break
			}
		}
	}
	r := &api.ReleasePR{Number: pick.Number, Title: pick.Title, URL: pick.URL, State: pick.State, Checks: pick.Checks.State}
	if v, ok := conventional.ParseVersion(pick.Title); ok {
		r.Version = v.String()
	}
	return r
}

// prRef finds "(#12)" at the end of a squash-merge subject.
var prRef = regexp.MustCompile(`\(#(\d+)\)\s*$`)

// change is a pull request as a release change.
func change(pr api.PullRequest) api.Change {
	typ, breaking := conventional.Parse(pr.Title)
	return api.Change{Type: typ, Breaking: breaking, Number: pr.Number, SHA: pr.MergeSHA, Title: pr.Title, Author: pr.Author, URL: pr.URL}
}

// NextRelease is the next release of a project from its stored release state and pull requests:
// the merged pull requests into the default branch not yet released, plus the commits after
// the latest tag that came from none of them, by conventional type; the next version by the
// project's convention; and the release tags of the merged pull requests still stored.
func NextRelease(vcs api.VCSSpec, st api.ReleaseState, prs []api.PullRequest) api.NextRelease {
	r := api.NextRelease{Convention: vcs.Convention(), LatestTag: st.LatestTag, Current: st.Current, ReleasePR: st.ReleasePR,
		Capped: st.Capped, Waiting: api.ReleaseGroup{Feat: []api.Change{}, Fix: []api.Change{}, Other: []api.Change{}}, Released: []api.Released{}}
	var waiting []api.Change
	listed := map[string]bool{}
	numbers := map[int]bool{}
	released := map[string][]api.Change{}
	for _, pr := range prs {
		if pr.State != api.PRMerged || pr.BaseRef != vcs.Branch() {
			continue
		}
		numbers[pr.Number] = true
		if pr.MergeSHA != "" {
			listed[pr.MergeSHA] = true
		}
		if pr.ReleasedIn != "" {
			released[pr.ReleasedIn] = append(released[pr.ReleasedIn], change(pr))
			continue
		}
		if st.ReleasePR != nil && pr.Number == st.ReleasePR.Number {
			continue
		}
		waiting = append(waiting, change(pr))
	}
	for _, c := range st.Commits {
		if listed[c.SHA] {
			continue
		}
		if m := prRef.FindStringSubmatch(c.Title); m != nil {
			var n int
			fmt.Sscan(m[1], &n)
			if numbers[n] {
				continue
			}
		}
		waiting = append(waiting, c)
	}
	for _, c := range waiting {
		switch c.Type {
		case "feat":
			r.Waiting.Feat = append(r.Waiting.Feat, c)
		case "fix":
			r.Waiting.Fix = append(r.Waiting.Fix, c)
		default:
			r.Waiting.Other = append(r.Waiting.Other, c)
		}
	}
	switch r.Convention {
	case api.ReleasePlease:
		if st.ReleasePR != nil {
			r.Next = st.ReleasePR.Version
		}
		if r.Next == "" {
			r.NextNote = "no release PR open"
		}
	case api.ReleaseConventional:
		if r.Next = conventional.Next(st.Current, waiting); r.Next == "" {
			r.NextNote = "nothing to release"
		}
	default:
		r.NextNote = "tags only"
	}
	tags := slices.Collect(maps.Keys(released))
	slices.SortFunc(tags, func(a, b string) int {
		va, oka := conventional.ParseVersion(a)
		vb, okb := conventional.ParseVersion(b)
		if oka && okb {
			return conventional.Compare(vb, va)
		}
		return strings.Compare(b, a)
	})
	for _, t := range tags {
		prs := released[t]
		slices.SortFunc(prs, func(a, b api.Change) int { return cmp.Compare(b.Number, a.Number) })
		r.Released = append(r.Released, api.Released{Tag: t, PRs: prs})
	}
	return r
}

// WebURL is the repository host's web address for an API URL: https://github.com for the GitHub
// API, https://<host> for GitHub Enterprise Server's https://<host>/api/v3.
func WebURL(apiURL string) string {
	apiURL = strings.TrimSuffix(apiURL, "/")
	if apiURL == "" || apiURL == DefaultGitHubAPI {
		return "https://github.com"
	}
	return strings.TrimSuffix(apiURL, "/api/v3")
}

// BranchURL is a branch's page on the repository host.
func BranchURL(apiURL, repo, branch string) string {
	return fmt.Sprintf("%s/%s/tree/%s", WebURL(apiURL), repo, url.PathEscape(branch))
}
