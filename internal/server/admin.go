package server

import (
	"net/http"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

func (s *Server) handlers() map[string]handler {
	h := map[string]handler{
		"health":               s.health,
		"install.script":       s.installScript,
		"downloads.get":        s.downloadsGet,
		"schema":               s.schema,
		"doctor":               s.doctor,
		"jobs.submit":          s.submit,
		"jobs.list":            s.jobsList,
		"jobs.get":             s.jobsGet,
		"jobs.wait":            s.jobsWait,
		"jobs.cancel":          s.jobsCancel,
		"jobs.cancel_matching": s.jobsCancelMatching,
		"jobs.withdraw":        s.jobsWithdraw,
		"jobs.prioritize":      s.jobsPrioritize,
		"logs.get":             s.logsGet,
		"outputs.get":          s.outputsGet,
		"git.negotiate":        s.gitNegotiate,
		"git.upload":           s.gitUpload,
		"machines.list":        s.machinesList,
		"machines.invite":      s.machinesInvite,
		"machines.join":        s.machinesJoin,
		"machines.remove":      s.machinesRemove,
		"machine.self":         s.machineSelf,
		"machine.lease":        s.lease,
		"machine.log":          s.machineLog,
		"machine.bundle":       s.machineBundle,
		"machine.report":       s.machineReport,
		"projects.list":        s.projectsList,
		"projects.get":         s.projectsGet,
		"projects.apply":       s.projectsApply,
		"projects.history":     s.projectsHistory,
		"projects.rollback":    s.projectsRollback,
		"settings.get":         s.settingsGet,
		"settings.put":         s.settingsPut,
		"tokens.create":        s.tokensCreate,
		"tokens.list":          s.tokensList,
		"tokens.revoke":        s.tokensRevoke,
		"events.watch":         s.eventsWatch,
		"events.list":          s.eventsList,
		"usage.report":         s.usageReport,
		"profiles.list":        s.profilesList,
	}
	for name, state := range machineStates {
		h[name] = s.machineState(state)
	}
	return h
}

func (s *Server) health(c *call) (any, error) {
	c.w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	c.w.Write([]byte("ok\n"))
	return written, nil
}

type schemaOp struct {
	Name    string `json:"name"`
	Method  string `json:"method"`
	Path    string `json:"path"`
	Scope   string `json:"scope"`
	Summary string `json:"summary"`
	MCP     bool   `json:"mcp"`
}

func (s *Server) schema(c *call) (any, error) {
	ops := make([]schemaOp, 0, len(api.Ops))
	for _, o := range api.Ops {
		ops = append(ops, schemaOp{o.Name, o.Method, o.Path, o.Scope, o.Summary, o.MCP})
	}
	return map[string]any{"ops": ops, "event_types": api.EventTypes, "error_codes": api.ErrorCodes}, nil
}

func (s *Server) gitNegotiate(c *call) (any, error) {
	var req api.NegotiateRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	if err := validCommit(req.Commit); err != nil {
		return nil, err
	}
	project := c.r.PathValue("project")
	if _, err := s.store.Project(c.r.Context(), c.org(), project); err != nil {
		return nil, err
	}
	return s.relay.Negotiate(c.r.Context(), c.org(), project, req.Commit)
}

func (s *Server) gitUpload(c *call) (any, error) {
	project := c.r.PathValue("project")
	if _, err := s.store.Project(c.r.Context(), c.org(), project); err != nil {
		return nil, err
	}
	// The slot covers reading the body too: that is where the disk and time go.
	release, err := s.gitSlot(c.r.Context(), s.uploadWait)
	if err != nil {
		return nil, err
	}
	defer release()
	commits, err := s.relay.Upload(c.r.Context(), c.org(), project, http.MaxBytesReader(c.w, c.r.Body, maxBundle))
	if err != nil {
		return nil, err
	}
	return api.UploadResult{Commits: emptyIfNil(commits)}, nil
}

func (s *Server) projectsList(c *call) (any, error) { return s.store.Projects(c.r.Context(), c.org()) }

func (s *Server) projectsGet(c *call) (any, error) {
	return s.store.Project(c.r.Context(), c.org(), c.r.PathValue("project"))
}

func (s *Server) projectsHistory(c *call) (any, error) {
	return s.store.ProjectHistory(c.r.Context(), c.org(), c.r.PathValue("project"))
}

func (s *Server) projectsApply(c *call) (any, error) {
	var req api.ApplyRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	name := c.r.PathValue("project")
	if req.Spec.Project == "" {
		req.Spec.Project = name
	}
	if req.Spec.Project != name {
		return nil, api.E(api.CodeBadRequest, "", "spec.project %q does not match the path's project %q", req.Spec.Project, name)
	}
	return s.store.ApplyProject(c.r.Context(), c.org(), req.Spec, req.DryRun, c.p.Name)
}

func (s *Server) projectsRollback(c *call) (any, error) {
	var req api.RollbackRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	return s.store.RollbackProject(c.r.Context(), c.org(), c.r.PathValue("project"), req.Version, c.p.Name)
}

func (s *Server) settingsGet(c *call) (any, error) { return s.store.Settings(c.r.Context(), c.org()) }

func (s *Server) settingsPut(c *call) (any, error) {
	var in api.Settings
	if err := decode(c, &in, maxJSON); err != nil {
		return nil, err
	}
	return s.store.PutSettings(c.r.Context(), c.org(), in, c.p.Name)
}

func (s *Server) tokensCreate(c *call) (any, error) {
	var req api.TokenRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	secret := newSecret("plt_")
	tok, err := s.store.CreateToken(c.r.Context(), c.org(), req.Name, req.Scopes, hashSecret(secret), c.p.Name)
	if err != nil {
		return nil, err
	}
	tok.Secret = secret
	return tok, nil
}

func (s *Server) tokensList(c *call) (any, error) { return s.store.ListTokens(c.r.Context(), c.org()) }

func (s *Server) tokensRevoke(c *call) (any, error) {
	return nil, s.store.RevokeToken(c.r.Context(), c.org(), c.r.PathValue("name"), c.p.Name)
}

func (s *Server) eventsList(c *call) (any, error) {
	since, err := queryInt(c, "since", 0)
	if err != nil {
		return nil, err
	}
	limit, err := queryInt(c, "limit", 100)
	if err != nil {
		return nil, err
	}
	return s.store.Events(c.r.Context(), c.org(), since, list(c, "types"), int(min(max(limit, 1), 1000)))
}

func (s *Server) usageReport(c *call) (any, error) {
	until := time.Now()
	from := until.Add(-30 * 24 * time.Hour)
	if v := c.r.URL.Query().Get("from"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return nil, api.E(api.CodeBadRequest, "", "from=%q is not RFC 3339 (e.g. 2026-01-01T00:00:00Z)", v)
		}
		from = t
	}
	return s.store.Usage(c.r.Context(), c.org(), from, until)
}

func (s *Server) profilesList(c *call) (any, error) {
	return s.store.Profiles(c.r.Context(), c.org(), c.r.URL.Query().Get("project"))
}
