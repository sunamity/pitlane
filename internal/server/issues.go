package server

import (
	"context"
	"net/url"
	"strconv"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// Issues (architecture, "Issues"). Every operation, writes included, is for callers at or above
// the project's issues.expose (default submit): a caller writes only what it may read back.

// issuesVisible reports whether the caller may read a project's issues.
func issuesVisible(c *call, p api.Project) bool {
	return api.ScopeAllows(c.p.Scopes, p.Spec.IssuesExpose())
}

// issuesHidden is forbidden unless issuesVisible.
func issuesHidden(c *call, p api.Project) error {
	if issuesVisible(c, p) {
		return nil
	}
	scope := p.Spec.IssuesExpose()
	next := "use a token with " + scope + " scope"
	if api.ScopeAllows(c.p.Scopes, api.ScopeRead) && !api.ScopeAllows(c.p.Scopes, api.ScopeSubmit) {
		next = "ask an admin to set issues.expose: read in project " + p.Name
	}
	return api.E(api.CodeForbidden, next, "the issues of project %s are visible to %s and above; %s has %s", p.Name, scope, c.p.Name, strings.Join(c.p.Scopes, ","))
}

// issueProject reads the project of a /v1/projects/{project}/issues path, if the caller may see
// its issues. A caller that may not is told so (forbidden): every caller of these operations may
// read the projects, so naming one reveals nothing.
func (s *Server) issueProject(c *call) (api.Project, error) {
	p, err := s.store.Project(c.r.Context(), c.org(), c.r.PathValue("project"))
	if err != nil {
		return p, err
	}
	return p, issuesHidden(c, p)
}

// issueOf reads the project and number of a /v1/issues/{key} path, if the caller may see its
// issues. An issue the caller may not see is not_found like one that does not exist: a key must
// not tell which project it belongs to.
func (s *Server) issueOf(c *call) (api.Project, int, error) {
	id := c.r.PathValue("key")
	key, n, err := api.ParseIssueID(id)
	if err != nil {
		return api.Project{}, 0, err
	}
	project, err := s.store.IssueProject(c.r.Context(), c.org(), key)
	if api.IsCode(err, api.CodeNotFound) {
		return api.Project{}, 0, issueNotFound(id)
	}
	if err != nil {
		return api.Project{}, 0, err
	}
	p, err := s.store.Project(c.r.Context(), c.org(), project)
	if err != nil {
		return p, 0, err
	}
	if !issuesVisible(c, p) {
		return p, 0, issueNotFound(id)
	}
	return p, n, nil
}

func issueNotFound(id string) error {
	return api.E(api.CodeNotFound, "issues.list", "issue %s not found", id)
}

// activityPage reads issues.get's before and activity_limit.
func activityPage(c *call) (store.ActivityPage, error) {
	before, err := queryInt(c, "before", 0)
	if err != nil {
		return store.ActivityPage{}, err
	}
	limit, err := queryInt(c, "activity_limit", 0)
	return store.ActivityPage{Before: int(before), Limit: int(limit)}, err
}

// assigneeArg resolves an assignee argument: "me" is the caller's agent session when the request's
// agent labels name one, else the caller's name; "none" or "" nobody; anything else a person.
func assigneeArg(c *call, v string, labels map[string]string) *api.Assignee {
	switch v = strings.TrimSpace(v); v {
	case "", "none":
		return nil
	case "me":
		if ag := agentOf(labels); ag != nil {
			return &api.Assignee{Kind: api.AssignAgent, Agent: ag.Agent, Session: ag.Session, SessionTitle: ag.SessionTitle, Link: ag.Link}
		}
		return &api.Assignee{Kind: api.AssignPerson, Name: c.p.Name}
	}
	return &api.Assignee{Kind: api.AssignPerson, Name: v}
}

func (s *Server) issuesList(c *call) (any, error) {
	ctx, org, q := c.r.Context(), c.org(), c.r.URL.Query()
	statuses, err := store.IssueStatuses(q.Get("status"))
	if err != nil {
		return nil, err
	}
	priorities, err := store.IssuePriorities(q.Get("priority"))
	if err != nil {
		return nil, err
	}
	limit, err := queryInt(c, "limit", api.IssuesPageDefault)
	if err != nil {
		return nil, err
	}
	f := store.IssueFilter{Projects: []string{}, Statuses: statuses, Priorities: priorities, Labels: list(c, "label"),
		Assignee: strings.TrimSpace(q.Get("assignee")), Q: q.Get("q"), Deps: strings.TrimSpace(q.Get("deps")), Limit: int(limit)}
	if f.Assignee == "me" {
		f.Assignee = c.p.Name
	}
	if v := q.Get("cursor"); v != "" {
		cur, err := store.ParseIssueCursor(v)
		if err != nil {
			return nil, err
		}
		f.Cursor = &cur
	}
	if f.Projects, err = s.listedIssueProjects(c); err != nil {
		return nil, err
	}
	return s.store.Issues(ctx, org, f)
}

// listedIssueProjects is the projects a list of issues covers: the one ?project= names (forbidden
// when the caller may not read its issues), else every project whose issues the caller may read.
func (s *Server) listedIssueProjects(c *call) ([]string, error) {
	ctx, org := c.r.Context(), c.org()
	if name := c.r.URL.Query().Get("project"); name != "" {
		p, err := s.store.Project(ctx, org, name)
		if err != nil {
			return nil, err
		}
		return []string{p.Name}, issuesHidden(c, p)
	}
	ps, err := s.store.Projects(ctx, org)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, p := range ps {
		if issuesVisible(c, p) {
			out = append(out, p.Name)
		}
	}
	return out, nil
}

// issuesFacets counts the labels and assignees of the issues issues.list would list.
func (s *Server) issuesFacets(c *call) (any, error) {
	statuses, err := store.IssueStatuses(c.r.URL.Query().Get("status"))
	if err != nil {
		return nil, err
	}
	projects, err := s.listedIssueProjects(c)
	if err != nil {
		return nil, err
	}
	return s.store.IssueFacets(c.r.Context(), c.org(), projects, statuses)
}

func (s *Server) issuesGet(c *call) (any, error) {
	p, n, err := s.issueOf(c)
	if err != nil {
		return nil, err
	}
	page, err := activityPage(c)
	if err != nil {
		return nil, err
	}
	return s.store.Issue(c.r.Context(), c.org(), p.Name, n, page)
}

func (s *Server) issuesGetNumber(c *call) (any, error) {
	p, err := s.issueProject(c)
	if err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(c.r.PathValue("number"))
	if err != nil || n <= 0 {
		return nil, api.E(api.CodeBadRequest, "issues.list", "issue number %q is not a positive number", c.r.PathValue("number"))
	}
	page, err := activityPage(c)
	if err != nil {
		return nil, err
	}
	return s.store.Issue(c.r.Context(), c.org(), p.Name, n, page)
}

func (s *Server) issuesCreate(c *call) (any, error) {
	p, err := s.issueProject(c)
	if err != nil {
		return nil, err
	}
	var req api.IssueCreate
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	return s.store.CreateIssue(c.r.Context(), c.org(), store.IssueInput{Project: p.Name, Title: req.Title, Body: req.Body, Status: req.Status,
		Priority: req.Priority, Labels: req.Labels, Assignee: assigneeArg(c, req.Assignee, req.AgentLabels), Actor: c.p.Name})
}

func (s *Server) issuesUpdate(c *call) (any, error) {
	p, n, err := s.issueOf(c)
	if err != nil {
		return nil, err
	}
	var req api.IssueUpdate
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	ch := store.IssueChange{Title: req.Title, Body: req.Body, Status: req.Status, Priority: req.Priority, Labels: req.Labels,
		AddLabels: req.AddLabels, RemoveLabels: req.RemoveLabels, Revision: req.Revision}
	if req.Assignee != nil {
		ch.SetAssignee, ch.Assignee = true, assigneeArg(c, *req.Assignee, req.AgentLabels)
	}
	return s.store.UpdateIssue(c.r.Context(), c.org(), p.Name, n, ch, c.p.Name)
}

func (s *Server) issuesComment(c *call) (any, error) {
	p, n, err := s.issueOf(c)
	if err != nil {
		return nil, err
	}
	var req api.IssueComment
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	return s.store.CommentIssue(c.r.Context(), c.org(), p.Name, n, req.Body, c.p.Name)
}

// issuesAttach stores an attachment of an issue's body, or with comment of one of its comments,
// as approvals.attach does.
func (s *Server) issuesAttach(c *call) (any, error) {
	p, n, err := s.issueOf(c)
	if err != nil {
		return nil, err
	}
	comment := func(meta url.Values, a *api.Attachment) error {
		v := meta.Get("comment")
		if v == "" {
			return nil
		}
		seq, err := strconv.Atoi(v)
		if err != nil || seq <= 0 {
			return api.E(api.CodeBadRequest, "issues.get", "comment %q: want the seq of one of the issue's comments", v)
		}
		a.Round = seq
		return nil
	}
	return s.receiveAttachment(c, api.Attachment{Project: p.Name, Subject: api.IssueSubject(n)}, comment,
		func(ctx context.Context, a api.Attachment, lim store.AttachLimits) (api.Attachment, error) {
			return s.store.AttachIssue(ctx, c.org(), a, lim)
		})
}

func (s *Server) issuesLink(c *call) (any, error) {
	p, n, err := s.issueOf(c)
	if err != nil {
		return nil, err
	}
	var req api.IssueLinkRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	return s.store.LinkIssue(c.r.Context(), c.org(), p.Name, n, api.IssueLink{Kind: req.Kind, Ref: req.Ref, Source: api.LinkManual, By: c.p.Name})
}

func (s *Server) issuesUnlink(c *call) (any, error) {
	p, n, err := s.issueOf(c)
	if err != nil {
		return nil, err
	}
	q := c.r.URL.Query()
	return nil, s.store.UnlinkIssue(c.r.Context(), c.org(), p.Name, n, q.Get("kind"), q.Get("ref"), c.p.Name)
}

// blockerOf reads the blocker an issues.block or issues.unblock names (id), if the caller may see
// its issues: one it may not is not_found, as by its id anywhere.
func (s *Server) blockerOf(c *call, id string) (string, int, error) {
	if strings.TrimSpace(id) == "" {
		return "", 0, api.E(api.CodeBadRequest, "issues.list", "name the blocking issue: issue, e.g. WEB-3")
	}
	key, n, err := api.ParseIssueID(id)
	if err != nil {
		return "", 0, err
	}
	project, err := s.store.IssueProject(c.r.Context(), c.org(), key)
	if api.IsCode(err, api.CodeNotFound) {
		return "", 0, issueNotFound(api.IssueID(key, n))
	}
	if err != nil {
		return "", 0, err
	}
	p, err := s.store.Project(c.r.Context(), c.org(), project)
	if err != nil {
		return "", 0, err
	}
	if !issuesVisible(c, p) {
		return "", 0, issueNotFound(api.IssueID(key, n))
	}
	return p.Name, n, nil
}

func (s *Server) issuesBlock(c *call) (any, error) {
	p, n, err := s.issueOf(c)
	if err != nil {
		return nil, err
	}
	var req api.IssueBlockRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	bp, bn, err := s.blockerOf(c, req.Issue)
	if err != nil {
		return nil, err
	}
	return s.store.BlockIssue(c.r.Context(), c.org(), p.Name, n, bp, bn, c.p.Name)
}

func (s *Server) issuesUnblock(c *call) (any, error) {
	p, n, err := s.issueOf(c)
	if err != nil {
		return nil, err
	}
	bp, bn, err := s.blockerOf(c, c.r.URL.Query().Get("issue"))
	if err != nil {
		return nil, err
	}
	return s.store.UnblockIssue(c.r.Context(), c.org(), p.Name, n, bp, bn, c.p.Name)
}

func (s *Server) issuesImport(c *call) (any, error) {
	p, err := s.store.Project(c.r.Context(), c.org(), c.r.PathValue("project"))
	if err != nil {
		return nil, err
	}
	var req api.IssueImport
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	return s.store.ImportIssue(c.r.Context(), c.org(), p.Name, req, c.p.Name)
}

// linkSubmittedJob links a job submitted with the label issue=<KEY-N> (id) to that issue of the
// job's project (source auto), when the caller may write the project's issues. Best-effort: the
// label may mean something else to whoever set it, and the job is queued either way.
func (s *Server) linkSubmittedJob(ctx context.Context, c *call, project, ref, id string) {
	if id == "" {
		return
	}
	key, n, err := api.ParseIssueID(id)
	if err != nil {
		return
	}
	issueProject, err := s.store.IssueProject(ctx, c.org(), key)
	if err != nil || issueProject != project {
		return
	}
	p, err := s.store.Project(ctx, c.org(), project)
	if err != nil || !issuesVisible(c, p) {
		return
	}
	if _, err := s.store.LinkIssue(ctx, c.org(), project, n, api.IssueLink{Kind: api.LinkJob, Ref: ref, Source: api.LinkAuto, By: c.p.Name}); err != nil &&
		!api.IsCode(err, api.CodeNotFound) {
		s.log.Warn("issues: linking a submitted job", "job", ref, "issue", id, "err", err)
	}
}
