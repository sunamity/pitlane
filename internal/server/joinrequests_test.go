package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

func joinAsk(name string) api.JoinAsk {
	return api.JoinAsk{Name: name, Budget: api.Budget{CPUs: 2, Memory: "4GiB"}, Labels: []string{"mac"},
		Platform: "darwin/arm64", Version: "test", InstallID: "inst-" + name}
}

// ask creates a join request without a token.
func (h *harness) ask(name string) api.JoinAskResult {
	h.t.Helper()
	var r api.JoinAskResult
	h.call("POST", "/v1/machines/requests", "", joinAsk(name), &r)
	if r.ID == "" || !strings.HasPrefix(r.Secret, "plr_") || r.Verify == "" {
		h.t.Fatalf("request: %+v", r)
	}
	return r
}

// poll polls a join request with its secret.
func (h *harness) poll(id, secret string, waitMs int) (*http.Response, []byte) {
	h.t.Helper()
	req, err := http.NewRequest("GET", h.ts.URL+"/v1/machines/requests/"+id+"?wait_ms="+strconv.Itoa(waitMs), nil)
	if err != nil {
		h.t.Fatal(err)
	}
	if secret != "" {
		req.Header.Set(api.HeaderRequestSecret, secret)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp, data
}

func (h *harness) pollStatus(id, secret string, waitMs int) api.JoinRequestStatus {
	h.t.Helper()
	resp, data := h.poll(id, secret, waitMs)
	if resp.StatusCode != 200 {
		h.t.Fatalf("poll: %d %s", resp.StatusCode, data)
	}
	var st api.JoinRequestStatus
	if err := json.Unmarshal(data, &st); err != nil {
		h.t.Fatal(err)
	}
	return st
}

func (h *harness) pollFails(id, secret, code string) {
	h.t.Helper()
	resp, data := h.poll(id, secret, 0)
	var e api.Error
	json.Unmarshal(data, &e)
	if e.Code != code || resp.StatusCode != api.StatusOf(code) {
		h.t.Fatalf("poll: %d %s, want %s", resp.StatusCode, data, code)
	}
}

func TestJoinRequestApprove(t *testing.T) {
	h := newHarness(t)
	r := h.ask("Laptop")

	// The secret, and only the right one, polls the request.
	h.pollFails(r.ID, "", api.CodeUnauthorized)
	h.pollFails(r.ID, "plr_wrong", api.CodeJoinExpired)
	h.pollFails("jr_unknown", r.Secret, api.CodeJoinExpired)
	if st := h.pollStatus(r.ID, r.Secret, 0); st.State != api.RequestPending || st.Token != "" || st.Verify != r.Verify {
		t.Fatalf("pending: %+v", st)
	}

	// Admins see it; other tokens do not.
	var reqs []api.MachineRequest
	h.call("GET", "/v1/machines/requests", h.admin, nil, &reqs)
	if len(reqs) != 1 || reqs[0].Verify != r.Verify || reqs[0].Name != "laptop" || reqs[0].Source != "127.0.0.1" ||
		reqs[0].Platform != "darwin/arm64" || reqs[0].Budget.CPUs != 2 {
		t.Fatalf("requests: %+v", reqs)
	}
	op := h.token("ops", api.ScopeOperate)
	h.fail("GET", "/v1/machines/requests", op, nil, api.CodeForbidden)
	h.fail("POST", "/v1/machines/requests/"+r.Verify+"/approve", op, api.ApproveRequest{}, api.CodeForbidden)
	h.fail("POST", "/v1/machines/requests/"+r.Verify+"/approve", "", api.ApproveRequest{}, api.CodeUnauthorized)

	// A long poll returns as soon as an admin approves.
	got := make(chan api.JoinRequestStatus, 1)
	go func() { got <- h.pollStatus(r.ID, r.Secret, 10000) }()
	time.Sleep(100 * time.Millisecond)
	var approved api.MachineRequest
	h.call("POST", "/v1/machines/requests/"+strings.ToLower(r.Verify)+"/approve", h.admin,
		api.ApproveRequest{Name: "studio", Labels: []string{"gpu"}}, &approved)
	if approved.State != api.RequestApproved || approved.Name != "studio" || approved.DecidedBy != "admin" {
		t.Fatalf("approve: %+v", approved)
	}
	var st api.JoinRequestStatus
	select {
	case st = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the poll did not return on approval")
	}
	if st.State != api.RequestJoined || !strings.HasPrefix(st.Token, "plm_") || st.Machine == nil || st.Machine.Name != "studio" ||
		strings.Join(st.Machine.Labels, ",") != "gpu" {
		t.Fatalf("joined: %+v", st)
	}
	var self api.Machine
	h.call("GET", "/v1/machine", st.Token, nil, &self)
	if self.Name != "studio" {
		t.Fatalf("machine.self: %+v", self)
	}
	// Delivered once.
	h.pollFails(r.ID, r.Secret, api.CodeConflict)

	var evs []api.Event
	h.call("GET", "/v1/events/list?types=machine.requested,machine.approved,machine.joined", h.admin, nil, &evs)
	if len(evs) != 3 || evs[1].Actor != "admin" || evs[2].Actor != store.MachineTokenPrefix+"studio" {
		t.Fatalf("events: %+v", evs)
	}
}

func TestJoinRequestRejectAndReplace(t *testing.T) {
	h := newHarness(t)
	r := h.ask("box")
	var rej api.MachineRequest
	h.call("POST", "/v1/machines/requests/"+r.ID+"/reject", h.admin, nil, &rej)
	if rej.State != api.RequestRejected {
		t.Fatalf("reject: %+v", rej)
	}
	h.pollFails(r.ID, r.Secret, api.CodeJoinRejected)
	h.fail("POST", "/v1/machines/requests/"+r.ID+"/approve", h.admin, api.ApproveRequest{}, api.CodeConflict)

	// Asking again from the same install replaces the pending request: the old one is expired.
	a := h.ask("mini")
	b := h.ask("mini")
	h.pollFails(a.ID, a.Secret, api.CodeJoinExpired)
	if st := h.pollStatus(b.ID, b.Secret, 0); st.State != api.RequestPending {
		t.Fatalf("newer request: %+v", st)
	}
	var ms []api.Machine
	h.call("GET", "/v1/machines", h.admin, nil, &ms)
	if len(ms) != 0 {
		t.Fatalf("machines: %+v", ms)
	}
}

func TestJoinRequestLimitsAndSetting(t *testing.T) {
	h := newHarness(t)
	// Bad input is refused before it is stored.
	h.fail("POST", "/v1/machines/requests", "", api.JoinAsk{Name: "Bad Name", Budget: api.Budget{CPUs: 1, Memory: "1GiB"}}, api.CodeBadRequest)
	h.fail("POST", "/v1/machines/requests", "", []byte(`{"name":"x","labels":["`+strings.Repeat("a", maxAsk)+`"]}`), api.CodeBadRequest)

	for i := range store.MaxJoinRequestsPerSource {
		h.ask("m" + strconv.Itoa(i))
	}
	e, _ := h.fail("POST", "/v1/machines/requests", "", joinAsk("one-more"), api.CodeBusy)
	if e.Next == "" {
		t.Fatalf("busy without next: %+v", e)
	}

	var st api.Settings
	h.call("GET", "/v1/settings", h.admin, nil, &st)
	if st.JoinRequests != "on" {
		t.Fatalf("default join_requests: %q", st.JoinRequests)
	}
	st.JoinRequests = "off"
	h.call("PUT", "/v1/settings", h.admin, st, &st)
	e, _ = h.fail("POST", "/v1/machines/requests", "", joinAsk("off"), api.CodeJoinRequestsOff)
	if !strings.Contains(e.Next, "invite") {
		t.Fatalf("next: %+v", e)
	}
}
