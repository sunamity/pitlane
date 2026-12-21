package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
)

type fakeSnapServer struct {
	entries []api.SnapshotEntry
	bodies  map[string]string // key -> what a download returns
	claim   api.SnapshotClaim
	puts    map[string]string // key -> sha256 sent
	putBody map[string]string
}

func (f *fakeSnapServer) SnapshotList(context.Context, string, string, string) ([]api.SnapshotEntry, error) {
	return f.entries, nil
}

func (f *fakeSnapServer) SnapshotGet(_ context.Context, _, _, _, key string, w io.Writer) (int64, error) {
	n, err := io.Copy(w, strings.NewReader(f.bodies[key]))
	return n, err
}

func (f *fakeSnapServer) SnapshotClaim(context.Context, string, string, string) (api.SnapshotClaim, error) {
	return f.claim, nil
}

func (f *fakeSnapServer) SnapshotPut(_ context.Context, _, _, _, key, sha string, r io.Reader, _ int64) (bool, error) {
	b, _ := io.ReadAll(r)
	f.puts[key], f.putBody[key] = sha, string(b)
	return true, nil
}

type fakeSnapVolume struct {
	local    map[string]int64
	sums     string
	keep     []string
	prune    bool
	installs int
	export   map[string]string // key -> body the producer left
}

func (f *fakeSnapVolume) List(context.Context, string) (map[string]int64, error) { return f.local, nil }

func (f *fakeSnapVolume) Install(_ context.Context, _, stage string, keep []string, prune bool) (string, error) {
	b, _ := os.ReadFile(filepath.Join(stage, ".sums"))
	f.sums, f.keep, f.prune = string(b), keep, prune
	f.installs++
	return "", nil
}

func (f *fakeSnapVolume) Stage(context.Context, string, string) error { return nil }

func (f *fakeSnapVolume) Export(_ context.Context, _, stage string, _ int64) (string, error) {
	var out strings.Builder
	for k, body := range f.export {
		os.WriteFile(filepath.Join(stage, k+".tar"), []byte(body), 0o644)
		fmt.Fprintf(&out, "%d\t%s\n", len(body), k)
	}
	return out.String(), nil
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestSnapshotPullChecksDigests(t *testing.T) {
	ka, kb, kc := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	srv := &fakeSnapServer{
		entries: []api.SnapshotEntry{{Key: ka, Size: 4, SHA256: sha("good")}, {Key: kb, Size: 4, SHA256: sha("orig")}},
		bodies:  map[string]string{ka: "good", kb: "flip"}, // b is corrupt in transit
	}
	vol := &fakeSnapVolume{local: map[string]int64{kc: 3}}
	var log bytes.Buffer
	s := &jobSnapshots{srv: srv, vol: vol, platform: "linux/amd64", stage: t.TempDir(),
		logf: func(f string, a ...any) { fmt.Fprintf(&log, f+"\n", a...) }}
	s.pull(context.Background(), true)
	if !strings.Contains(vol.sums, sha("good")) || strings.Contains(vol.sums, kb) {
		t.Fatalf("sums: %q", vol.sums)
	}
	if !vol.prune || !slices.Equal(vol.keep, []string{ka, kb}) {
		t.Fatalf("keep %v prune %v", vol.keep, vol.prune)
	}
	if !strings.Contains(log.String(), "digest mismatch") || !strings.Contains(log.String(), "pulled 1 entries") {
		t.Fatalf("log: %s", log.String())
	}
	// Up to date: nothing downloaded, nothing installed.
	vol2 := &fakeSnapVolume{local: map[string]int64{ka: 4}}
	s.vol = vol2
	srv.entries = srv.entries[:1]
	s.pull(context.Background(), true)
	if vol2.installs != 0 {
		t.Fatal("an up-to-date copy was reinstalled")
	}
}

func TestSnapshotPushUploadsWithDigest(t *testing.T) {
	ka := strings.Repeat("a", 64)
	srv := &fakeSnapServer{puts: map[string]string{}, putBody: map[string]string{}}
	vol := &fakeSnapVolume{export: map[string]string{ka: "stack tar"}}
	s := &jobSnapshots{srv: srv, vol: vol, platform: "linux/arm64", stage: t.TempDir(), staging: "v",
		spec: api.JobSnapshots{Write: true, EntryMax: 1 << 20}, logf: func(string, ...any) {}}
	s.push(context.Background())
	if srv.puts[ka] != sha("stack tar") || srv.putBody[ka] != "stack tar" {
		t.Fatalf("puts: %+v", srv.puts)
	}
	// A job that did not pass uploads nothing.
	srv.puts = map[string]string{}
	j := &job{snaps: s}
	j.publishSnapshots(context.Background(), &api.Report{State: api.StateFailed})
	if len(srv.puts) != 0 {
		t.Fatal("a failed job uploaded")
	}
}

func TestSnapshotEnvComesFromTheAgentOnly(t *testing.T) {
	_, drop := api.SnapshotEnvNames("e2e")
	j := &job{a: &Agent{cfg: &Config{}}, l: &api.Lease{JobID: "j1", Spec: api.JobSpec{Env: map[string]string{
		"PITLANE_SNAPSHOT_WRITE": "/evil", "PITLANE_E2E_SNAPSHOT_WRITE": "/evil", "PITLANE_IMAGE_DIGEST": "fake"}}},
		dropEnv: drop, extraEnv: map[string]string{"PITLANE_E2E_SNAPSHOT_READ": api.SnapshotReadPath, api.EnvImageDigest: "sha256:real"}}
	env := strings.Join(j.env(1<<30), "\n")
	if strings.Contains(env, "SNAPSHOT_WRITE") || !strings.Contains(env, "PITLANE_IMAGE_DIGEST=sha256:real") || !strings.Contains(env, "PITLANE_E2E_SNAPSHOT_READ=/pitlane/snapshots") {
		t.Fatalf("env:\n%s", env)
	}
}

func TestImageIdentity(t *testing.T) {
	b := &api.ImageBuild{Keys: map[string]string{"linux/arm64": "k1"}}
	local := docker.ImageInspect{ID: "sha256:local", RepoDigests: []string{"r@sha256:b", "r@sha256:a"}}
	for _, c := range []struct {
		b    *api.ImageBuild
		ii   docker.ImageInspect
		want string
	}{
		{b, local, "pitlane-image:k1"},
		{nil, local, "r@sha256:a"},
		{nil, docker.ImageInspect{ID: "sha256:local"}, "sha256:local"},
		{&api.ImageBuild{}, docker.ImageInspect{ID: "sha256:local"}, "sha256:local"},
	} {
		if got := imageIdentity(c.b, "linux/arm64", c.ii); got != c.want {
			t.Errorf("imageIdentity(%+v, %+v) = %q, want %q", c.b, c.ii, got, c.want)
		}
	}
}
