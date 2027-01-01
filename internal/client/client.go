// Package client is a Go client for every operation in api.Ops, driven by the op table.
package client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/report"
	"github.com/sunamity/pitlane/internal/tlspin"
)

// Client calls a Pitlane server. It sets no overall HTTP timeout: long polls and the event stream
// are bounded by their own wait_ms and by the caller's context.
type Client struct {
	Server    string // base URL, e.g. http://127.0.0.1:7420
	Token     string
	HTTP      *http.Client
	UserAgent string
	Header    http.Header // extra headers sent with every request
}

// New returns a client for a resolved config.
// With a pin it talks only to the server holding that TLS key.
func New(c Config) *Client {
	hc := &http.Client{}
	if c.Pin != "" {
		hc.Transport = tlspin.Transport(c.Pin)
	}
	return &Client{Server: NormalizeServer(c.Server), Token: c.Token, HTTP: hc, UserAgent: "pitlane-cli"}
}

// IsPathParam reports whether a param of op is a path parameter ({name} in the path).
func IsPathParam(op api.Op, name string) bool { return strings.Contains(op.Path, "{"+name+"}") }

// RawRequest reports whether op takes a raw request body (bytes in, JSON out).
func RawRequest(op api.Op) bool { return op.Body == "raw" && op.Out != nil }

// RawResponse reports whether op returns raw bytes.
func RawResponse(op api.Op) bool { return op.Body == "raw" && op.Out == nil }

// URL builds the full URL of op with path params substituted.
func (c *Client) URL(op api.Op, path map[string]string, query url.Values) (string, error) {
	p := op.Path
	for _, prm := range op.Query {
		if !IsPathParam(op, prm.Name) {
			continue
		}
		v, ok := path[prm.Name]
		if !ok || v == "" {
			return "", &api.Error{Code: api.CodeBadRequest, Message: fmt.Sprintf("%s: missing %s", op.Name, prm.Name), Status: 400}
		}
		p = strings.ReplaceAll(p, "{"+prm.Name+"}", url.PathEscape(v))
	}
	u := c.Server + p
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return u, nil
}

// Send performs op and returns the successful response (caller closes the body). body is the
// request body as is (JSON already encoded or raw bytes); nil for none. Non-2xx becomes *api.Error.
func (c *Client) Send(ctx context.Context, opName string, path map[string]string, query url.Values, body io.Reader, contentType string) (*http.Response, error) {
	op, ok := api.OpByName(opName)
	if !ok {
		return nil, fmt.Errorf("unknown operation %q", opName)
	}
	u, err := c.URL(op, path, query)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, op.Method, u, body)
	if err != nil {
		return nil, err
	}
	if body != nil && contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	for k, v := range c.Header {
		req.Header[k] = v
	}
	if op.Body == "sse" {
		req.Header.Set("Accept", "text/event-stream")
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &api.Error{Code: api.CodeInternal, Message: fmt.Sprintf("cannot reach %s: %v", c.Server, err), Next: "pitlane doctor"}
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, DecodeError(resp)
	}
	return resp, nil
}

// DecodeError turns a non-2xx response into an *api.Error, synthesizing one when the body is not JSON.
func DecodeError(resp *http.Response) *api.Error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var e api.Error
	if json.Unmarshal(b, &e) != nil || e.Code == "" {
		e = api.Error{Code: codeForStatus(resp.StatusCode), Message: strings.TrimSpace(string(b))}
		if e.Message == "" {
			e.Message = resp.Status
		}
	}
	e.Status = resp.StatusCode
	return &e
}

func codeForStatus(st int) string {
	switch {
	case st == 401:
		return api.CodeUnauthorized
	case st == 403:
		return api.CodeForbidden
	case st == 404:
		return api.CodeNotFound
	case st == 409:
		return api.CodeConflict
	case st >= 500:
		return api.CodeInternal
	}
	return api.CodeBadRequest
}

// Do performs op. in is JSON-encoded (or, for raw-request ops, an io.Reader or []byte). out receives
// the JSON result; for raw-response ops it may be *[]byte or io.Writer. A 204 leaves out untouched.
func (c *Client) Do(ctx context.Context, opName string, path map[string]string, query url.Values, in, out any) error {
	op, ok := api.OpByName(opName)
	if !ok {
		return fmt.Errorf("unknown operation %q", opName)
	}
	var body io.Reader
	ctype := ""
	switch {
	case RawRequest(op) && in != nil:
		ctype = "application/octet-stream"
		switch v := in.(type) {
		case io.Reader:
			body = v
		case []byte:
			body = bytes.NewReader(v)
		default:
			return fmt.Errorf("%s takes a raw body", opName)
		}
	case in != nil:
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, ctype = bytes.NewReader(b), "application/json"
	}
	resp, err := c.Send(ctx, opName, path, query, body, ctype)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if RawResponse(op) {
		switch v := out.(type) {
		case *[]byte:
			b, err := io.ReadAll(resp.Body)
			*v = b
			return err
		case io.Writer:
			_, err := io.Copy(v, resp.Body)
			return err
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil && err != io.EOF {
		return fmt.Errorf("%s: decoding response: %w", opName, err)
	}
	return nil
}

func idPath(id string) map[string]string { return map[string]string{"id": id} }

// ---- typed helpers ----

func (c *Client) Submit(ctx context.Context, r api.SubmitRequest) (api.SubmitResult, error) {
	var out api.SubmitResult
	return out, c.Do(ctx, "jobs.submit", nil, nil, r, &out)
}

func (c *Client) Job(ctx context.Context, id string) (api.Job, error) {
	var out api.Job
	return out, c.Do(ctx, "jobs.get", idPath(id), nil, nil, &out)
}

// Wait long-polls once for up to waitMs (server max 60000).
func (c *Client) Wait(ctx context.Context, id string, waitMs int64) (api.Job, error) {
	var out api.Job
	q := url.Values{"wait_ms": {strconv.FormatInt(waitMs, 10)}}
	return out, c.Do(ctx, "jobs.wait", idPath(id), q, nil, &out)
}

// WaitFinal loops jobs.wait until the job is final.
func (c *Client) WaitFinal(ctx context.Context, id string) (api.Job, error) {
	for {
		j, err := c.Wait(ctx, id, 60000)
		if err != nil || api.Final(j.State) {
			return j, err
		}
	}
}

func (c *Client) Group(ctx context.Context, id string) (api.Group, error) {
	var out api.Group
	return out, c.Do(ctx, "groups.get", idPath(id), nil, nil, &out)
}

// WaitGroup long-polls once for up to waitMs (server max 60000).
func (c *Client) WaitGroup(ctx context.Context, id string, waitMs int64) (api.Group, error) {
	var out api.Group
	q := url.Values{"wait_ms": {strconv.FormatInt(waitMs, 10)}}
	return out, c.Do(ctx, "groups.wait", idPath(id), q, nil, &out)
}

func (c *Client) ListGroups(ctx context.Context, f api.JobFilter) ([]api.Group, error) {
	q := url.Values{}
	if len(f.States) > 0 {
		q.Set("state", strings.Join(f.States, ","))
	}
	if f.Project != "" {
		q.Set("project", f.Project)
	}
	for k, v := range f.Labels {
		q.Add("label", k+"="+v)
	}
	if f.Limit > 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}
	var out []api.Group
	return out, c.Do(ctx, "groups.list", nil, q, nil, &out)
}

func (c *Client) CancelGroup(ctx context.Context, id, reason string) (api.CancelResult, error) {
	var out api.CancelResult
	return out, c.Do(ctx, "groups.cancel", idPath(id), nil, api.CancelRequest{Reason: reason}, &out)
}

// RetryGroup runs shard again (0: every finished shard that did not pass).
func (c *Client) RetryGroup(ctx context.Context, id string, shard int) (api.Group, error) {
	var out api.Group
	return out, c.Do(ctx, "groups.retry", idPath(id), nil, api.RetryRequest{Shard: shard}, &out)
}

// RetryJob queues a finished job that is in no group again and returns the new job.
func (c *Client) RetryJob(ctx context.Context, id string) (api.Job, error) {
	var out api.Job
	return out, c.Do(ctx, "jobs.retry", idPath(id), nil, nil, &out)
}

func (c *Client) ListJobs(ctx context.Context, f api.JobFilter) ([]api.Job, error) {
	q := url.Values{}
	if len(f.States) > 0 {
		q.Set("state", strings.Join(f.States, ","))
	}
	if f.Project != "" {
		q.Set("project", f.Project)
	}
	for k, v := range f.Labels {
		q.Add("label", k+"="+v)
	}
	if f.Limit > 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}
	var out []api.Job
	return out, c.Do(ctx, "jobs.list", nil, q, nil, &out)
}

func (c *Client) Cancel(ctx context.Context, id, reason string) (api.CancelResult, error) {
	var out api.CancelResult
	return out, c.Do(ctx, "jobs.cancel", idPath(id), nil, api.CancelRequest{Reason: reason}, &out)
}

func (c *Client) CancelMatching(ctx context.Context, f api.JobFilter, reason string) (api.CancelResult, error) {
	var out api.CancelResult
	return out, c.Do(ctx, "jobs.cancel_matching", nil, nil, api.CancelRequest{Reason: reason, Filter: &f}, &out)
}

func (c *Client) Withdraw(ctx context.Context, id string) (api.Job, error) {
	var out api.Job
	return out, c.Do(ctx, "jobs.withdraw", idPath(id), nil, nil, &out)
}

func (c *Client) Prioritize(ctx context.Context, id string) (api.Job, error) {
	var out api.Job
	return out, c.Do(ctx, "jobs.prioritize", idPath(id), nil, nil, &out)
}

// LogChunk is one logs.get answer: bytes from the offset and the job state from the headers.
type LogChunk struct {
	Data    []byte
	State   string
	Attempt int
	Machine string
	Size    int64 // X-Pitlane-Log-Size: bytes of the log the server holds; -1 if absent
}

// Log reads the job log from offset, long-polling up to waitMs for new bytes or a state change.
func (c *Client) Log(ctx context.Context, id string, offset, waitMs int64) (LogChunk, error) {
	q := url.Values{"offset": {strconv.FormatInt(offset, 10)}}
	if waitMs > 0 {
		q.Set("wait_ms", strconv.FormatInt(waitMs, 10))
	}
	resp, err := c.Send(ctx, "logs.get", idPath(id), q, nil, "")
	if err != nil {
		return LogChunk{}, err
	}
	defer resp.Body.Close()
	ch := LogChunk{State: resp.Header.Get(api.HeaderState), Machine: resp.Header.Get(api.HeaderMachine), Size: -1}
	ch.Attempt, _ = strconv.Atoi(resp.Header.Get(api.HeaderAttempt))
	if s := resp.Header.Get(api.HeaderLogSize); s != "" {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			ch.Size = n
		}
	}
	ch.Data, err = io.ReadAll(resp.Body)
	return ch, err
}

func (c *Client) Outputs(ctx context.Context, id string) (map[string][]byte, error) {
	var out map[string][]byte
	return out, c.Do(ctx, "outputs.get", idPath(id), nil, nil, &out)
}

func (c *Client) Negotiate(ctx context.Context, project, commit string) (api.NegotiateResult, error) {
	var out api.NegotiateResult
	return out, c.Do(ctx, "git.negotiate", map[string]string{"project": project}, nil, api.NegotiateRequest{Commit: commit}, &out)
}

func (c *Client) Upload(ctx context.Context, project string, bundle io.Reader) (api.UploadResult, error) {
	var out api.UploadResult
	return out, c.Do(ctx, "git.upload", map[string]string{"project": project}, nil, bundle, &out)
}

func (c *Client) Doctor(ctx context.Context) (api.Doctor, error) {
	var out api.Doctor
	return out, c.Do(ctx, "doctor", nil, nil, nil, &out)
}

func (c *Client) Machines(ctx context.Context) ([]api.Machine, error) {
	var out []api.Machine
	return out, c.Do(ctx, "machines.list", nil, nil, nil, &out)
}

func (c *Client) Join(ctx context.Context, r api.JoinRequest) (api.JoinResult, error) {
	var out api.JoinResult
	return out, c.Do(ctx, "machines.join", nil, nil, r, &out)
}

// Agents lists the agent sessions active in the last hours (0: the server's default).
func (c *Client) Agents(ctx context.Context, hours int) ([]api.AgentSession, error) {
	var q url.Values
	if hours > 0 {
		q = url.Values{"hours": {strconv.Itoa(hours)}}
	}
	var out []api.AgentSession
	err := c.Do(ctx, "agents.list", nil, q, nil, &out)
	return out, err
}

// RequestJoin asks to join without a code (machines.request).
func (c *Client) RequestJoin(ctx context.Context, r api.JoinAsk) (api.JoinAskResult, error) {
	var out api.JoinAskResult
	return out, c.Do(ctx, "machines.request", nil, nil, r, &out)
}

// JoinRequestStatus long-polls a join request (up to waitMs) with its secret.
func (c *Client) JoinRequestStatus(ctx context.Context, id, secret string, waitMs int64) (api.JoinRequestStatus, error) {
	sc := *c // the secret goes with this call only
	sc.Header = c.Header.Clone()
	if sc.Header == nil {
		sc.Header = http.Header{}
	}
	sc.Header.Set(api.HeaderRequestSecret, secret)
	var out api.JoinRequestStatus
	q := url.Values{"wait_ms": {strconv.FormatInt(waitMs, 10)}}
	return out, sc.Do(ctx, "machines.request_status", map[string]string{"id": id}, q, nil, &out)
}

// Profiles lists the learned usage per scope (all projects for "").
func (c *Client) Profiles(ctx context.Context, project string) ([]api.Profile, error) {
	var q url.Values
	if project != "" {
		q = url.Values{"project": {project}}
	}
	var out []api.Profile
	err := c.Do(ctx, "profiles.list", nil, q, nil, &out)
	return out, err
}

// Work lists a project's pull requests and branches by stage ("" for the server's default
// project: the first with vcs).
func (c *Client) Work(ctx context.Context, project string) (api.Work, error) {
	var q url.Values
	if project != "" {
		q = url.Values{"project": {project}}
	}
	var out api.Work
	err := c.Do(ctx, "work.list", nil, q, nil, &out)
	return out, err
}

// NextRelease is a project's next release.
func (c *Client) NextRelease(ctx context.Context, project string) (api.NextRelease, error) {
	var out api.NextRelease
	err := c.Do(ctx, "releases.next", map[string]string{"project": project}, nil, nil, &out)
	return out, err
}

func (c *Client) Settings(ctx context.Context) (api.Settings, error) {
	var out api.Settings
	return out, c.Do(ctx, "settings.get", nil, nil, nil, &out)
}

// Events follows the SSE stream from since, calling fn for each event until ctx ends, the stream
// closes, or fn returns an error.
func (c *Client) Events(ctx context.Context, since int64, types []string, fn func(api.Event) error) error {
	q := url.Values{}
	if since > 0 {
		q.Set("since", strconv.FormatInt(since, 10))
	}
	if len(types) > 0 {
		q.Set("types", strings.Join(types, ","))
	}
	resp, err := c.Send(ctx, "events.watch", nil, q, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return ReadSSE(resp.Body, func(data []byte) error {
		var ev api.Event
		if err := json.Unmarshal(data, &ev); err != nil {
			return fmt.Errorf("event: %w", err)
		}
		return fn(ev)
	})
}

// ReadSSE calls fn with the data of each server-sent event (multi-line data joined with "\n").
func ReadSSE(r io.Reader, fn func(data []byte) error) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var data []byte
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimRight(line, "\r\n")
			switch {
			case len(line) == 0:
				if data != nil {
					if ferr := fn(data); ferr != nil {
						return ferr
					}
					data = nil
				}
			case bytes.HasPrefix(line, []byte("data:")):
				v := bytes.TrimPrefix(bytes.TrimPrefix(line, []byte("data:")), []byte(" "))
				if data != nil {
					data = append(data, '\n')
				}
				data = append(append([]byte{}, data...), v...)
			}
		}
		if err == io.EOF {
			if data != nil {
				return fn(data)
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// ---- approvals ----

func approvalPath(project, subject string) map[string]string {
	return map[string]string{"project": project, "subject": subject}
}

// Approvals lists approvals: of a project ("" all), in state (pending, stale, decided, draft, all; ""
// pending), one subject ("" all).
func (c *Client) Approvals(ctx context.Context, project, state, subject string) ([]api.Approval, error) {
	q := url.Values{}
	for k, v := range map[string]string{"project": project, "state": state, "subject": subject} {
		if v != "" {
			q.Set(k, v)
		}
	}
	var out []api.Approval
	return out, c.Do(ctx, "approvals.list", nil, q, nil, &out)
}

// Approval is one subject's approval; with waitMs > 0 it waits up to that long until it is
// decided or moves on.
func (c *Client) Approval(ctx context.Context, project, subject string, waitMs int64) (api.Approval, error) {
	return c.approvalIn(ctx, project, subject, 0, waitMs)
}

// approvalIn is Approval waiting on round only (0: any change).
func (c *Client) approvalIn(ctx context.Context, project, subject string, round int, waitMs int64) (api.Approval, error) {
	q := url.Values{}
	if waitMs > 0 {
		q.Set("wait_ms", strconv.FormatInt(waitMs, 10))
		if round > 0 {
			q.Set("round", strconv.Itoa(round))
		}
	}
	var out api.Approval
	return out, c.Do(ctx, "approvals.get", approvalPath(project, subject), q, nil, &out)
}

// RoundDecision is the decision of round in a's history (approvals.get), or nil.
func RoundDecision(a api.Approval, round int) *api.ApprovalEntry {
	for i := len(a.History) - 1; i >= 0; i-- {
		if e := a.History[i]; e.Kind == api.EntryDecided && e.Round == round {
			return &e
		}
	}
	return nil
}

// WaitDecision waits until round of a (as approvals.get or approvals.request returned it) is
// decided, following the requests the round makes meanwhile (a new request, changed evidence),
// and returns the approval and that decision: also when the next round opened before this call
// saw it. A round still a draft has nothing to wait for (bad_request); an approval deleted
// meanwhile answers not_found. With until set, it returns (a, nil, nil) once until passes
// undecided.
func (c *Client) WaitDecision(ctx context.Context, a api.Approval, round int, until time.Time) (api.Approval, *api.ApprovalEntry, error) {
	for {
		if a.State == api.ApprovalDraft && a.Round == round {
			if n := len(a.History); n > 0 && a.History[n-1].Kind == api.EntryWithdrawn {
				return a, nil, api.E(api.CodeBadRequest, "approvals.get", "%s %s: request withdrawn by %s in round %d", a.Project, a.Subject, a.History[n-1].By, round)
			}
			return a, nil, api.E(api.CodeBadRequest, "approvals.request", "%s %s has no request in round %d: nothing to wait for", a.Project, a.Subject, a.Round)
		}
		if d := RoundDecision(a, round); d != nil {
			return a, d, nil
		}
		wait := int64(60000)
		if !until.IsZero() {
			if wait = min(wait, time.Until(until).Milliseconds()); wait <= 0 {
				return a, nil, nil
			}
		}
		var err error
		if a, err = c.approvalIn(ctx, a.Project, a.Subject, round, wait); err != nil {
			return a, nil, err
		}
	}
}

// RoundStale reports whether a's round is round and approved at an older commit than its head:
// a decision of an earlier round is reported as it was.
func RoundStale(a api.Approval, round int) bool { return a.Round == round && a.Stale }

func (c *Client) RequestApproval(ctx context.Context, project, subject string, r api.ApprovalRequest) (api.Approval, error) {
	var out api.Approval
	return out, c.Do(ctx, "approvals.request", approvalPath(project, subject), nil, r, &out)
}

func (c *Client) WithdrawApproval(ctx context.Context, project, subject string, r api.WithdrawRequest) (api.Approval, error) {
	var out api.Approval
	return out, c.Do(ctx, "approvals.withdraw", approvalPath(project, subject), nil, r, &out)
}

// Attach uploads an attachment: file as the body (nil for a link in meta's url), with meta
// (kind, variant, role, caption, url) in the query.
func (c *Client) Attach(ctx context.Context, project, subject string, meta url.Values, file io.Reader) (api.Attachment, error) {
	var out api.Attachment
	var in any // nil for a link: a nil io.Reader in an interface would not be
	if file != nil {
		in = file
	}
	return out, c.Do(ctx, "approvals.attach", approvalPath(project, subject), meta, in, &out)
}

// AttachFile uploads the local file at path as an attachment.
func (c *Client) AttachFile(ctx context.Context, project, subject string, meta url.Values, path string) (api.Attachment, error) {
	f, err := os.Open(path)
	if err != nil {
		return api.Attachment{}, &api.Error{Code: api.CodeBadRequest, Message: err.Error(), Status: 400}
	}
	defer f.Close()
	return c.Attach(ctx, project, subject, meta, f)
}

// Marked downloads a screenshot with decision seq's marks drawn on it (attachments.marked) into w.
func (c *Client) Marked(ctx context.Context, attachment string, seq int, w io.Writer) error {
	return c.Do(ctx, "attachments.marked", map[string]string{"id": attachment, "decision": strconv.Itoa(seq)}, nil, nil, w)
}

// MarkedFile is a marked screenshot saved to a local file.
type MarkedFile struct {
	Path       string `json:"path"`       // the local PNG
	Attachment string `json:"attachment"` // the screenshot marked
	Screenshot string `json:"screenshot"`
	Marks      []int  `json:"marks"` // the numbers drawn on it
}

// SaveMarked downloads the marked screenshots of decision d into dir (MarkedDir when ""), a
// private directory (PrivateDir), as <project>-<subject>-r<round>-<attachment>-marked.png
// (MarkedName). Each is written to a new file of its own (mode 0600), then renamed into place: a
// file or link already at that name is replaced, never written through.
func (c *Client) SaveMarked(ctx context.Context, a api.Approval, d *api.ApprovalEntry, dir string) ([]MarkedFile, error) {
	if d == nil || len(d.Marked) == 0 {
		return nil, nil
	}
	var err error
	if dir == "" {
		dir, err = MarkedDir()
	} else {
		err = PrivateDir(dir)
	}
	if err != nil {
		return nil, err
	}
	var out []MarkedFile
	for _, m := range d.Marked {
		path := filepath.Join(dir, MarkedName(a.Project, a.Subject, d.Round, m.Attachment))
		f, err := os.CreateTemp(dir, ".marked-*.png") // O_EXCL, 0600
		if err != nil {
			return out, err
		}
		err = c.Marked(ctx, m.Attachment, d.Seq, f)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Rename(f.Name(), path)
		}
		if err != nil {
			os.Remove(f.Name())
			return out, err
		}
		out = append(out, MarkedFile{Path: path, Attachment: m.Attachment, Screenshot: m.Screenshot, Marks: m.Marks})
	}
	return out, nil
}

// markedNameMax bounds the project and subject part of a marked screenshot's file name, in bytes:
// the whole name stays well under the 255 bytes file systems allow.
const markedNameMax = 120

// MarkedName is the file name of attachment's marked screenshot in a decision of round: the
// project and subject (a long one shortened, with a hash of it kept unique) and the attachment.
func MarkedName(project, subject string, round int, attachment string) string {
	safe := strings.NewReplacer("/", "-", ":", "-", "\\", "-", " ", "-").Replace
	name := safe(project + "-" + subject)
	if len(name) > markedNameMax {
		sum := sha256.Sum256([]byte(name))
		cut := markedNameMax - 13
		for cut > 0 && !utf8.RuneStart(name[cut]) {
			cut--
		}
		name = name[:cut] + "-" + hex.EncodeToString(sum[:6])
	}
	return fmt.Sprintf("%s-r%d-%s-marked.png", name, round, safe(attachment))
}

// MarkedDir is where an agent's tools save the marked screenshots of a decision: pitlane/marked
// in the user's cache directory, private to the user (PrivateDir).
func MarkedDir() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("no directory to save the marked screenshots in: %w", err)
	}
	dir := filepath.Join(cache, "pitlane", "marked")
	return dir, PrivateDir(dir)
}

// PrivateDir makes dir (mode 0700) when it is missing, and refuses one that is a symbolic link
// or another user's; one the group or others may open is made the user's alone (chmod 0700).
func PrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory (a symbolic link?): remove it", dir)
	}
	if err := checkOwner(dir, fi); err != nil {
		return err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

// FullLog reads a job's whole log as the server holds it now.
func (c *Client) FullLog(ctx context.Context, id string) ([]byte, error) {
	var all []byte
	for {
		ch, err := c.Log(ctx, id, int64(len(all)), 0)
		if err != nil {
			return all, err
		}
		all = append(all, ch.Data...)
		if len(ch.Data) == 0 || ch.Size < 0 || int64(len(all)) >= ch.Size {
			return all, nil
		}
	}
}

// Digest is j's result for a coding agent (report.Build): its outputs and log are read only when
// it ended without passing.
func (c *Client) Digest(ctx context.Context, j api.Job) (report.Digest, error) {
	if !report.NeedsDetail(j) {
		return report.Build(j, nil, nil), nil
	}
	out, err := c.Outputs(ctx, j.ID)
	if err != nil {
		return report.Digest{}, err
	}
	log, err := c.FullLog(ctx, j.ID)
	if err != nil {
		return report.Digest{}, err
	}
	return report.Build(j, out, log), nil
}

// GroupDigest is a sharded run's result: the digest of each shard's latest job.
func (c *Client) GroupDigest(ctx context.Context, g api.Group) (report.GroupDigest, error) {
	gd := report.GroupDigest{Group: g.ID, Project: g.Project, Scope: g.Scope, Commit: g.Commit[:min(12, len(g.Commit))],
		State: g.State, Summary: report.Summary(g)}
	for _, j := range g.Jobs {
		d, err := c.Digest(ctx, j)
		if err != nil {
			return gd, err
		}
		gd.Shards = append(gd.Shards, d)
	}
	return gd, nil
}

// Screens takes screenshots (screens.capture).
func (c *Client) Screens(ctx context.Context, r api.ScreensRequest) (api.ScreensResult, error) {
	var out api.ScreensResult
	return out, c.Do(ctx, "screens.capture", nil, nil, r, &out)
}

// ScreensQueue is a project's screens queue now (screens.queue).
func (c *Client) ScreensQueue(ctx context.Context, project string) (api.ScreensQueue, error) {
	var out api.ScreensQueue
	return out, c.Do(ctx, "screens.queue", nil, url.Values{"project": {project}}, nil, &out)
}

// Artifact downloads a stored screenshot (artifacts.get) into w.
func (c *Client) Artifact(ctx context.Context, id string, w io.Writer) error {
	return c.Do(ctx, "artifacts.get", map[string]string{"id": id}, nil, nil, w)
}
