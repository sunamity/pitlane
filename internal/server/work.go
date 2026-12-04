package server

import (
	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/vcs"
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
	p, ok := api.WorkProject(ps)
	if !ok {
		return api.Project{}, api.E(api.CodeUnknownProject, "projects.apply", "there are no projects yet")
	}
	return p, nil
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
	if v := p.Spec.VCS; v != nil {
		s.vcs.Kick(p.Name)
		for _, st := range stages {
			for i := range st.Items {
				if it := &st.Items[i]; it.Number == 0 && it.URL == "" {
					it.URL = vcs.BranchURL(s.opts.GitHubAPIURL, v.Repo, it.Branch)
				}
			}
		}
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
	var spec api.VCSSpec
	var rs api.ReleaseState
	var prs []api.PullRequest
	if p.Spec.VCS != nil {
		spec = *p.Spec.VCS
		if rs, err = s.store.ReleaseState(ctx, org, p.Name, spec.Repo); err != nil {
			return nil, err
		}
		if prs, err = s.store.PullRequests(ctx, org, p.Name, spec.Repo); err != nil {
			return nil, err
		}
	}
	r := vcs.NextRelease(spec, rs, prs)
	r.Project, r.Status = p.Name, s.vcs.Status(p)
	return r, nil
}
