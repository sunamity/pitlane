package server

import (
	"slices"

	"github.com/sunamity/pitlane/internal/api"
)

// jobsRetry runs a finished job again: a shard at its place in its group (groups.retry of that
// shard), any other job as a copy linked to it. Submitters retry their own jobs, operate any.
func (s *Server) jobsRetry(c *call) (any, error) {
	ctx, org, id := c.r.Context(), c.org(), c.r.PathValue("id")
	j, err := s.store.Job(ctx, org, id)
	if err != nil {
		return nil, err
	}
	owner := j.SubmittedBy
	var g api.Group
	if j.Group != "" {
		// A shard is the group's: its submitter retries it, as with groups.retry.
		if g, err = s.store.Group(ctx, org, j.Group); err != nil {
			return nil, err
		}
		owner = g.SubmittedBy
	}
	if !api.SameSubmitter(owner, c.p.Name) && !api.ScopeAllows(c.p.Scopes, api.ScopeOperate) {
		return nil, api.E(api.CodeForbidden, "ask a token with operate scope", "job %s was submitted by %s", id, owner)
	}
	var nid string
	if j.Group == "" {
		n, err := s.store.RetryJob(ctx, org, id, c.p.Name)
		if err != nil {
			return nil, err
		}
		nid = n.ID
	} else {
		if !api.Final(j.State) {
			return nil, api.E(api.CodeConflict, "jobs.wait "+id, "job %s is %s, not finished", id, j.State)
		}
		// Only the shard's latest job: an older one was retried already.
		if i := slices.IndexFunc(g.Jobs, func(x api.Job) bool { return x.Shard == j.Shard }); i >= 0 && g.Jobs[i].ID != id {
			return nil, api.E(api.CodeConflict, "jobs.retry "+g.Jobs[i].ID, "shard %d of %s was run again as %s: retry that job", j.Shard, j.Group, g.Jobs[i].ID)
		}
		g, err := s.store.RetryGroup(ctx, org, j.Group, j.Shard, c.p.Name)
		if err != nil {
			return nil, err
		}
		for _, x := range g.Jobs { // the shard's latest job is the one just queued
			if x.Shard == j.Shard {
				nid = x.ID
			}
		}
	}
	return s.shownJob(c, nid)
}
