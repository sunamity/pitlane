package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// Bounds on what an unauthenticated join request may store.
const (
	maxAskLabels  = 32
	maxAskField   = 64 // characters of a label, the platform, the version, the install id
	approvalGrace = 10 * time.Minute
)

// verifyWords are the first half of verification codes (WORD-1234): short, distinct when read
// aloud, nothing that reads as a judgement.
var verifyWords = []string{
	"ACORN", "AMBER", "ANCHOR", "ARROW", "BADGE", "BIRCH", "BRICK", "CANOE", "CEDAR", "CHALK",
	"CLOUD", "COMET", "CORAL", "CRANE", "DELTA", "DUNE", "EMBER", "FERN", "FJORD", "FLINT",
	"FROST", "GLADE", "GROVE", "HARBOR", "HAZEL", "HERON", "IVORY", "JADE", "KITE", "LAGOON",
	"LANTERN", "LARCH", "LOTUS", "MAPLE", "MEADOW", "MESA", "MOSS", "NOVA", "OAK", "OCEAN",
	"ORBIT", "OTTER", "PEBBLE", "PINE", "PRISM", "QUARTZ", "RAVEN", "REEF", "RIDGE", "RIVER",
	"SAGE", "SPRUCE", "STONE", "SUMMIT", "TIDE", "TULIP", "VALLEY", "WILLOW", "ZEPHYR", "ZINC",
}

func randInt(n int) int {
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		panic(err) // crypto/rand does not fail
	}
	return int(v.Int64())
}

func newVerify() string {
	return fmt.Sprintf("%s-%04d", verifyWords[randInt(len(verifyWords))], randInt(10000))
}

// machineName normalizes a requested machine name and checks it as a join does.
func machineName(raw string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	if !store.ValidName(name) {
		return "", api.E(api.CodeBadRequest, "", "machine name %q must match ^[a-z0-9][a-z0-9-_.]{0,62}$", raw)
	}
	return name, nil
}

// checkAsk validates a join request from an unauthenticated caller: the name and budget as a
// join checks them, and bounded sizes for everything else it stores.
func checkAsk(req api.JoinAsk) (api.JoinAsk, error) {
	name, err := machineName(req.Name)
	if err != nil {
		return req, err
	}
	req.Name = name
	if err := validBudget(req.Budget); err != nil {
		return req, err
	}
	if len(req.Labels) > maxAskLabels {
		return req, api.E(api.CodeBadRequest, "", "at most %d labels", maxAskLabels)
	}
	for _, f := range append([]string{req.Platform, req.Version, req.InstallID, req.Budget.Memory}, req.Labels...) {
		if len(f) > maxAskField {
			return req, api.E(api.CodeBadRequest, "", "%q is longer than %d characters", f[:maxAskField]+"…", maxAskField)
		}
	}
	req.Labels = emptyIfNil(req.Labels)
	return req, nil
}

// askAgain is the next step for a machine whose request is gone.
const askAgain = "ask to join again (re-run the installer or `pitlane machine join`)"

const joinRequestCols = `id, verify, state, name, cpus, memory, labels, platform, version, install_id, source, created_at, expires_at, decided_by`

func scanJoinRequest(row interface{ Scan(...any) error }, now time.Time) (api.MachineRequest, error) {
	var r api.MachineRequest
	var labels string
	var created, expires int64
	err := row.Scan(&r.ID, &r.Verify, &r.State, &r.Name, &r.Budget.CPUs, &r.Budget.Memory, &labels, &r.Platform,
		&r.Version, &r.InstallID, &r.Source, &created, &expires, &r.DecidedBy)
	if err != nil {
		return r, err
	}
	r.Labels = emptyIfNil(fromJSON[[]string](labels))
	r.CreatedAt, r.ExpiresAt = fromMs(created), fromMs(expires)
	if (r.State == api.RequestPending || r.State == api.RequestApproved) && !now.Before(r.ExpiresAt) {
		r.State = api.RequestExpired
	}
	return r, nil
}

func (s *Store) RequestJoin(ctx context.Context, org string, req api.JoinAsk, source, secretHash string) (api.MachineRequest, error) {
	req, err := checkAsk(req)
	if err != nil {
		return api.MachineRequest{}, err
	}
	var out api.MachineRequest
	err = s.tx(ctx, func(t *txn) error {
		st, err := settings(ctx, t, org)
		if err != nil {
			return err
		}
		if st.JoinRequests == "off" {
			return api.E(api.CodeJoinRequestsOff, "ask an admin for an invite (pitlane machine invite)", "this server takes no join requests (settings join_requests: off)")
		}
		now := ms(t.now)
		if _, err := t.ExecContext(ctx, `DELETE FROM join_requests WHERE org = ? AND expires_at <= ?`, org, now); err != nil {
			return err
		}
		var fromSource, pending int
		if err := t.QueryRowContext(ctx, `SELECT
			COUNT(*) FILTER (WHERE source = ? AND created_at > ?),
			COUNT(*) FILTER (WHERE state = 'pending')
			FROM join_requests WHERE org = ?`, source, ms(t.now.Add(-store.JoinRequestWindow)), org).Scan(&fromSource, &pending); err != nil {
			return err
		}
		if fromSource >= store.MaxJoinRequestsPerSource {
			return api.E(api.CodeBusy, "retry within the hour, or ask an admin for an invite (pitlane machine invite)",
				"%s made %d join requests within the last hour", source, fromSource)
		}
		// A new request from the same install and address replaces its pending one (an installer
		// run again), so the admin sees one request per machine.
		if req.InstallID != "" {
			res, err := t.ExecContext(ctx, `UPDATE join_requests SET state = 'replaced'
				WHERE org = ? AND state = 'pending' AND install_id = ? AND source = ?`, org, req.InstallID, source)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			pending -= int(n)
		}
		if pending >= store.MaxPendingJoinRequests {
			return api.E(api.CodeBusy, "ask an admin to approve or reject the pending requests (machines.requests)",
				"%d join requests are pending already", pending)
		}
		verify, err := t.freeVerify(ctx, org)
		if err != nil {
			return err
		}
		out = api.MachineRequest{ID: newID("jr_"), Verify: verify, State: api.RequestPending, Name: req.Name, Budget: req.Budget,
			Labels: req.Labels, Platform: req.Platform, Version: req.Version, InstallID: req.InstallID, Source: source,
			CreatedAt: fromMs(now), ExpiresAt: fromMs(ms(t.now.Add(store.JoinRequestTTL)))}
		if _, err := t.ExecContext(ctx, `INSERT INTO join_requests (`+joinRequestCols+`, org, secret_hash)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?)`, out.ID, out.Verify, out.State, out.Name, out.Budget.CPUs,
			out.Budget.Memory, toJSON(out.Labels), out.Platform, out.Version, out.InstallID, out.Source, now, ms(out.ExpiresAt),
			org, secretHash); err != nil {
			return err
		}
		return t.emitRequest(ctx, org, api.EvMachineRequested, "", out)
	})
	return out, err
}

// freeVerify returns a verification code no live request of the org uses.
func (t *txn) freeVerify(ctx context.Context, org string) (string, error) {
	for range 100 {
		v := newVerify()
		var n int
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM join_requests WHERE org = ? AND verify = ?`, org, v).Scan(&n); err != nil {
			return "", err
		}
		if n == 0 {
			return v, nil
		}
	}
	return "", errors.New("no free verification code") // 600,000 codes for at most a few hundred rows
}

// emitRequest emits a join request event. It changes nothing the scheduler decides on, so lease
// polls are not woken (the transaction changes nothing else).
func (t *txn) emitRequest(ctx context.Context, org, typ, actor string, r api.MachineRequest) error {
	err := t.emit(ctx, api.Event{Org: org, Type: typ, Actor: actor, Data: map[string]any{
		"request": r.ID, "verify": r.Verify, "name": r.Name, "platform": r.Platform, "source": r.Source}})
	t.sched = false
	return err
}

func (s *Store) JoinRequests(ctx context.Context, org string) ([]api.MachineRequest, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+joinRequestCols+` FROM join_requests
		WHERE org = ? AND state = 'pending' AND expires_at > ? ORDER BY created_at, id`, org, ms(s.now()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.MachineRequest{}
	for rows.Next() {
		r, err := scanJoinRequest(rows, s.now())
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// decide loads the live request ref (id or verification code) for an admin decision.
func (t *txn) decide(ctx context.Context, org, ref string) (api.MachineRequest, error) {
	r, err := scanJoinRequest(t.QueryRowContext(ctx, `SELECT `+joinRequestCols+` FROM join_requests
		WHERE org = ? AND (id = ? OR verify = ?) AND state != 'replaced'`, org, ref, strings.ToUpper(strings.TrimSpace(ref))), t.now)
	if errors.Is(err, sql.ErrNoRows) {
		return r, notFound("join request", ref, "machines.requests")
	}
	return r, err
}

func (s *Store) ApproveJoin(ctx context.Context, org, ref string, o api.ApproveRequest, actor string) (api.MachineRequest, error) {
	var out api.MachineRequest
	err := s.tx(ctx, func(t *txn) error {
		r, err := t.decide(ctx, org, ref)
		if err != nil {
			return err
		}
		if err := undecided(r); err != nil {
			return err
		}
		if o.Name != "" {
			if r.Name, err = machineName(o.Name); err != nil {
				return err
			}
		}
		if o.Budget.CPUs != 0 {
			r.Budget.CPUs = o.Budget.CPUs
		}
		if o.Budget.Memory != "" {
			r.Budget.Memory = o.Budget.Memory
		}
		if err := validBudget(r.Budget); err != nil {
			return err
		}
		if o.Labels != nil {
			r.Labels = o.Labels
		}
		// The machine polls at least every minute; a request approved just before it expires
		// still gets picked up.
		r.State, r.DecidedBy = api.RequestApproved, actor
		if grace := t.now.Add(approvalGrace); grace.After(r.ExpiresAt) {
			r.ExpiresAt = grace
		}
		if _, err := t.ExecContext(ctx, `UPDATE join_requests SET state = ?, name = ?, cpus = ?, memory = ?, labels = ?, decided_by = ?, expires_at = ?
			WHERE id = ?`, r.State, r.Name, r.Budget.CPUs, r.Budget.Memory, toJSON(r.Labels), actor, ms(r.ExpiresAt), r.ID); err != nil {
			return err
		}
		out = r
		return t.emitRequest(ctx, org, api.EvMachineApproved, actor, r)
	})
	return out, err
}

// undecided refuses a decision on a request that is no longer pending.
func undecided(r api.MachineRequest) error {
	switch r.State {
	case api.RequestPending:
		return nil
	case api.RequestExpired:
		return api.E(api.CodeJoinExpired, askAgain, "join request %s expired", r.Verify)
	}
	return api.E(api.CodeConflict, "machines.requests", "join request %s is %s already", r.Verify, r.State)
}

func (s *Store) RejectJoin(ctx context.Context, org, ref, actor string) (api.MachineRequest, error) {
	var out api.MachineRequest
	err := s.tx(ctx, func(t *txn) error {
		r, err := t.decide(ctx, org, ref)
		if err != nil {
			return err
		}
		// An approval can be taken back until the machine has collected its token.
		if err := undecided(r); err != nil && r.State != api.RequestApproved {
			return err
		}
		r.State, r.DecidedBy = api.RequestRejected, actor
		if _, err := t.ExecContext(ctx, `UPDATE join_requests SET state = ?, decided_by = ? WHERE id = ?`, r.State, actor, r.ID); err != nil {
			return err
		}
		out = r
		return t.emitRequest(ctx, org, api.EvMachineRejected, actor, r)
	})
	return out, err
}

// pollable reads the request id for its machine's poll: pending or approved, or the error the
// machine gets for any other state. An unknown id and a wrong secret get the same answer.
func pollable(ctx context.Context, q querier, now time.Time, org, id, secretHash string) (api.MachineRequest, error) {
	r, err := scanJoinRequest(q.QueryRowContext(ctx, `SELECT `+joinRequestCols+` FROM join_requests
		WHERE org = ? AND id = ? AND secret_hash = ?`, org, id, secretHash), now)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return r, api.E(api.CodeJoinExpired, askAgain, "join request %q is unknown or expired", id)
	case err != nil:
		return r, err
	}
	switch r.State {
	case api.RequestRejected:
		return r, api.E(api.CodeJoinRejected, "ask the server's admin", "join request %s was rejected by %s", r.Verify, r.DecidedBy)
	case api.RequestExpired:
		return r, api.E(api.CodeJoinExpired, askAgain, "join request %s expired", r.Verify)
	case api.RequestReplaced:
		return r, api.E(api.CodeJoinExpired, askAgain, "join request %s was replaced by a newer one from this machine", r.Verify)
	case api.RequestJoined:
		return r, api.E(api.CodeConflict, "if this machine lost its token: pitlane machine remove "+r.Name+", then ask to join again",
			"join request %s was collected already", r.Verify)
	}
	return r, nil
}

func (s *Store) CollectJoin(ctx context.Context, org, id, secretHash, tokenHash string) (api.JoinRequestStatus, error) {
	// A pending request is answered with a plain read: machines poll while they wait, and a write
	// transaction would hold the only connection for nothing.
	r, err := pollable(ctx, s.db, s.now(), org, id, secretHash)
	if err != nil || r.State == api.RequestPending {
		return api.JoinRequestStatus{State: r.State, Verify: r.Verify}, err
	}
	var out api.JoinRequestStatus
	err = s.tx(ctx, func(t *txn) error {
		r, err := pollable(ctx, t, t.now, org, id, secretHash) // again: another poll may have collected it
		if err != nil || r.State != api.RequestApproved {
			out = api.JoinRequestStatus{State: r.State, Verify: r.Verify}
			return err
		}
		m, err := t.addMachine(ctx, org, api.JoinRequest{Name: r.Name, Budget: r.Budget, Labels: r.Labels,
			Platform: r.Platform, Version: r.Version}, tokenHash)
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE join_requests SET state = 'joined', name = ? WHERE id = ?`, m.Name, r.ID); err != nil {
			return err
		}
		out = api.JoinRequestStatus{State: api.RequestJoined, Verify: r.Verify, Machine: &m}
		return nil
	})
	return out, err
}
