package store

import (
	"cmp"
	"slices"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// AgentRow is what agents.list reads of a job.
type AgentRow struct {
	api.AgentJob
	Labels      map[string]string
	SubmittedBy string
}

// lastActivity is the latest of its created, started and finished times.
func (r AgentRow) lastActivity() time.Time {
	t := r.CreatedAt
	for _, u := range []*time.Time{r.StartedAt, r.FinishedAt} {
		if u != nil && u.After(t) {
			t = *u
		}
	}
	return t
}

// GroupAgents groups jobs, newest first, into agent sessions: by the session label, else the
// agent label, else the submitting token. Each session takes its descriptive labels from its
// newest job that has them. Sessions are ordered by last activity, newest first.
func GroupAgents(rows []AgentRow) []api.AgentSession {
	byKey := map[string]*api.AgentSession{}
	var order []*api.AgentSession
	for _, r := range rows {
		key := "token:" + r.SubmittedBy
		if s := r.Labels[api.LabelSession]; s != "" {
			key = "session:" + s
		} else if a := r.Labels[api.LabelAgent]; a != "" {
			key = "agent:" + a
		}
		g := byKey[key]
		if g == nil {
			g = &api.AgentSession{Key: key, Token: r.SubmittedBy, Branch: cmp.Or(r.Branch, r.Labels["branch"]), Jobs: []api.AgentJob{}}
			byKey[key] = g
			order = append(order, g)
		}
		for _, f := range []struct {
			to    *string
			label string
		}{{&g.Agent, api.LabelAgent}, {&g.Session, api.LabelSession}, {&g.SessionTitle, api.LabelSessionTitle}, {&g.Model, api.LabelModel}, {&g.Link, api.LabelLink}} {
			if *f.to == "" {
				*f.to = r.Labels[f.label]
			}
		}
		if t := r.lastActivity(); t.After(g.LastActivity) {
			g.LastActivity = t
		}
		switch r.State {
		case api.StatePassed:
			g.Passed++
		case api.StateFailed, api.StateError, api.StateLost:
			g.Failed++
		case api.StateRunning:
			g.Running++
			if g.Current == nil || g.Current.State != api.StateRunning {
				j := r.AgentJob
				g.Current = &j
			}
		case api.StateQueued:
			g.Queued++
			if g.Current == nil || g.Current.State == api.StateQueued { // the oldest queued: rows are newest first
				j := r.AgentJob
				g.Current = &j
			}
		}
		if len(g.Jobs) < api.AgentJobsMax {
			g.Jobs = append(g.Jobs, r.AgentJob)
		}
	}
	out := make([]api.AgentSession, len(order))
	for i, g := range order {
		out[i] = *g
	}
	slices.SortStableFunc(out, func(a, b api.AgentSession) int { return b.LastActivity.Compare(a.LastActivity) })
	return out
}
