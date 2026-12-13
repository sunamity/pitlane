package store

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
)

// WorkWindow is how long merged and closed pull requests stay in the Work view (and are synced),
// and how far back a branch's jobs make it a work item.
const WorkWindow = 14 * 24 * time.Hour

// WorkUpdate is what a VCS sync writes for a project.
type WorkUpdate struct {
	PRs     []api.PullRequest // upserted by number; unchanged ones are no change
	Release *api.ReleaseState // replaces the stored state when set
	// ApprovalLabel is the project's vcs.approval_label: an open pull request that newly carries
	// it gets an approval request (unless one is pending).
	ApprovalLabel string
	// DefaultBranch is the project's vcs default branch (default main): only a pull request
	// merged into it closes the issues it names.
	DefaultBranch string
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
	if j.State == api.StateRunning && j.StartedAt != nil && j.Estimate != nil && j.Estimate.Passed >= sched.MinSamples && j.Estimate.DurationS > 0 {
		end := j.StartedAt.Add(time.Duration(j.Estimate.DurationS * float64(time.Second)))
		w.EstimatedEnd = &end
	}
	return w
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

func activity(j api.Job) time.Time { return api.LatestOf(j.CreatedAt, j.StartedAt, j.FinishedAt) }

// newest is the latest of t and the jobs' activity.
func newest(t time.Time, jobs []api.Job) time.Time {
	for _, j := range jobs {
		t = maxTime(t, activity(j))
	}
	return t
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// lead is the job that says most about an item: a running one, else a queued one, else a failed
// one, else the newest; nil without jobs.
func lead(latest []api.Job) *api.Job {
	for _, ok := range []func(api.Job) bool{
		func(j api.Job) bool { return j.State == api.StateRunning },
		func(j api.Job) bool { return j.State == api.StateQueued },
		func(j api.Job) bool { return api.Failed(j.State) },
	} {
		for i := range latest {
			if ok(latest[i]) {
				return &latest[i]
			}
		}
	}
	var best *api.Job
	for i := range latest {
		if best == nil || activity(latest[i]).After(activity(*best)) {
			best = &latest[i]
		}
	}
	return best
}

// jobsStage classifies the latest jobs of each scope on a head commit by their lead job:
// testing while one is active, failed when one failed, ready when all passed, building when
// there is none (or all were cancelled). The reason names the lead job.
func jobsStage(latest []api.Job, sha string) (stage, reason string) {
	l := lead(latest)
	switch {
	case l == nil:
		return api.StageBuilding, "no Pitlane job for " + sha[:min(7, len(sha))]
	case !api.Final(l.State):
		r := l.Scope + " " + l.State
		if l.State == api.StateQueued && l.WaitReason != "" {
			r += ": " + l.WaitReason
		}
		return api.StageTesting, r
	case api.Failed(l.State):
		return api.StageFailed, l.Scope + " " + l.State
	case !slices.ContainsFunc(latest, func(j api.Job) bool { return !endedWithoutResult(j.State) }):
		return api.StageBuilding, "jobs cancelled"
	}
	return api.StageReady, ""
}

// agentOf is the agent session of the newest job with the standard agent labels.
func agentOf(jobs []api.Job) *api.WorkAgent {
	for _, j := range jobs {
		if a := api.AgentFromLabels(j.Labels); a != nil {
			return a
		}
	}
	return nil
}

// item fills an item's jobs from the latest jobs of each scope on its head commit.
func item(it api.WorkItem, latest []api.Job) api.WorkItem {
	it.Jobs = make([]api.WorkJob, len(latest))
	for i, j := range latest {
		it.Jobs[i] = workJob(j)
	}
	if l := lead(latest); l != nil {
		it.Lead = l.ID
	}
	return it
}

// prStage adds the pull request's checks and review to the stage of its jobs. A pull request
// with no Pitlane job on its head commit is staged by its checks and review alone ("checks
// only"), and stays building while it has no checks either. A pull request merged into another
// branch than the default one is merged, with no release tracking (api.VCSSpec.Tracks).
func prStage(pr api.PullRequest, latest []api.Job, vcs *api.VCSSpec) (stage, reason string) {
	if pr.State == api.PRMerged {
		switch {
		case vcs != nil && !vcs.Tracks(pr):
			return api.StageMerged, "merged into " + pr.BaseRef
		case pr.ReleasedIn != "":
			return api.StageReleased, pr.ReleasedIn
		}
		return api.StageMerged, "awaiting release"
	}
	c := pr.Checks
	noJobs := len(latest) == 0
	if noJobs && (c.State == api.ChecksNone || c.State == "") {
		return jobsStage(latest, pr.HeadSHA)
	}
	checksOnly := func(r string) string {
		if noJobs {
			return "checks only: " + r
		}
		return r
	}
	stage, reason = jobsStage(latest, pr.HeadSHA)
	switch {
	case !noJobs && (stage == api.StageTesting || stage == api.StageFailed):
		return stage, reason
	case c.State == api.ChecksFailing:
		r := fmt.Sprintf("%d check(s) failing", c.Failing)
		if len(c.Failed) > 0 {
			r = c.Failed[0] + " failing"
			if c.Failing > 1 {
				r += fmt.Sprintf(" (+%d)", c.Failing-1)
			}
		}
		return api.StageFailed, checksOnly(r)
	case !noJobs && stage == api.StageBuilding: // all cancelled
		return stage, reason
	case c.State == api.ChecksPending:
		return api.StageTesting, checksOnly("checks pending")
	case pr.Review == api.ReviewChangesRequested:
		return api.StageBuilding, "changes requested"
	case pr.Review == api.ReviewRequired:
		return api.StageBuilding, "awaiting review"
	case pr.State == api.PRDraft:
		return api.StageBuilding, "draft"
	case noJobs:
		return api.StageReady, "checks only"
	}
	return api.StageReady, ""
}

// BuildWork joins a project's pull requests with its jobs into stages. prs are the stored pull
// requests; jobs are the project's jobs of the last WorkWindow and the active ones, newest first,
// with the queued ones annotated. A pull request's jobs are those on its head commit (from its
// repository, when the job knows its repo). A branch with jobs and no open pull request (other
// than the default branch) is an item of its own, from the jobs on its newest commit; its URL is
// left to the caller, which knows the repository host.
func BuildWork(vcs *api.VCSSpec, prs []api.PullRequest, jobs []api.Job, now time.Time) []api.WorkStage {
	repo, defaultBranch := "", ""
	if vcs != nil {
		repo, defaultBranch = vcs.Repo, vcs.Branch()
	}
	bySHA := map[string][]api.Job{}
	byBranch := map[string][]api.Job{} // newest first
	var branches []string              // newest activity first
	for _, j := range CollapseGroups(jobs) {
		if !RepoMatches(j.Repo, repo) {
			continue
		}
		bySHA[j.Commit] = append(bySHA[j.Commit], j)
		if j.Branch != "" {
			if byBranch[j.Branch] == nil {
				branches = append(branches, j.Branch)
			}
			byBranch[j.Branch] = append(byBranch[j.Branch], j)
		}
	}
	byStage := map[string][]api.WorkItem{}
	prBranches := map[string]bool{}   // open pull requests' branches
	prHeads := map[string]string{}    // merged and closed pull requests' branches: their last head commit
	prEnded := map[string]time.Time{} // and when they were merged or closed
	for _, pr := range prs {
		var shaJobs []api.Job
		if pr.State == api.PRClosed || pr.State == api.PRMerged {
			prHeads[pr.HeadRef] = pr.HeadSHA
			if end := cmp.Or(pr.MergedAt, pr.ClosedAt); end != nil && end.After(prEnded[pr.HeadRef]) {
				prEnded[pr.HeadRef] = *end
			}
		} else {
			prBranches[pr.HeadRef] = true
			shaJobs = bySHA[pr.HeadSHA]
		}
		if pr.State == api.PRClosed {
			continue
		}
		latest := latestPerScope(shaJobs)
		stage, reason := prStage(pr, latest, vcs)
		checks := pr.Checks
		it := item(api.WorkItem{Key: fmt.Sprintf("pr:%d", pr.Number), Stage: stage, Reason: reason, Number: pr.Number, Title: pr.Title,
			Author: pr.Author, URL: pr.URL, Branch: pr.HeadRef, Base: pr.BaseRef, HeadSHA: pr.HeadSHA, State: pr.State,
			Labels: pr.Labels, Review: pr.Review, Reviewers: pr.Reviewers, Checks: &checks, Agent: agentOf(shaJobs),
			MergedAt: pr.MergedAt, ReleasedIn: pr.ReleasedIn, UpdatedAt: newest(pr.UpdatedAt, shaJobs)}, latest)
		byStage[stage] = append(byStage[stage], it)
	}

	// Branches with jobs and no open pull request: their newest commit's jobs. A merged or
	// closed pull request's branch is its item already, unless it got new commits since: jobs
	// submitted before the merge or close belong to the pull request, whatever commit they ran on.
	cutoff := now.Add(-WorkWindow)
	for _, b := range branches {
		onBranch := byBranch[b]
		head := onBranch[0]
		ended, wasPR := prEnded[b]
		if prBranches[b] || prHeads[b] == head.Commit || wasPR && !head.CreatedAt.After(ended) || b == defaultBranch || vcs == nil && (b == "main" || b == "master") ||
			activity(head).Before(cutoff) && api.Final(head.State) {
			continue
		}
		var shaJobs []api.Job
		for _, k := range onBranch {
			if k.Commit == head.Commit {
				shaJobs = append(shaJobs, k)
			}
		}
		latest := latestPerScope(shaJobs)
		stage, reason := jobsStage(latest, head.Commit)
		it := item(api.WorkItem{Key: "branch:" + b, Stage: stage, Reason: reason, Title: cmp.Or(head.Title, b), Author: head.SubmittedBy,
			Branch: b, HeadSHA: head.Commit, Agent: agentOf(onBranch), UpdatedAt: newest(time.Time{}, shaJobs)}, latest)
		byStage[stage] = append(byStage[stage], it)
	}

	out := make([]api.WorkStage, len(api.Stages))
	for i, st := range api.Stages {
		items := byStage[st]
		if items == nil {
			items = []api.WorkItem{}
		}
		slices.SortStableFunc(items, func(a, b api.WorkItem) int {
			return cmp.Or(b.UpdatedAt.Compare(a.UpdatedAt), cmp.Compare(b.Number, a.Number), strings.Compare(a.Key, b.Key))
		})
		out[i] = api.WorkStage{Stage: st, Items: items}
	}
	return out
}

// CollapseGroups replaces the shard jobs of each group with one job standing for the group
// (its id, the state derived from its latest shards, the earliest start and the latest end), at
// the place of the group's newest job. Plain jobs pass through.
func CollapseGroups(jobs []api.Job) []api.Job {
	members := map[string][]api.Job{}
	for _, j := range jobs {
		if j.Group != "" {
			members[j.Group] = append(members[j.Group], j)
		}
	}
	if len(members) == 0 {
		return jobs
	}
	out := make([]api.Job, 0, len(jobs))
	for _, j := range jobs {
		if j.Group == "" {
			out = append(out, j)
			continue
		}
		all, ok := members[j.Group]
		if !ok {
			continue
		}
		delete(members, j.Group)
		latest := api.LatestShards(all)
		g := j
		for _, m := range all {
			g.Seq = max(g.Seq, m.Seq)
		}
		g.ID, g.Shard, g.Machine, g.Attempt = j.Group, 0, "", 0
		g.State = api.GroupState(latest, len(latest))
		g.CreatedAt, g.StartedAt, g.FinishedAt, g.ExitCode = all[0].CreatedAt, nil, nil, nil
		g.WaitReason, g.EstimatedStart, g.EstimatedMachine = "", nil, ""
		done := true
		for _, m := range latest {
			g.CreatedAt = minTime(g.CreatedAt, m.CreatedAt)
			if m.StartedAt != nil && (g.StartedAt == nil || m.StartedAt.Before(*g.StartedAt)) {
				g.StartedAt = m.StartedAt
			}
			if m.State == api.StateQueued && g.WaitReason == "" {
				g.WaitReason, g.EstimatedStart, g.EstimatedMachine = m.WaitReason, m.EstimatedStart, m.EstimatedMachine
			}
			if !api.Final(m.State) {
				done = false
			}
		}
		if done {
			for _, m := range latest {
				if m.FinishedAt != nil && (g.FinishedAt == nil || m.FinishedAt.After(*g.FinishedAt)) {
					g.FinishedAt = m.FinishedAt
				}
			}
		}
		out = append(out, g)
	}
	return out
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}
