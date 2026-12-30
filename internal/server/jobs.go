package server

import (
	"net/http"
	"strconv"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// maxLogChunk caps one logs.get response; clients continue from the returned size.
const maxLogChunk = 1 << 20

func (s *Server) submit(c *call) (any, error) {
	var req api.SubmitRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	if req.Project == "" || req.Scope == "" {
		return nil, api.E(api.CodeBadRequest, "projects.get", "project and scope are required")
	}
	if err := validCommit(req.Commit); err != nil {
		return nil, err
	}
	p, err := s.store.Project(c.r.Context(), c.org(), req.Project)
	if err != nil {
		return nil, err
	}
	// Seen now (and given its own ref): the retention task will not prune it before the job
	// exists. Before Has, so a prune cannot land between the check and the submit.
	if err := s.relay.Touch(c.r.Context(), c.org(), req.Project, req.Commit); err != nil {
		return nil, err
	}
	has, err := s.relay.Has(c.r.Context(), c.org(), req.Project, req.Commit)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, api.E(api.CodeCommitMissing, "git.negotiate + git.upload",
			"commit %s is not in the server's mirror of %s", req.Commit, req.Project)
	}
	// Builds are keyed from the paths of this project version. Should a new version change them
	// before the store resolves the job, it refuses the job (invalid_spec) and a resubmit works.
	images, tree, err := s.submitInputs(c.r.Context(), c.org(), p, req.Scope, req.Commit)
	if err != nil {
		return nil, err
	}
	grant, err := s.snapshotGrant(c.r.Context(), c, p, req)
	if err != nil {
		return nil, err
	}
	if grant.Write {
		// A producer runs: the test-result cache would skip the work that fills the snapshot cache.
		req.NoCache = true
		if req.SnapshotPrime {
			never := ""
			req.DedupeKey = &never
		}
	}
	res, err := s.store.Submit(c.r.Context(), c.org(), store.Submission{Request: req, Actor: c.p.Name, Images: images, Tree: tree, Snapshot: grant})
	if err != nil {
		return nil, err
	}
	// The request's labels: a submission that joined an existing job is linked too.
	ref := res.Job.ID
	if res.Group != nil {
		ref = res.Group.ID
		if res.Group, err = s.shownGroup(c, *res.Group); err != nil {
			return nil, err
		}
	}
	s.linkSubmittedJob(c.r.Context(), c, req.Project, ref, req.Labels[api.LabelIssue])
	return res, nil
}

func (s *Server) jobsList(c *call) (any, error) {
	labels, err := labelsParam(c)
	if err != nil {
		return nil, err
	}
	limit, err := queryInt(c, "limit", 100)
	if err != nil {
		return nil, err
	}
	before, err := queryInt(c, "before", 0)
	if err != nil {
		return nil, err
	}
	brief, _ := strconv.ParseBool(c.r.URL.Query().Get("brief"))
	jobs, err := s.store.Jobs(c.r.Context(), c.org(), api.JobFilter{States: list(c, "state"), Project: c.r.URL.Query().Get("project"),
		Labels: labels, Limit: int(min(limit, 1000)), Before: before})
	if err != nil {
		return nil, err
	}
	if err := s.store.Annotate(c.r.Context(), c.org(), jobs); err != nil {
		return nil, err
	}
	if !api.SeesSecrets(c.p.Scopes) {
		for i := range jobs {
			jobs[i] = api.RedactJob(jobs[i])
		}
	}
	if brief {
		for i := range jobs {
			jobs[i] = api.ListedJob(jobs[i])
		}
	}
	return jobs, nil
}

func (s *Server) jobsGet(c *call) (any, error) {
	return s.shownJob(c, c.r.PathValue("id"))
}

// shownJob reads a job and adds the scheduler's view of it, as jobs.get shows it, with env
// values redacted for a read-only caller.
func (s *Server) shownJob(c *call, id string) (api.Job, error) {
	j, err := s.store.Job(c.r.Context(), c.org(), id)
	if err != nil {
		return j, err
	}
	js := []api.Job{j}
	if err := s.store.Annotate(c.r.Context(), c.org(), js); err != nil {
		return api.Job{}, err
	}
	if !api.SeesSecrets(c.p.Scopes) {
		return api.RedactJob(js[0]), nil
	}
	return js[0], nil
}

// sinceHours reads hours (default 24, 1 to 168) as the start of a window ending now.
func (s *Server) sinceHours(c *call) (time.Time, error) {
	hours, err := queryInt(c, "hours", 24)
	return s.now().Add(-time.Duration(min(max(hours, 1), 168)) * time.Hour), err
}

func (s *Server) agentsList(c *call) (any, error) {
	since, err := s.sinceHours(c)
	if err != nil {
		return nil, err
	}
	return s.store.Agents(c.r.Context(), c.org(), since)
}

func (s *Server) jobsStats(c *call) (any, error) {
	labels, err := labelsParam(c)
	if err != nil {
		return nil, err
	}
	since, err := s.sinceHours(c)
	if err != nil {
		return nil, err
	}
	return s.store.JobStats(c.r.Context(), c.org(), api.JobFilter{Project: c.r.URL.Query().Get("project"), Labels: labels}, since)
}

func (s *Server) jobsWait(c *call) (any, error) {
	wait, err := waitParam(c)
	if err != nil {
		return nil, err
	}
	id := c.r.PathValue("id")
	err = s.poll(c.r.Context(), wait, func() (bool, error) {
		state, err := s.store.JobState(c.r.Context(), c.org(), id)
		return api.Final(state), err
	})
	if err != nil {
		return nil, err
	}
	return s.shownJob(c, id)
}

func (s *Server) jobsCancel(c *call) (any, error) {
	var req api.CancelRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	ownerOnly := !api.ScopeAllows(c.p.Scopes, api.ScopeOperate)
	return s.store.Cancel(c.r.Context(), c.org(), c.r.PathValue("id"), req.Reason, c.p.Name, ownerOnly)
}

func (s *Server) jobsCancelMatching(c *call) (any, error) {
	var req api.CancelRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	if req.Filter == nil || (len(req.Filter.Labels) == 0 && req.Filter.Project == "" && len(req.Filter.States) == 0) {
		return nil, api.E(api.CodeBadRequest, `pass a filter, e.g. {"filter":{"labels":{"branch":"x"}}}`, "refusing to cancel every job without a filter")
	}
	return s.store.CancelMatching(c.r.Context(), c.org(), *req.Filter, req.Reason, c.p.Name)
}

func (s *Server) jobsWithdraw(c *call) (any, error) {
	id := c.r.PathValue("id")
	j, err := s.store.Job(c.r.Context(), c.org(), id)
	if err != nil {
		return nil, err
	}
	if !api.SameSubmitter(j.SubmittedBy, c.p.Name) && !api.ScopeAllows(c.p.Scopes, api.ScopeOperate) {
		return nil, api.E(api.CodeForbidden, "ask a token with operate scope", "job %s was submitted by %s", id, j.SubmittedBy)
	}
	return s.store.Withdraw(c.r.Context(), c.org(), id, c.p.Name)
}

func (s *Server) jobsPrioritize(c *call) (any, error) {
	return s.store.Prioritize(c.r.Context(), c.org(), c.r.PathValue("id"), c.p.Name)
}

// logsGet returns log bytes from offset. It long-polls until there are bytes past offset, the job
// is final, or its state differs from the optional `state` parameter.
func (s *Server) logsGet(c *call) (any, error) {
	offset, err := queryInt(c, "offset", 0)
	if err != nil {
		return nil, err
	}
	wait, err := waitParam(c)
	if err != nil {
		return nil, err
	}
	known := c.r.URL.Query().Get("state")
	var (
		data []byte
		job  api.Job
		size int64
	)
	err = s.poll(c.r.Context(), wait, func() (bool, error) {
		var err error
		data, job, size, err = s.store.ReadLog(c.r.Context(), c.org(), c.r.PathValue("id"), offset, maxLogChunk)
		return len(data) > 0 || api.Final(job.State) || (known != "" && known != job.State), err
	})
	if err != nil {
		return nil, err
	}
	h := c.w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set(api.HeaderState, job.State)
	h.Set(api.HeaderAttempt, strconv.Itoa(job.Attempt))
	h.Set(api.HeaderMachine, job.Machine)
	h.Set(api.HeaderLogSize, strconv.FormatInt(size, 10))
	h.Set("Content-Length", strconv.Itoa(len(data)))
	c.w.WriteHeader(http.StatusOK)
	c.w.Write(data)
	return written, nil
}

func (s *Server) outputsGet(c *call) (any, error) {
	return s.store.Outputs(c.r.Context(), c.org(), c.r.PathValue("id"))
}

// shownGroup adds the scheduler's view to a group's shard jobs, with env values redacted for a
// read-only caller.
func (s *Server) shownGroup(c *call, g api.Group) (*api.Group, error) {
	if err := s.store.Annotate(c.r.Context(), c.org(), g.Jobs); err != nil {
		return nil, err
	}
	if !api.SeesSecrets(c.p.Scopes) {
		for i := range g.Jobs {
			g.Jobs[i] = api.RedactJob(g.Jobs[i])
		}
	}
	return &g, nil
}

func (s *Server) groupsList(c *call) (any, error) {
	labels, err := labelsParam(c)
	if err != nil {
		return nil, err
	}
	limit, err := queryInt(c, "limit", 100)
	if err != nil {
		return nil, err
	}
	groups, err := s.store.Groups(c.r.Context(), c.org(), api.JobFilter{States: list(c, "state"), Project: c.r.URL.Query().Get("project"),
		Labels: labels, Limit: int(min(limit, 1000))})
	if err != nil {
		return nil, err
	}
	for i := range groups {
		g, err := s.shownGroup(c, groups[i])
		if err != nil {
			return nil, err
		}
		groups[i] = *g
	}
	return groups, nil
}

func (s *Server) groupsGet(c *call) (any, error) {
	g, err := s.store.Group(c.r.Context(), c.org(), c.r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	return s.shownGroup(c, g)
}

func (s *Server) groupsWait(c *call) (any, error) {
	wait, err := waitParam(c)
	if err != nil {
		return nil, err
	}
	id := c.r.PathValue("id")
	err = s.poll(c.r.Context(), wait, func() (bool, error) {
		state, err := s.store.GroupState(c.r.Context(), c.org(), id)
		return api.Final(state), err
	})
	if err != nil {
		return nil, err
	}
	return s.groupsGet(c)
}

func (s *Server) groupsCancel(c *call) (any, error) {
	var req api.CancelRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	ownerOnly := !api.ScopeAllows(c.p.Scopes, api.ScopeOperate)
	return s.store.CancelGroup(c.r.Context(), c.org(), c.r.PathValue("id"), req.Reason, c.p.Name, ownerOnly)
}

func (s *Server) groupsRetry(c *call) (any, error) {
	var req api.RetryRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	id := c.r.PathValue("id")
	g, err := s.store.Group(c.r.Context(), c.org(), id)
	if err != nil {
		return nil, err
	}
	if !api.SameSubmitter(g.SubmittedBy, c.p.Name) && !api.ScopeAllows(c.p.Scopes, api.ScopeOperate) {
		return nil, api.E(api.CodeForbidden, "ask a token with operate scope", "group %s was submitted by %s", id, g.SubmittedBy)
	}
	g, err = s.store.RetryGroup(c.r.Context(), c.org(), id, req.Shard, c.p.Name)
	if err != nil {
		return nil, err
	}
	return s.shownGroup(c, g)
}
