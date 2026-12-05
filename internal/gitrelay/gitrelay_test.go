package gitrelay

import (
	"bytes"
	"context"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
)

func TestRelay(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	r, err := New(filepath.Join(base, "git"), filepath.Join(base, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	src := gittest.New(t)
	c1 := src.Commit()

	neg, err := r.Negotiate(ctx, "default", "demo", c1)
	if err != nil || neg.Present || neg.Tips == nil || len(neg.Tips) != 0 {
		t.Fatalf("empty mirror: %+v %v", neg, err)
	}
	if ok, _ := r.Has(ctx, "default", "demo", c1); ok {
		t.Fatal("empty mirror has nothing")
	}

	got, err := r.Upload(ctx, "default", "demo", bytes.NewReader(src.Bundle("HEAD")))
	if err != nil || !slices.Equal(got, []string{c1}) {
		t.Fatalf("upload: %v %v", got, err)
	}
	neg, _ = r.Negotiate(ctx, "default", "demo", c1)
	if !neg.Present || !slices.Equal(neg.Tips, []string{c1}) {
		t.Fatalf("after upload: %+v", neg)
	}

	c2 := src.Commit()
	neg, _ = r.Negotiate(ctx, "default", "demo", c2)
	if neg.Present {
		t.Fatal("c2 not uploaded yet")
	}
	got, err = r.Upload(ctx, "default", "demo", bytes.NewReader(src.Bundle("HEAD", neg.Tips...)))
	if err != nil || !slices.Equal(got, []string{c2}) {
		t.Fatalf("thin upload: %v %v", got, err)
	}
	if neg, _ = r.Negotiate(ctx, "default", "demo", c2); neg.Tips[0] != c2 || len(neg.Tips) != 2 {
		t.Fatalf("tips newest first: %+v", neg)
	}

	// A machine with nothing gets everything; then one with c1 gets only c2's objects.
	dst := gittest.NewBare(t)
	b := bundle(t, r, c1, nil)
	if fetched := dst.FetchBundle(b); !slices.Equal(fetched, []string{c1}) {
		t.Fatalf("fetched %v", fetched)
	}
	bogus := strings.Repeat("f", 40)
	thin := bundle(t, r, c2, []string{c1, bogus})
	if len(thin) >= len(b)+200 || !strings.Contains(string(thin), "refs/pitlane/job/lease1") {
		t.Fatalf("thin bundle (%d bytes vs %d)", len(thin), len(b))
	}
	if fetched := dst.FetchBundle(thin); !slices.Contains(fetched, c2) {
		t.Fatalf("fetched %v", fetched)
	}
	if nb, err := r.Bundle(ctx, "default", "demo", c2, "refs/pitlane/job/lease2", []string{c2}); nb != nil || err != nil {
		t.Fatalf("nothing missing should be nil: %v %v", nb, err)
	}
	if out := strings.TrimSpace(mustGit(t, r, "for-each-ref", "refs/pitlane/job/")); out != "" {
		t.Fatalf("temporary job refs left behind: %s", out)
	}

	_, err = r.Upload(ctx, "default", "demo", strings.NewReader("not a bundle"))
	if !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("garbage upload: %v", err)
	}
	// A thin bundle whose prerequisite the mirror lacks is refused.
	other := gittest.New(t)
	o1 := other.Commit()
	other.Commit()
	_, err = r.Upload(ctx, "default", "other", bytes.NewReader(other.Bundle("HEAD", o1)))
	if !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("missing prerequisite: %v", err)
	}

	if v, err := Version(ctx); err != nil || !strings.HasPrefix(v, "git version") {
		t.Fatalf("version %q %v", v, err)
	}
}

func bundle(t *testing.T, r *Relay, commit string, haves []string) []byte {
	t.Helper()
	b, err := r.Bundle(context.Background(), "default", "demo", commit, "refs/pitlane/job/lease1", haves)
	if err != nil || b == nil {
		t.Fatalf("bundle: %v %v", b, err)
	}
	defer b.Close()
	data, err := io.ReadAll(b)
	if err != nil || int64(len(data)) != b.Size {
		t.Fatalf("read bundle: %v (%d of %d)", err, len(data), b.Size)
	}
	return data
}

func mustGit(t *testing.T, r *Relay, args ...string) string {
	out, err := git(context.Background(), r.dir("default", "demo"), nil, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestObjects(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	r, err := New(filepath.Join(base, "git"), filepath.Join(base, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := r.Objects(ctx, "default", "demo", strings.Repeat("a", 40), []string{"."}); err != nil || len(got) != 0 {
		t.Fatalf("no mirror: %v %v", got, err)
	}
	src := gittest.New(t)
	os.MkdirAll(filepath.Join(src.Dir, "ci dir"), 0o755)
	os.WriteFile(filepath.Join(src.Dir, "ci dir", "Dockerfile"), []byte("FROM x\n"), 0o644)
	src.Git("add", ".")
	c := src.Commit()
	if _, err := r.Upload(ctx, "default", "demo", bytes.NewReader(src.Bundle("HEAD"))); err != nil {
		t.Fatal(err)
	}
	got, err := r.Objects(ctx, "default", "demo", c, []string{".", "ci dir", "ci dir/Dockerfile", "nope", "ci dir/nope x"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Object{
		".":                 {"tree", src.Git("rev-parse", c+"^{tree}")},
		"ci dir":            {"tree", src.Git("rev-parse", c+":ci dir")},
		"ci dir/Dockerfile": {"blob", src.Git("rev-parse", c+":ci dir/Dockerfile")},
	}
	if !maps.Equal(got, want) {
		t.Fatalf("Objects = %v, want %v", got, want)
	}
}
