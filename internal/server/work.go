package server

import (
	"slices"
	"strings"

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
	// The default is among the projects this caller may see.
	if visible := slices.DeleteFunc(slices.Clone(ps), func(p api.Project) bool { return !workVisible(c, p) }); len(visible) > 0 {
		ps = visible
	}
	p, ok := api.WorkProject(ps)
	if !ok {
		return api.Project{}, api.E(api.CodeUnknownProject, "projects.apply", "there are no projects yet")
	}
	return p, nil
}

// workHidden refuses a caller below the project's vcs.expose scope (default operate): the
// pull requests of a private repository are not for every read login. A project without vcs
// shows only Pitlane's own jobs, which read sees anyway.
func workHidden(c *call, p api.Project) error {
	if workVisible(c, p) {
		return nil
	}
	scope := p.Spec.VCS.ExposeScope()
	return api.E(api.CodeForbidden, "ask an admin to set vcs.expose: read in project "+p.Name,
		"the pull requests of project %s are visible to %s and above; %s has %s", p.Name, scope, c.p.Name, strings.Join(c.p.Scopes, ","))
}

func workVisible(c *call, p api.Project) bool {
	return p.Spec.VCS == nil || api.ScopeAllows(c.p.Scopes, p.Spec.VCS.ExposeScope())
}

// workList is work.list: the project's pull requests and branches by stage. Reading it asks the
// sync for fresh data (at most every few seconds); work.updated says when it has landed.
func (s *Server) workList(c *call) (any, error) {
	p, err := s.workProject(c, c.r.URL.Query().Get("project"))
	if err != nil {
		return nil, err
	}
	if err := workHidden(c, p); err != nil {
		return nil, err
	}
	limit, err := queryInt(c, "limit", 0)
	if err != nil {
		return nil, err
	}
	stages, err := s.store.Work(c.r.Context(), c.org(), p)
	if err != nil {
		return nil, err
	}
	for i := range stages {
		st := &stages[i]
		if st.Total = len(st.Items); limit > 0 && int64(st.Total) > limit {
			st.Items = st.Items[:limit]
		}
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
	if err := workHidden(c, p); err != nil {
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
