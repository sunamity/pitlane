package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
)

// Snapshot caches (architecture §4, Snapshots). Before a job whose scope reads snapshots, the
// machine brings its copy of the project's cache (a volume) up to date with the entries the
// server publishes for its platform: each download is checked against its SHA-256, and entries
// the server no longer lists are removed once no job of the project uses the copy. The job
// mounts the copy read-only. A trusted producer that is its group's claimant on the platform
// also gets a private, empty staging volume; after a passed job, what it left there is uploaded
// as candidates, which the server publishes once the job (and its group) passed. Nothing here
// fails a job: every problem is logged and the job runs with a cache miss.

// Bounds of one pull and one push.
const (
	snapshotPullTimeout = 10 * time.Minute
	snapshotPushTimeout = 15 * time.Minute
)

// LabelSnapshots marks a machine's copy of a project's snapshot cache.
const LabelSnapshots = "dev.pitlane.snapshots"

// snapshotServer is the server side: the machine client.
type snapshotServer interface {
	SnapshotList(ctx context.Context, jobID, lease, platform string) ([]api.SnapshotEntry, error)
	SnapshotGet(ctx context.Context, jobID, lease, platform, key string, w io.Writer) (int64, error)
	SnapshotClaim(ctx context.Context, jobID, lease, platform string) (api.SnapshotClaim, error)
	SnapshotPut(ctx context.Context, jobID, lease, platform, key, sha string, r io.Reader, size int64) (bool, error)
}

// snapshotVolume is the machine side, over helper containers: the copy volume and the staging
// volume, with a host directory (stage) for files in transit.
type snapshotVolume interface {
	List(ctx context.Context, vol string) (map[string]int64, error)
	Install(ctx context.Context, vol, stage string, keep []string, prune bool) (string, error)
	Stage(ctx context.Context, staging, uid string) error
	Export(ctx context.Context, staging, stage string, entryMax int64) (string, error)
}

// jobSnapshots is one job's use of the snapshot cache.
type jobSnapshots struct {
	srv      snapshotServer
	vol      snapshotVolume
	jobID    string
	lease    string
	platform string
	logf     func(string, ...any)

	spec    api.JobSnapshots
	copyVol string // the machine's copy of the project's cache
	staging string // the producer's staging volume; "" unless this job writes
	stage   string // host directory for files in transit
}

// snapshotCopyVolume is the volume of a project's snapshot cache on this machine.
func (j *job) snapshotCopyVolume() string {
	return volumeName("pitlane-snapshots-", j.org(), j.l.Project)
}

// prepareSnapshots pulls the copy up to date and, for a trusted producer that holds its group's
// claim, makes the staging volume. It returns the job container's mounts and env.
func (j *job) prepareSnapshots(ctx context.Context, owner func() string) ([]docker.Mount, map[string]string) {
	spec := j.l.Spec.Snapshots
	if spec == nil {
		return nil, nil
	}
	s := &jobSnapshots{srv: j.a.mc, vol: helperSnapshots{j: j}, jobID: j.l.JobID, lease: j.l.LeaseID,
		platform: j.a.platform, logf: j.logf, spec: *spec, copyVol: j.snapshotCopyVolume(),
		stage: filepath.Join(j.dir, "snapshots")}
	j.snaps = s
	readNames, writeNames := api.SnapshotEnvNames(spec.Name)
	env := map[string]string{}
	var mounts []docker.Mount

	if err := j.volume(ctx, s.copyVol, map[string]string{LabelSnapshots: "1"}, false); err != nil {
		j.logf("snapshots: %v; the job runs without them", err)
		return nil, nil
	}
	j.persistent = append(j.persistent, s.copyVol)
	j.a.touchVolumes(s.copyVol)
	mu := j.a.lockFor(j.a.projLock, "snapshots\x00"+s.copyVol)
	mu.Lock()
	prune := j.a.snapshotUsers(s.copyVol, 0) == 0
	s.pull(ctx, prune)
	j.a.snapshotUsers(s.copyVol, 1)
	j.releaseSnaps = func() { j.a.snapshotUsers(s.copyVol, -1) }
	mu.Unlock()
	mounts = append(mounts, docker.Mount{Type: "volume", Source: s.copyVol, Target: api.SnapshotReadPath, ReadOnly: true})
	for _, n := range readNames {
		env[n] = api.SnapshotReadPath
	}

	if spec.Write {
		if s.claim(ctx) {
			staging := "pitlane-snapstage-" + sanitize(j.l.JobID)
			if err := j.volume(ctx, staging, nil, true); err != nil {
				j.logf("snapshots: %v; the job does not write snapshots", err)
			} else if err := s.vol.Stage(ctx, staging, owner()); err != nil {
				j.logf("snapshots: preparing the staging volume: %v; the job does not write snapshots", oneLine(err.Error()))
			} else {
				s.staging = staging
				mounts = append(mounts, docker.Mount{Type: "volume", Source: staging, Target: api.SnapshotWritePath})
				for _, n := range writeNames {
					env[n] = api.SnapshotWritePath
				}
			}
		}
	}
	return mounts, env
}

// snapshotUsers changes (by delta) and returns the count of running jobs that mount a copy.
func (a *Agent) snapshotUsers(vol string, delta int) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.snapUse == nil {
		a.snapUse = map[string]int{}
	}
	a.snapUse[vol] += delta
	n := a.snapUse[vol]
	if n <= 0 {
		delete(a.snapUse, vol)
	}
	return n
}

// claim asks to be the group's producer on this platform.
func (s *jobSnapshots) claim(ctx context.Context) bool {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cl, err := s.srv.SnapshotClaim(cctx, s.jobID, s.lease, s.platform)
	switch {
	case err != nil:
		s.logf("snapshots: claiming the producer slot: %v; the job does not write snapshots", oneLine(err.Error()))
		return false
	case !cl.Write:
		s.logf("snapshots: %s", cmpOr(cl.Why, "read only"))
		return false
	}
	s.logf("snapshots: this job may write snapshots (%s)", cmpOr(cl.Why, s.spec.Why))
	return true
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// pull fetches the entries the copy lacks and, with prune, removes those the server no longer
// lists. A server that cannot be reached leaves the copy as it is.
func (s *jobSnapshots) pull(ctx context.Context, prune bool) {
	ctx, cancel := context.WithTimeout(ctx, snapshotPullTimeout)
	defer cancel()
	start := time.Now()
	remote, err := s.srv.SnapshotList(ctx, s.jobID, s.lease, s.platform)
	if err != nil {
		s.logf("snapshots: listing the server's entries: %v; using this machine's copy", oneLine(err.Error()))
		return
	}
	local, err := s.vol.List(ctx, s.copyVol)
	if err != nil {
		s.logf("snapshots: reading this machine's copy: %v; the job runs without snapshots", oneLine(err.Error()))
		return
	}
	in := filepath.Join(s.stage, "in")
	if err := os.MkdirAll(in, 0o755); err != nil {
		s.logf("snapshots: %v", err)
		return
	}
	defer os.RemoveAll(in)
	var keep, sums []string
	var got int
	var bytes int64
	for _, e := range remote {
		if !api.ValidSnapshotKey(e.Key) || len(e.SHA256) != 64 {
			continue
		}
		keep = append(keep, e.Key)
		if size, ok := local[e.Key]; ok && size == e.Size {
			continue
		}
		if err := s.download(ctx, e, in); err != nil {
			s.logf("snapshots: entry %.12s: %v; skipped", e.Key, oneLine(err.Error()))
			continue
		}
		sums = append(sums, e.SHA256+"  "+api.SnapshotFile(e.Key))
		got++
		bytes += e.Size
	}
	if len(sums) == 0 && (!prune || !stale(local, keep)) {
		s.logf("snapshots: %d entries for %s, up to date", len(keep), s.platform)
		return
	}
	if err := os.WriteFile(filepath.Join(in, ".sums"), []byte(strings.Join(sums, "\n")+"\n"), 0o644); err != nil {
		s.logf("snapshots: %v", err)
		return
	}
	ictx, icancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer icancel()
	out, err := s.vol.Install(ictx, s.copyVol, in, keep, prune)
	if err != nil {
		s.logf("snapshots: installing: %v; the job runs without new entries", oneLine(err.Error()))
		return
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line != "" {
			s.logf("snapshots: entry %s", line)
		}
	}
	if got > 0 {
		s.logf("snapshots: pulled %d entries (%s) for %s in %s", got, api.FormatSize(bytes), s.platform, since(start))
	} else {
		s.logf("snapshots: %d entries for %s, removed the ones the server no longer keeps", len(keep), s.platform)
	}
}

// stale reports whether the copy holds a key the server does not list.
func stale(local map[string]int64, keep []string) bool {
	for k := range local {
		if !slices.Contains(keep, k) {
			return true
		}
	}
	return false
}

// download fetches one entry into dir and checks its size and SHA-256 on the way.
func (s *jobSnapshots) download(ctx context.Context, e api.SnapshotEntry, dir string) error {
	tmp, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := s.srv.SnapshotGet(ctx, s.jobID, s.lease, s.platform, e.Key, io.MultiWriter(tmp, h))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return err
	case n != e.Size:
		return fmt.Errorf("got %d bytes, the server listed %d", n, e.Size)
	case hex.EncodeToString(h.Sum(nil)) != e.SHA256:
		return fmt.Errorf("digest mismatch")
	}
	os.Chmod(tmp.Name(), 0o644)
	return os.Rename(tmp.Name(), filepath.Join(dir, api.SnapshotFile(e.Key)))
}

// publishSnapshots uploads a producer's entries after a passed job. Failed, cancelled and
// stopped jobs upload nothing: what they left is not known to be good.
func (j *job) publishSnapshots(ctx context.Context, rep *api.Report) {
	s := j.snaps
	if s == nil || s.staging == "" || rep.State != api.StatePassed || context.Cause(ctx) != nil {
		return
	}
	s.push(ctx)
}

func (s *jobSnapshots) push(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, snapshotPushTimeout)
	defer cancel()
	start := time.Now()
	out := filepath.Join(s.stage, "out")
	if err := os.MkdirAll(out, 0o777); err != nil {
		s.logf("snapshots: %v", err)
		return
	}
	os.Chmod(out, 0o777)
	defer os.RemoveAll(out)
	list, err := s.vol.Export(ctx, s.staging, out, s.spec.EntryMax)
	if err != nil {
		s.logf("snapshots: reading the staging volume: %v; nothing uploaded", oneLine(err.Error()))
		return
	}
	var n int
	var total int64
	for _, line := range strings.Split(strings.TrimSpace(list), "\n") {
		f := strings.Split(line, "\t")
		if len(f) >= 2 && f[0] == "skip" {
			s.logf("snapshots: entry %.12s skipped: %s", f[1], strings.Join(f[2:], " "))
			continue
		}
		if len(f) != 2 || !api.ValidSnapshotKey(f[1]) {
			continue
		}
		size, perr := strconv.ParseInt(f[0], 10, 64)
		if perr != nil {
			continue
		}
		created, err := s.upload(ctx, f[1], filepath.Join(out, api.SnapshotFile(f[1])), size)
		switch {
		case err != nil:
			s.logf("snapshots: uploading entry %.12s: %v", f[1], oneLine(err.Error()))
		case !created:
			s.logf("snapshots: entry %.12s is published already", f[1])
		default:
			n++
			total += size
		}
	}
	switch {
	case n > 0:
		s.logf("snapshots: uploaded %d candidate(s) (%s) in %s; the server publishes them once the job and its group passed", n, api.FormatSize(total), since(start))
	case list == "":
		s.logf("snapshots: the job left no entries to publish")
	}
}

// upload sends one exported entry with its digest.
func (s *jobSnapshots) upload(ctx context.Context, key, path string, size int64) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|oSafeOpen, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != size {
		return false, fmt.Errorf("the exported file changed")
	}
	sum, err := digest(f, sha256.New())
	if err != nil {
		return false, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	return s.srv.SnapshotPut(ctx, s.jobID, s.lease, s.platform, key, sum, f, size)
}

func digest(r io.Reader, h hash.Hash) (string, error) {
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// helperSnapshots is snapshotVolume over short-lived helper containers that mount the copy at
// /snapshots, the staging volume at /staging and the host directory at /stage.
type helperSnapshots struct{ j *job }

const (
	pathSnapCopy    = "/snapshots"
	pathSnapStaging = "/staging"
)

func (h helperSnapshots) List(ctx context.Context, vol string) (map[string]int64, error) {
	out, err := h.j.helper(ctx, []docker.Mount{{Type: "volume", Source: vol, Target: pathSnapCopy, ReadOnly: true}},
		"snapshot-list", "--dir", pathSnapCopy)
	if err != nil {
		return nil, err
	}
	m := map[string]int64{}
	for _, line := range strings.Split(out, "\n") {
		size, key, ok := strings.Cut(strings.TrimSpace(line), "\t")
		n, perr := strconv.ParseInt(size, 10, 64)
		if ok && perr == nil && api.ValidSnapshotKey(key) {
			m[key] = n
		}
	}
	return m, nil
}

func (h helperSnapshots) Install(ctx context.Context, vol, stage string, keep []string, prune bool) (string, error) {
	args := []string{"snapshot-install", "--from", pathStage, "--to", pathSnapCopy, "--sums", pathStage + "/.sums"}
	if prune {
		args = append(args, "--prune", "--keep", strings.Join(keep, ","))
	}
	return h.j.helper(ctx, []docker.Mount{
		{Type: "volume", Source: vol, Target: pathSnapCopy},
		{Type: "bind", Source: stage, Target: pathStage, ReadOnly: true},
	}, args...)
}

func (h helperSnapshots) Stage(ctx context.Context, staging, uid string) error {
	args := []string{"snapshot-stage", "--dir", pathSnapStaging}
	if uid != "" {
		args = append(args, "--uid", uid)
	}
	_, err := h.j.helper(ctx, []docker.Mount{{Type: "volume", Source: staging, Target: pathSnapStaging}}, args...)
	return err
}

func (h helperSnapshots) Export(ctx context.Context, staging, stage string, entryMax int64) (string, error) {
	return h.j.helper(ctx, []docker.Mount{
		{Type: "volume", Source: staging, Target: pathSnapStaging, ReadOnly: true},
		{Type: "bind", Source: stage, Target: pathStage},
	}, "snapshot-export", "--dir", pathSnapStaging, "--out", pathStage,
		"--max", strconv.Itoa(api.MaxSnapshotCandidates), "--entry-max", strconv.FormatInt(entryMax, 10))
}

// imageIdentity is PITLANE_IMAGE_DIGEST: the same on every machine of a platform that runs the
// same image, so snapshot keys built from it match between machines. A built image is named by
// the server's image key for the platform; a pulled one by its registry digest; only an image
// that has neither falls back to the local image ID, which depends on the machine's image store.
func imageIdentity(b *api.ImageBuild, platform string, ii docker.ImageInspect) string {
	if b != nil {
		if k := b.Keys[platform]; k != "" {
			return "pitlane-image:" + k
		}
	}
	if len(ii.RepoDigests) > 0 {
		d := slices.Clone(ii.RepoDigests)
		slices.Sort(d)
		return d[0]
	}
	return ii.ID
}
