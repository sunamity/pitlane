package helper

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
)

// The cache-* subcommands move the synced files of a cache volume (architecture §4, Caches) to
// and from a directory on the host (bind-mounted), so the agent never touches a volume itself.
// Only regular files with a valid entry name (api.ValidCacheEntryName) count; links and odd
// names are ignored. Files already in place are never rewritten.

// CacheList prints "<size>\t<name>" for every entry below dir (none when it does not exist).
func CacheList(dir string, w io.Writer) error {
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		name := filepath.ToSlash(rel)
		if !api.ValidCacheEntryName(name) {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%d\t%s\n", fi.Size(), name)
		return err
	})
	return err
}

// CacheInstall puts every entry below from into the cache directory to, each written to a
// temporary name and linked into place, so a name already there is kept and a partial file is
// never visible. With uid[:gid], what it creates (and a fresh volume's root, root) is theirs.
func CacheInstall(from, to, root, owner string) error {
	var uid, gid int
	chown := owner != ""
	if chown {
		var err error
		if uid, gid, err = parseUID(owner); err != nil {
			return err
		}
	}
	_, statErr := os.Lstat(to)
	fresh := errors.Is(statErr, fs.ErrNotExist)
	if err := mkdirOwned(to, uid, gid, chown, root); err != nil {
		return err
	}
	if chown && fresh && root != "" {
		if fi, err := os.Stat(root); err == nil && ownerOf(fi) == 0 {
			os.Chown(root, uid, gid)
		}
	}
	return filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		name := filepath.ToSlash(rel)
		if !api.ValidCacheEntryName(name) {
			return nil
		}
		dst := filepath.Join(to, filepath.FromSlash(name))
		if fi, err := os.Lstat(dst); err == nil && fi.Mode().IsRegular() {
			return nil
		}
		if err := mkdirOwned(filepath.Dir(dst), uid, gid, chown, to); err != nil {
			return err
		}
		return copyInto(p, dst, uid, gid, chown)
	})
}

// mkdirOwned creates dir (and parents below stop) with the given owner.
func mkdirOwned(dir string, uid, gid int, chown bool, stop string) error {
	var made []string
	for d := dir; d != stop && d != filepath.Dir(d); d = filepath.Dir(d) {
		if _, err := os.Lstat(d); err == nil {
			break
		}
		made = append(made, d)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if chown {
		for _, d := range made {
			os.Lchown(d, uid, gid)
		}
	}
	return nil
}

// copyInto copies src to a temporary file next to dst and links it as dst (an existing dst wins).
func copyInto(src, dst string, uid, gid int, chown bool) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	var rnd [6]byte
	rand.Read(rnd[:])
	tmp := filepath.Join(filepath.Dir(dst), ".pitlane-tmp-"+hex.EncodeToString(rnd[:]))
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if chown {
		os.Lchown(tmp, uid, gid)
	}
	if err := os.Link(tmp, dst); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// CacheExport copies the entries named in the file names (one per line) from the cache directory
// dir into out, keeping their relative paths. A name that is gone or invalid is skipped.
func CacheExport(dir, out, names string) error {
	f, err := os.Open(names)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		name := strings.TrimSpace(sc.Text())
		if !api.ValidCacheEntryName(name) {
			continue
		}
		src := filepath.Join(dir, filepath.FromSlash(name))
		if fi, err := os.Lstat(src); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		dst := filepath.Join(out, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o777); err != nil {
			return err
		}
		// The agent on the host (another user) must be able to read and remove it.
		for d := filepath.Dir(dst); d != out && d != filepath.Dir(d); d = filepath.Dir(d) {
			os.Chmod(d, 0o777)
		}
		if err := copyInto(src, dst, 0, 0, false); err != nil {
			return err
		}
		os.Chmod(dst, 0o666)
	}
	return sc.Err()
}
