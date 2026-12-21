package snapstore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

const amd, arm = "linux/amd64", "linux/arm64"

func key(c string) string { return strings.Repeat(c, 64) }

func sum(b string) string {
	s := sha256.Sum256([]byte(b))
	return hex.EncodeToString(s[:])
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newStore(t *testing.T) (*Store, *clock) {
	c := &clock{time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)}
	return New(t.TempDir(), c.now), c
}

func put(t *testing.T, s *Store, job, platform, k, body string, attempt int) {
	t.Helper()
	c := Candidate{Org: "o", Project: "p", Job: job, Platform: platform, Key: k, Commit: "c1", Attempt: attempt}
	if _, err := s.PutPending(c, strings.NewReader(body), 64, sum(body)); err != nil {
		t.Fatal(err)
	}
}

func TestPendingPublishDiscard(t *testing.T) {
	s, _ := newStore(t)
	c := Candidate{Org: "o", Project: "p", Job: "j1", Platform: amd, Key: key("a")}
	if _, err := s.PutPending(c, strings.NewReader("abc"), 64, sum("other")); !errors.Is(err, ErrDigest) {
		t.Fatalf("digest: %v", err)
	}
	if _, err := s.PutPending(c, strings.NewReader(strings.Repeat("x", 65)), 64, ""); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("too large: %v", err)
	}
	for _, bad := range []Candidate{{Org: "o", Project: "../p", Job: "j", Platform: amd, Key: key("a")},
		{Org: "o", Project: "p", Job: "j", Platform: "linux/s390x", Key: key("a")},
		{Org: "o", Project: "p", Job: "j", Platform: amd, Key: "short"}} {
		if _, err := s.PutPending(bad, strings.NewReader("x"), 0, ""); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
	put(t, s, "j1", amd, key("a"), "first", 1)
	put(t, s, "j1", arm, key("b"), "arm", 1)
	if es, _ := s.List("o", "p", amd); len(es) != 0 {
		t.Fatalf("a candidate is listed: %+v", es)
	}
	// An earlier attempt's candidate is not published with a later attempt.
	put(t, s, "j2", amd, key("c"), "old attempt", 1)
	if es, err := s.Publish("o", "p", "j2", 2); err != nil || len(es) != 0 {
		t.Fatalf("publish of another attempt: %+v %v", es, err)
	}
	es, err := s.Publish("o", "p", "j1", 1)
	if err != nil || len(es) != 2 {
		t.Fatalf("publish: %+v %v", es, err)
	}
	if s.HasPending("o", "p", "j1") || s.HasPending("o", "p", "j2") {
		t.Fatal("candidates left after publishing")
	}
	got, _ := s.List("o", "p", amd)
	if len(got) != 1 || got[0].Key != key("a") || got[0].SHA256 != sum("first") || got[0].Size != 5 || got[0].Platform != amd || got[0].Commit != "c1" {
		t.Fatalf("listed: %+v", got)
	}
	f, e, err := s.Open("o", "p", amd, key("a"))
	if err != nil || e.SHA256 != sum("first") {
		t.Fatal(err)
	}
	f.Close()
	fi, _ := os.Stat(filepath.Join(s.Dir(), "o", "p", "linux-amd64", key("a")+".tar"))
	if fi.Mode().Perm()&0o222 != 0 {
		t.Fatalf("a published entry is writable: %v", fi.Mode())
	}

	// The first publish of a key wins.
	put(t, s, "j3", amd, key("a"), "second", 0)
	s.Publish("o", "p", "j3", 0)
	if got, _ := s.List("o", "p", amd); len(got) != 1 || got[0].SHA256 != sum("first") {
		t.Fatalf("a key was republished: %+v", got)
	}
	put(t, s, "j4", amd, key("d"), "dropped", 0)
	s.Discard("o", "p", "j4")
	if got, _ := s.List("o", "p", amd); len(got) != 1 {
		t.Fatalf("a discarded candidate was published: %+v", got)
	}
	if pj, _ := s.Pending(); len(pj) != 0 {
		t.Fatalf("pending: %+v", pj)
	}
}

func TestCorruptEntriesAreMisses(t *testing.T) {
	s, _ := newStore(t)
	put(t, s, "j1", amd, key("a"), "abc", 0)
	put(t, s, "j1", amd, key("b"), "def", 0)
	s.Publish("o", "p", "j1", 0)
	dir := filepath.Join(s.Dir(), "o", "p", "linux-amd64")
	// A truncated file and an unreadable metadata file are not entries.
	os.Chmod(filepath.Join(dir, key("a")+".tar"), 0o644)
	os.WriteFile(filepath.Join(dir, key("a")+".tar"), []byte("ab"), 0o644)
	os.WriteFile(filepath.Join(dir, key("b")+".json"), []byte("{"), 0o644)
	if es, _ := s.List("o", "p", amd); len(es) != 0 {
		t.Fatalf("corrupt entries listed: %+v", es)
	}
	if _, _, err := s.Open("o", "p", amd, key("a")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("open of a truncated entry: %v", err)
	}
}

func TestRetainKeepAndTTL(t *testing.T) {
	s, c := newStore(t)
	for i, k := range []string{"a", "b", "c"} {
		put(t, s, "j"+k, amd, key(k), k, 0)
		s.Publish("o", "p", "j"+k, 0)
		c.t = c.t.Add(time.Duration(i+1) * time.Hour)
	}
	put(t, s, "jz", arm, key("e"), "e", 0)
	s.Publish("o", "p", "jz", 0)
	if n, err := s.Retain("o", "p", 2, 24*time.Hour); err != nil || n != 1 {
		t.Fatalf("retain: %d %v", n, err)
	}
	es, _ := s.List("o", "p", amd)
	if len(es) != 2 || es[0].Key != key("c") || es[1].Key != key("b") {
		t.Fatalf("kept: %+v", es)
	}
	if es, _ := s.List("o", "p", arm); len(es) != 1 {
		t.Fatalf("another platform's entries are counted apart: %+v", es)
	}
	c.t = c.t.Add(24 * time.Hour)
	s.Retain("o", "p", 2, 24*time.Hour)
	if es, _ := s.List("o", "p", amd); len(es) != 0 {
		t.Fatalf("expired entries kept: %+v", es)
	}
	if ps, _ := s.Projects("o"); len(ps) != 0 {
		t.Fatalf("an empty project dir is left: %v", ps)
	}
	put(t, s, "jy", amd, key("f"), "f", 0)
	s.Publish("o", "p", "jy", 0)
	if n, _ := s.Retain("o", "p", 0, 0); n != 1 {
		t.Fatal("keep 0 must remove everything (a project without snapshots)")
	}
}

func TestDeleteAndSummaries(t *testing.T) {
	s, _ := newStore(t)
	put(t, s, "j1", amd, key("a"), "abc", 0)
	put(t, s, "j1", arm, key("a"), "abcd", 0)
	s.Publish("o", "p", "j1", 0)
	put(t, s, "j2", amd, key("b"), "x", 0)
	sm, err := s.Summaries("o", "")
	if err != nil || len(sm) != 2 || sm[0].Platform != amd || sm[0].Bytes != 3 || sm[0].Pending != 1 || sm[1].Bytes != 4 {
		t.Fatalf("summaries: %+v %v", sm, err)
	}
	if n, _ := s.Delete("o", "p", arm, ""); n != 1 {
		t.Fatal("delete of one platform")
	}
	if n, _ := s.Delete("o", "p", "", key("a")); n != 1 {
		t.Fatal("delete of one key")
	}
	if _, err := s.Delete("o", "p", "", "bad"); !errors.Is(err, ErrInvalid) {
		t.Fatal("a bad key")
	}
	if u, err := s.Usage(); err != nil || u == 0 {
		t.Fatalf("usage counts the candidate: %d %v", u, err)
	}
	_ = api.SnapshotFile
}
