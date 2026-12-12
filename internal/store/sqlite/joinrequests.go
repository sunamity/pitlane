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

// approvalGrace keeps a request approved just before it expires collectable.
const approvalGrace = 10 * time.Minute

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
		panic(err) // unreachable: crypto/rand crashes the program rather than return a read error
	}
	return int(v.Int64())
}

func newVerify() string {
	return fmt.Sprintf("%s-%04d", verifyWords[randInt(len(verifyWords))], randInt(10000))
}

// askAgain is the next step for a machine whose request is gone.
const askAgain = "ask to join again (re-run the installer or `pitlane machine join`)"

const joinRequestCols = `id, verify, state, name, cpus, memory, job_limit, labels, platform, version, install_id, source, created_at, expires_at, decided_by`

// scanJoinRequest scans joinRequestCols, then any extra columns into extra.
func scanJoinRequest(row interface{ Scan(...any) error }, now time.Time, extra ...any) (api.MachineRequest, error) {
	var r api.MachineRequest
	var labels string
	var created, expires int64
	err := row.Scan(append([]any{&r.ID, &r.Verify, &r.State, &r.Name, &r.Budget.CPUs, &r.Budget.Memory, &r.Budget.Jobs, &labels, &r.Platform,
		&r.Version, &r.InstallID, &r.Source, &created, &expires, &r.DecidedBy}, extra...)...)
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

// replaces is the condition for the pending requests a new request replaces: a machine asking
// again (an installer run again) from the same address, with the same name or install id. A
// machine that never joined has no saved install id, so the name is what stays the same.
const replaces = `state = 'pending' AND source = ? AND (name = ? OR (install_id != '' AND install_id = ?))`

// admit checks whether a request from source may be recorded now: the setting, the limits and
// a token hash no one uses. It only reads, so RequestJoin runs it before it takes the write lock
// (a refused request writes nothing) and again inside the transaction.
func admit(ctx context.Context, q querier, now time.Time, org string, req api.JoinAsk, source string) error {
	st, err := settings(ctx, q, org)
	if err != nil {
		return err
	}
	if st.JoinRequests == "off" {
		return api.E(api.CodeJoinRequestsOff, "ask an admin for an invite (pitlane machine invite)", "this server takes no join requests (settings join_requests: off)")
	}
	// A pending request this one replaces does not count against it.
	var hour, pending, fromSource int
	var hashUsed bool
	if err := q.QueryRowContext(ctx, `SELECT
		COUNT(*) FILTER (WHERE source = ? AND created_at > ?),
		COUNT(*) FILTER (WHERE stays),
		COUNT(*) FILTER (WHERE stays AND source = ?),
		COUNT(*) FILTER (WHERE token_hash = ?) > 0 OR EXISTS (SELECT 1 FROM tokens WHERE hash = ?)
		FROM (SELECT *, state = 'pending' AND expires_at > ? AND NOT (`+replaces+`) AS stays FROM join_requests WHERE org = ?)`,
		source, ms(now.Add(-store.JoinRequestWindow)), source, req.TokenHash, req.TokenHash,
		ms(now), source, req.Name, req.InstallID, org).Scan(&hour, &pending, &fromSource, &hashUsed); err != nil {
		return err
	}
	switch {
	case hour >= store.MaxJoinRequestsPerSource:
		return api.E(api.CodeBusy, "retry within the hour, or ask an admin for an invite (pitlane machine invite)",
			"%s made %d join requests within the last hour", source, hour)
	case fromSource >= store.MaxPendingJoinRequestsPerSource:
		return api.E(api.CodeBusy, "ask an admin to decide the pending requests from this address (machines.requests)",
			"%d join requests from %s are pending already", fromSource, source)
	case pending >= store.MaxPendingJoinRequests:
		return api.E(api.CodeBusy, "ask an admin to approve or reject the pending requests (machines.requests)",
			"%d join requests are pending already", pending)
	case hashUsed:
		return api.E(api.CodeBadRequest, "make a new machine token for this request", "token_hash is in use")
	}
	return nil
}

func (s *Store) RequestJoin(ctx context.Context, org string, req api.JoinAsk, source, secretHash string) (api.MachineRequest, error) {
	req, err := store.CheckJoinAsk(req)
	if err != nil {
		return api.MachineRequest{}, err
	}
	if err := admit(ctx, s.db, s.now(), org, req, source); err != nil {
		return api.MachineRequest{}, err
	}
	var out api.MachineRequest
	err = s.tx(ctx, func(t *txn) error {
		if err := admit(ctx, t, t.now, org, req, source); err != nil { // again: another request may have come first
			return err
		}
		now := ms(t.now)
		if _, err := t.ExecContext(ctx, `DELETE FROM join_requests WHERE org = ? AND expires_at <= ?`, org, now); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE join_requests SET state = 'replaced' WHERE org = ? AND `+replaces,
			org, source, req.Name, req.InstallID); err != nil {
			return err
		}
		verify, err := t.freeVerify(ctx, org)
		if err != nil {
			return err
		}
		out = api.MachineRequest{ID: newID("jr_"), Verify: verify, State: api.RequestPending, Name: req.Name, Budget: req.Budget,
			Labels: req.Labels, Platform: req.Platform, Version: req.Version, InstallID: req.InstallID, Source: source,
			CreatedAt: fromMs(now), ExpiresAt: fromMs(ms(t.now.Add(store.JoinRequestTTL)))}
		if _, err := t.ExecContext(ctx, `INSERT INTO join_requests (`+joinRequestCols+`, org, secret_hash, token_hash)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?)`, out.ID, out.Verify, out.State, out.Name, out.Budget.CPUs,
			out.Budget.Memory, out.Budget.Jobs, toJSON(out.Labels), out.Platform, out.Version, out.InstallID, out.Source, now, ms(out.ExpiresAt),
			org, secretHash, req.TokenHash); err != nil {
			return err
		}
		return t.emitRequest(ctx, org, api.EvMachineRequested, "", out)
	})
	return out, err
}

// freeVerify returns a verification code no request of the org has, whose word no undecided
// request has: admins tell those apart by the word alone (KITE-····).
func (t *txn) freeVerify(ctx context.Context, org string) (string, error) {
	for range 100 {
		v := newVerify()
		var n int
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM join_requests WHERE org = ? AND (verify = ?
			OR (verify LIKE ? AND state IN ('pending', 'approved') AND expires_at > ?))`,
			org, v, strings.Split(v, "-")[0]+"-%", ms(t.now)).Scan(&n); err != nil {
			return "", err
		}
		if n == 0 {
			return v, nil
		}
	}
	// 60 words for at most 20 pending requests (and the approved ones of the last minutes).
	return "", errors.New("no free verification code")
}

// emitRequest records a join request event, which changes nothing the scheduler decides on.
func (t *txn) emitRequest(ctx context.Context, org, typ, actor string, r api.MachineRequest) error {
	return t.record(ctx, api.Event{Org: org, Type: typ, Actor: actor, Data: map[string]any{
		"request": r.ID, "verify": api.MaskVerify(r.Verify), "name": r.Name, "platform": r.Platform, "source": r.Source}})
}

func (s *Store) JoinRequests(ctx context.Context, org string) ([]api.MachineRequest, error) {
	rs, err := s.joinRequests(ctx, s.db, s.now(), `org = ? AND state = 'pending' AND expires_at > ?`, org, ms(s.now()))
	for i := range rs {
		rs[i].Verify = api.MaskVerify(rs[i].Verify)
	}
	return rs, err
}

// joinRequests reads the requests matching where, oldest first.
func (s *Store) joinRequests(ctx context.Context, q querier, now time.Time, where string, args ...any) ([]api.MachineRequest, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+joinRequestCols+` FROM join_requests WHERE `+where+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.MachineRequest{}
	for rows.Next() {
		r, err := scanJoinRequest(rows, now)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// decide loads the live request with the id or the verification code (either may be empty)
// for an admin decision; ref names it in the error.
func (t *txn) decide(ctx context.Context, org, id, code, ref string) (api.MachineRequest, error) {
	r, err := scanJoinRequest(t.QueryRowContext(ctx, `SELECT `+joinRequestCols+` FROM join_requests
		WHERE org = ? AND (id = ? OR verify = ?) AND state != 'replaced'`, org, id, code), t.now)
	if errors.Is(err, sql.ErrNoRows) {
		return r, notFound("join request", ref, "machines.requests")
	}
	return r, err
}

func (s *Store) ApproveJoin(ctx context.Context, org, code string, o api.ApproveRequest, actor string) (api.MachineRequest, error) {
	verify, ok := store.Verify(code)
	if !ok {
		return api.MachineRequest{}, api.E(api.CodeBadRequest, "approve the code the machine shows, as a person read it off its screen",
			"approve takes a verification code like KITE-4821, not %.40q", code)
	}
	var out api.MachineRequest
	err := s.tx(ctx, func(t *txn) error {
		r, err := t.decide(ctx, org, "", verify, code)
		if err != nil {
			return err
		}
		if err := undecided(r); err != nil {
			return err
		}
		if o.Name != "" {
			if r.Name, err = store.MachineName(o.Name); err != nil {
				return err
			}
		}
		if o.Budget.CPUs != 0 {
			r.Budget.CPUs = o.Budget.CPUs
		}
		if o.Budget.Memory != "" {
			r.Budget.Memory = o.Budget.Memory
		}
		if o.Budget.Jobs != 0 {
			r.Budget.Jobs = o.Budget.Jobs
		}
		if err := store.CheckBudget(r.Budget); err != nil {
			return err
		}
		if o.Labels != nil {
			if err := store.CheckLabels(o.Labels); err != nil {
				return err
			}
			r.Labels = o.Labels
		}
		// The machine polls at least every minute; a request approved just before it expires
		// still gets picked up.
		r.State, r.DecidedBy = api.RequestApproved, actor
		if grace := t.now.Add(approvalGrace); grace.After(r.ExpiresAt) {
			r.ExpiresAt = grace
		}
		if _, err := t.ExecContext(ctx, `UPDATE join_requests SET state = ?, name = ?, cpus = ?, memory = ?, job_limit = ?, labels = ?, decided_by = ?, expires_at = ?
			WHERE id = ?`, r.State, r.Name, r.Budget.CPUs, r.Budget.Memory, r.Budget.Jobs, toJSON(r.Labels), actor, ms(r.ExpiresAt), r.ID); err != nil {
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
		return api.E(api.CodeJoinExpired, askAgain, "join request %s expired", api.MaskVerify(r.Verify))
	}
	return api.E(api.CodeConflict, "machines.requests", "join request %s is %s already", api.MaskVerify(r.Verify), r.State)
}

func (s *Store) RejectJoin(ctx context.Context, org, ref, actor string) (api.MachineRequest, error) {
	var out api.MachineRequest
	err := s.tx(ctx, func(t *txn) error {
		code, _ := store.Verify(ref)
		r, err := t.decide(ctx, org, ref, code, ref)
		if err != nil {
			return err
		}
		// An approval can be taken back until the machine has collected its token.
		if err := undecided(r); err != nil && r.State != api.RequestApproved {
			return err
		}
		out, err = t.reject(ctx, org, r, actor)
		return err
	})
	return out, err
}

func (t *txn) reject(ctx context.Context, org string, r api.MachineRequest, actor string) (api.MachineRequest, error) {
	r.State, r.DecidedBy, r.Verify = api.RequestRejected, actor, api.MaskVerify(r.Verify)
	if _, err := t.ExecContext(ctx, `UPDATE join_requests SET state = ?, decided_by = ? WHERE id = ?`, r.State, actor, r.ID); err != nil {
		return r, err
	}
	return r, t.emitRequest(ctx, org, api.EvMachineRejected, actor, r)
}

func (s *Store) RejectJoinSource(ctx context.Context, org, source, actor string) ([]api.MachineRequest, error) {
	var out []api.MachineRequest
	err := s.tx(ctx, func(t *txn) error {
		rs, err := s.joinRequests(ctx, t, t.now, `org = ? AND source = ? AND state IN ('pending', 'approved') AND expires_at > ?`, org, source, ms(t.now))
		if err != nil {
			return err
		}
		out = make([]api.MachineRequest, len(rs))
		for i, r := range rs {
			if out[i], err = t.reject(ctx, org, r, actor); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// pollable reads the request id for its machine's poll: pending, approved or joined, or the
// error the machine gets for any other state. An unknown id and a wrong secret get the same
// answer.
func pollable(ctx context.Context, q querier, now time.Time, org, id, secretHash string) (api.MachineRequest, string, error) {
	var tokenHash string
	r, err := scanJoinRequest(q.QueryRowContext(ctx, `SELECT `+joinRequestCols+`, token_hash FROM join_requests
		WHERE org = ? AND id = ? AND secret_hash = ?`, org, id, secretHash), now, &tokenHash)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return r, "", api.E(api.CodeJoinExpired, askAgain, "join request %q is unknown or expired", id)
	case err != nil:
		return r, "", err
	}
	switch r.State {
	case api.RequestRejected:
		return r, "", api.E(api.CodeJoinRejected, "ask the server's admin", "join request %s was rejected by %s", r.Verify, r.DecidedBy)
	case api.RequestExpired:
		return r, "", api.E(api.CodeJoinExpired, askAgain, "join request %s expired", r.Verify)
	case api.RequestReplaced:
		return r, "", api.E(api.CodeJoinExpired, askAgain, "join request %s was replaced by a newer one from this machine", r.Verify)
	}
	return r, tokenHash, nil
}

// joined answers a poll of a request whose machine has its token: the machine, while a token
// with the request's hash exists.
func (s *Store) joined(ctx context.Context, q querier, org string, r api.MachineRequest, tokenHash string) (api.JoinRequestStatus, error) {
	var name string
	err := q.QueryRowContext(ctx, `SELECT machine FROM tokens WHERE org = ? AND hash = ?`, org, tokenHash).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return api.JoinRequestStatus{}, api.E(api.CodeJoinExpired, askAgain, "the machine that joined with request %s was removed", r.Verify)
	}
	if err != nil {
		return api.JoinRequestStatus{}, err
	}
	m, err := s.machine(ctx, q, org, name)
	if err != nil {
		return api.JoinRequestStatus{}, err
	}
	return api.JoinRequestStatus{State: api.RequestJoined, Verify: r.Verify, Machine: &m}, nil
}

func (s *Store) CollectJoin(ctx context.Context, org, id, secretHash string) (api.JoinRequestStatus, error) {
	// Pending and joined requests are answered with reads: machines poll while they wait, and a
	// write transaction would hold the only connection for nothing.
	r, tokenHash, err := pollable(ctx, s.db, s.now(), org, id, secretHash)
	switch {
	case err != nil:
		return api.JoinRequestStatus{}, err
	case r.State == api.RequestPending:
		return api.JoinRequestStatus{State: r.State, Verify: r.Verify}, nil
	case r.State == api.RequestJoined:
		return s.joined(ctx, s.db, org, r, tokenHash)
	}
	var out api.JoinRequestStatus
	err = s.tx(ctx, func(t *txn) error {
		r, tokenHash, err := pollable(ctx, t, t.now, org, id, secretHash) // again: another poll may have collected it
		if err != nil {
			return err
		}
		switch r.State {
		case api.RequestJoined:
			out, err = s.joined(ctx, t, org, r, tokenHash)
			return err
		case api.RequestApproved: // below
		default:
			return api.E(api.CodeConflict, "", "join request %s is %s", r.Verify, r.State)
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
