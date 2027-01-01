package server

import (
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

func (s *Server) handlers() map[string]handler {
	h := map[string]handler{
		"health":                  s.health,
		"install.script":          s.installScript,
		"downloads.get":           s.downloadsGet,
		"downloads.get_release":   s.downloadsGetRelease,
		"join.page":               s.joinPage,
		"join.file":               s.joinFile,
		"join.tailnet_key":        s.joinTailnetKey,
		"session.me":              s.sessionMe,
		"session.get":             s.sessionGet,
		"session.create":          s.sessionCreate,
		"session.delete":          s.sessionDelete,
		"schema":                  s.schema,
		"doctor":                  s.doctor,
		"jobs.submit":             s.submit,
		"jobs.list":               s.jobsList,
		"jobs.stats":              s.jobsStats,
		"agents.list":             s.agentsList,
		"jobs.get":                s.jobsGet,
		"jobs.wait":               s.jobsWait,
		"jobs.cancel":             s.jobsCancel,
		"jobs.cancel_matching":    s.jobsCancelMatching,
		"jobs.withdraw":           s.jobsWithdraw,
		"jobs.prioritize":         s.jobsPrioritize,
		"groups.list":             s.groupsList,
		"groups.get":              s.groupsGet,
		"groups.wait":             s.groupsWait,
		"groups.cancel":           s.groupsCancel,
		"groups.retry":            s.groupsRetry,
		"jobs.retry":              s.jobsRetry,
		"logs.get":                s.logsGet,
		"outputs.get":             s.outputsGet,
		"git.negotiate":           s.gitNegotiate,
		"git.upload":              s.gitUpload,
		"machines.list":           s.machinesList,
		"machines.invite":         s.machinesInvite,
		"machines.join":           s.machinesJoin,
		"machines.remove":         s.machinesRemove,
		"machines.set_budget":     s.machinesSetBudget,
		"machines.request":        s.machinesRequest,
		"machines.request_status": s.machinesRequestStatus,
		"machines.requests":       s.machinesRequests,
		"machines.approve":        s.machinesApprove,
		"machines.reject":         s.machinesReject,
		"machines.reject_source":  s.machinesRejectSource,
		"machine.self":            s.machineSelf,
		"machine.lease":           s.lease,
		"machine.stats":           s.machineStats,
		"machine.log":             s.machineLog,
		"machine.bundle":          s.machineBundle,
		"machine.report":          s.machineReport,
		"machine.image_get":       s.machineImageGet,
		"machine.image_info":      s.machineImageInfo,
		"machine.image_lease":     s.machineImageLease,
		"machine.image_release":   s.machineImageRelease,
		"machine.image_put":       s.machineImagePut,
		"machine.cache_list":      s.machineCacheList,
		"machine.cache_get":       s.machineCacheGet,
		"machine.cache_put":       s.machineCachePut,
		"caches.list":             s.cachesList,
		"machine.snapshot_list":   s.machineSnapshotList,
		"machine.snapshot_get":    s.machineSnapshotGet,
		"machine.snapshot_claim":  s.machineSnapshotClaim,
		"machine.snapshot_put":    s.machineSnapshotPut,
		"snapshots.list":          s.snapshotsList,
		"snapshots.delete":        s.snapshotsDelete,
		"images.list":             s.imagesList,
		"images.delete":           s.imagesDelete,
		"projects.list":           s.projectsList,
		"projects.get":            s.projectsGet,
		"projects.apply":          s.projectsApply,
		"projects.history":        s.projectsHistory,
		"projects.rollback":       s.projectsRollback,
		"settings.get":            s.settingsGet,
		"settings.put":            s.settingsPut,
		"tokens.create":           s.tokensCreate,
		"tokens.list":             s.tokensList,
		"tokens.revoke":           s.tokensRevoke,
		"devices.pair_start":      s.devicesPairStart,
		"devices.pair":            s.devicesPair,
		"devices.list":            s.devicesList,
		"devices.update":          s.devicesUpdate,
		"devices.revoke":          s.devicesRevoke,
		"events.watch":            s.eventsWatch,
		"events.list":             s.eventsList,
		"usage.report":            s.usageReport,
		"savings.report":          s.savingsReport,
		"savings.config_get":      s.savingsConfigGet,
		"savings.config_put":      s.savingsConfigPut,
		"cloud.config_get":        s.cloudConfigGet,
		"cloud.config_put":        s.cloudConfigPut,
		"cloud.status":            s.cloudStatus,
		"cloud.bake":              s.cloudBake,
		"cloud.warm_build":        s.cloudWarmBuild,
		"cloud.warm_delete":       s.cloudWarmDelete,
		"cloud.worker_remove":     s.cloudWorkerRemove,
		"cloud.pause":             s.cloudPause,
		"cloud.resume":            s.cloudResume,
		"profiles.list":           s.profilesList,
		"work.list":               s.workList,
		"releases.next":           s.releasesNext,
		"approvals.list":          s.approvalsList,
		"approvals.get":           s.approvalsGet,
		"approvals.request":       s.approvalsRequest,
		"approvals.withdraw":      s.approvalsWithdraw,
		"approvals.decide":        s.approvalsDecide,
		"approvals.attach":        s.approvalsAttach,
		"screens.capture":         s.screensCapture,
		"screens.queue":           s.screensQueue,
		"artifacts.get":           s.artifactsGet,
		"machine.screens_lease":   s.machineScreensLease,
		"machine.screens_bundle":  s.machineScreensBundle,
		"machine.screens_put":     s.machineScreensPut,
		"machine.screens_report":  s.machineScreensReport,
		"attachments.get":         s.attachmentsGet,
		"attachments.marked":      s.attachmentsMarked,
		"attachments.delete":      s.attachmentsDelete,
		"issues.list":             s.issuesList,
		"issues.get":              s.issuesGet,
		"issues.get_number":       s.issuesGetNumber,
		"issues.facets":           s.issuesFacets,
		"issues.create":           s.issuesCreate,
		"issues.update":           s.issuesUpdate,
		"issues.comment":          s.issuesComment,
		"issues.attach":           s.issuesAttach,
		"issues.link":             s.issuesLink,
		"issues.unlink":           s.issuesUnlink,
		"issues.block":            s.issuesBlock,
		"issues.unblock":          s.issuesUnblock,
		"issues.import":           s.issuesImport,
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
	People  bool   `json:"people,omitempty"`
}

func (s *Server) schema(c *call) (any, error) {
	ops := make([]schemaOp, 0, len(api.Ops))
	for _, o := range api.Ops {
		ops = append(ops, schemaOp{o.Name, o.Method, o.Path, o.Scope, o.Summary, o.MCP, o.People})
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

// shownProject is a project as a caller sees it: env values redacted for read-only callers.
func shownProject(c *call, p api.Project) api.Project {
	if !api.SeesSecrets(c.p.Scopes) {
		p.Spec = api.RedactSpec(p.Spec)
	}
	return p
}

func (s *Server) projectsList(c *call) (any, error) {
	ps, err := s.store.Projects(c.r.Context(), c.org())
	for i := range ps {
		ps[i] = shownProject(c, ps[i])
	}
	return ps, err
}

func (s *Server) projectsGet(c *call) (any, error) {
	p, err := s.store.Project(c.r.Context(), c.org(), c.r.PathValue("project"))
	if err != nil {
		return nil, err
	}
	return shownProject(c, p), nil
}

func (s *Server) projectsHistory(c *call) (any, error) {
	hist, err := s.store.ProjectHistory(c.r.Context(), c.org(), c.r.PathValue("project"))
	if err != nil {
		return nil, err
	}
	out := make([]api.ProjectVersion, len(hist))
	for i, p := range hist { // newest first; redacted before the YAML and the diffs are made
		p = shownProject(c, p)
		out[i] = api.ProjectVersion{Project: p, YAML: store.RenderYAML(p.Spec)}
	}
	for i := range out {
		prev := ""
		if i+1 < len(out) {
			prev = out[i+1].YAML
		}
		name := out[i].Name
		out[i].Diff = store.UnifiedDiff(fmt.Sprintf("%s@v%d", name, out[i].Version-1), fmt.Sprintf("%s@v%d", name, out[i].Version), prev, out[i].YAML)
	}
	return out, nil
}

func (s *Server) projectsApply(c *call) (any, error) {
	var req api.ApplyRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	name := c.r.PathValue("project")
	note := ""
	if req.YAML != "" {
		spec, limits, err := store.ParseSpec([]byte(req.YAML))
		if err != nil {
			return nil, err
		}
		if len(limits) > 0 {
			note = "`limits` is a server setting and was not applied with the project; set class limits in settings.put"
		}
		req.Spec = spec
	}
	if req.Spec.Project == "" {
		req.Spec.Project = name
	}
	if req.Spec.Project != name {
		return nil, api.E(api.CodeBadRequest, "", "spec.project %q does not match the path's project %q", req.Spec.Project, name)
	}
	res, err := s.store.ApplyProject(c.r.Context(), c.org(), req.Spec, req.DryRun, c.p.Name)
	res.Note = note
	return res, err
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
	before, err := queryInt(c, "before", 0)
	if err != nil {
		return nil, err
	}
	limit = min(max(limit, 1), 1000)
	q := store.EventQuery{Since: since, Before: before, Types: list(c, "types"), Job: c.r.URL.Query().Get("job"), Limit: int(limit)}
	var evs []api.Event
	if newest, _ := strconv.ParseBool(c.r.URL.Query().Get("newest")); newest {
		evs, err = s.store.LatestEvents(c.r.Context(), c.org(), q)
	} else {
		evs, err = s.store.Events(c.r.Context(), c.org(), q)
	}
	for i := range evs {
		evs[i] = api.RedactEvent(evs[i], c.p.Scopes)
	}
	return evs, err
}

func (s *Server) usageReport(c *call) (any, error) {
	until := s.now()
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
