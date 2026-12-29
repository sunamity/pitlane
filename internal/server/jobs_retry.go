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
	if !api.SameSubmitter(j.SubmittedBy, c.p.Name) && !api.ScopeAllows(c.p.Scopes, api.ScopeOperate) {
		return nil, api.E(api.CodeForbidden, "ask a token with operate scope", "job %s was submitted by %s", id, j.SubmittedBy)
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
		g, err := s.store.RetryGroup(ctx, org, j.Group, j.Shard, c.p.Name)
		if err != nil {
			return nil, err
		}
		// The shard's newest job (jobs in seq order) is the one just queued.
		for _, x := range slices.Backward(g.Jobs) {
			if x.Shard == j.Shard {
				nid = x.ID
				break
			}
		}
	}
	return s.shownJob(c, nid)
}
