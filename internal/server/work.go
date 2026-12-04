package server

import (
	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// workProject is the project a work.list call names, else the first with vcs, else the first.
func (s *Server) workProject(c *call, name string) (api.Project, error) {
	ctx, org := c.r.Context(), c.org()
	if name != "" {
		return s.store.Project(ctx, org, name)
	}
	ps, err := s.store.Projects(ctx, org)
	if err != nil {
		return api.Project{}, err
	}
	if len(ps) == 0 {
		return api.Project{}, api.E(api.CodeUnknownProject, "projects.apply", "there are no projects yet")
	}
	for _, p := range ps {
		if p.Spec.VCS != nil {
			return p, nil
		}
	}
	return ps[0], nil
}

// workList is work.list: the project's pull requests and branches by stage. Reading it asks the
// sync for fresh data (at most every few seconds); work.updated says when it has landed.
func (s *Server) workList(c *call) (any, error) {
	p, err := s.workProject(c, c.r.URL.Query().Get("project"))
	if err != nil {
		return nil, err
	}
	stages, err := s.store.Work(c.r.Context(), c.org(), p)
	if err != nil {
		return nil, err
	}
	if p.Spec.VCS != nil {
		s.vcs.Kick(p.Name)
	}
	return api.Work{Project: p.Name, Status: s.vcs.Status(p), Stages: stages}, nil
}

// releasesNext is releases.next. A project without vcs answers with status.configured false.
func (s *Server) releasesNext(c *call) (any, error) {
	ctx, org := c.r.Context(), c.org()
	p, err := s.store.Project(ctx, org, c.r.PathValue("project"))
	if err != nil {
		return nil, err
	}
	var vcs api.VCSSpec
	var rs api.ReleaseState
	var prs []api.PullRequest
	if p.Spec.VCS != nil {
		vcs = *p.Spec.VCS
		if rs, _, err = s.store.ReleaseState(ctx, org, p.Name, vcs.Repo); err != nil {
			return nil, err
		}
		if prs, err = s.store.PullRequests(ctx, org, p.Name, vcs.Repo); err != nil {
			return nil, err
		}
	}
	r := store.NextRelease(vcs, rs, prs)
	r.Project, r.Status = p.Name, s.vcs.Status(p)
	return r, nil
}
