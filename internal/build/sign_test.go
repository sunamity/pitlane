package build

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// signer is a throwaway ssh-keygen key in a temp dir; it signs with the real ssh-keygen.
type signer struct {
	t        *testing.T
	key, pub string
}

func newSigner(t *testing.T) signer {
	t.Helper()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not found")
	}
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "test", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	return signer{t: t, key: key, pub: strings.TrimSpace(string(pub))}
}

func (s signer) sign(namespace string, msg []byte) []byte {
	s.t.Helper()
	f := filepath.Join(s.t.TempDir(), "SHA256SUMS")
	os.WriteFile(f, msg, 0o644)
	if out, err := exec.Command("ssh-keygen", "-Y", "sign", "-q", "-f", s.key, "-n", namespace, f).CombinedOutput(); err != nil {
		s.t.Fatalf("ssh-keygen -Y sign: %v: %s", err, out)
	}
	sig, err := os.ReadFile(f + ".sig")
	if err != nil {
		s.t.Fatal(err)
	}
	return sig
}

func TestVerifySSHSig(t *testing.T) {
	s := newSigner(t)
	msg := []byte("0123  pitlane-linux-amd64\n")
	sig := s.sign(ReleaseNamespace, msg)
	if err := VerifySSHSig(s.pub, ReleaseNamespace, msg, sig); err != nil {
		t.Fatalf("a good signature: %v", err)
	}
	for name, tc := range map[string]struct {
		key, ns   string
		msg, sig  []byte
		wantInErr string
	}{
		"tampered file":   {s.pub, ReleaseNamespace, []byte("0124  pitlane-linux-amd64\n"), sig, "does not match"},
		"other key":       {newSigner(t).pub, ReleaseNamespace, msg, sig, "another key"},
		"the release key": {ReleaseSigningKey, ReleaseNamespace, msg, sig, "another key"},
		"other namespace": {s.pub, ReleaseNamespace, msg, s.sign("file", msg), "namespace"},
		"not armored":     {s.pub, ReleaseNamespace, msg, []byte("garbage"), "not an armored"},
		"empty":           {s.pub, ReleaseNamespace, msg, nil, "not an armored"},
		"truncated":       {s.pub, ReleaseNamespace, msg, truncate(sig), "signature"},
	} {
		t.Run(name, func(t *testing.T) {
			err := VerifySSHSig(tc.key, tc.ns, tc.msg, tc.sig)
			if err == nil || !strings.Contains(err.Error(), tc.wantInErr) {
				t.Fatalf("err %v, want %q", err, tc.wantInErr)
			}
		})
	}
	// ssh-keygen agrees with the Go check on the same files.
	dir := t.TempDir()
	signers := filepath.Join(dir, "allowed_signers")
	os.WriteFile(signers, []byte(ReleaseNamespace+" "+s.pub+"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "sig"), sig, 0o644)
	cmd := exec.Command("ssh-keygen", "-Y", "verify", "-f", signers, "-I", ReleaseNamespace, "-n", ReleaseNamespace, "-s", filepath.Join(dir, "sig"))
	cmd.Stdin = strings.NewReader(string(msg))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen -Y verify: %v: %s", err, out)
	}
}

func truncate(sig []byte) []byte {
	lines := strings.Split(strings.TrimSpace(string(sig)), "\n")
	return []byte(strings.Join(append(lines[:2], lines[len(lines)-1]), "\n"))
}

func TestReleaseSigningKeyParses(t *testing.T) {
	if _, err := parseAuthorizedKey(ReleaseSigningKey); err != nil {
		t.Fatal(err)
	}
}
