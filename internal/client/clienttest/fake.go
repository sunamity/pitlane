// Package clienttest is an in-memory fake Pitlane server for client, CLI and MCP tests. Routes come
// from api.Ops; job state changes are driven by the test (Start, AppendLog, Finish, Requeue).
package clienttest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// Call is one recorded request.
type Call struct {
	Op     string
	Path   map[string]string
	Query  map[string][]string
	Body   []byte
	Auth   string
	Header http.Header
}

// Fake is the fake server. Zero hooks mean sensible defaults.
type Fake struct {
	*httptest.Server
	Token string // if set, required as bearer token on authenticated ops

	mu      sync.Mutex
	changed chan struct{}
	seq     int
	Jobs    map[string]*api.Job
	Groups  map[string]*api.Group // a sharded run's fixed fields; state and shards derive from Jobs
	logs    map[string][]byte
	outputs map[string]map[string][]byte
	Calls   []Call
	Events  []api.Event

	// Canned results for ops without built-in behavior (op name -> value marshalled as JSON).
	Canned map[string]any
	// Sequences answer an op with each value in turn (an *api.Error answers as an error); the
	// last one repeats (before Canned).
	Sequences map[string][]any
	// Errors forces an op to fail with this error.
	Errors map[string]*api.Error

	OnSubmit func(r api.SubmitRequest, j *api.Job) *api.Error // may refuse (e.g. no_idle_machine)
	// Join, when it names an existing job, makes jobs.submit join it (joined: true) instead of
	// creating a job, as the server does for a matching dedupe key.
	Join        string
	OnWithdraw  func(j *api.Job) *api.Error // called before the default withdraw
	OnNegotiate func(project string, r api.NegotiateRequest) api.NegotiateResult
	OnUpload    func(project string, bundle []byte) (api.UploadResult, *api.Error)
	// JoinStatuses are the answers of machines.request_status, in order; the last one repeats.
	JoinStatuses []api.JoinRequestStatus
}

// New starts a fake server; it is closed with t.Cleanup by the caller (Close).
func New() *Fake { return newFake(false) }

// NewTLS starts a fake server over TLS with a self-signed certificate (its key's pin:
// tlspin.Of(f.Certificate())).
func NewTLS() *Fake { return newFake(true) }

func newFake(tls bool) *Fake {
	f := &Fake{changed: make(chan struct{}), Jobs: map[string]*api.Job{}, Groups: map[string]*api.Group{}, logs: map[string][]byte{},
		outputs: map[string]map[string][]byte{}, Canned: map[string]any{}, Sequences: map[string][]any{}, Errors: map[string]*api.Error{}}
	mux := http.NewServeMux()
	for _, op := range api.Ops {
		op := op
		mux.HandleFunc(op.Method+" "+op.Path, func(w http.ResponseWriter, r *http.Request) { f.serve(op, w, r) })
	}
	if tls {
		f.Server = httptest.NewTLSServer(mux)
	} else {
		f.Server = httptest.NewServer(mux)
	}
	return f
}

func (f *Fake) bump() {
	close(f.changed)
	f.changed = make(chan struct{})
}

// waitChange waits (unlocked) for a mutation or timeout; call with f.mu held, returns with it held.
func (f *Fake) waitChange(d time.Duration, done <-chan struct{}) {
	ch := f.changed
	f.mu.Unlock()
	select {
	case <-ch:
	case <-time.After(d):
	case <-done:
	}
	f.mu.Lock()
}

// CallsOf returns the recorded calls of one op.
func (f *Fake) CallsOf(op string) []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Call
	for _, c := range f.Calls {
		if c.Op == op {
			out = append(out, c)
		}
	}
	return out
}

// Get returns a copy of a job.
func (f *Fake) Get(id string) api.Job {
	f.mu.Lock()
	defer f.mu.Unlock()
	if j := f.Jobs[id]; j != nil {
		return *j
	}
	return api.Job{}
}

// AddJob inserts a job directly and returns its id.
func (f *Fake) AddJob(j api.Job) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	if j.ID == "" {
		j.ID = fmt.Sprintf("j%d", f.seq)
	}
	if j.State == "" {
		j.State = api.StateQueued
	}
	j.Seq = int64(f.seq)
	j.CreatedAt = time.Now()
	f.Jobs[j.ID] = &j
	f.bump()
	return j.ID
}

func (f *Fake) mutate(id string, fn func(j *api.Job)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.Jobs[id])
	f.bump()
}

// Start moves a job to running on a machine and bumps the attempt.
func (f *Fake) Start(id, machine string) {
	f.mutate(id, func(j *api.Job) {
		now := time.Now()
		j.State, j.Machine, j.StartedAt = api.StateRunning, machine, &now
		j.Attempt++
	})
}

// Requeue puts a running job back in the queue (a lost lease); the attempt counter is kept.
func (f *Fake) Requeue(id string) {
	f.mutate(id, func(j *api.Job) {
		j.State, j.Machine = api.StateQueued, ""
		f.logs[id] = nil
	})
}

// AppendLog adds bytes to a job's log.
func (f *Fake) AppendLog(id string, b string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs[id] = append(f.logs[id], b...)
	f.bump()
}

// SetOutputs sets a job's output files.
func (f *Fake) SetOutputs(id string, o map[string][]byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.outputs[id] = o
}

// Finish ends a job; exit may be nil. A failed shard cancels the queued shards of its group, as
// the server does.
func (f *Fake) Finish(id, state string, exit *int, reason string) {
	f.mutate(id, func(j *api.Job) {
		now := time.Now()
		j.State, j.ExitCode, j.Reason, j.FinishedAt = state, exit, reason, &now
		if j.Group != "" && api.Failed(state) {
			for _, o := range f.Jobs {
				if o.Group == j.Group && o.State == api.StateQueued {
					o.State, o.Reason, o.FinishedAt = api.StateCancelled, "shard "+j.ShardLabel()+" failed", &now
				}
			}
		}
	})
}

// group is a group as the server shows it: its shards' latest jobs and their state. Call with
// f.mu held.
func (f *Fake) group(id string) (api.Group, bool) {
	meta := f.Groups[id]
	if meta == nil {
		return api.Group{}, false
	}
	g := *meta
	var jobs []api.Job
	for _, j := range f.Jobs {
		if j.Group == id {
			jobs = append(jobs, *j)
		}
	}
	g.Jobs = api.LatestShards(jobs)
	g.Counts, g.State = api.GroupCounts(g.Jobs), api.GroupState(g.Jobs, g.Shards)
	return g, true
}

// AddGroup creates a sharded run of n queued shard jobs and returns its id.
func (f *Fake) AddGroup(project, scope string, n int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.newGroup(api.SubmitRequest{Project: project, Scope: scope, Shards: n})
}

func (f *Fake) newGroup(req api.SubmitRequest) string {
	f.seq++
	id := fmt.Sprintf("g%d", f.seq)
	f.Groups[id] = &api.Group{ID: id, Org: api.DefaultOrg, Project: req.Project, Scope: req.Scope, Commit: req.Commit, Shards: req.Shards,
		Labels: req.Labels, SubmittedBy: "test", CreatedAt: time.Now()}
	for i := 1; i <= req.Shards; i++ {
		f.seq++
		f.Jobs[fmt.Sprintf("j%d", f.seq)] = &api.Job{ID: fmt.Sprintf("j%d", f.seq), Org: api.DefaultOrg, Seq: int64(f.seq), Project: req.Project,
			Scope: req.Scope, Commit: req.Commit, Labels: req.Labels, State: api.StateQueued, SubmittedBy: "test", CreatedAt: time.Now(),
			Group: id, Shard: i, Shards: req.Shards, Spec: api.JobSpec{Env: map[string]string{api.EnvShard: fmt.Sprint(i), api.EnvShards: fmt.Sprint(req.Shards)}}}
	}
	f.bump()
	return id
}

// GroupJobs returns a group's shard jobs in shard order (copies).
func (f *Fake) GroupJobs(id string) []api.Job {
	f.mu.Lock()
	defer f.mu.Unlock()
	g, _ := f.group(id)
	return g.Jobs
}

// StartAndFinish runs and ends a job in one step, as if it happened between two client polls.
func (f *Fake) StartAndFinish(id, machine, state string, exit *int) {
	f.mutate(id, func(j *api.Job) {
		now := time.Now()
		j.State, j.Machine, j.StartedAt, j.FinishedAt, j.ExitCode = state, machine, &now, &now, exit
		j.Attempt++
	})
}

// Exit is a helper for an exit code pointer.
func Exit(n int) *int { return &n }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, e *api.Error) {
	st := e.Status
	if st == 0 {
		st = api.StatusOf(e.Code)
	}
	writeJSON(w, st, e)
}

func (f *Fake) serve(op api.Op, w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	path := map[string]string{}
	for _, p := range op.Query {
		if v := r.PathValue(p.Name); v != "" {
			path[p.Name] = v
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, Call{Op: op.Name, Path: path, Query: r.URL.Query(), Body: body, Auth: r.Header.Get("Authorization"), Header: r.Header.Clone()})
	if f.Token != "" && op.Scope != api.ScopeNone && r.Header.Get("Authorization") != "Bearer "+f.Token {
		writeErr(w, api.E(api.CodeUnauthorized, "pitlane login", "bad token"))
		return
	}
	if e := f.Errors[op.Name]; e != nil {
		writeErr(w, e)
		return
	}
	job := func() *api.Job {
		j := f.Jobs[path["id"]]
		if j == nil {
			writeErr(w, api.E(api.CodeNotFound, "jobs.list", "no job %s", path["id"]))
		}
		return j
	}
	switch op.Name {
	case "health":
		_, _ = io.WriteString(w, "ok")
	case "jobs.submit":
		var req api.SubmitRequest
		if err := json.Unmarshal(body, &req); err != nil {
			writeErr(w, api.E(api.CodeBadRequest, "", "%v", err))
			return
		}
		if existing := f.Jobs[f.Join]; existing != nil {
			writeJSON(w, 200, api.SubmitResult{Job: *existing, Joined: true})
			return
		}
		if req.Shards >= 2 {
			g, _ := f.group(f.newGroup(req))
			writeJSON(w, 200, api.SubmitResult{Group: &g})
			return
		}
		f.seq++
		j := &api.Job{ID: fmt.Sprintf("j%d", f.seq), Org: api.DefaultOrg, Seq: int64(f.seq), Project: req.Project,
			Scope: req.Scope, Commit: req.Commit, Labels: req.Labels, Priority: req.Priority, Handoff: req.Handoff,
			State: api.StateQueued, SubmittedBy: "test", CreatedAt: time.Now(), Spec: api.JobSpec{Command: req.Command}}
		if f.OnSubmit != nil {
			if e := f.OnSubmit(req, j); e != nil {
				writeErr(w, e)
				return
			}
		}
		f.Jobs[j.ID] = j
		f.bump()
		writeJSON(w, 200, api.SubmitResult{Job: *j})
	case "groups.get", "groups.wait":
		g, ok := f.group(path["id"])
		if !ok {
			writeErr(w, api.E(api.CodeNotFound, "groups.list", "no group %s", path["id"]))
			return
		}
		if op.Name == "groups.wait" {
			ms, _ := strconv.Atoi(r.URL.Query().Get("wait_ms"))
			deadline := time.Now().Add(time.Duration(ms) * time.Millisecond)
			for !api.Final(g.State) && time.Now().Before(deadline) && r.Context().Err() == nil {
				f.waitChange(time.Until(deadline), r.Context().Done())
				g, _ = f.group(path["id"])
			}
		}
		writeJSON(w, 200, g)
	case "groups.list":
		out := []api.Group{}
		for id := range f.Groups {
			g, _ := f.group(id)
			out = append(out, g)
		}
		sort.Slice(out, func(a, b int) bool { return out[a].ID > out[b].ID })
		writeJSON(w, 200, out)
	case "groups.cancel":
		g, ok := f.group(path["id"])
		if !ok {
			writeErr(w, api.E(api.CodeNotFound, "groups.list", "no group %s", path["id"]))
			return
		}
		res := api.CancelResult{Cancelled: []string{}, Stopping: []string{}}
		for _, sj := range g.Jobs {
			j := f.Jobs[sj.ID]
			switch j.State {
			case api.StateQueued:
				j.State = api.StateCancelled
				res.Cancelled = append(res.Cancelled, j.ID)
			case api.StateRunning:
				j.CancelReq = true
				res.Stopping = append(res.Stopping, j.ID)
				go func(id string) {
					time.Sleep(20 * time.Millisecond)
					f.Finish(id, api.StateCancelled, nil, "cancelled")
				}(j.ID)
			}
		}
		f.bump()
		writeJSON(w, 200, res)
	case "jobs.get":
		if j := job(); j != nil {
			writeJSON(w, 200, j)
		}
	case "jobs.wait":
		j := job()
		if j == nil {
			return
		}
		ms, _ := strconv.Atoi(r.URL.Query().Get("wait_ms"))
		deadline := time.Now().Add(time.Duration(ms) * time.Millisecond)
		for !api.Final(j.State) && time.Now().Before(deadline) && r.Context().Err() == nil {
			f.waitChange(time.Until(deadline), r.Context().Done())
		}
		writeJSON(w, 200, j)
	case "jobs.list":
		out := []api.Job{}
		states := r.URL.Query().Get("state")
		for _, j := range f.Jobs {
			if states != "" && !strings.Contains(","+states+",", ","+j.State+",") {
				continue
			}
			if p := r.URL.Query().Get("project"); p != "" && j.Project != p {
				continue
			}
			out = append(out, *j)
		}
		sort.Slice(out, func(a, b int) bool { return out[a].Seq > out[b].Seq })
		writeJSON(w, 200, out)
	case "jobs.cancel":
		j := job()
		if j == nil {
			return
		}
		res := api.CancelResult{Cancelled: []string{}, Stopping: []string{}}
		switch j.State {
		case api.StateQueued:
			j.State = api.StateCancelled
			res.Cancelled = append(res.Cancelled, j.ID)
		case api.StateRunning:
			j.CancelReq = true
			res.Stopping = append(res.Stopping, j.ID)
			go func(id string) { // the machine stops it shortly after
				time.Sleep(20 * time.Millisecond)
				f.Finish(id, api.StateCancelled, nil, "cancelled")
			}(j.ID)
		}
		f.bump()
		writeJSON(w, 200, res)
	case "jobs.withdraw":
		j := job()
		if j == nil {
			return
		}
		if f.OnWithdraw != nil {
			if e := f.OnWithdraw(j); e != nil {
				f.bump()
				writeErr(w, e)
				return
			}
		}
		if !j.Handoff {
			writeErr(w, api.E(api.CodeNotWithdrawable, "jobs.cancel", "not a handoff job"))
			return
		}
		if j.State != api.StateQueued {
			writeErr(w, api.E(api.CodeNotQueued, "jobs.wait", "job is %s", j.State))
			return
		}
		j.State = api.StateWithdrawn
		f.bump()
		writeJSON(w, 200, j)
	case "jobs.prioritize":
		if j := job(); j != nil {
			j.Priority = 1 << 20
			writeJSON(w, 200, j)
		}
	case "jobs.retry":
		if j := job(); j != nil {
			n := *j
			n.ID, n.State, n.RetryOf, n.ExitCode = j.ID+"r", api.StateQueued, j.ID, nil
			writeJSON(w, 200, n)
		}
	case "logs.get":
		j := job()
		if j == nil {
			return
		}
		q := r.URL.Query()
		off, _ := strconv.Atoi(q.Get("offset"))
		ms, _ := strconv.Atoi(q.Get("wait_ms"))
		deadline := time.Now().Add(time.Duration(ms) * time.Millisecond)
		state, attempt := j.State, j.Attempt
		for len(f.logs[j.ID]) <= off && j.State == state && j.Attempt == attempt && !api.Final(j.State) && time.Now().Before(deadline) && r.Context().Err() == nil {
			f.waitChange(time.Until(deadline), r.Context().Done())
		}
		lg := f.logs[j.ID]
		w.Header().Set(api.HeaderState, j.State)
		w.Header().Set(api.HeaderAttempt, strconv.Itoa(j.Attempt))
		w.Header().Set(api.HeaderMachine, j.Machine)
		w.Header().Set(api.HeaderLogSize, strconv.Itoa(len(lg)))
		if off < len(lg) {
			_, _ = w.Write(lg[off:])
		}
	case "outputs.get":
		if j := job(); j != nil {
			o := f.outputs[j.ID]
			if o == nil {
				o = map[string][]byte{}
			}
			writeJSON(w, 200, o)
		}
	case "git.negotiate":
		var req api.NegotiateRequest
		_ = json.Unmarshal(body, &req)
		res := api.NegotiateResult{Present: true, Tips: []string{}}
		if f.OnNegotiate != nil {
			res = f.OnNegotiate(path["project"], req)
		}
		writeJSON(w, 200, res)
	case "git.upload":
		res := api.UploadResult{Commits: []string{}}
		if f.OnUpload != nil {
			var e *api.Error
			if res, e = f.OnUpload(path["project"], body); e != nil {
				writeErr(w, e)
				return
			}
		}
		writeJSON(w, 200, res)
	case "events.watch":
		w.Header().Set("Content-Type", "text/event-stream")
		since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		for _, ev := range f.Events {
			if ev.Seq > since {
				b, _ := json.Marshal(ev)
				fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Type, b)
			}
		}
	case "events.list":
		out := []api.Event{}
		since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		for _, ev := range f.Events {
			if ev.Seq > since {
				out = append(out, ev)
			}
		}
		writeJSON(w, 200, out)
	case "machines.request_status":
		if len(f.JoinStatuses) == 0 {
			writeJSON(w, 200, api.JoinRequestStatus{State: api.RequestPending})
			return
		}
		writeJSON(w, 200, f.JoinStatuses[0])
		if len(f.JoinStatuses) > 1 {
			f.JoinStatuses = f.JoinStatuses[1:]
		}
	default:
		if seq := f.Sequences[op.Name]; len(seq) > 0 {
			if e, ok := seq[0].(*api.Error); ok {
				writeErr(w, e)
			} else {
				writeJSON(w, 200, seq[0])
			}
			if len(seq) > 1 {
				f.Sequences[op.Name] = seq[1:]
			}
			return
		}
		if v, ok := f.Canned[op.Name]; ok {
			if b, raw := v.([]byte); raw && op.Body == "raw" {
				w.Write(b) // a raw response's bytes as they are
				return
			}
			writeJSON(w, 200, v)
			return
		}
		if op.Out == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, 200, op.Out)
	}
}
