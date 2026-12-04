package store

import (
	"cmp"
	"fmt"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/conventional"
)

// WorkWindow is how long merged and closed pull requests stay in the Work view (and are synced),
// and how far back a branch's jobs make it a work item.
const WorkWindow = 14 * 24 * time.Hour

// WorkUpdate is what a VCS sync writes for a project.
type WorkUpdate struct {
	PRs     []api.PullRequest // upserted by number; unchanged ones are no change
	Release *api.ReleaseState // replaces the stored state when set
}

// RepoMatches reports whether a job's repo (host/owner/name from its checkout's origin, or "")
// is the VCS repository owner/name. A job without a repo matches: it is the project's.
func RepoMatches(jobRepo, repo string) bool {
	if jobRepo == "" || repo == "" {
		return true
	}
	j := strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(jobRepo, "/"), ".git"))
	r := strings.ToLower(strings.Trim(repo, "/"))
	return j == r || strings.HasSuffix(j, "/"+r)
}

// workJob is the WorkJob of a job, with its predicted end when it runs.
func workJob(j api.Job) api.WorkJob {
	w := api.WorkJob{ID: j.ID, Seq: j.Seq, Scope: j.Scope, Title: j.Title, State: j.State, Machine: j.Machine,
		CreatedAt: j.CreatedAt, StartedAt: j.StartedAt, FinishedAt: j.FinishedAt, WaitReason: j.WaitReason,
		EstimatedStart: j.EstimatedStart, EstimatedMachine: j.EstimatedMachine}
	if j.State == api.StateRunning && j.StartedAt != nil && j.Estimate != nil && j.Estimate.Passed >= 3 && j.Estimate.DurationS > 0 {
		end := j.StartedAt.Add(time.Duration(j.Estimate.DurationS * float64(time.Second)))
		w.EstimatedEnd = &end
	}
	return w
}

func failedState(s string) bool {
	return s == api.StateFailed || s == api.StateError || s == api.StateLost
}

func endedWithoutResult(s string) bool { return s == api.StateCancelled || s == api.StateWithdrawn }

// latestPerScope picks, from jobs newest first, the newest job of each scope, preferring one
// that ran over a cancelled or withdrawn one. The result is ordered by scope.
func latestPerScope(jobs []api.Job) []api.Job {
	by := map[string]api.Job{}
	for _, j := range jobs {
		if have, ok := by[j.Scope]; !ok || endedWithoutResult(have.State) && !endedWithoutResult(j.State) {
			by[j.Scope] = j
		}
	}
	out := make([]api.Job, 0, len(by))
	for _, j := range by {
		out = append(out, j)
	}
	slices.SortFunc(out, func(a, b api.Job) int { return strings.Compare(a.Scope, b.Scope) })
	return out
}

// activity is the latest of a job's created, started and finished times.
func activity(j api.Job) time.Time {
	t := j.CreatedAt
	for _, u := range []*time.Time{j.StartedAt, j.FinishedAt} {
		if u != nil && u.After(t) {
			t = *u
		}
	}
	return t
}

// jobsStage classifies the latest jobs of each scope on a head commit: testing while one is
// active, failed when one failed, ready when all passed, building when there is none (or all
// were cancelled). The reason names the deciding job.
func jobsStage(latest []api.Job, sha string) (stage, reason string) {
	var active, failed []api.Job
	ran := 0
	for _, j := range latest {
		switch {
		case !api.Final(j.State):
			active = append(active, j)
		case failedState(j.State):
			failed = append(failed, j)
		}
		if !endedWithoutResult(j.State) {
			ran++
		}
	}
	switch {
	case len(active) > 0:
		j := active[0]
		r := j.Scope + " " + j.State
		if j.State == api.StateQueued && j.WaitReason != "" {
			r += ": " + j.WaitReason
		}
		return api.StageTesting, r
	case len(failed) > 0:
		return api.StageFailed, failed[0].Scope + " " + failed[0].State
	case ran == 0 && len(latest) > 0:
		return api.StageBuilding, "jobs cancelled"
	case ran == 0:
		return api.StageBuilding, "no Pitlane job for " + shortSHA(sha)
	}
	return api.StageReady, ""
}

func shortSHA(s string) string { return s[:min(7, len(s))] }

// agentOf is the agent session of the newest job with the standard agent labels.
func agentOf(jobs []api.Job) *api.WorkAgent {
	for _, j := range jobs {
		l := j.Labels
		if l[api.LabelAgent] != "" || l[api.LabelSession] != "" {
			return &api.WorkAgent{Agent: l[api.LabelAgent], Session: l[api.LabelSession], SessionTitle: l[api.LabelSessionTitle],
				Model: l[api.LabelModel], Link: l[api.LabelLink]}
		}
	}
	return nil
}

func workJobs(latest []api.Job) []api.WorkJob {
	out := make([]api.WorkJob, len(latest))
	for i, j := range latest {
		out[i] = workJob(j)
	}
	return out
}

// prStage adds the pull request's checks and review to the stage of its jobs.
func prStage(pr api.PullRequest, latest []api.Job) (stage, reason string) {
	if pr.State == api.PRMerged {
		if pr.ReleasedIn != "" {
			return api.StageReleased, pr.ReleasedIn
		}
		return api.StageMerged, "awaiting release"
	}
	stage, reason = jobsStage(latest, pr.HeadSHA)
	c := pr.Checks
	switch {
	case stage == api.StageTesting || stage == api.StageFailed:
		return stage, reason
	case c.State == api.ChecksFailing:
		r := fmt.Sprintf("%d check(s) failing", c.Failing)
		if len(c.Failed) > 0 {
			r = c.Failed[0] + " failing"
			if c.Failing > 1 {
				r += fmt.Sprintf(" (+%d)", c.Failing-1)
			}
		}
		return api.StageFailed, r
	case stage == api.StageBuilding:
		return stage, reason
	case c.State == api.ChecksPending:
		return api.StageTesting, "checks pending"
	case pr.Review == api.ReviewChangesRequested:
		return api.StageBuilding, "changes requested"
	case pr.Review == api.ReviewRequired:
		return api.StageBuilding, "awaiting review"
	case pr.State == api.PRDraft:
		return api.StageBuilding, "draft"
	}
	return api.StageReady, ""
}

// BuildWork joins a project's pull requests with its jobs into stages. prs are the stored pull
// requests; jobs are the project's jobs of the last WorkWindow and the active ones, newest first,
// with the queued ones annotated. A pull request's jobs are those on its head commit (from its
// repository, when the job knows its repo). A branch with jobs and no pull request (other than
// the default branch) is an item of its own, from the jobs on its newest commit.
func BuildWork(vcs *api.VCSSpec, prs []api.PullRequest, jobs []api.Job, now time.Time) []api.WorkStage {
	repo, defaultBranch := "", ""
	if vcs != nil {
		repo, defaultBranch = vcs.Repo, vcs.Branch()
	}
	var mine []api.Job
	bySHA := map[string][]api.Job{}
	for _, j := range jobs {
		if RepoMatches(j.Repo, repo) {
			mine = append(mine, j)
			bySHA[j.Commit] = append(bySHA[j.Commit], j)
		}
	}
	byStage := map[string][]api.WorkItem{}
	prBranches := map[string]bool{}
	for _, pr := range prs {
		if pr.State == api.PRClosed {
			continue
		}
		if pr.State != api.PRMerged {
			prBranches[pr.HeadRef] = true
		}
		var shaJobs []api.Job
		if pr.State != api.PRMerged {
			shaJobs = bySHA[pr.HeadSHA]
		}
		latest := latestPerScope(shaJobs)
		stage, reason := prStage(pr, latest)
		checks := pr.Checks
		it := api.WorkItem{Key: fmt.Sprintf("pr:%d", pr.Number), Stage: stage, Reason: reason, Number: pr.Number, Title: pr.Title,
			Author: pr.Author, URL: pr.URL, Branch: pr.HeadRef, Base: pr.BaseRef, HeadSHA: pr.HeadSHA, State: pr.State,
			Labels: pr.Labels, Review: pr.Review, Reviewers: pr.Reviewers, Checks: &checks, Jobs: workJobs(latest),
			Agent: agentOf(shaJobs), MergedAt: pr.MergedAt, ReleasedIn: pr.ReleasedIn, UpdatedAt: pr.UpdatedAt}
		for _, j := range shaJobs {
			if t := activity(j); t.After(it.UpdatedAt) {
				it.UpdatedAt = t
			}
		}
		byStage[stage] = append(byStage[stage], it)
	}

	// Branches with jobs and no open pull request: their newest commit's jobs.
	cutoff := now.Add(-WorkWindow)
	seen := map[string]bool{}
	for _, j := range mine {
		b := j.Branch
		if b == "" || seen[b] || prBranches[b] || b == defaultBranch || vcs == nil && (b == "main" || b == "master") {
			continue
		}
		seen[b] = true
		if activity(j).Before(cutoff) && api.Final(j.State) {
			continue
		}
		var onBranch, shaJobs []api.Job
		for _, k := range mine {
			if k.Branch == b {
				onBranch = append(onBranch, k)
				if k.Commit == j.Commit {
					shaJobs = append(shaJobs, k)
				}
			}
		}
		latest := latestPerScope(shaJobs)
		stage, reason := jobsStage(latest, j.Commit)
		it := api.WorkItem{Key: "branch:" + b, Stage: stage, Reason: reason, Title: cmp.Or(j.Title, b), Author: j.SubmittedBy,
			Branch: b, HeadSHA: j.Commit, Jobs: workJobs(latest), Agent: agentOf(onBranch), UpdatedAt: activity(j)}
		if repo != "" && vcs.Provider == api.VCSGitHub {
			it.URL = "https://github.com/" + repo + "/tree/" + url.PathEscape(b)
		}
		for _, k := range shaJobs {
			if t := activity(k); t.After(it.UpdatedAt) {
				it.UpdatedAt = t
			}
		}
		byStage[stage] = append(byStage[stage], it)
	}

	out := make([]api.WorkStage, len(api.Stages))
	for i, st := range api.Stages {
		items := byStage[st]
		slices.SortStableFunc(items, func(a, b api.WorkItem) int {
			return cmp.Or(b.UpdatedAt.Compare(a.UpdatedAt), cmp.Compare(b.Number, a.Number), strings.Compare(a.Key, b.Key))
		})
		out[i] = api.WorkStage{Stage: st, Items: emptyIfNil(items)}
	}
	return out
}

func emptyIfNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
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
		switch conventional.Group(c.Type) {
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
	case api.ReleaseConventional:
		r.Next = conventional.Next(st.Current, waiting)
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

// TagMatches reports whether a tag matches a release tag pattern (a path.Match glob).
func TagMatches(pattern, tag string) bool {
	ok, err := path.Match(pattern, tag)
	return ok && err == nil
}
