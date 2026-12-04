package server

import (
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
)

// maxHaves caps the commits a machine may list for bundle exclusion.
const maxHaves = 256

func (s *Server) machinesList(c *call) (any, error) {
	ms, err := s.store.Machines(c.r.Context(), c.org())
	if err != nil {
		return nil, err
	}
	for i := range ms {
		ms[i].Waiting = s.isWaiting(c.org(), ms[i].Name)
	}
	return ms, nil
}

func (s *Server) machinesInvite(c *call) (any, error) {
	var req api.InviteRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	ttl := 24 * time.Hour
	if req.TTL != "" {
		d, err := time.ParseDuration(req.TTL)
		if err != nil || d <= 0 {
			return nil, api.E(api.CodeBadRequest, "", "ttl %q must be a positive duration like 24h", req.TTL)
		}
		ttl = d
	}
	code := newSecret("plj_")
	inv := api.Invite{Code: code, ExpiresAt: time.Now().Add(ttl).UTC().Truncate(time.Second), Labels: emptyIfNil(req.Labels)}
	if err := s.store.CreateInvite(c.r.Context(), c.org(), hashSecret(code), inv.ExpiresAt, inv.Labels, c.p.Name); err != nil {
		return nil, err
	}
	return api.InviteResult{Invite: inv, Server: s.publicURL(c.r)}, nil
}

func (s *Server) publicURL(r *http.Request) string {
	if s.opts.PublicURL != "" {
		return s.opts.PublicURL
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (s *Server) machinesJoin(c *call) (any, error) {
	var req api.JoinRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	if req.Code == "" {
		return nil, api.E(api.CodeInviteInvalid, "machines.invite", "a join code is required")
	}
	token := newSecret("plm_")
	m, err := s.store.Join(c.r.Context(), c.org(), hashSecret(req.Code), req, hashSecret(token))
	if err != nil {
		return nil, err
	}
	s.log.Info("machine joined", "machine", m.Name, "platform", m.Platform)
	return api.JoinResult{Machine: m, Token: token}, nil
}

func (s *Server) machineState(state string) handler {
	return func(c *call) (any, error) {
		return s.store.SetMachineState(c.r.Context(), c.org(), c.r.PathValue("name"), state, c.p.Name)
	}
}

func (s *Server) machinesRemove(c *call) (any, error) {
	return nil, s.store.RemoveMachine(c.r.Context(), c.org(), c.r.PathValue("name"), c.p.Name)
}

// lease long-polls for a job that fits the calling machine. The machine counts as waiting while
// the poll is open (machines.list, if_idle).
func (s *Server) lease(c *call) (any, error) {
	var req api.LeaseRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	ctx, org, machine := c.r.Context(), c.org(), c.p.Machine
	if err := s.store.TouchMachine(ctx, org, machine, req.Budget, req.Labels, req.Version); err != nil {
		return nil, err
	}
	defer s.startWaiting(org, machine)()
	wait := time.Duration(min(max(req.WaitMs, 0), 60000)) * time.Millisecond
	var lease *api.Lease
	err := s.poll(ctx, wait, func() (bool, error) {
		var err error
		lease, err = s.store.Claim(ctx, org, machine)
		return lease != nil, err
	})
	if err != nil || lease == nil {
		return nil, err
	}
	return lease, nil
}

func (s *Server) machineLog(c *call) (any, error) {
	offset, err := queryInt(c, "offset", 0)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, maxLog))
	if err != nil {
		return nil, api.E(api.CodeBadRequest, "send at most 32MiB per call", "reading the log body: %v", err)
	}
	reply, err := s.store.AppendLog(c.r.Context(), c.org(), c.p.Machine, c.r.PathValue("id"), c.r.URL.Query().Get("lease"), offset, data)
	if api.IsCode(err, api.CodeConflict) {
		c.w.Header().Set(api.HeaderAccepted, strconv.FormatInt(reply.Accepted, 10))
	}
	if err != nil {
		return nil, err
	}
	return reply, nil
}

func (s *Server) machineBundle(c *call) (any, error) {
	ctx, lease := c.r.Context(), c.r.URL.Query().Get("lease")
	haves := list(c, "have")
	if len(haves) > maxHaves {
		haves = haves[:maxHaves]
	}
	for _, h := range haves {
		if err := validCommit(h); err != nil {
			return nil, err
		}
	}
	j, err := s.store.LeasedJob(ctx, c.org(), c.p.Machine, c.r.PathValue("id"), lease)
	if err != nil {
		return nil, err
	}
	release, err := s.gitSlot(ctx, -1) // the machine waits; its heartbeats keep the lease
	if err != nil {
		return nil, err
	}
	b, err := s.relay.Bundle(ctx, c.org(), j.Project, j.Commit, "refs/pitlane/job/"+lease, haves)
	release() // the bundle is built: sending the file needs no slot
	if err != nil || b == nil {
		return nil, err
	}
	defer b.Close()
	c.w.Header().Set("Content-Type", "application/x-git-bundle")
	c.w.Header().Set("Content-Length", strconv.FormatInt(b.Size, 10))
	c.w.WriteHeader(http.StatusOK)
	io.Copy(c.w, b)
	return written, nil
}

func (s *Server) machineReport(c *call) (any, error) {
	var rep api.Report
	if err := decode(c, &rep, maxReport); err != nil {
		return nil, err
	}
	return nil, s.store.Report(c.r.Context(), c.org(), c.p.Machine, c.r.PathValue("id"), c.r.URL.Query().Get("lease"), rep)
}

var machineStates = map[string]string{
	"machines.drain":  sched.Draining,
	"machines.pause":  sched.Paused,
	"machines.resume": sched.Active,
}
