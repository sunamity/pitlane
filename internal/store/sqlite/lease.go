package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/store"
)

func (s *Store) Claim(ctx context.Context, org, machine, token string) (store.Claimed, error) {
	var out store.Claimed
	err := s.tx(ctx, func(t *txn) error {
		seen, err := machinesSeen(ctx, t, org)
		if err != nil {
			return err
		}
		m, ok := seen[machine]
		if !ok {
			return notFound("machine", machine, "pitlane machine join")
		}
		if token != "" {
			// The caller's token must still be this machine's: one removed (and maybe joined
			// anew under its name) while the poll was open gets nothing.
			n := 0
			if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM tokens WHERE org = ? AND hash = ? AND machine = ?`, org, token, machine).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return api.E(api.CodeUnauthorized, "pitlane machine join", "the token of this poll is not machine %s's any more", machine)
			}
		}
		if m.state != sched.Active {
			return nil // drained or paused: it waits for a change of state
		}
		// A cloud worker's machine takes jobs only while its worker is joined: not once the loop
		// started removing it, whatever happened to the machine's own state meanwhile.
		if worker, wstate, err := t.workerOf(ctx, org, machine); err != nil {
			return err
		} else if worker != "" && wstate != api.WorkerJoined {
			return nil
		}
		if t.s.ownerAway(org, t.now)[machine] {
			return nil // its owner keeps it from working: it waits for the owner (SetHostStats)
		}
		st, b, hostStale, err := t.schedState(ctx, org, seen)
		if err != nil {
			return err
		}
		if short, _ := t.s.diskShort(org, t.now, b.set.MinFreeDisk); short != nil {
			if _, ok := short[machine]; ok {
				return nil // too little disk: it waits for a sample with room (SetHostStats)
			}
		}
		if t.s.unhealthy(org, t.now)[machine] != "" {
			return nil // its container runtime does not work: it waits for a sample that says it does
		}
		if v := b.views[machine]; v != nil && v.quar.holds(t.now) {
			out.Recheck = v.quar.until // then it gets a trial job
			return nil
		}
		d := st.Pick(machine)
		// A host sample going stale stops holding jobs back; a new one that leaves more room is
		// a scheduling change of its own (SetHostStats).
		out.Recheck = earliest(earliest(st.NextChange(), offlineAt(seen, t.now)), hostStale)
		if !d.OK {
			return nil
		}
		pick := d.Job
		ttl := store.LeaseTTL(b.settings)
		leaseID := newID("l")
		if _, err := t.ExecContext(ctx, `UPDATE jobs SET state = 'running', attempt = attempt + 1, machine = ?, lease_id = ?,
			lease_expires = ?, started_at = ?, attempt_bytes = 0, stop = '', stop_for = '', stop_sent = 0, mem_now = 0, phase = '',
			sched_cpus = ?, sched_mem = ?, waited_ms = waited_ms + MAX(0, ? - queued_at) WHERE id = ? AND state = 'queued'`,
			machine, leaseID, ms(t.now.Add(ttl)), ms(t.now), pick.Need.CPUs, pick.Need.Mem, ms(t.now), pick.ID); err != nil {
			return err
		}
		if err := t.markCloudWorker(ctx, org, machine, "first_lease_at"); err != nil {
			return err
		}
		j, err := getJob(ctx, t, org, pick.ID)
		if err != nil {
			return err
		}
		if err := t.marker(ctx, org, j.ID, "attempt %d on %s%s", j.Attempt, machine, costNote(b.declared[j.ID], pick.Need)); err != nil {
			return err
		}
		if err := t.emit(ctx, jobEvent(api.EvJobStarted, "", j, map[string]any{"state": j.State, "attempt": j.Attempt})); err != nil {
			return err
		}
		out.Lease = &api.Lease{Org: org, JobID: j.ID, LeaseID: leaseID, Attempt: j.Attempt, Project: j.Project, Scope: j.Scope,
			Commit: j.Commit, Spec: j.Spec, Labels: j.Labels, HeartbeatMs: sched.HeartbeatInterval(ttl).Milliseconds(),
			LeaseTTLMs: ttl.Milliseconds(), SchedCost: apiResources(pick.Need), CPUOvercommit: b.set.CPUOvercommit,
			MemoryLimitFactor: b.set.MemoryLimitFactor}
		return nil
	})
	return out, err
}

// costNote says in the log when the scheduler counts a job as less than it declares.
func costNote(declared, need sched.Resources) string {
	if need == declared || declared == (sched.Resources{}) {
		return ""
	}
	return fmt.Sprintf(" (scheduled as %g cpus / %s from measured runs; declared %g cpus / %s)",
		need.CPUs, api.FormatMem(need.Mem), declared.CPUs, api.FormatMem(declared.Mem))
}

// leased is the fenced view of a job for the machine protocol.
type leased struct {
	job          api.Job
	attemptBytes int64
	stop         sched.Stop
	stopSent     bool  // a preempt was delivered: it can no longer be withdrawn
	held         int64 // the memory it holds: max(scheduled, measured)
	belowMem     bool  // it was scheduled below its declared memory
}

// fence loads the job and checks that lease is its current lease on machine.
func (t *txn) fence(ctx context.Context, org, machine, id, lease string) (leased, error) {
	var l leased
	var err error
	if l.job, err = getJob(ctx, t, org, id); err != nil {
		return l, err
	}
	var leaseID string
	if err := t.QueryRowContext(ctx, `SELECT lease_id, attempt_bytes, stop, stop_for, stop_sent,
		MAX(CASE WHEN sched_cpus > 0 THEN sched_mem ELSE mem END, mem_now), sched_cpus > 0 AND sched_mem < mem
		FROM jobs WHERE id = ?`, id).
		Scan(&leaseID, &l.attemptBytes, &l.stop.Reason, &l.stop.For, &l.stopSent, &l.held, &l.belowMem); err != nil {
		return l, err
	}
	if lease == "" || leaseID != lease || l.job.Machine != machine || l.job.State != api.StateRunning {
		return l, api.E(api.CodeStaleLease, "stop the job; it was requeued or ended", "lease %s of job %s is no longer current (job is %s)", lease, id, l.job.State)
	}
	return l, t.seen(ctx, org, machine)
}

func (s *Store) AppendLog(ctx context.Context, org, machine, id, lease string, offset int64, data []byte, mem int64, phase string) (api.LogReply, error) {
	var reply api.LogReply
	err := s.tx(ctx, func(t *txn) error {
		l, err := t.fence(ctx, org, machine, id, lease)
		if err != nil {
			return err
		}
		reply = api.LogReply{Accepted: l.attemptBytes}
		if offset < 0 || offset > l.attemptBytes {
			return api.E(api.CodeConflict, "resend from offset "+strconv.FormatInt(l.attemptBytes, 10),
				"offset %d is beyond the %d bytes accepted for this attempt", offset, l.attemptBytes)
		}
		if reply.Cancel, reply.Preempt, err = t.stopAnswer(ctx, org, l); err != nil {
			return err
		}
		st, err := settings(ctx, t, org)
		if err != nil {
			return err
		}
		// The heartbeat: extend the lease, and record the memory the job uses now. Memory
		// rising above what the job held is a scheduling change; falling is not (the cached
		// view stays conservative until the next change).
		q, args := `UPDATE jobs SET lease_expires = ?`, []any{ms(t.now.Add(store.LeaseTTL(st)))}
		if mem > 0 {
			q, args = q+`, mem_now = ?`, append(args, mem)
			t.sched = t.sched || mem > l.held
		}
		newPhase := phase != "" && phase != l.job.Phase
		if newPhase {
			q, args = q+`, phase = ?`, append(args, phase)
		}
		if _, err := t.ExecContext(ctx, q+` WHERE id = ?`, append(args, id)...); err != nil {
			return err
		}
		if newPhase {
			if err := t.emit(ctx, jobEvent(api.EvJobPhase, "", l.job, map[string]any{"phase": phase, "attempt": l.job.Attempt})); err != nil {
				return err
			}
			if phase == api.PhaseRunning { // its machine works: it starts commands
				if err := t.infraReset(ctx, org, machine, "", "job "+id+"'s command started there"); err != nil {
					return err
				}
			}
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
	case api.StatePassed, api.StateFailed, api.StateCancelled, api.StateError, api.StatePreempted, api.StateOOM, api.StateYielded:
	default:
		return api.E(api.CodeBadRequest, "", "report state must be passed, failed, cancelled, error, preempted, oom or yielded (got %q)", r.State)
	}
	return s.tx(ctx, func(t *txn) error {
		l, err := t.fence(ctx, org, machine, id, lease)
		if err != nil {
			return err
		}
		if r.Image != nil {
			if _, err := t.ExecContext(ctx, `UPDATE jobs SET image = ? WHERE id = ?`, toJSON(r.Image), id); err != nil {
				return err
			}
		}
		if r.State == api.StateYielded {
			if l.job.CancelReq { // a cancel wins
				return t.finish(ctx, l.job, api.StateCancelled, nil, l.job.Reason, store.MachineTokenPrefix+machine)
			}
			if r.Reason == api.YieldNoBuilder {
				// Its machine may not build images and none that may built the job's: another
				// machine runs it (a builder, or one that loads the image once built), up to
				// infra_retries. No quarantine strike: nothing is wrong with the machine.
				return t.infraError(ctx, l.job, machine, "the job's image is not built, and no machine that may build it did while "+machine+" waited (it may not build images)", false)
			}
			if r.Reason == api.YieldRelease {
				// A hold that ran out (store.ReleaseHoldMax) and its machine still cannot build the
				// image: an infrastructure error, which tries another machine or ends the job.
				version, err := t.expiredHold(ctx, l.job, machine)
				if err != nil {
					return err
				}
				if version != "" {
					return t.infraError(ctx, l.job, machine, fmt.Sprintf("this machine's release (%s) may not build the job's image, which is keyed for another release's base, and it did not upgrade within %s", version, store.ReleaseHoldMax), false)
				}
			}
			return t.yielded(ctx, l.job, machine, r.Reason)
		}
		if r.State == api.StatePreempted {
			switch {
			case l.stop.Reason == sched.StopCancel: // a cancel wins over a preemption
				return t.finish(ctx, l.job, api.StateCancelled, nil, l.job.Reason, store.MachineTokenPrefix+machine)
			case l.stop.Reason != sched.StopPreempt || !l.stopSent:
				return api.E(api.CodeBadRequest, "report the job's own result", "job %s was not asked to stop for preemption", id)
			}
			return t.preempted(ctx, l.job, "stopped by "+machine, store.MachineTokenPrefix+machine)
		}
		if r.State == api.StateOOM {
			if l.belowMem && l.job.OOMRetries == 0 {
				if err := t.recordUsage(ctx, l.job, r.Usage); err != nil {
					return err
				}
				return t.oomRequeue(ctx, l.job, store.MachineTokenPrefix+machine)
			}
			// Killed at its declared memory (or already retried there): an ordinary failure.
			code := 137
			r = api.Report{State: api.StateFailed, ExitCode: &code, Reason: "out of memory", Usage: r.Usage}
		}
		if r.State == api.StateError && r.Infra {
			return t.infraError(ctx, l.job, machine, r.Reason, !r.NoStrike)
		}
		if r.State == api.StatePassed || r.State == api.StateFailed { // its command ran there
			if err := t.infraReset(ctx, org, machine, "", "job "+id+"'s command ran there"); err != nil {
				return err
			}
		}
		if err := t.recordUsage(ctx, l.job, r.Usage); err != nil {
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

func (s *Store) Reap(ctx context.Context, org string) (store.Reaped, error) {
	var out store.Reaped
	asked := s.stall.now()
	err := s.tx(ctx, func(t *txn) error {
		st, err := settings(ctx, t, org)
		if err != nil {
			return err
		}
		ttl := store.LeaseTTL(st)
		if stalled := s.stall.pass(asked, reapTick); stalled >= stallAfter(ttl) {
			// The server could not take heartbeats for a while: the leases that ran out did so
			// on its account. Each gets a fresh TTL; a machine that is really gone misses that.
			// One that already got maxExtensions without a heartbeat since expires below.
			out.Stalled = stalled
			if out.Extended, err = t.extendLeases(ctx, org, ttl, stalled); err != nil {
				return err
			}
		}
		rows, err := t.QueryContext(ctx, `SELECT id, stop_sent FROM jobs WHERE org = ? AND state = 'running' AND lease_expires < ?
			ORDER BY seq`, org, ms(t.now))
		if err != nil {
			return err
		}
		type expired struct {
			id   string
			sent bool // a preemption was delivered
		}
		var ids []expired
		for rows.Next() {
			var e expired
			if err := rows.Scan(&e.id, &e.sent); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, e := range ids {
			j, err := getJob(ctx, t, org, e.id)
			if err != nil {
				return err
			}
			out.Expired++
			switch {
			case j.CancelReq:
				err = t.finish(ctx, j, api.StateCancelled, nil, j.Reason+" ("+j.Machine+" stopped responding)", "")
			case j.PreemptReq && e.sent:
				// The machine was told to stop it: the attempt ends for the preemption, not for
				// the lost lease. A request never delivered did not stop it: it counts.
				err = t.preempted(ctx, j, j.Machine+" lost the lease while stopping", "")
			case counted(j) < st.MaxAttempts:
				err = t.requeue(ctx, j, j.Machine+" lost the lease", "")
			default:
				err = t.finish(ctx, j, api.StateLost, nil, j.Machine+" lost the lease; attempt "+itoa(counted(j))+" of "+itoa(st.MaxAttempts), "")
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// extendLeases gives the running leases of org a fresh ttl from now, after the server itself
// stalled for stalled, and notes it in each such job's log. A lease that got maxExtensions in a
// row with no heartbeat in between gets no more: under stalls that never end, a machine that is
// gone is still noticed. Returns how many it extended.
func (t *txn) extendLeases(ctx context.Context, org string, ttl, stalled time.Duration) (int, error) {
	until := ms(t.now.Add(ttl))
	rows, err := t.QueryContext(ctx, `SELECT id, lease_expires FROM jobs WHERE org = ? AND state = 'running' AND lease_expires < ?`, org, until)
	if err != nil {
		return 0, err
	}
	leases := map[string]int64{}
	for rows.Next() {
		var id string
		var expires int64
		if err := rows.Scan(&id, &expires); err != nil {
			rows.Close()
			return 0, err
		}
		leases[id] = expires
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, id := range t.s.stall.extend(leases, until) {
		if _, err := t.ExecContext(ctx, `UPDATE jobs SET lease_expires = ? WHERE id = ?`, until, id); err != nil {
			return 0, err
		}
		if err := t.marker(ctx, org, id, "the server stalled for %s and could not take heartbeats; the lease runs on", stalled.Round(time.Second)); err != nil {
			return 0, err
		}
		n++
	}
	return n, nil
}

// requeue puts a running job back in the queue; a job being cancelled is cancelled instead.
func (t *txn) requeue(ctx context.Context, j api.Job, why, actor string) error {
	if j.CancelReq {
		return t.finish(ctx, j, api.StateCancelled, nil, j.Reason, actor)
	}
	if err := t.toQueue(ctx, j.ID); err != nil {
		return err
	}
	if err := t.marker(ctx, j.Org, j.ID, "%s; requeued", why); err != nil {
		return err
	}
	return t.emit(ctx, jobEvent(api.EvJobRequeued, actor, j, map[string]any{"state": api.StateQueued, "attempt": j.Attempt, "reason": why}))
}

func itoa(n int) string { return strconv.Itoa(n) }

// counted is how many of a job's attempts count against max_attempts: preemptions, requeues for
// memory below the declared limit and retries after infrastructure errors do not.
func counted(j api.Job) int { return j.Attempt - j.Preemptions - j.OOMRetries - j.InfraRetries }

// oomRequeue requeues a job killed for memory at a hard limit below its declared one. The next
// attempt is scheduled (and limited) at its declared memory, and this one does not count against
// max_attempts. A cancel wins.
func (t *txn) oomRequeue(ctx context.Context, j api.Job, actor string) error {
	if j.CancelReq {
		return t.finish(ctx, j, api.StateCancelled, nil, j.Reason, actor)
	}
	if err := t.toQueue(ctx, j.ID); err != nil {
		return err
	}
	// u_samples = 0: the killed attempt is no profile sample (its peak is the limit it hit), and
	// a retry that reports no usage must not leave it standing as the job's run.
	if _, err := t.ExecContext(ctx, `UPDATE jobs SET oom_retries = oom_retries + 1, u_samples = 0 WHERE id = ?`, j.ID); err != nil {
		return err
	}
	if err := t.marker(ctx, j.Org, j.ID, "requeued at its declared memory; the attempt does not count"); err != nil {
		return err
	}
	return t.emit(ctx, jobEvent(api.EvJobRequeued, actor, j, map[string]any{"state": api.StateQueued, "attempt": j.Attempt, "reason": "oom"}))
}

// toQueue puts a running job back in the queue.
func (t *txn) toQueue(ctx context.Context, id string) error {
	if err := t.chargeFair(ctx, id); err != nil {
		return err
	}
	_, err := t.ExecContext(ctx, `UPDATE jobs SET state = 'queued', machine = '', lease_id = '', lease_expires = 0,
		started_at = NULL, attempt_bytes = 0, queued_at = ?, stop = '', stop_for = '', stop_sent = 0, sched_cpus = 0, sched_mem = 0,
		mem_now = 0, phase = '' WHERE id = ?`, ms(t.now), id)
	return err
}

// preempted requeues a job stopped for a higher-priority one. The attempt does not count
// against max_attempts.
func (t *txn) preempted(ctx context.Context, j api.Job, why, actor string) error {
	if err := t.toQueue(ctx, j.ID); err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `UPDATE jobs SET preemptions = preemptions + 1 WHERE id = ?`, j.ID); err != nil {
		return err
	}
	if err := t.marker(ctx, j.Org, j.ID, "preempted (%s); requeued, the attempt does not count", why); err != nil {
		return err
	}
	return t.emit(ctx, jobEvent(api.EvJobPreempted, actor, j, map[string]any{"state": api.StateQueued, "attempt": j.Attempt, "reason": why}))
}

// expiredHold returns the machine's version when the job has a release hold on it for that
// version older than store.ReleaseHoldMax, else "".
func (t *txn) expiredHold(ctx context.Context, j api.Job, machine string) (string, error) {
	var version, holds string
	if err := t.QueryRowContext(ctx, `SELECT m.version, j.release_holds FROM machines m, jobs j WHERE m.org = ? AND m.name = ? AND j.id = ?`,
		j.Org, machine, j.ID).Scan(&version, &holds); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	h, ok := fromJSON[map[string]store.ReleaseHold](holds)[machine]
	if !ok || h.Version != version || t.now.Sub(fromMs(h.Since)) < store.ReleaseHoldMax {
		return "", nil
	}
	return version, nil
}

// yielded requeues a job its machine stopped for the machine's owner (a pause or the end of a
// schedule window). Like a preemption, the attempt does not count against max_attempts.
func (t *txn) yielded(ctx context.Context, j api.Job, machine, reason string) error {
	if err := t.toQueue(ctx, j.ID); err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `UPDATE jobs SET preemptions = preemptions + 1 WHERE id = ?`, j.ID); err != nil {
		return err
	}
	why, marker := "its machine's owner", fmt.Sprintf("stopped on %s for its owner (paused or off schedule); requeued, the attempt does not count", machine)
	switch reason {
	case api.YieldUpgrade:
		why, marker = "its machine upgrades", fmt.Sprintf("handed back by %s before its command ran: the machine is upgrading and cannot run it on its current release; requeued, the attempt does not count", machine)
	case api.YieldRelease:
		// Not offered to this machine again until it runs another release (schedstate: Held).
		var version, holds string
		if err := t.QueryRowContext(ctx, `SELECT m.version, j.release_holds FROM machines m, jobs j WHERE m.org = ? AND m.name = ? AND j.id = ?`,
			j.Org, machine, j.ID).Scan(&version, &holds); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		held := fromJSON[map[string]store.ReleaseHold](holds)
		if held == nil {
			held = map[string]store.ReleaseHold{}
		}
		if h, ok := held[machine]; !ok || h.Version != version { // a hold's age counts from its first hand-back
			held[machine] = store.ReleaseHold{Version: version, Since: ms(t.now)}
		}
		if _, err := t.ExecContext(ctx, `UPDATE jobs SET release_holds = ? WHERE id = ?`, toJSON(held), j.ID); err != nil {
			return err
		}
		why = "its machine's release cannot build its image"
		marker = fmt.Sprintf("handed back by %s before its command ran: its release (%s) may not build the job's image; requeued for another machine, or for %s once it upgrades; the attempt does not count", machine, version, machine)
	}
	if err := t.marker(ctx, j.Org, j.ID, "%s", marker); err != nil {
		return err
	}
	return t.emit(ctx, jobEvent(api.EvJobRequeued, store.MachineTokenPrefix+machine, j, map[string]any{"state": api.StateQueued, "attempt": j.Attempt, "reason": why}))
}

// minUsageSamples is how many stats samples a run needs to feed its profile.
const minUsageSamples = 3

// recordUsage stores what an attempt measured; runs with samples feed the scope's profile.
// The profile's duration is from the lease to this report (image pull, checkout and services
// included), the span the scheduler predicts for a running job from its lease time.
func (t *txn) recordUsage(ctx context.Context, j api.Job, u *api.JobUsage) error {
	if u == nil {
		return nil
	}
	n := u.Samples
	if n < minUsageSamples || u.DurationMs <= 0 || u.PeakMemory <= 0 {
		n = 0 // too little was measured: a run of a second or two shows no real peak
	}
	dur := u.DurationMs
	if j.StartedAt != nil {
		dur = max(t.now.Sub(*j.StartedAt).Milliseconds(), dur)
	}
	t.learned = n > 0 // a new sample for its profile: estimates change
	_, err := t.ExecContext(ctx, `UPDATE jobs SET usage = ?, u_samples = ?, u_peak = ?, u_cpu = ?, u_p95 = ?, u_ms = ? WHERE id = ?`,
		toJSON(u), n, u.PeakMemory, u.AvgCPUs, u.P95CPUs, dur, j.ID)
	return err
}

// stopAnswer is what a heartbeat tells the machine about the job's stop request. A cancel is
// always delivered. A preemption is delivered only while it still serves its job: that job is
// still queued and still fits no machine (another may have freed up since it was requested);
// otherwise the request is withdrawn. Once delivered it is final, since the machine stops the
// job at once.
func (t *txn) stopAnswer(ctx context.Context, org string, l leased) (cancel, preempt bool, err error) {
	switch {
	case l.stop.Reason == sched.StopCancel:
		return true, false, nil
	case l.stop.Reason != sched.StopPreempt:
		return false, false, nil
	case l.stopSent:
		return false, true, nil
	}
	st, _, _, err := t.schedState(ctx, org, nil)
	if err != nil {
		return false, false, err
	}
	t.sched = true // either way the stop request changes
	if st.NeedsRoom(l.stop.For) {
		_, err := t.ExecContext(ctx, `UPDATE jobs SET stop_sent = 1 WHERE id = ?`, l.job.ID)
		return false, true, err
	}
	if _, err := t.ExecContext(ctx, `UPDATE jobs SET stop = '', stop_for = '' WHERE id = ?`, l.job.ID); err != nil {
		return false, false, err
	}
	return false, false, t.marker(ctx, org, l.job.ID, "preemption withdrawn: job %s no longer needs the room", l.stop.For)
}

// Preempt marks the scheduler's victims; their machines stop them on the next heartbeat. It runs
// every second, so it returns at once when nothing it decides on changed since it last found
// nothing to do and no threshold was crossed since.
func (s *Store) Preempt(ctx context.Context, org string) (int, error) {
	n := 0
	err := s.tx(ctx, func(t *txn) error {
		s.mu.Lock()
		c, gen := s.orgCache(org), s.gen
		idle := c.preemptIdle && c.preemptGen == gen && (c.preemptNext.IsZero() || t.now.Before(c.preemptNext))
		s.mu.Unlock()
		if idle {
			return nil
		}
		// next records that nothing is to be done until then (zero: until a change).
		next := func(at time.Time) {
			s.mu.Lock()
			c := s.orgCache(org)
			c.preemptIdle, c.preemptGen, c.preemptNext = s.gen == gen, gen, at
			s.mu.Unlock()
		}
		raw, err := settings(ctx, t, org)
		if err != nil {
			return err
		}
		after := store.SchedSettings(raw).PreemptAfter
		if after <= 0 {
			next(time.Time{})
			return nil
		}
		// Cheap check first: queued jobs above the priority of some preemptible running job,
		// that have waited preempt_after (due), and when the next one will have (soonest).
		var due int
		var soonest sql.NullInt64
		cutoff := ms(t.now.Add(-after))
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE queued_at <= ?), MIN(queued_at) FILTER (WHERE queued_at > ?)
			FROM jobs WHERE org = ? AND state = 'queued'
			AND priority > (SELECT MIN(priority) FROM jobs WHERE org = ? AND state = 'running' AND preemptible = 1)`,
			cutoff, cutoff, org, org).Scan(&due, &soonest); err != nil {
			return err
		}
		if due == 0 {
			var at time.Time
			if soonest.Valid {
				at = fromMs(soonest.Int64).Add(after)
			}
			next(at)
			return nil
		}
		seen, err := machinesSeen(ctx, t, org)
		if err != nil {
			return err
		}
		st, _, hostStale, err := t.schedState(ctx, org, seen)
		if err != nil {
			return err
		}
		for _, v := range st.Preempt() {
			res, err := t.ExecContext(ctx, `UPDATE jobs SET stop = ?, stop_for = ?, stop_sent = 0 WHERE org = ? AND id = ?
				AND state = 'running' AND stop = ''`, sched.StopPreempt, v.For, org, v.JobID)
			if err != nil {
				return err
			}
			if k, _ := res.RowsAffected(); k == 0 {
				continue
			}
			n++
			for_, err := getJob(ctx, t, org, v.For)
			if err != nil {
				return err
			}
			if err := t.marker(ctx, org, v.JobID, "preemption requested: making room for job %s (#%d, priority %d)", for_.ID, for_.Seq, for_.Priority); err != nil {
				return err
			}
			t.changed, t.sched = true, true
		}
		if n == 0 {
			at := earliest(st.NextChange(), offlineAt(seen, t.now))
			if !hostStale.IsZero() { // host samples count: less room on a host is no scheduling change
				at = earliest(at, t.now.Add(api.HostStatsInterval))
			}
			next(at)
		}
		return nil
	})
	return n, err
}
