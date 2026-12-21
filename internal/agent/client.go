package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/tlspin"
)

// machineClient speaks the machine protocol (machine.lease, machine.log, machine.bundle,
// machine.report) with the machine token.
type machineClient struct {
	base  string
	token string
	hc    *http.Client
}

// newMachineClient talks to the server at base; with pin (an https server with a self-signed
// certificate), only to the server holding that key.
func newMachineClient(base, token, pin string) *machineClient {
	tr := tlspin.Transport(pin)
	tr.MaxIdleConnsPerHost = 8
	tr.IdleConnTimeout = 90 * time.Second
	tr.ResponseHeaderTimeout = 0
	return &machineClient{
		base:  strings.TrimRight(base, "/"),
		token: token,
		// No overall timeout: the lease long-polls and bundles can be large. Calls carry contexts.
		hc: &http.Client{Transport: tr},
	}
}

func (c *machineClient) do(ctx context.Context, method, path string, q url.Values, body io.Reader, ctype string) (*http.Response, error) {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("User-Agent", "pitlane-agent/"+Version)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, decodeError(resp)
	}
	return resp, nil
}

// headerAccepted carries the server's accepted log offset on a 409 conflict from machine.log.
const headerAccepted = "X-Pitlane-Accepted"

// logConflict is a 409 conflict from machine.log that tells where to resend from.
type logConflict struct {
	err      *api.Error
	accepted int64
}

func (c *logConflict) Error() string {
	return fmt.Sprintf("%v (server holds %d bytes)", c.err, c.accepted)
}

// decodeError turns a non-2xx answer into an *api.Error, or a *logConflict when a 409 carries the
// server's accepted offset (header X-Pitlane-Accepted, or an "accepted" field in the body).
func decodeError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var body struct {
		api.Error
		Accepted *int64 `json:"accepted"`
	}
	if json.Unmarshal(b, &body) != nil || body.Code == "" {
		body.Error = api.Error{Code: codeForStatus(resp.StatusCode), Message: strings.TrimSpace(string(b))}
		if body.Message == "" {
			body.Message = resp.Status
		}
	}
	body.Status = resp.StatusCode
	e := body.Error
	if resp.StatusCode == http.StatusConflict && e.Code != api.CodeStaleLease {
		if h := resp.Header.Get(headerAccepted); h != "" {
			if n, err := strconv.ParseInt(h, 10, 64); err == nil {
				return &logConflict{err: &e, accepted: n}
			}
		}
		if body.Accepted != nil {
			return &logConflict{err: &e, accepted: *body.Accepted}
		}
	}
	return &e
}

func codeForStatus(st int) string {
	switch st {
	case 400:
		return api.CodeBadRequest
	case 401:
		return api.CodeUnauthorized
	case 403:
		return api.CodeForbidden
	case 404:
		return api.CodeNotFound
	case 409:
		return api.CodeConflict
	}
	return api.CodeInternal
}

// retryable reports whether an error is worth retrying: network trouble or a 5xx.
func retryable(err error) bool {
	if err == nil {
		return false
	}
	if e, ok := asAPIError(err); ok {
		return e.Status >= 500 || e.Status == http.StatusTooManyRequests
	}
	return true
}

func asAPIError(err error) (*api.Error, bool) {
	switch e := err.(type) {
	case *api.Error:
		return e, true
	case *logConflict:
		return e.err, true
	}
	return nil, false
}

func isCode(err error, code string) bool {
	e, ok := asAPIError(err)
	return ok && e.Code == code
}

func jobPath(id, leaf string) string {
	return "/v1/jobs/" + url.PathEscape(id) + "/attempt/" + leaf
}

// Lease long-polls for a job. It returns nil, nil when nothing fit before wait_ms.
func (c *machineClient) Lease(ctx context.Context, req api.LeaseRequest) (*api.Lease, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	// Bound the poll a little past the server's own wait so a dead connection is noticed.
	ctx, cancel := context.WithTimeout(ctx, time.Duration(req.WaitMs)*time.Millisecond+30*time.Second)
	defer cancel()
	resp, err := c.do(ctx, "POST", "/v1/machine/lease", nil, bytes.NewReader(b), "application/json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	var l api.Lease
	if err := json.NewDecoder(resp.Body).Decode(&l); err != nil {
		return nil, fmt.Errorf("decode lease: %w", err)
	}
	if l.JobID == "" || l.LeaseID == "" {
		return nil, fmt.Errorf("lease without job_id or lease_id")
	}
	return &l, nil
}

// Log appends p at offset of the attempt's log (an empty p is a plain heartbeat), with the memory
// the job uses and what it is doing (phase) now.
func (c *machineClient) Log(ctx context.Context, jobID, lease string, offset int64, p []byte, mem int64, phase string) (api.LogReply, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	q := url.Values{"lease": {lease}, "offset": {strconv.FormatInt(offset, 10)}}
	if mem > 0 {
		q.Set("mem", strconv.FormatInt(mem, 10))
	}
	if phase != "" {
		q.Set("phase", phase)
	}
	resp, err := c.do(ctx, "POST", jobPath(jobID, "log"), q, bytes.NewReader(p), "application/octet-stream")
	if err != nil {
		return api.LogReply{}, err
	}
	defer resp.Body.Close()
	var r api.LogReply
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return api.LogReply{}, fmt.Errorf("decode log reply: %w", err)
	}
	return r, nil
}

// Bundle writes the git bundle of the job's commit without haves to w. It returns false (and writes
// nothing) when the server answers 204: the machine already has every needed commit.
func (c *machineClient) Bundle(ctx context.Context, jobID, lease string, haves []string, w io.Writer) (bool, error) {
	q := url.Values{"lease": {lease}}
	if len(haves) > 0 {
		q.Set("have", strings.Join(haves, ","))
	}
	resp, err := c.do(ctx, "GET", jobPath(jobID, "bundle"), q, nil, "")
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return false, nil
	}
	if _, err := io.Copy(w, resp.Body); err != nil {
		return false, fmt.Errorf("download bundle: %w", err)
	}
	return true, nil
}

// Stats reports the host (machine.stats). It returns the budget set on the server for this
// machine, nil when none (a 204, also from older servers).
func (c *machineClient) Stats(ctx context.Context, h api.HostStats) (*api.StatsReply, error) {
	b, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := c.do(ctx, "POST", "/v1/machine/stats", nil, bytes.NewReader(b), "application/json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var r api.StatsReply
	if resp.StatusCode == http.StatusNoContent {
		return &r, nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&r); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("decode stats reply: %w", err)
	}
	return &r, nil
}

// Report finishes the attempt.
func (c *machineClient) Report(ctx context.Context, jobID, lease string, r api.Report) error {
	return c.postJSON(ctx, jobPath(jobID, "report"), url.Values{"lease": {lease}}, r, 60*time.Second)
}

// postJSON posts v as JSON, within timeout, and discards the answer.
func (c *machineClient) postJSON(ctx context.Context, path string, q url.Values, v any, timeout time.Duration) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := c.do(ctx, "POST", path, q, bytes.NewReader(b), "application/json")
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return nil
}

// cacheQuery is the query of the machine.cache_* calls: the leased job names the project.
func cacheQuery(jobID, lease, name string) url.Values {
	q := url.Values{"job": {jobID}, "lease": {lease}}
	if name != "" {
		q.Set("name", name)
	}
	return q
}

func cachePath(cache, leaf string) string {
	p := "/v1/caches/" + url.PathEscape(cache)
	if leaf != "" {
		p += "/" + leaf
	}
	return p
}

// CacheList is the entries the server holds of the job project's synced cache.
func (c *machineClient) CacheList(ctx context.Context, jobID, lease, cache string) ([]api.CacheEntry, error) {
	resp, err := c.do(ctx, "GET", cachePath(cache, ""), cacheQuery(jobID, lease, ""), nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var l api.CacheListing
	if err := json.NewDecoder(resp.Body).Decode(&l); err != nil {
		return nil, fmt.Errorf("decode cache listing: %w", err)
	}
	return l.Entries, nil
}

// CacheGet downloads one entry to w and returns its size, checked against the Content-Length.
func (c *machineClient) CacheGet(ctx context.Context, jobID, lease, cache, name string, w io.Writer) (int64, error) {
	resp, err := c.do(ctx, "GET", cachePath(cache, "entry"), cacheQuery(jobID, lease, name), nil, "")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	n, err := io.Copy(w, resp.Body)
	if err == nil && resp.ContentLength >= 0 && n != resp.ContentLength {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// CachePut uploads one entry; created is false when the server already had it.
func (c *machineClient) CachePut(ctx context.Context, jobID, lease, cache, name string, r io.Reader) (bool, error) {
	resp, err := c.do(ctx, "PUT", cachePath(cache, "entry"), cacheQuery(jobID, lease, name), r, "application/octet-stream")
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	var res api.CachePutResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&res); err != nil {
		return false, fmt.Errorf("decode cache upload reply: %w", err)
	}
	return res.Created, nil
}

// snapshotPath is a machine.snapshot_* path for the machine's platform.
func snapshotPath(platform, leaf string) string {
	p := "/v1/snapshots/" + url.PathEscape(api.PlatformSlug(platform))
	if leaf != "" {
		p += "/" + url.PathEscape(leaf)
	}
	return p
}

func snapshotQuery(jobID, lease string) url.Values {
	return url.Values{"job": {jobID}, "lease": {lease}}
}

// SnapshotList is the published entries of the job project's snapshot cache for platform.
func (c *machineClient) SnapshotList(ctx context.Context, jobID, lease, platform string) ([]api.SnapshotEntry, error) {
	resp, err := c.do(ctx, "GET", snapshotPath(platform, ""), snapshotQuery(jobID, lease), nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var l api.SnapshotListing
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&l); err != nil {
		return nil, fmt.Errorf("decode snapshot listing: %w", err)
	}
	return l.Entries, nil
}

// SnapshotGet downloads one entry to w and returns its size, checked against the Content-Length.
func (c *machineClient) SnapshotGet(ctx context.Context, jobID, lease, platform, key string, w io.Writer) (int64, error) {
	resp, err := c.do(ctx, "GET", snapshotPath(platform, key), snapshotQuery(jobID, lease), nil, "")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	n, err := io.Copy(w, resp.Body)
	if err == nil && resp.ContentLength >= 0 && n != resp.ContentLength {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// SnapshotClaim asks to be the snapshot producer of the job's group on platform.
func (c *machineClient) SnapshotClaim(ctx context.Context, jobID, lease, platform string) (api.SnapshotClaim, error) {
	var cl api.SnapshotClaim
	resp, err := c.do(ctx, "POST", snapshotPath(platform, "claim"), snapshotQuery(jobID, lease), nil, "")
	if err != nil {
		return cl, err
	}
	defer resp.Body.Close()
	err = json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&cl)
	return cl, err
}

// SnapshotPut uploads a candidate entry of size bytes whose SHA-256 is sha; created is false
// when the key is published already.
func (c *machineClient) SnapshotPut(ctx context.Context, jobID, lease, platform, key, sha string, r io.Reader, size int64) (bool, error) {
	q := snapshotQuery(jobID, lease)
	q.Set("sha256", sha)
	u := c.base + snapshotPath(platform, key) + "?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, "PUT", u, r)
	if err != nil {
		return false, err
	}
	req.ContentLength = size
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("User-Agent", "pitlane-agent/"+Version)
	req.Header.Set("Content-Type", "application/x-tar")
	resp, err := c.hc.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return false, decodeError(resp)
	}
	var res api.SnapshotPutResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&res); err != nil {
		return false, fmt.Errorf("decode snapshot upload reply: %w", err)
	}
	return res.Created, nil
}
