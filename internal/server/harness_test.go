package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

type harness struct {
	t     *testing.T
	srv   *Server
	ts    *httptest.Server
	admin string
	// stopRun ends the server's background loops (Run) as a shutdown does; stopped is closed when
	// Run has returned.
	stopRun context.CancelFunc
	stopped chan struct{}
}

func newHarness(t *testing.T) *harness { return newHarnessWith(t, Options{}) }

// newHarnessAt is newHarness with the server's clock (nil: the real one).
func newHarnessAt(t *testing.T, now func() time.Time) *harness {
	return newHarnessWith(t, Options{Now: now})
}

// newHarnessWith is newHarness with options; DataDir and Logger are filled in.
func newHarnessWith(t *testing.T, opts Options) *harness { return newHarnessSetup(t, opts, nil) }

// newHarnessSetup is newHarnessWith, with setup run on the server before it serves or runs
// anything (to wrap its store or shrink its limits).
func newHarnessSetup(t *testing.T, opts Options, setup func(*Server)) *harness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	opts.DataDir, opts.Logger = t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		setup(srv)
	}
	created, err := srv.EnsureAdminToken(ctx)
	if err != nil || !created {
		t.Fatalf("admin token: %v %v", created, err)
	}
	if again, _ := srv.EnsureAdminToken(ctx); again {
		t.Fatal("a second admin token was created")
	}
	st, err := os.Stat(srv.AdminTokenPath())
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("admin.token: %v %v", st, err)
	}
	secret, _ := os.ReadFile(srv.AdminTokenPath())

	ts := httptest.NewServer(srv.Handler())
	reaped := make(chan struct{})
	go func() {
		defer close(reaped)
		srv.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		ts.Close()
		<-reaped
		srv.Close()
	})
	return &harness{t: t, srv: srv, ts: ts, admin: string(secret), stopRun: cancel, stopped: reaped}
}

// stopLoops stops Run and waits for it, so a test may swap srv.store: requests and direct ticks
// still work.
func (h *harness) stopLoops() {
	h.stopRun()
	<-h.stopped
}

// do sends a request; body is nil, []byte (raw) or a value sent as JSON.
func (h *harness) do(method, path, token string, body any) (*http.Response, []byte) {
	h.t.Helper()
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		r = bytes.NewReader(b)
	default:
		data, err := json.Marshal(b)
		if err != nil {
			h.t.Fatal(err)
		}
		r = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, h.ts.URL+path, r)
	if err != nil {
		h.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return h.send(req)
}

// send sends a prepared request and reads the whole response.
func (h *harness) send(req *http.Request) (*http.Response, []byte) {
	h.t.Helper()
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

// call expects status 200 (or 204 when out is nil) and decodes the JSON result into out.
func (h *harness) call(method, path, token string, body, out any) *http.Response {
	h.t.Helper()
	resp, data := h.do(method, path, token, body)
	want := http.StatusOK
	if out == nil {
		want = http.StatusNoContent
	}
	if resp.StatusCode != want {
		h.t.Fatalf("%s %s: status %d, want %d: %s", method, path, resp.StatusCode, want, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			h.t.Fatalf("%s %s: decoding %s: %v", method, path, data, err)
		}
	}
	return resp
}

// fail expects an api.Error with the code (and its status).
func (h *harness) fail(method, path, token string, body any, code string) (api.Error, *http.Response) {
	h.t.Helper()
	resp, data := h.do(method, path, token, body)
	return h.wantError(method+" "+path, resp, data, code), resp
}

// wantError expects data to be an api.Error with the code (and its status).
func (h *harness) wantError(what string, resp *http.Response, data []byte, code string) api.Error {
	h.t.Helper()
	var e api.Error
	if err := json.Unmarshal(data, &e); err != nil {
		h.t.Fatalf("%s: not a JSON error (%d): %s", what, resp.StatusCode, data)
	}
	if e.Code != code || resp.StatusCode != api.E(code, "", "").Status {
		h.t.Fatalf("%s: got %d %+v, want %s", what, resp.StatusCode, e, code)
	}
	return e
}

func (h *harness) token(name string, scopes ...string) string {
	h.t.Helper()
	var tok api.Token
	h.call("POST", "/v1/tokens", h.admin, api.TokenRequest{Name: name, Scopes: scopes}, &tok)
	if tok.Secret == "" {
		h.t.Fatal("tokens.create must return the secret")
	}
	return tok.Secret
}

func (h *harness) applyDemo() {
	h.t.Helper()
	spec := api.ProjectSpec{Image: "registry.example.com/demo:1", Scopes: map[string]api.ScopeSpec{
		"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}},
		"run":  {AllowCommand: true, Cost: api.Cost{CPUs: 1, Memory: "1GiB"}},
	}}
	var res api.ApplyResult
	h.call("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{Spec: spec}, &res)
	if !res.Changed || res.Project.Version != 1 || res.Project.Spec.Project != "demo" {
		h.t.Fatalf("apply: %+v", res)
	}
}

// joinMachine invites and joins a machine, returning its name and token.
func (h *harness) joinMachine(name string) (string, string) {
	h.t.Helper()
	var inv api.InviteResult
	h.call("POST", "/v1/machines/invites", h.admin, api.InviteRequest{Labels: []string{"linux"}}, &inv)
	if inv.Code == "" || inv.Server != h.ts.URL {
		h.t.Fatalf("invite: %+v", inv)
	}
	req := api.JoinRequest{Code: inv.Code, Name: name, Budget: api.Budget{CPUs: 4, Memory: "8GiB"}, Platform: "linux/amd64", Version: "test"}
	var res api.JoinResult
	h.call("POST", "/v1/machines/join", "", req, &res)
	if res.Token == "" || res.Machine.Name == "" {
		h.t.Fatalf("join: %+v", res)
	}
	h.fail("POST", "/v1/machines/join", "", req, api.CodeInviteInvalid)
	return res.Machine.Name, res.Token
}
