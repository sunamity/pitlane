package api

import (
	"time"
	"unicode/utf8"
)

// Work: branches and pull requests by stage, joined with Pitlane's own jobs, and the next
// release (architecture, "Work and VCS"). The server keeps a copy of each project's pull requests, checks,
// reviews and release tags, synced from the project's VCS (ProjectSpec.VCS).

// VCS providers.
const VCSGitHub = "github"

// Release conventions: how the next version is found.
const (
	// ReleasePlease: the open release PR of release-please names the next version.
	ReleasePlease = "release-please"
	// ReleaseConventional: the next version follows from the conventional commit subjects
	// between the latest release tag and the default branch.
	ReleaseConventional = "conventional-commits"
	// ReleaseTags: only the latest release tag is known.
	ReleaseTags = "tags"
)

// VCSSpec connects a project to its repository host (ProjectSpec.VCS). The server reads its
// token from serve.yaml's github_token_file, never from the project.
type VCSSpec struct {
	Provider      string       `json:"provider" yaml:"provider"`                                 // "github"
	Repo          string       `json:"repo" yaml:"repo"`                                         // owner/name
	DefaultBranch string       `json:"default_branch,omitempty" yaml:"default_branch,omitempty"` // default "main"
	Release       *ReleaseSpec `json:"release,omitempty" yaml:"release,omitempty"`
	// Expose is the lowest scope that may read the project's pull requests (work.list,
	// releases.next): "operate" (default) or "read". Titles, authors, branches and labels of a
	// private repository are not for every read login.
	Expose string `json:"expose,omitempty" yaml:"expose,omitempty"`
	// ApprovalLabel, when a pull request newly carries it, asks for an approval of the pull
	// request (summary: its title) unless one is pending (architecture, "Approvals").
	ApprovalLabel string `json:"approval_label,omitempty" yaml:"approval_label,omitempty"`
}

// ExposeScope is the lowest scope that may read the project's Work view.
func (v VCSSpec) ExposeScope() string {
	if v.Expose == "" {
		return ScopeOperate
	}
	return v.Expose
}

// ReleaseSpec says how the project releases.
type ReleaseSpec struct {
	Convention string `json:"convention" yaml:"convention"`                       // release-please | conventional-commits | tags
	TagPattern string `json:"tag_pattern,omitempty" yaml:"tag_pattern,omitempty"` // glob, default "v*"
}

// Branch is the default branch, "main" when unset.
func (v VCSSpec) Branch() string {
	if v.DefaultBranch == "" {
		return "main"
	}
	return v.DefaultBranch
}

// Convention is the release convention, ReleaseTags when unset.
func (v VCSSpec) Convention() string {
	if v.Release == nil || v.Release.Convention == "" {
		return ReleaseTags
	}
	return v.Release.Convention
}

// TagPattern is the glob release tags match, "v*" when unset.
func (v VCSSpec) TagPattern() string {
	if v.Release == nil || v.Release.TagPattern == "" {
		return "v*"
	}
	return v.Release.TagPattern
}

// Work stages, in order.
const (
	StageBuilding = "building" // an open PR or branch with no Pitlane job for its head commit
	StageTesting  = "testing"  // a job for the head commit is queued or running (or checks are pending)
	StageFailed   = "failed"   // the latest job for the head commit failed, or checks fail
	StageReady    = "ready"    // jobs passed, checks pass, approved if a review is requested
	StageMerged   = "merged"   // merged, not in a release yet
	StageReleased = "released" // merged and contained in the latest release tag
)

// Stages lists the work stages in order.
var Stages = []string{StageBuilding, StageTesting, StageFailed, StageReady, StageMerged, StageReleased}

// Pull request states.
const (
	PROpen   = "open"
	PRDraft  = "draft"
	PRClosed = "closed" // closed without merging
	PRMerged = "merged"
)

// Review decisions, from each reviewer's latest review.
const (
	ReviewApproved         = "approved"
	ReviewChangesRequested = "changes_requested"
	ReviewRequired         = "review_required" // reviewers were requested and none approved yet
)

// Check summaries.
const (
	ChecksPassing = "passing"
	ChecksFailing = "failing"
	ChecksPending = "pending"
	ChecksNone    = "none"
)

// Checks summarises the check runs and commit statuses on a commit.
type Checks struct {
	State   string   `json:"state"` // passing | failing | pending | none
	Passing int      `json:"passing"`
	Failing int      `json:"failing"`
	Pending int      `json:"pending"`
	Failed  []string `json:"failed,omitempty"` // names of failing checks, at most 5
	// StatusesOnly: the token cannot read check runs (no Checks permission), so only commit
	// statuses are counted.
	StatusesOnly bool `json:"statuses_only,omitempty"`
	// Truncated: there are more checks than the sync reads (10 pages); the state is then
	// failing or pending, never passing.
	Truncated bool `json:"truncated,omitempty"`
}

// Fail counts a failing check, keeping the names of the first five.
func (c *Checks) Fail(name string) {
	c.Failing++
	if len(c.Failed) < 5 {
		c.Failed = append(c.Failed, name)
	}
}

// Summarize sets State from the counts: failing if one fails, else pending if one is pending
// or some were left unread (Truncated: never passing), else passing, else none. Every provider
// counts; this decides.
func (c *Checks) Summarize() {
	switch {
	case c.Failing > 0:
		c.State = ChecksFailing
	case c.Pending > 0 || c.Truncated:
		c.State = ChecksPending
	case c.Passing > 0:
		c.State = ChecksPassing
	default:
		c.State = ChecksNone
	}
}

// Tracks reports whether a merged pull request counts for releases: it was merged into the
// default branch, which releases are cut from.
func (v VCSSpec) Tracks(pr PullRequest) bool { return pr.BaseRef == v.Branch() }

// PullRequest is the server's copy of a pull request.
type PullRequest struct {
	Number    int        `json:"number"`
	Title     string     `json:"title"`
	Author    string     `json:"author"`
	URL       string     `json:"url"`
	HeadRef   string     `json:"head_ref"`
	HeadSHA   string     `json:"head_sha"`
	BaseRef   string     `json:"base_ref"`
	State     string     `json:"state"` // open | draft | closed | merged
	Labels    []string   `json:"labels,omitempty"`
	Reviewers []string   `json:"reviewers,omitempty"` // requested reviewers (users and teams) not yet reviewing
	Review    string     `json:"review,omitempty"`    // approved | changes_requested | review_required | ""
	Checks    Checks     `json:"checks"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	ClosedAt  *time.Time `json:"closed_at,omitempty"`
	MergedAt  *time.Time `json:"merged_at,omitempty"`
	MergeSHA  string     `json:"merge_sha,omitempty"`
	// ReleasedIn is the release tag that contains the merge commit, once one does.
	ReleasedIn string `json:"released_in,omitempty"`
	// Body is the description's markdown as the sync read it, at most PRBodyMax bytes: the sync
	// looks in it for issue ids (architecture, "Issues"). It is never stored nor shown.
	Body string `json:"-"`
}

// PRBodyMax bounds the bytes of a pull request's description the sync keeps (PullRequest.Body).
const PRBodyMax = 64 << 10

// CutUTF8 returns s cut to at most max bytes, on a character boundary.
func CutUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

// WorkJob is a Pitlane job on a work item's head commit: the latest of each scope.
type WorkJob struct {
	ID               string     `json:"id"`
	Seq              int64      `json:"seq"`
	Scope            string     `json:"scope"`
	Title            string     `json:"title,omitempty"`
	State            string     `json:"state"`
	Machine          string     `json:"machine,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	StartedAt        *time.Time `json:"started_at,omitempty"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
	WaitReason       string     `json:"wait_reason,omitempty"`       // queued: why it waits
	EstimatedStart   *time.Time `json:"estimated_start,omitempty"`   // queued: predicted start
	EstimatedMachine string     `json:"estimated_machine,omitempty"` // queued: where
	// EstimatedEnd is when a running job is predicted to finish (its scope's p75 duration).
	EstimatedEnd *time.Time `json:"estimated_end,omitempty"`
}

// WorkAgent is the coding agent session behind a work item's jobs (the standard agent labels).
type WorkAgent struct {
	Agent        string `json:"agent,omitempty"`
	Session      string `json:"session,omitempty"`
	SessionTitle string `json:"session_title,omitempty"`
	Model        string `json:"model,omitempty"`
	Link         string `json:"link,omitempty"`
}

// WorkItem is a pull request, or a branch with Pitlane jobs and no pull request.
type WorkItem struct {
	Key    string `json:"key"` // "pr:<number>" or "branch:<name>"
	Stage  string `json:"stage"`
	Reason string `json:"reason,omitempty"` // why it is in its stage, e.g. "unit failed", "awaiting review"
	// Lead is the job that says most about the item (the one Reason names when a job decides the
	// stage): a running one, else a queued one, else a failed one, else the newest.
	Lead string `json:"lead,omitempty"`
	// Number is the pull request number; 0 for a branch.
	Number     int        `json:"number,omitempty"`
	Title      string     `json:"title"`
	Author     string     `json:"author,omitempty"` // the PR's author, else the newest job's token
	URL        string     `json:"url,omitempty"`    // the PR, or the branch on the repository host
	Branch     string     `json:"branch"`
	Base       string     `json:"base,omitempty"`
	HeadSHA    string     `json:"head_sha"`
	State      string     `json:"state,omitempty"` // the PR's state
	Labels     []string   `json:"labels,omitempty"`
	Review     string     `json:"review,omitempty"`
	Reviewers  []string   `json:"reviewers,omitempty"`
	Checks     *Checks    `json:"checks,omitempty"`
	Jobs       []WorkJob  `json:"jobs"` // the latest job of each scope on the head commit
	Agent      *WorkAgent `json:"agent,omitempty"`
	MergedAt   *time.Time `json:"merged_at,omitempty"`
	ReleasedIn string     `json:"released_in,omitempty"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

// WorkStage is one stage with its items, most recently updated first.
type WorkStage struct {
	Stage string     `json:"stage"`
	Items []WorkItem `json:"items"`
	Total int        `json:"total"` // how many items the stage has, also those limit left out
}

// VCSStatus is the state of a project's VCS sync.
type VCSStatus struct {
	Configured bool   `json:"configured"` // the project has vcs
	Connected  bool   `json:"connected"`  // a token is readable and the last sync worked
	Provider   string `json:"provider,omitempty"`
	Repo       string `json:"repo,omitempty"`
	// Detail says what is wrong when not connected, e.g. "no github_token_file in serve.yaml",
	// and Next what to do about it.
	Detail   string     `json:"detail,omitempty"`
	Next     string     `json:"next,omitempty"`
	SyncedAt *time.Time `json:"synced_at,omitempty"` // the last successful sync of open pull requests
	// StatusesOnly: check runs are not readable with this token; only commit statuses count.
	StatusesOnly bool `json:"statuses_only,omitempty"`
	// RateLimitedUntil is set while the sync waits for the host's rate limit to reset.
	RateLimitedUntil *time.Time `json:"rate_limited_until,omitempty"`
	// Truncated: the repository has more open (or recently closed) pull requests than the sync
	// reads (10 pages of 100); the most recently updated are shown.
	Truncated bool `json:"truncated,omitempty"`
}

// Work is what work.list returns.
type Work struct {
	Project string      `json:"project"`
	Status  VCSStatus   `json:"status"`
	Stages  []WorkStage `json:"stages"` // every stage of Stages, in order, empty ones included
}

// ReleasePR is release-please's open release pull request.
type ReleasePR struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	URL     string `json:"url"`
	State   string `json:"state"`
	Version string `json:"version,omitempty"` // from its title
	Checks  string `json:"checks,omitempty"`
}

// Change is a merged pull request or a commit waiting for (or in) a release.
type Change struct {
	Type     string `json:"type"` // conventional type: feat, fix, ..., or "" when the subject has none
	Breaking bool   `json:"breaking,omitempty"`
	Number   int    `json:"number,omitempty"` // pull request number, 0 for a commit
	SHA      string `json:"sha,omitempty"`
	Title    string `json:"title"`
	Author   string `json:"author,omitempty"`
	URL      string `json:"url,omitempty"`
}

// ReleaseState is what the sync stores about a project's releases.
type ReleaseState struct {
	LatestTag string     `json:"latest_tag,omitempty"`
	Current   string     `json:"current,omitempty"` // the latest tag's version
	ReleasePR *ReleasePR `json:"release_pr,omitempty"`
	// Commits are those on the default branch after the latest tag (all of its history when no
	// tag matches), oldest first, at most ReleaseCommitsMax.
	Commits []Change `json:"commits,omitempty"`
	Capped  bool     `json:"capped,omitempty"` // more commits than ReleaseCommitsMax
}

// ReleaseCommitsMax caps the commits a release reads.
const ReleaseCommitsMax = 250

// ReleaseGroup is the changes waiting for a release, by conventional type.
type ReleaseGroup struct {
	Feat  []Change `json:"feat"`
	Fix   []Change `json:"fix"`
	Other []Change `json:"other"`
}

// Released is a release tag with the pull requests it shipped (within the sync window).
type Released struct {
	Tag string   `json:"tag"`
	PRs []Change `json:"prs"`
}

// NextRelease is what releases.next returns.
type NextRelease struct {
	Project    string `json:"project"`
	Convention string `json:"convention"`
	LatestTag  string `json:"latest_tag,omitempty"`
	Current    string `json:"current,omitempty"` // the latest tag's version
	// Next is the next version: the release PR's (release-please) or the one the waiting
	// changes lead to (conventional-commits); "" when unknown or nothing calls for a release.
	Next string `json:"next,omitempty"`
	// NextAtLeast: more commits wait than were read (Capped), so Next is a lower bound: the
	// unread ones may call for a bigger bump (conventional-commits).
	NextAtLeast bool `json:"next_at_least,omitempty"`
	// NextNote says why Next is empty: "nothing to release", "no release PR open" or "tags only".
	NextNote  string     `json:"next_note,omitempty"`
	ReleasePR *ReleasePR `json:"release_pr,omitempty"`
	// Waiting is what the next release would ship: merged pull requests not yet released, and
	// commits after the latest tag that came from no listed pull request.
	Waiting  ReleaseGroup `json:"waiting"`
	Capped   bool         `json:"capped,omitempty"`
	Released []Released   `json:"released"` // recent release tags, newest first
	Status   VCSStatus    `json:"status"`
}

// WorkProject is the project work.list and releases.next use when none is named: the first
// with vcs, else the first.
func WorkProject(ps []Project) (Project, bool) {
	for _, p := range ps {
		if p.Spec.VCS != nil {
			return p, true
		}
	}
	if len(ps) == 0 {
		return Project{}, false
	}
	return ps[0], true
}

// EvWorkUpdated is emitted when a sync changed a project's stored pull requests or release
// state; data carries "prs" (how many changed) and "release" (whether the release state did).
const EvWorkUpdated = "work.updated"
