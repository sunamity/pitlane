package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// A trusted producer leaves a tar (a file of another user, mode 0600, inside) in its staging
// volume; the agent uploads it after the pass. Once published, a reader restores it from the
// read-only copy with owner and mode intact, and an entry whose bytes do not match the listed
// digest never reaches the copy.
func TestSnapshotsInDocker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	h := newDockerHarness(t, ctx, "snap", nil)
	fs := h.fs
	key, bad := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	small := api.Cost{CPUs: 0.5, Memory: "256MiB"}

	producer := fs.add("producer", api.JobSpec{Image: "alpine:3.20", Cost: small, TimeoutSec: 120, OutputsMax: 1 << 20,
		Env:       map[string]string{"PITLANE_SNAPSHOT_READ": "/elsewhere"},
		Snapshots: &api.JobSnapshots{Name: "e2e", Write: true, EntryMax: 1 << 20},
		Command: `set -e
case "$PITLANE_IMAGE_DIGEST" in alpine@sha256:*) ;; *) echo "not the registry digest: $PITLANE_IMAGE_DIGEST"; exit 1;; esac
test "$PITLANE_SNAPSHOT_READ" = /pitlane/snapshots
test "$PITLANE_E2E_SNAPSHOT_WRITE" = /pitlane/snapshot-staging
mkdir -p /tmp/s/data && echo pg > /tmp/s/data/f && chown 70:70 /tmp/s/data/f && chmod 600 /tmp/s/data/f
mkdir "$PITLANE_SNAPSHOT_WRITE/.staging-1"
tar -cf "$PITLANE_SNAPSHOT_WRITE/.staging-1/x.tar" -C /tmp/s data
chmod 600 "$PITLANE_SNAPSHOT_WRITE/.staging-1/x.tar"
mv "$PITLANE_SNAPSHOT_WRITE/.staging-1/x.tar" "$PITLANE_SNAPSHOT_WRITE/` + key + `.tar"
if touch "$PITLANE_SNAPSHOT_READ/x" 2>/dev/null; then echo "the read copy is writable"; exit 1; fi
echo produced`}, h.commit, nil)
	if rep := h.waitReport(producer); rep.State != api.StatePassed {
		t.Fatalf("producer: %+v\n%s", rep, h.logOf(producer))
	}
	fs.mu.Lock()
	body, ok := fs.snapPending[key]
	fs.mu.Unlock()
	if !ok || len(fs.snapPending) != 1 {
		t.Fatalf("uploaded: %d entries\n%s", len(fs.snapPending), h.logOf(producer))
	}
	if strings.Contains(h.logOf(producer), string(body[:min(len(body), 64)])) {
		t.Fatal("snapshot bytes reached the log")
	}

	// Publish it, plus an entry whose bytes do not match its digest.
	sum := sha256.Sum256(body)
	fs.mu.Lock()
	fs.snaps[key], fs.snapSHA[key] = body, hex.EncodeToString(sum[:])
	fs.snaps[bad], fs.snapSHA[bad] = []byte("flipped"), strings.Repeat("0", 64)
	fs.mu.Unlock()

	reader := fs.add("reader", api.JobSpec{Image: "alpine:3.20", Cost: small, TimeoutSec: 120, OutputsMax: 1 << 20,
		Env:       map[string]string{"PITLANE_SNAPSHOT_WRITE": "/tmp/fake"},
		Snapshots: &api.JobSnapshots{Name: "e2e", EntryMax: 1 << 20},
		Command: `set -e
test -z "${PITLANE_SNAPSHOT_WRITE:-}" && test -z "${PITLANE_E2E_SNAPSHOT_WRITE:-}"
test -f "$PITLANE_E2E_SNAPSHOT_READ/` + key + `.tar"
test ! -e "$PITLANE_E2E_SNAPSHOT_READ/` + bad + `.tar"
if rm -f "$PITLANE_SNAPSHOT_READ/` + key + `.tar" 2>/dev/null && test ! -e "$PITLANE_SNAPSHOT_READ/` + key + `.tar"; then echo "the read copy is writable"; exit 1; fi
mkdir /r && tar -xf "$PITLANE_SNAPSHOT_READ/` + key + `.tar" -C /r
test "$(stat -c %u:%g:%a /r/data/f)" = 70:70:600
echo restored`}, h.commit, nil)
	if rep := h.waitReport(reader); rep.State != api.StatePassed {
		t.Fatalf("reader: %+v\n%s", rep, h.logOf(reader))
	}
	if log := h.logOf(reader); !strings.Contains(log, "digest mismatch") || !strings.Contains(log, "pulled 1 entries") {
		t.Fatalf("reader log:\n%s", log)
	}
}
