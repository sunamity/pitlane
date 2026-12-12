package server

import (
	"bytes"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
)

// syncProject applies a project whose spec has a synced cache (turbo), a plain shared one and a
// per-job one; every submit gets a commit of its own so it never joins another job.
func (h *harness) syncProject(name string) string {
	h.t.Helper()
	src := gittest.New(h.t)
	commit := src.Commit()
	spec := api.ProjectSpec{Image: "registry.example.com/x:1",
		Caches: map[string]api.Cache{
			"turbo": {Path: "/cache/turbo", Sync: "shared"},
			"deps":  {Path: "/root/.deps"},
			"tmp":   {Path: "/tmp/x", PerJob: true},
		},
		Scopes: map[string]api.ScopeSpec{"unit": {Command: "make", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}}}
	h.call("POST", "/v1/projects/"+name+"/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	h.call("POST", "/v1/projects/"+name+"/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})
	return commit
}

func (h *harness) leaseSyncJob(project, commit, mtok string) api.Lease {
	h.t.Helper()
	never := ""
	h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: project, Scope: "unit", Commit: commit, DedupeKey: &never}, &api.SubmitResult{})
	var l api.Lease
	h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "8GiB"}, WaitMs: 2000, Running: []string{}}, &l)
	if l.JobID == "" || l.Project != project {
		h.t.Fatalf("lease: %+v", l)
	}
	return l
}

func cachePathOf(l api.Lease, cache, leaf, name string) string {
	q := url.Values{"job": {l.JobID}, "lease": {l.LeaseID}}
	if name != "" {
		q.Set("name", name)
	}
	p := "/v1/caches/" + cache
	if leaf != "" {
		p += "/" + leaf
	}
	return p + "?" + q.Encode()
}

func (h *harness) putEntry(l api.Lease, tok, name, body string) api.CachePutResult {
	h.t.Helper()
	var r api.CachePutResult
	h.call("PUT", cachePathOf(l, "turbo", "entry", name), tok, []byte(body), &r)
	return r
}

func TestSyncedCachePushPull(t *testing.T) {
	h := newHarness(t)
	commit := h.syncProject("app")
	_, tokA := h.joinMachine("a")
	_, tokB := h.joinMachine("b")
	la := h.leaseSyncJob("app", commit, tokA)

	var ls api.CacheListing
	h.call("GET", cachePathOf(la, "turbo", "", ""), tokA, nil, &ls)
	if len(ls.Entries) != 0 {
		t.Fatalf("a new cache lists %v", ls.Entries)
	}
	if !h.putEntry(la, tokA, "abc.tar.zst", "tarball").Created || !h.putEntry(la, tokA, "ab/cd/meta", "{}").Created {
		t.Fatal("new entries must be created")
	}
	// The same name again is a no-op, whatever the bytes: entries are never rewritten.
	if h.putEntry(la, tokA, "abc.tar.zst", "other bytes").Created {
		t.Fatal("a repeated upload created the entry again")
	}
	h.call("GET", cachePathOf(la, "turbo", "", ""), tokA, nil, &ls)
	if len(ls.Entries) != 2 || ls.Entries[0].Name != "ab/cd/meta" || ls.Entries[1].Name != "abc.tar.zst" || ls.Entries[1].Size != 7 {
		t.Fatalf("listing: %+v", ls.Entries)
	}

	// Another machine, running the same project, pulls them.
	lb := h.leaseSyncJob("app", commit+"", tokB)
	resp, body := h.do("GET", cachePathOf(lb, "turbo", "entry", "abc.tar.zst"), tokB, nil)
	if resp.StatusCode != 200 || string(body) != "tarball" || resp.ContentLength != 7 {
		t.Fatalf("pull: %d %q", resp.StatusCode, body)
	}
	h.fail("GET", cachePathOf(lb, "turbo", "entry", "nope"), tokB, nil, api.CodeNotFound)

	var sums []api.CacheSummary
	h.call("GET", "/v1/caches?project=app", h.token("viewer", "read"), nil, &sums)
	if len(sums) != 1 || sums[0].Cache != "turbo" || sums[0].Entries != 2 || sums[0].Bytes != 9 || time.Since(sums[0].LastUsed) > time.Minute {
		t.Fatalf("summaries: %+v", sums)
	}
	var doc api.Doctor
	h.call("GET", "/v1/doctor", h.admin, nil, &doc)
	found := false
	for _, c := range doc.Checks {
		if c.Name == "caches" && c.OK && strings.Contains(c.Detail, "take 9 in") {
			found = true
		}
	}
	if !found {
		t.Fatalf("doctor: %+v", doc.Checks)
	}
}

func TestSyncedCacheAuthScoping(t *testing.T) {
	h := newHarness(t)
	commit := h.syncProject("app")
	other := h.syncProject("other")
	_, tokA := h.joinMachine("a")
	_, tokB := h.joinMachine("b")
	la := h.leaseSyncJob("app", commit, tokA)
	lb := h.leaseSyncJob("other", other, tokB)
	h.putEntry(la, tokA, "secret-of-app", "app data")

	// No token, a token that is not a machine's, and a machine without the lease get nothing.
	for _, tok := range []string{"", h.token("sub", "submit"), h.token("viewer", "read"), h.admin} {
		resp, _ := h.do("GET", cachePathOf(la, "turbo", "entry", "secret-of-app"), tok, nil)
		if resp.StatusCode != 401 && resp.StatusCode != 403 {
			t.Errorf("token %q: status %d", tok, resp.StatusCode)
		}
		resp, _ = h.do("PUT", cachePathOf(la, "turbo", "entry", "x"), tok, []byte("x"))
		if resp.StatusCode != 401 && resp.StatusCode != 403 {
			t.Errorf("put with token %q: status %d", tok, resp.StatusCode)
		}
	}
	// Machine B holds a job of another project: the lease of A's job is not its to use ...
	h.fail("GET", cachePathOf(la, "turbo", "entry", "secret-of-app"), tokB, nil, api.CodeStaleLease)
	h.fail("PUT", cachePathOf(la, "turbo", "entry", "x"), tokB, []byte("x"), api.CodeStaleLease)
	// ... and with its own job it sees its own project's cache, never app's.
	var ls api.CacheListing
	h.call("GET", cachePathOf(lb, "turbo", "", ""), tokB, nil, &ls)
	if len(ls.Entries) != 0 {
		t.Fatalf("project other sees %v", ls.Entries)
	}
	h.fail("GET", cachePathOf(lb, "turbo", "entry", "secret-of-app"), tokB, nil, api.CodeNotFound)
	// A wrong lease id is refused.
	bad := la
	bad.LeaseID = "nope"
	h.fail("GET", cachePathOf(bad, "turbo", "", ""), tokA, nil, api.CodeStaleLease)

	// Only a cache the job's spec declares with sync is reachable: not a plain one, a per-job
	// one or one that does not exist.
	for _, c := range []string{"deps", "tmp", "nonesuch"} {
		h.fail("GET", cachePathOf(la, c, "", ""), tokA, nil, api.CodeNotFound)
		h.fail("PUT", cachePathOf(la, c, "entry", "x"), tokA, []byte("x"), api.CodeNotFound)
	}

	// Once the job is over its lease no longer opens the cache.
	h.call("POST", "/v1/jobs/"+la.JobID+"/attempt/report?lease="+la.LeaseID, tokA, api.Report{State: api.StatePassed}, nil)
	h.fail("GET", cachePathOf(la, "turbo", "", ""), tokA, nil, api.CodeStaleLease)
}

func TestSyncedCacheRejectsOddNames(t *testing.T) {
	h := newHarness(t)
	commit := h.syncProject("app")
	_, tok := h.joinMachine("a")
	l := h.leaseSyncJob("app", commit, tok)
	for _, name := range []string{"../escape", "a/../../escape", "%2e%2e/x", "/abs", ".hidden", "a//b", "", "a\\b", "a/b/c/d/e", strings.Repeat("x", 300)} {
		h.fail("PUT", cachePathOf(l, "turbo", "entry", name), tok, []byte("x"), api.CodeBadRequest)
		h.fail("GET", cachePathOf(l, "turbo", "entry", name), tok, nil, api.CodeBadRequest)
	}
	// A path in the cache name is not a cache.
	resp, _ := h.do("GET", "/v1/caches/..%2Fother?job="+l.JobID+"&lease="+l.LeaseID, tok, nil)
	if resp.StatusCode != 404 && resp.StatusCode != 400 {
		t.Errorf("traversal in the cache name: %d", resp.StatusCode)
	}
	var ls api.CacheListing
	h.call("GET", cachePathOf(l, "turbo", "", ""), tok, nil, &ls)
	if len(ls.Entries) != 0 {
		t.Fatalf("odd names were stored: %v", ls.Entries)
	}
	// Nothing was written outside the cache directories.
	filepath.WalkDir(h.srv.opts.DataDir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(p, "escape") {
			t.Errorf("stray file %s", p)
		}
		return nil
	})
	// A name that clashes with another entry is a conflict, not a crash.
	h.putEntry(l, tok, "d", "x")
	h.fail("PUT", cachePathOf(l, "turbo", "entry", "d/e"), tok, []byte("x"), api.CodeConflict)
}

func TestSyncedCacheEntryMax(t *testing.T) {
	h := newHarness(t)
	commit := h.syncProject("app")
	_, tok := h.joinMachine("a")
	l := h.leaseSyncJob("app", commit, tok)
	h.call("PUT", "/v1/settings", h.admin, api.Settings{CacheEntryMax: "1MiB"}, &api.Settings{})
	h.fail("PUT", cachePathOf(l, "turbo", "entry", "big"), tok, make([]byte, 1<<20+1), api.CodeTooLarge)
	// A chunked upload with no length is stopped at the bound too.
	req, _ := http.NewRequest("PUT", h.ts.URL+cachePathOf(l, "turbo", "entry", "chunked"), io.NopCloser(bytes.NewReader(make([]byte, 2<<20))))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, data := h.send(req)
	h.wantError("chunked put", resp, data, api.CodeTooLarge)
	if r := h.putEntry(l, tok, "fits", string(make([]byte, 1<<20))); !r.Created {
		t.Fatal("an entry at the bound was refused")
	}
	var ls api.CacheListing
	h.call("GET", cachePathOf(l, "turbo", "", ""), tok, nil, &ls)
	if len(ls.Entries) != 1 {
		t.Fatalf("refused uploads left entries: %+v", ls.Entries)
	}
}

func TestSyncedCacheEvictionUnderTheCap(t *testing.T) {
	h := newHarness(t)
	commit := h.syncProject("app")
	_, tok := h.joinMachine("a")
	l := h.leaseSyncJob("app", commit, tok)
	h.call("PUT", "/v1/settings", h.admin, api.Settings{CacheSyncMax: "1MiB"}, &api.Settings{})
	chunk := func(c byte) string { return strings.Repeat(string(c), 400<<10) } // 400 KiB

	age := func(name string, ago time.Duration) {
		t.Helper()
		p := filepath.Join(h.srv.caches.Dir(), "default", "app", "turbo", name)
		at := time.Now().Add(-ago)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	h.putEntry(l, tok, "a", chunk('a'))
	h.putEntry(l, tok, "b", chunk('b'))
	age("a", 3*time.Hour)
	age("b", 2*time.Hour)
	// A pull uses a: b is now the least recently used.
	if resp, _ := h.do("GET", cachePathOf(l, "turbo", "entry", "a"), tok, nil); resp.StatusCode != 200 {
		t.Fatalf("pull: %d", resp.StatusCode)
	}
	// c takes the total past the cap (1.2 MiB): the least recently used, b, goes; c itself stays.
	h.putEntry(l, tok, "c", chunk('c'))
	var ls api.CacheListing
	h.call("GET", cachePathOf(l, "turbo", "", ""), tok, nil, &ls)
	var names []string
	for _, e := range ls.Entries {
		names = append(names, e.Name)
	}
	if strings.Join(names, ",") != "a,c" {
		t.Fatalf("after eviction: %v, want a,c", names)
	}
	// The hourly pass applies the cap too (e.g. after it was lowered).
	h.call("PUT", "/v1/settings", h.admin, api.Settings{CacheSyncMax: "1MiB"}, &api.Settings{})
	h.srv.retain(t.Context(), time.Now())
	if u, _ := h.srv.caches.Usage("default"); u > 1<<20 {
		t.Fatalf("usage %d over the cap", u)
	}
	// 0 turns the cap off.
	h.call("PUT", "/v1/settings", h.admin, api.Settings{CacheSyncMax: "0"}, &api.Settings{})
	h.putEntry(l, tok, "d", chunk('d'))
	h.putEntry(l, tok, "e", chunk('e'))
	h.call("GET", cachePathOf(l, "turbo", "", ""), tok, nil, &ls)
	if len(ls.Entries) != 4 {
		t.Fatalf("with no cap: %+v", ls.Entries)
	}
}

func TestSyncedCacheSettingsDefaults(t *testing.T) {
	h := newHarness(t)
	var st api.Settings
	h.call("GET", "/v1/settings", h.admin, nil, &st)
	if st.CacheSyncMax != "20GiB" || st.CacheEntryMax != "1GiB" {
		t.Fatalf("defaults: %q %q", st.CacheSyncMax, st.CacheEntryMax)
	}
	h.fail("PUT", "/v1/settings", h.admin, api.Settings{CacheSyncMax: "5"}, api.CodeBadRequest)
}
