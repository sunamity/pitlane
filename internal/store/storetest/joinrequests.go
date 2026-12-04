package storetest

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

func ask(name string) api.JoinAsk {
	return api.JoinAsk{Name: name, Budget: api.Budget{CPUs: 4, Memory: "8GiB"}, Labels: []string{"mac"},
		Platform: "darwin/arm64", Version: "v1", InstallID: "inst-" + name}
}

func (e *env) request(a api.JoinAsk, source string) api.MachineRequest {
	e.t.Helper()
	r, err := e.s.RequestJoin(e.ctx, org, a, source, "secret-"+a.Name+source)
	e.must(err)
	return r
}

func (e *env) pending() []api.MachineRequest {
	e.t.Helper()
	rs, err := e.s.JoinRequests(e.ctx, org)
	e.must(err)
	return rs
}

var verifyRE = regexp.MustCompile(`^[A-Z]+-[0-9]{4}$`)

func testJoinRequests(t *testing.T, e *env) {
	r := e.request(ask("Laptop"), "100.64.0.7")
	if r.State != api.RequestPending || r.Name != "laptop" || !verifyRE.MatchString(r.Verify) || !strings.HasPrefix(r.ID, "jr_") ||
		r.Source != "100.64.0.7" || !r.ExpiresAt.Equal(e.clock.Now().Add(store.JoinRequestTTL)) {
		t.Fatalf("request: %+v", r)
	}
	if ps := e.pending(); len(ps) != 1 || ps[0].ID != r.ID || ps[0].InstallID != "inst-Laptop" {
		t.Fatalf("pending: %+v", ps)
	}

	// The secret is needed to poll; the same answer for a wrong secret and an unknown id.
	_, err := e.s.CollectJoin(e.ctx, org, r.ID, "wrong", "tok")
	e.wantCode(err, api.CodeJoinExpired)
	_, err = e.s.CollectJoin(e.ctx, org, "jr_nope", "secret-Laptop100.64.0.7", "tok")
	e.wantCode(err, api.CodeJoinExpired)
	st, err := e.s.CollectJoin(e.ctx, org, r.ID, "secret-Laptop100.64.0.7", "tok")
	e.must(err)
	if st.State != api.RequestPending || st.Machine != nil || st.Verify != r.Verify {
		t.Fatalf("pending status: %+v", st)
	}

	// Approve by verification code (any case) with overrides; nothing joins until the machine polls.
	ch := e.s.Changes()
	a, err := e.s.ApproveJoin(e.ctx, org, strings.ToLower(r.Verify), api.ApproveRequest{Name: "Studio", Budget: api.Budget{CPUs: 2}}, "admin")
	e.must(err)
	if a.State != api.RequestApproved || a.Name != "studio" || a.Budget != (api.Budget{CPUs: 2, Memory: "8GiB"}) || a.DecidedBy != "admin" {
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
	_, err = e.s.ApproveJoin(e.ctx, org, r.ID, api.ApproveRequest{}, "admin")
	e.wantCode(err, api.CodeConflict)

	e.join("studio", 1, "1GiB") // the name is taken by then: the next free one, as for an invite
	st, err = e.s.CollectJoin(e.ctx, org, r.ID, "secret-Laptop100.64.0.7", "mtok-studio")
	e.must(err)
	if st.State != api.RequestJoined || st.Machine == nil || st.Machine.Name != "studio-2" || st.Machine.Budget.CPUs != 2 ||
		strings.Join(st.Machine.Labels, ",") != "mac" || st.Machine.Platform != "darwin/arm64" {
		t.Fatalf("joined: %+v %+v", st, st.Machine)
	}
	p, err := e.s.Authenticate(e.ctx, org, "mtok-studio")
	e.must(err)
	if p.Machine != "studio-2" || p.Name != store.MachineTokenPrefix+"studio-2" {
		t.Fatalf("principal: %+v", p)
	}
	// The token is delivered once.
	_, err = e.s.CollectJoin(e.ctx, org, r.ID, "secret-Laptop100.64.0.7", "mtok-again")
	e.wantCode(err, api.CodeConflict)
	_, err = e.s.Authenticate(e.ctx, org, "mtok-again")
	e.wantCode(err, api.CodeUnauthorized)

	// Reject: pending, or approved but not yet collected.
	r2 := e.request(ask("box"), "100.64.0.8")
	_, err = e.s.ApproveJoin(e.ctx, org, r2.ID, api.ApproveRequest{Name: "Bad Name"}, "admin")
	e.wantCode(err, api.CodeBadRequest)
	_, err = e.s.ApproveJoin(e.ctx, org, r2.ID, api.ApproveRequest{Budget: api.Budget{Memory: "lots"}}, "admin")
	e.wantCode(err, api.CodeBadRequest)
	_, err = e.s.ApproveJoin(e.ctx, org, r2.ID, api.ApproveRequest{}, "admin")
	e.must(err)
	rj, err := e.s.RejectJoin(e.ctx, org, r2.Verify, "admin2")
	e.must(err)
	if rj.State != api.RequestRejected || rj.DecidedBy != "admin2" {
		t.Fatalf("rejected: %+v", rj)
	}
	_, err = e.s.CollectJoin(e.ctx, org, r2.ID, "secret-box100.64.0.8", "tok-box")
	e.wantCode(err, api.CodeJoinRejected)
	_, err = e.s.RejectJoin(e.ctx, org, r2.ID, "admin")
	e.wantCode(err, api.CodeConflict)
	_, err = e.s.RejectJoin(e.ctx, org, "NOPE-0000", "admin")
	e.wantCode(err, api.CodeNotFound)

	// Validation, as a join.
	_, err = e.s.RequestJoin(e.ctx, org, api.JoinAsk{Name: "-x", Budget: api.Budget{CPUs: 1, Memory: "1GiB"}}, "a", "s")
	e.wantCode(err, api.CodeBadRequest)
	_, err = e.s.RequestJoin(e.ctx, org, api.JoinAsk{Name: "x", Budget: api.Budget{CPUs: 0, Memory: "1GiB"}}, "a", "s")
	e.wantCode(err, api.CodeBadRequest)
	_, err = e.s.RequestJoin(e.ctx, org, api.JoinAsk{Name: "x", Budget: api.Budget{CPUs: 1, Memory: "1GiB"}, Version: strings.Repeat("v", store.MaxJoinAskField+1)}, "a", "s")
	e.wantCode(err, api.CodeBadRequest)

	// The same machine from the same address replaces its pending request: same name (a machine
	// that never joined gets a new install id each time), or same install id under a new name.
	r3 := e.request(ask("mini"), "100.64.0.9")
	again := ask("mini")
	again.InstallID = "inst-new"
	r4 := e.request(again, "100.64.0.9")
	if ps := e.pending(); len(ps) != 1 || ps[0].ID != r4.ID {
		t.Fatalf("pending after a repeat: %+v", ps)
	}
	renamed := again
	renamed.Name = "mini2"
	r4 = e.request(renamed, "100.64.0.9")
	if ps := e.pending(); len(ps) != 1 || ps[0].ID != r4.ID {
		t.Fatalf("pending after a rename: %+v", ps)
	}
	_, err = e.s.CollectJoin(e.ctx, org, r3.ID, "secret-mini100.64.0.9", "t")
	e.wantCode(err, api.CodeJoinExpired)
	e.request(ask("mini"), "100.64.0.10") // another address: its own request
	if len(e.pending()) != 2 {
		t.Fatal("a request from another address replaced one")
	}

	for typ, n := range map[string]int{api.EvMachineRequested: 6, api.EvMachineApproved: 2, api.EvMachineRejected: 1, api.EvMachineJoined: 2} {
		evs := e.events(typ)
		if len(evs) != n {
			t.Fatalf("%s: %d events, want %d", typ, len(evs), n)
		}
		if typ == api.EvMachineApproved && (evs[0].Actor != "admin" || evs[0].Data["verify"] != r.Verify) {
			t.Fatalf("approved event: %+v", evs[0])
		}
	}
}

func testJoinRequestExpiry(t *testing.T, e *env) {
	r := e.request(ask("old"), "100.64.0.1")
	late := e.request(ask("late"), "100.64.0.1")
	e.clock.Advance(store.JoinRequestTTL - time.Minute)
	_, err := e.s.ApproveJoin(e.ctx, org, late.ID, api.ApproveRequest{}, "admin")
	e.must(err)
	e.clock.Advance(time.Minute)
	if len(e.pending()) != 0 {
		t.Fatal("expired requests are not pending")
	}
	_, err = e.s.CollectJoin(e.ctx, org, r.ID, "secret-old100.64.0.1", "t")
	e.wantCode(err, api.CodeJoinExpired)
	_, err = e.s.ApproveJoin(e.ctx, org, r.Verify, api.ApproveRequest{}, "admin")
	e.wantCode(err, api.CodeJoinExpired)
	// An approval just before the expiry still reaches the machine.
	st, err := e.s.CollectJoin(e.ctx, org, late.ID, "secret-late100.64.0.1", "t-late")
	e.must(err)
	if st.State != api.RequestJoined {
		t.Fatalf("late approval: %+v", st)
	}

	// The next request purges expired ones.
	e.request(ask("new"), "100.64.0.2")
	_, err = e.s.ApproveJoin(e.ctx, org, r.ID, api.ApproveRequest{}, "admin")
	e.wantCode(err, api.CodeNotFound)
}

func testJoinRequestLimits(t *testing.T, e *env) {
	for i := range store.MaxJoinRequestsPerSource {
		e.request(ask(fmt.Sprint("m", i)), "100.64.0.1")
	}
	_, err := e.s.RequestJoin(e.ctx, org, ask("one-more"), "100.64.0.1", "s")
	e.wantCode(err, api.CodeBusy)
	// Decided requests still count against their address within the hour.
	_, err = e.s.RejectJoin(e.ctx, org, e.pending()[0].ID, "admin")
	e.must(err)
	_, err = e.s.RequestJoin(e.ctx, org, ask("one-more"), "100.64.0.1", "s")
	e.wantCode(err, api.CodeBusy)
	e.clock.Advance(store.JoinRequestWindow + time.Second)
	e.request(ask("next-hour"), "100.64.0.1")

	// At most MaxPendingJoinRequests pending, from any number of addresses.
	for i := len(e.pending()); i < store.MaxPendingJoinRequests; i++ {
		e.request(ask(fmt.Sprint("p", i)), fmt.Sprint("100.64.1.", i))
	}
	_, err = e.s.RequestJoin(e.ctx, org, ask("over"), "100.64.2.1", "s")
	e.wantCode(err, api.CodeBusy)

	// Off: refused with its own code.
	e.settings(func(s *api.Settings) { s.JoinRequests = "off" })
	_, err = e.s.RequestJoin(e.ctx, org, ask("off"), "100.64.3.1", "s")
	e.wantCode(err, api.CodeJoinRequestsOff)
}
