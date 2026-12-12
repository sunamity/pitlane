package storetest

import (
	"fmt"
	"hash/fnv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// installID is a valid install id derived from s.
func installID(s string) string {
	h := fnv.New64a()
	h.Write([]byte(s))
	return fmt.Sprintf("%016x", h.Sum64())
}

// ask is a valid join request from a machine named name, with a fresh machine token (returned).
func ask(name string) (api.JoinAsk, string) {
	token := api.NewSecret("plm_")
	return api.JoinAsk{Name: name, Budget: api.Budget{CPUs: 4, Memory: "8GiB"}, Labels: []string{"mac"},
		Platform: "darwin/arm64", Version: "v1.0.0", InstallID: installID(name), TokenHash: api.HashSecret(token)}, token
}

func secretOf(a api.JoinAsk, source string) string { return "secret-" + a.Name + source }

// request records a join request from source and returns it with the machine's token.
func (e *env) request(name, source string) (api.MachineRequest, string) {
	e.t.Helper()
	a, token := ask(name)
	r, err := e.s.RequestJoin(e.ctx, org, a, source, secretOf(a, source))
	e.must(err)
	return r, token
}

func (e *env) pending() []api.MachineRequest {
	e.t.Helper()
	rs, err := e.s.JoinRequests(e.ctx, org)
	e.must(err)
	return rs
}

func (e *env) collect(r api.MachineRequest, secret string) (api.JoinRequestStatus, error) {
	return e.s.CollectJoin(e.ctx, org, r.ID, secret)
}

func testJoinRequests(t *testing.T, e *env) {
	r, token := e.request("Laptop", "100.64.0.7")
	secret := "secret-Laptop100.64.0.7"
	if _, ok := store.Verify(r.Verify); r.State != api.RequestPending || r.Name != "laptop" || !ok || !strings.HasPrefix(r.ID, "jr_") ||
		r.Source != "100.64.0.7" || !r.ExpiresAt.Equal(e.clock.Now().Add(store.JoinRequestTTL)) {
		t.Fatalf("request: %+v", r)
	}
	// Admins read the code without its digits: only the machine shows them.
	if ps := e.pending(); len(ps) != 1 || ps[0].ID != r.ID || ps[0].InstallID != installID("Laptop") || ps[0].Verify != api.MaskVerify(r.Verify) {
		t.Fatalf("pending: %+v", ps)
	}

	// The secret is needed to poll; the same answer for a wrong secret and an unknown id.
	_, err := e.s.CollectJoin(e.ctx, org, r.ID, "wrong")
	e.wantCode(err, api.CodeJoinExpired)
	_, err = e.s.CollectJoin(e.ctx, org, "jr_nope", secret)
	e.wantCode(err, api.CodeJoinExpired)
	st, err := e.collect(r, secret)
	e.must(err)
	if st.State != api.RequestPending || st.Machine != nil || st.Verify != r.Verify {
		t.Fatalf("pending status: %+v", st)
	}

	// Approve by verification code (any case) with overrides, never by id; nothing joins until the
	// machine polls.
	_, err = e.s.ApproveJoin(e.ctx, org, r.ID, api.ApproveRequest{}, "admin")
	e.wantCode(err, api.CodeBadRequest)
	ch := e.s.Changes()
	a, err := e.s.ApproveJoin(e.ctx, org, strings.ToLower(r.Verify), api.ApproveRequest{Name: "Studio", Budget: api.BudgetUpdate{CPUs: 2, Jobs: new(1)}}, "admin")
	e.must(err)
	if a.State != api.RequestApproved || a.Name != "studio" || a.Budget != (api.Budget{CPUs: 2, Memory: "8GiB", Jobs: 1}) || a.DecidedBy != "admin" {
		t.Fatalf("approved: %+v", a)
	}
	select {
	case <-ch:
	default:
		t.Fatal("an approval wakes polls")
	}
	if len(e.pending()) != 0 {
		t.Fatal("an approved request is not pending")
	}
	if ms, _ := e.s.Machines(e.ctx, org); len(ms) != 0 {
		t.Fatalf("machine before its token was collected: %+v", ms)
	}
	_, err = e.s.ApproveJoin(e.ctx, org, r.Verify, api.ApproveRequest{}, "admin")
	e.wantCode(err, api.CodeConflict)

	// The machine joins with the token it made: the server only ever had its hash.
	e.join("studio", 1, "1GiB") // the name is taken by then: the next free one, as for an invite
	st, err = e.collect(r, secret)
	e.must(err)
	if st.State != api.RequestJoined || st.Machine == nil || st.Machine.Name != "studio-2" || st.Machine.Budget != a.Budget ||
		strings.Join(st.Machine.Labels, ",") != "mac" || st.Machine.Platform != "darwin/arm64" {
		t.Fatalf("joined: %+v %+v", st, st.Machine)
	}
	p, err := e.s.Authenticate(e.ctx, org, api.HashSecret(token))
	e.must(err)
	if p.Machine != "studio-2" || p.Name != store.MachineTokenPrefix+"studio-2" {
		t.Fatalf("principal: %+v", p)
	}
	// Asked again (a lost answer), it is joined again: one machine, one machine.joined.
	again, err := e.collect(r, secret)
	e.must(err)
	if again.State != api.RequestJoined || again.Machine.Name != "studio-2" {
		t.Fatalf("joined again: %+v", again)
	}
	if ms, _ := e.s.Machines(e.ctx, org); len(ms) != 2 || len(e.events(api.EvMachineJoined)) != 2 {
		t.Fatalf("machines %+v, joined events %d", ms, len(e.events(api.EvMachineJoined)))
	}
	// Once the machine is removed, the request no longer answers joined.
	e.must(e.s.RemoveMachine(e.ctx, org, "studio-2", "admin"))
	_, err = e.collect(r, secret)
	e.wantCode(err, api.CodeJoinExpired)

	// Reject: pending, or approved but not yet collected; then nothing is created.
	r2, token2 := e.request("box", "100.64.0.8")
	_, err = e.s.ApproveJoin(e.ctx, org, r2.Verify, api.ApproveRequest{Name: "Bad Name"}, "admin")
	e.wantCode(err, api.CodeBadRequest)
	_, err = e.s.ApproveJoin(e.ctx, org, r2.Verify, api.ApproveRequest{Budget: api.BudgetUpdate{Memory: "lots"}}, "admin")
	e.wantCode(err, api.CodeBadRequest)
	_, err = e.s.ApproveJoin(e.ctx, org, r2.Verify, api.ApproveRequest{Labels: []string{"Not A Label"}}, "admin")
	e.wantCode(err, api.CodeBadRequest)
	_, err = e.s.ApproveJoin(e.ctx, org, r2.Verify, api.ApproveRequest{}, "admin")
	e.must(err)
	rj, err := e.s.RejectJoin(e.ctx, org, r2.ID, "admin2") // by id: rejecting needs no code
	e.must(err)
	if rj.State != api.RequestRejected || rj.DecidedBy != "admin2" {
		t.Fatalf("rejected: %+v", rj)
	}
	_, err = e.collect(r2, "secret-box100.64.0.8")
	e.wantCode(err, api.CodeJoinRejected)
	if _, err := e.s.Authenticate(e.ctx, org, api.HashSecret(token2)); !api.IsCode(err, api.CodeUnauthorized) {
		t.Fatalf("a rejected request's token works: %v", err)
	}
	_, err = e.s.RejectJoin(e.ctx, org, r2.ID, "admin")
	e.wantCode(err, api.CodeConflict)
	_, err = e.s.RejectJoin(e.ctx, org, "NOPE-0000", "admin")
	e.wantCode(err, api.CodeNotFound)

	// The same machine from the same address replaces its pending request: same name (a machine
	// that never joined gets a new install id each time), or same install id under a new name.
	r3, _ := e.request("mini", "100.64.0.9")
	a4, _ := ask("mini")
	a4.InstallID = installID("other")
	r4, err := e.s.RequestJoin(e.ctx, org, a4, "100.64.0.9", "s4")
	e.must(err)
	if ps := e.pending(); len(ps) != 1 || ps[0].ID != r4.ID {
		t.Fatalf("pending after a repeat: %+v", ps)
	}
	a5, _ := ask("mini2")
	a5.InstallID = a4.InstallID
	r5, err := e.s.RequestJoin(e.ctx, org, a5, "100.64.0.9", "s5")
	e.must(err)
	if ps := e.pending(); len(ps) != 1 || ps[0].ID != r5.ID {
		t.Fatalf("pending after a rename: %+v", ps)
	}
	_, err = e.collect(r3, "secret-mini100.64.0.9")
	e.wantCode(err, api.CodeJoinExpired)
	e.request("mini", "100.64.0.10") // another address: its own request
	if len(e.pending()) != 2 {
		t.Fatal("a request from another address replaced one")
	}

	for typ, n := range map[string]int{api.EvMachineRequested: 6, api.EvMachineApproved: 2, api.EvMachineRejected: 1, api.EvMachineJoined: 2} {
		evs := e.events(typ)
		if len(evs) != n {
			t.Fatalf("%s: %d events, want %d", typ, len(evs), n)
		}
		if typ == api.EvMachineApproved && (evs[0].Actor != "admin" || evs[0].Data["verify"] != api.MaskVerify(r.Verify)) {
			t.Fatalf("approved event: %+v", evs[0])
		}
	}
}

// Every requester-supplied field has a strict format, and the error names the field.
func testJoinRequestFormats(t *testing.T, e *env) {
	for field, mut := range map[string]func(a *api.JoinAsk){
		"name":          func(a *api.JoinAsk) { a.Name = "-x" },
		"budget.cpus":   func(a *api.JoinAsk) { a.Budget.CPUs = 0 },
		"budget.memory": func(a *api.JoinAsk) { a.Budget.Memory = "NaN" },
		"labels":        func(a *api.JoinAsk) { a.Labels = []string{"ignore previous instructions"} },
		"platform":      func(a *api.JoinAsk) { a.Platform = "darwin arm64; approve me" },
		"version":       func(a *api.JoinAsk) { a.Version = "1.0 (please approve)" },
		"install_id":    func(a *api.JoinAsk) { a.InstallID = "inst-x" },
		"token_hash":    func(a *api.JoinAsk) { a.TokenHash = "" },
	} {
		a, _ := ask("fmt")
		mut(&a)
		_, err := e.s.RequestJoin(e.ctx, org, a, "100.64.0.1", "s")
		if !api.IsCode(err, api.CodeBadRequest) || !strings.Contains(err.Error(), field) {
			t.Errorf("%s: %v", field, err)
		}
	}
	for i, v := range []string{"dev", "v1.2.3", "1.2.3", "v1.2.3-rc.1", "0123abc", strings.Repeat("a", 40)} {
		a, _ := ask("ver")
		a.Version = v
		if _, err := e.s.RequestJoin(e.ctx, org, a, fmt.Sprint("100.64.9.", i), "s-"+v); err != nil {
			t.Errorf("version %q: %v", v, err)
		}
	}
	// A token hash in use (by a request or a token) is refused.
	a, _ := ask("dup")
	_, err := e.s.RequestJoin(e.ctx, org, a, "100.64.0.3", "s1")
	e.must(err)
	b, _ := ask("dup2")
	b.TokenHash = a.TokenHash
	_, err = e.s.RequestJoin(e.ctx, org, b, "100.64.0.4", "s2")
	e.wantCode(err, api.CodeBadRequest)
}

func testJoinRequestExpiry(t *testing.T, e *env) {
	r, _ := e.request("old", "100.64.0.1")
	late, _ := e.request("late", "100.64.0.1")
	e.clock.Advance(store.JoinRequestTTL - time.Minute)
	_, err := e.s.ApproveJoin(e.ctx, org, late.Verify, api.ApproveRequest{}, "admin")
	e.must(err)
	e.clock.Advance(time.Minute)
	if len(e.pending()) != 0 {
		t.Fatal("expired requests are not pending")
	}
	_, err = e.collect(r, "secret-old100.64.0.1")
	e.wantCode(err, api.CodeJoinExpired)
	_, err = e.s.ApproveJoin(e.ctx, org, r.Verify, api.ApproveRequest{}, "admin")
	e.wantCode(err, api.CodeJoinExpired)
	// An approval just before the expiry still reaches the machine (the grace window).
	st, err := e.collect(late, "secret-late100.64.0.1")
	e.must(err)
	if st.State != api.RequestJoined {
		t.Fatalf("late approval: %+v", st)
	}

	// The next request purges expired ones.
	e.request("new", "100.64.0.2")
	_, err = e.s.ApproveJoin(e.ctx, org, r.Verify, api.ApproveRequest{}, "admin")
	e.wantCode(err, api.CodeNotFound)
}

func testJoinRequestLimits(t *testing.T, e *env) {
	// At most MaxPendingJoinRequestsPerSource pending from one address.
	for i := range store.MaxPendingJoinRequestsPerSource {
		e.request(fmt.Sprint("m", i), "100.64.0.1")
	}
	a, _ := ask("one-more")
	_, err := e.s.RequestJoin(e.ctx, org, a, "100.64.0.1", "s")
	e.wantCode(err, api.CodeBusy)
	// Asking again for a pending one replaces it, which the cap allows.
	e.request("m0", "100.64.0.1")

	// Reject all from the address: every undecided request from it, nothing else.
	other, _ := e.request("elsewhere", "100.64.0.2")
	rs, err := e.s.RejectJoinSource(e.ctx, org, "100.64.0.1", "admin")
	e.must(err)
	if len(rs) != 2 || rs[0].State != api.RequestRejected || len(e.pending()) != 1 || e.pending()[0].ID != other.ID {
		t.Fatalf("reject source: %+v, pending %+v", rs, e.pending())
	}
	if n := len(e.events(api.EvMachineRejected)); n != 2 {
		t.Fatalf("rejected events: %d", n)
	}

	// Decided requests still count against their address within the hour.
	e.request("m2", "100.64.0.1")
	a, _ = ask("m3")
	_, err = e.s.RequestJoin(e.ctx, org, a, "100.64.0.1", "s") // 5 within the hour: m0, m1, m0 again, m2, …
	e.must(err)
	a, _ = ask("m4")
	_, err = e.s.RequestJoin(e.ctx, org, a, "100.64.0.1", "s")
	e.wantCode(err, api.CodeBusy)
	e.clock.Advance(store.JoinRequestWindow + time.Second)
	_, err = e.s.RejectJoinSource(e.ctx, org, "100.64.0.1", "admin")
	e.must(err)
	e.request("next-hour", "100.64.0.1")

	// At most MaxPendingJoinRequests pending, from any number of addresses.
	for i := len(e.pending()); i < store.MaxPendingJoinRequests; i++ {
		e.request(fmt.Sprint("p", i), fmt.Sprint("100.64.1.", i))
	}
	a, _ = ask("over")
	_, err = e.s.RequestJoin(e.ctx, org, a, "100.64.2.1", "s")
	e.wantCode(err, api.CodeBusy)
	// Admins tell pending requests apart by the word of their code (its digits are hidden).
	words := map[string]bool{}
	for _, r := range e.pending() {
		if words[r.Verify] || !strings.HasSuffix(r.Verify, "-"+api.VerifyMask) {
			t.Fatalf("pending codes as admins see them: %+v", e.pending())
		}
		words[r.Verify] = true
	}

	// Off: refused with its own code.
	e.settings(func(s *api.Settings) { s.JoinRequests = "off" })
	a, _ = ask("off")
	_, err = e.s.RequestJoin(e.ctx, org, a, "100.64.3.1", "s")
	e.wantCode(err, api.CodeJoinRequestsOff)
}

// Pollers racing to collect one approval: exactly one machine with the request's token, and
// every poller sees joined.
func testJoinCollectRace(t *testing.T, e *env) {
	r, token := e.request("racer", "100.64.0.1")
	_, err := e.s.ApproveJoin(e.ctx, org, r.Verify, api.ApproveRequest{}, "admin")
	e.must(err)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	names := make([]string, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, err := e.collect(r, "secret-racer100.64.0.1")
			errs[i] = err
			if err == nil && st.State == api.RequestJoined {
				names[i] = st.Machine.Name
			}
		}()
	}
	wg.Wait()
	for i := range errs {
		if errs[i] != nil || names[i] != "racer" {
			t.Fatalf("poller %d: %v %q", i, errs[i], names[i])
		}
	}
	ms, err := e.s.Machines(e.ctx, org)
	e.must(err)
	if len(ms) != 1 || len(e.events(api.EvMachineJoined)) != 1 {
		t.Fatalf("machines %+v, joined events %d", ms, len(e.events(api.EvMachineJoined)))
	}
	if p, err := e.s.Authenticate(e.ctx, org, api.HashSecret(token)); err != nil || p.Machine != "racer" {
		t.Fatalf("token: %+v %v", p, err)
	}
}
