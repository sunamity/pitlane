package helper

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func hexKey(c string) string { return strings.Repeat(c, 64) }

func shaHex(b string) string {
	s := sha256.Sum256([]byte(b))
	return hex.EncodeToString(s[:])
}

func TestSnapshotInstallChecksAndPrunes(t *testing.T) {
	from, to := t.TempDir(), filepath.Join(t.TempDir(), "copy")
	os.MkdirAll(to, 0o755)
	os.WriteFile(filepath.Join(to, hexKey("c")+".tar"), []byte("old"), 0o444)
	os.WriteFile(filepath.Join(to, hexKey("d")+".tar"), []byte("gone"), 0o444)
	os.WriteFile(filepath.Join(from, hexKey("a")+".tar"), []byte("good"), 0o644)
	os.WriteFile(filepath.Join(from, hexKey("b")+".tar"), []byte("flipped"), 0o644)
	os.WriteFile(filepath.Join(from, hexKey("e")+".tar"), []byte("unlisted"), 0o644)
	sums := filepath.Join(from, ".sums")
	os.WriteFile(sums, []byte(shaHex("good")+"  "+hexKey("a")+".tar\n"+shaHex("original")+"  "+hexKey("b")+".tar\n"), 0o644)
	var out bytes.Buffer
	if err := SnapshotInstall(from, to, sums, []string{hexKey("a"), hexKey("b"), hexKey("c")}, true, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "digest mismatch") {
		t.Fatalf("output: %q", out.String())
	}
	var list bytes.Buffer
	SnapshotList(to, &list)
	if got, want := list.String(), "4\t"+hexKey("a")+"\n3\t"+hexKey("c")+"\n"; got != want {
		t.Fatalf("list %q, want %q", got, want)
	}
	fi, _ := os.Stat(filepath.Join(to, hexKey("a")+".tar"))
	if fi.Mode().Perm() != 0o444 {
		t.Fatalf("installed entry mode %v", fi.Mode())
	}
	if ents, _ := os.ReadDir(to); len(ents) != 2 {
		t.Fatalf("left in the copy: %v", ents)
	}
}

func TestSnapshotExportTakesOnlyFinishedEntries(t *testing.T) {
	dir, out := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(dir, hexKey("a")+".tar"), []byte("tar"), 0o600)
	os.WriteFile(filepath.Join(dir, hexKey("b")+".tar"), bytes.Repeat([]byte("x"), 100), 0o600)
	os.Mkdir(filepath.Join(dir, ".staging-123"), 0o700)
	os.WriteFile(filepath.Join(dir, ".staging-123", "stack.tar"), []byte("partial"), 0o600)
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o600)
	secret := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(secret, []byte("host file"), 0o600)
	os.Symlink(secret, filepath.Join(dir, hexKey("c")+".tar"))
	var w bytes.Buffer
	if err := SnapshotExport(dir, out, 4, 10, &w); err != nil {
		t.Fatal(err)
	}
	if got := w.String(); !strings.HasPrefix(got, "3\t"+hexKey("a")+"\n") || !strings.Contains(got, "skip\t"+hexKey("b")) || strings.Contains(got, hexKey("c")) {
		t.Fatalf("export: %q", got)
	}
	ents, _ := os.ReadDir(out)
	if len(ents) != 1 || ents[0].Name() != hexKey("a")+".tar" {
		t.Fatalf("exported: %v", ents)
	}
	if err := SnapshotStage(filepath.Join(t.TempDir(), "s"), ""); err != nil {
		t.Fatal(err)
	}
}
