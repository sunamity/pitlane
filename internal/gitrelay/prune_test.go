package gitrelay

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
)

func TestPrune(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	r, err := New(filepath.Join(base, "git"), filepath.Join(base, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) // the fixture commits are from 2026-01-01
	r.Now = func() time.Time { return now }
	has := func(c string) bool { ok, _ := r.Has(ctx, "default", "demo", c); return ok }
	refs := func() string {
		out, _ := git(ctx, r.dir("default", "demo"), nil, "for-each-ref", "--format=%(refname)", "refs/pitlane/")
		return out
	}

	src := gittest.New(t)
	c1 := src.Commit()
	c2 := src.Commit()
	upload := func(b []byte) {
		t.Helper()
		if _, err := r.Upload(ctx, "default", "demo", bytes.NewReader(b)); err != nil {
			t.Fatal(err)
		}
	}
	upload(src.Bundle("HEAD"))
	c3 := src.Commit()
	upload(src.Bundle("HEAD", c2))
	other := gittest.New(t)
	other.Git("commit", "--quiet", "--allow-empty", "-m", "unrelated history")
	d1 := other.Git("rev-parse", "HEAD")
	upload(other.Bundle("HEAD"))
	// A leftover temporary ref (a crash between update-ref and its delete).
	if _, err := git(ctx, r.dir("default", "demo"), nil, "update-ref", "refs/pitlane/job/stale", c3); err != nil {
		t.Fatal(err)
	}

	// Within the retention nothing goes, even unreferenced commits with old committer dates.
	if n, err := r.Prune(ctx, "default", "demo", nil, now.Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("recently uploaded commits pruned: %d %v", n, err)
	}

	// A month later: only what a job still uses (c2) stays; its ancestor c1 stays as an object.
	now = now.Add(30 * 24 * time.Hour)
	if _, err := r.Negotiate(ctx, "default", "demo", d1); err != nil { // a client is about to submit d1
		t.Fatal(err)
	}
	n, err := r.Prune(ctx, "default", "demo", map[string]bool{c2: true}, now.Add(-24*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("pruned %d refs (%v), want c3's (c1 never had one: uploads record their heads)", n, err)
	}
	if !has(c2) || !has(c1) || has(c3) || !has(d1) {
		t.Fatalf("after prune: c1 %v c2 %v c3 %v d1 %v", has(c1), has(c2), has(c3), has(d1))
	}
	if got := refs(); strings.Contains(got, "job/stale") || strings.Contains(got, c1) || !strings.Contains(got, c2) {
		t.Fatalf("refs after prune (c1 %s c2 %s):\n%s", c1, c2, got)
	}

	// Once d1 is unseen for the retention it goes too; c2 stays while a job uses it.
	now = now.Add(30 * 24 * time.Hour)
	if n, err := r.Prune(ctx, "default", "demo", map[string]bool{c2: true}, now.Add(-24*time.Hour)); err != nil || n != 1 || has(d1) || !has(c2) {
		t.Fatalf("second prune: %d %v d1 %v", n, err, has(d1))
	}
	if ps, _ := r.Projects("default"); len(ps) != 1 || ps[0] != "demo" {
		t.Fatalf("projects %v", ps)
	}
}

// A job may name a commit that is only an ancestor of an uploaded head (submit --commit <older>:
// negotiate says present, nothing is uploaded), so it has no ref of its own. Pruning the head
// must not collect it while a job uses it.
func TestPruneKeepsAncestorWithoutRef(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	r, err := New(filepath.Join(base, "git"), filepath.Join(base, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return now }
	src := gittest.New(t)
	c1 := src.Commit()
	src.Commit()
	if _, err := r.Upload(ctx, "default", "demo", bytes.NewReader(src.Bundle("HEAD"))); err != nil {
		t.Fatal(err)
	}
	now = now.Add(60 * 24 * time.Hour)
	if _, err := r.Prune(ctx, "default", "demo", map[string]bool{c1: true}, now.Add(-30*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if ok, _ := r.Has(ctx, "default", "demo", c1); !ok {
		t.Fatal("a commit a job uses was collected because only its descendant had a ref")
	}
}

// Touch gives a present commit its own ref, so it no longer depends on a descendant's ref.
func TestTouchCreatesRef(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	r, err := New(filepath.Join(base, "git"), filepath.Join(base, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	src := gittest.New(t)
	c1 := src.Commit()
	src.Commit()
	if _, err := r.Upload(ctx, "default", "demo", bytes.NewReader(src.Bundle("HEAD"))); err != nil {
		t.Fatal(err)
	}
	if err := r.Touch(ctx, "default", "demo", c1, strings.Repeat("0", 40)); err != nil {
		t.Fatal(err)
	}
	out, _ := git(ctx, r.dir("default", "demo"), nil, "for-each-ref", "--format=%(refname)", knownPrefix)
	if !strings.Contains(out, knownPrefix+c1) || strings.Contains(out, strings.Repeat("0", 40)) {
		t.Fatalf("refs:\n%s", out)
	}
}
