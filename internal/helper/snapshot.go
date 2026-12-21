package helper

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
)

// The snapshot-* subcommands manage a machine's copy of a project's snapshot cache (architecture
// §4, Snapshots), a volume the job mounts read-only, and a producer's private staging volume.
// Only top-level regular files named <key>.tar count: links, directories (a producer's own
// work in progress) and other names are ignored. Entries are written to a temporary name,
// checked and renamed into place, so a job never sees a partial or unchecked file.

// SnapshotList prints "<size>\t<key>" for every entry in dir (none when it does not exist).
func SnapshotList(dir string, w io.Writer) error {
	des, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, de := range des {
		key := api.SnapshotKeyOf(de.Name())
		if key == "" || !de.Type().IsRegular() {
			continue
		}
		fi, err := de.Info()
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "%d\t%s\n", fi.Size(), key); err != nil {
			return err
		}
	}
	return nil
}

// readSums reads "<sha256>  <key>.tar" lines.
func readSums(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sums := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && len(fields[0]) == 64 {
			if key := api.SnapshotKeyOf(fields[1]); key != "" {
				sums[key] = fields[0]
			}
		}
	}
	return sums, sc.Err()
}

// SnapshotInstall copies the entries in from whose digest sums (a "<sha256>  <key>.tar" file)
// lists into to, each through a temporary file whose SHA-256 must match, then read-only and
// renamed into place; an entry already in to is kept. With keep, entries of to whose key it does
// not list are removed afterwards (prune). It prints a line per entry it could not install.
func SnapshotInstall(from, to, sumsFile string, keep []string, prune bool, w io.Writer) error {
	sums, err := readSums(sumsFile)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(to, 0o755); err != nil {
		return err
	}
	os.Chmod(to, 0o755)
	des, err := os.ReadDir(from)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, de := range des {
		key := api.SnapshotKeyOf(de.Name())
		if key == "" || !de.Type().IsRegular() || sums[key] == "" {
			continue
		}
		dst := filepath.Join(to, api.SnapshotFile(key))
		if fi, err := os.Lstat(dst); err == nil && fi.Mode().IsRegular() {
			continue
		}
		if err := copyChecked(filepath.Join(from, de.Name()), dst, sums[key]); err != nil {
			fmt.Fprintf(w, "%s: %v\n", key[:12], err)
		}
	}
	if !prune {
		return nil
	}
	des, err = os.ReadDir(to)
	if err != nil {
		return err
	}
	for _, de := range des {
		name := de.Name()
		key := api.SnapshotKeyOf(name)
		if (key != "" && slices.Contains(keep, key)) || (key == "" && !strings.HasPrefix(name, ".pitlane-tmp-")) {
			continue
		}
		os.RemoveAll(filepath.Join(to, name))
	}
	return nil
}

// copyChecked copies src to a temporary file beside dst, checks its SHA-256, makes it read-only
// for everyone and renames it to dst.
func copyChecked(src, dst, sha string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|oNoFollow, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	var rnd [6]byte
	rand.Read(rnd[:])
	tmp := filepath.Join(filepath.Dir(dst), ".pitlane-tmp-"+hex.EncodeToString(rnd[:]))
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sha {
		return errors.New("digest mismatch, not installed")
	}
	os.Lchown(tmp, 0, 0)
	if err := os.Chmod(tmp, 0o444); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// SnapshotStage prepares a producer's staging directory: empty, private, owned by the job
// image's user (uid[:gid], "" root).
func SnapshotStage(dir, owner string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	if owner == "" {
		return nil
	}
	uid, gid, err := parseUID(owner)
	if err != nil {
		return err
	}
	return os.Lchown(dir, uid, gid)
}

// SnapshotExport copies a producer's finished entries from the staging directory dir into out
// for the agent: at most max of them, each at most entryMax bytes, by name. It prints
// "<size>\t<key>" for each copied entry and a line for each it skipped.
func SnapshotExport(dir, out string, max int, entryMax int64, w io.Writer) error {
	des, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	n := 0
	for _, de := range des {
		key := api.SnapshotKeyOf(de.Name())
		if key == "" || !de.Type().IsRegular() {
			continue
		}
		fi, err := de.Info()
		if err != nil {
			return err
		}
		if entryMax > 0 && fi.Size() > entryMax {
			fmt.Fprintf(w, "skip\t%s\tlarger than entry_max (%s > %s)\n", key, api.FormatSize(fi.Size()), api.FormatSize(entryMax))
			continue
		}
		if n >= max {
			fmt.Fprintf(w, "skip\t%s\tmore than %d entries\n", key, max)
			continue
		}
		dst := filepath.Join(out, api.SnapshotFile(key))
		if err := copyPlain(filepath.Join(dir, de.Name()), dst); err != nil {
			return err
		}
		// The agent on the host (another user) must be able to read and remove it.
		os.Chmod(dst, 0o644)
		fmt.Fprintf(w, "%d\t%s\n", fi.Size(), key)
		n++
	}
	return nil
}

// copyPlain copies the regular file src (never through a link) to dst.
func copyPlain(src, dst string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|oNoFollow, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	if fi, err := in.Stat(); err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", filepath.Base(src))
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}
