package sqlite

import (
	"context"
	"maps"
	"slices"
	"strconv"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/store"
)

func (s *Store) Claim(ctx context.Context, org, machine string) (*api.Lease, error) {
	var lease *api.Lease
	err := s.tx(ctx, func(t *txn) error {
		views, running, err := machineViews(ctx, t, org)
		if err != nil {
			return err
		}
		v, ok := views[machine]
		if !ok {
			return notFound("machine", machine, "pitlane machine join")
		}
		if v.sched.State != sched.Active {
			return nil
		}
		st, err := settings(ctx, t, org)
		if err != nil {
			return err
		}
		queue, err := queuedJobs(ctx, t, org)
		if err != nil {
			return err
		}
		all := make([]sched.Machine, 0, len(views))
		for _, mv := range views {
			m := mv.sched
			m.Online = t.now.Sub(mv.api.LastSeen) < store.OnlineWindow
			all = append(all, m)
		}
		pick, ok := sched.PickReserving(v.sched, all, queue, running.classes, st.Limits, t.now, store.ReserveAfter(st))
		if !ok {
			return nil
		}

		ttl := store.LeaseTTL(st)
		leaseID := newID("l")
		if _, err := t.ExecContext(ctx, `UPDATE jobs SET state = 'running', attempt = attempt + 1, machine = ?, lease_id = ?,
			lease_expires = ?, started_at = ?, attempt_bytes = 0, cancel_req = 0 WHERE id = ? AND state = 'queued'`,
			machine, leaseID, ms(t.now.Add(ttl)), ms(t.now), pick.ID); err != nil {
			return err
		}
		j, err := getJob(ctx, t, org, pick.ID)
		if err != nil {
			return err
		}
		if err := t.marker(ctx, org, j.ID, "attempt %d on %s", j.Attempt, machine); err != nil {
			return err
		}
		if err := t.emit(ctx, jobEvent(api.EvJobStarted, "", j, map[string]any{"state": j.State, "attempt": j.Attempt})); err != nil {
			return err
		}
		lease = &api.Lease{JobID: j.ID, LeaseID: leaseID, Attempt: j.Attempt, Project: j.Project, Scope: j.Scope,
			Commit: j.Commit, Spec: j.Spec, Labels: j.Labels, HeartbeatMs: sched.HeartbeatInterval(ttl).Milliseconds(),
			LeaseTTLMs: ttl.Milliseconds()}
		return nil
	})
	return lease, err
}

func queuedJobs(ctx context.Context, q querier, org string) ([]sched.Job, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, priority, seq, cpus, mem, class, requires, created_at FROM jobs
		WHERE org = ? AND state = 'queued' ORDER BY priority DESC, seq`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sched.Job
	for rows.Next() {
		var j sched.Job
		var requires string
		var created int64
		if err := rows.Scan(&j.ID, &j.Priority, &j.Seq, &j.Need.CPUs, &j.Need.Mem, &j.Class, &requires, &created); err != nil {
			return nil, err
		}
		j.Queued = fromMs(created)
		j.Requires = fromJSON[[]string](requires)
		out = append(out, j)
	}
	return out, rows.Err()
}

// leased is the fenced view of a job for the machine protocol.
type leased struct {
	job          api.Job
	attemptBytes int64
}

// fence loads the job and checks that lease is its current lease on machine.
func (t *txn) fence(ctx context.Context, org, machine, id, lease string) (leased, error) {
	var l leased
	var err error
	if l.job, err = getJob(ctx, t, org, id); err != nil {
		return l, err
	}
	var leaseID string
	if err := t.QueryRowContext(ctx, `SELECT lease_id, attempt_bytes FROM jobs WHERE id = ?`, id).Scan(&leaseID, &l.attemptBytes); err != nil {
		return l, err
	}
	if lease == "" || leaseID != lease || l.job.Machine != machine || l.job.State != api.StateRunning {
		return l, api.E(api.CodeStaleLease, "stop the job; it was requeued or ended", "lease %s of job %s is no longer current (job is %s)", lease, id, l.job.State)
	}
	return l, t.seen(ctx, org, machine)
}

func (t *txn) extend(ctx context.Context, org, id string) error {
	st, err := settings(ctx, t, org)
	if err != nil {
		return err
	}
	_, err = t.ExecContext(ctx, `UPDATE jobs SET lease_expires = ? WHERE id = ?`, ms(t.now.Add(store.LeaseTTL(st))), id)
	return err
}

func (s *Store) AppendLog(ctx context.Context, org, machine, id, lease string, offset int64, data []byte) (api.LogReply, error) {
	var reply api.LogReply
	err := s.tx(ctx, func(t *txn) error {
		l, err := t.fence(ctx, org, machine, id, lease)
		if err != nil {
			return err
		}
		reply = api.LogReply{Accepted: l.attemptBytes, Cancel: l.job.CancelReq}
		if offset < 0 || offset > l.attemptBytes {
			return api.E(api.CodeConflict, "resend from offset "+strconv.FormatInt(l.attemptBytes, 10),
				"offset %d is beyond the %d bytes accepted for this attempt", offset, l.attemptBytes)
		}
		st, err := settings(ctx, t, org)
		if err != nil {
			return err
		}
		if err := t.extend(ctx, org, id); err != nil {
			return err
		}
		// A retry may resend bytes the server already holds; keep only the new suffix. Bytes
		// over log_max still count as accepted, so the machine's offsets keep moving.
		if skip := l.attemptBytes - offset; skip < int64(len(data)) {
			fresh := data[skip:]
			if _, err := t.ExecContext(ctx, `UPDATE jobs SET attempt_bytes = attempt_bytes + ? WHERE id = ?`, len(fresh), id); err != nil {
				return err
			}
			reply.Accepted += int64(len(fresh))
			return t.appendMachineLog(ctx, org, id, fresh, store.LogMax(st))
		}
		return nil
	})
	return reply, err
}

func (s *Store) LeasedJob(ctx context.Context, org, machine, id, lease string) (api.Job, error) {
	var j api.Job
	err := s.tx(ctx, func(t *txn) error {
		l, err := t.fence(ctx, org, machine, id, lease)
		j = l.job
		return err
	})
	return j, err
}

func (s *Store) Report(ctx context.Context, org, machine, id, lease string, r api.Report) error {
	switch r.State {
	case api.StatePassed, api.StateFailed, api.StateCancelled, api.StateError:
	default:
		return api.E(api.CodeBadRequest, "", "report state must be passed, failed, cancelled or error (got %q)", r.State)
	}
	return s.tx(ctx, func(t *txn) error {
		l, err := t.fence(ctx, org, machine, id, lease)
		if err != nil {
			return err
		}
		outputs, dropped := capOutputs(r.Outputs, l.job.Spec.OutputsMax)
		reason := r.Reason
		if reason == "" {
			reason = l.job.Reason // e.g. the cancel reason
		}
		if len(dropped) > 0 {
			if reason != "" {
				reason += "; "
			}
			reason += "outputs over the limit were dropped: " + joinNames(dropped)
		}
		if _, err := t.ExecContext(ctx, `UPDATE jobs SET outputs = ? WHERE id = ?`, toJSON(outputs), id); err != nil {
			return err
		}
		return t.finish(ctx, l.job, r.State, r.ExitCode, reason, store.MachineTokenPrefix+machine)
	})
}

// capOutputs keeps files in name order while their total size stays within max.
func capOutputs(in map[string][]byte, max int64) (map[string][]byte, []string) {
	out := map[string][]byte{}
	var dropped []string
	var total int64
	for _, name := range slices.Sorted(maps.Keys(in)) {
		if total+int64(len(in[name])) > max {
			dropped = append(dropped, name)
			continue
		}
		total += int64(len(in[name]))
		out[name] = in[name]
	}
	return out, dropped
}

func joinNames(names []string) string {
	s := ""
	for i, n := range names {
		if i > 0 {
			s += ", "
		}
		s += n
	}
	return s
}

func (s *Store) Reap(ctx context.Context, org string) (int, error) {
	var n int
	err := s.tx(ctx, func(t *txn) error {
		st, err := settings(ctx, t, org)
		if err != nil {
			return err
		}
		rows, err := t.QueryContext(ctx, `SELECT id FROM jobs WHERE org = ? AND state = 'running' AND lease_expires < ? ORDER BY seq`, org, ms(t.now))
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			j, err := getJob(ctx, t, org, id)
			if err != nil {
				return err
			}
			n++
			switch {
			case j.CancelReq:
				err = t.finish(ctx, j, api.StateCancelled, nil, j.Reason+" ("+j.Machine+" stopped responding)", "")
			case j.Attempt < st.MaxAttempts:
				err = t.requeue(ctx, j, j.Machine+" lost the lease", "")
			default:
				err = t.finish(ctx, j, api.StateLost, nil, j.Machine+" lost the lease; attempt "+itoa(j.Attempt)+" of "+itoa(st.MaxAttempts), "")
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	return n, err
}

// requeue puts a running job back in the queue; a job being cancelled is cancelled instead.
func (t *txn) requeue(ctx context.Context, j api.Job, why, actor string) error {
	if j.CancelReq {
		return t.finish(ctx, j, api.StateCancelled, nil, j.Reason, actor)
	}
	if _, err := t.ExecContext(ctx, `UPDATE jobs SET state = 'queued', machine = '', lease_id = '', lease_expires = 0,
		started_at = NULL, attempt_bytes = 0 WHERE id = ?`, j.ID); err != nil {
		return err
	}
	if err := t.marker(ctx, j.Org, j.ID, "%s; requeued", why); err != nil {
		return err
	}
	return t.emit(ctx, jobEvent(api.EvJobRequeued, actor, j, map[string]any{"state": api.StateQueued, "attempt": j.Attempt, "reason": why}))
}

func itoa(n int) string { return strconv.Itoa(n) }
