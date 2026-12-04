// Package build holds facts about how Pitlane is built and released that several parts of the
// binary share: the public key that signs release checksums, and how to verify that signature.
package build

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// ReleaseSigningKey is the trust root for release files: the OpenSSH public key whose private
// half (a GitHub Actions secret) signs SHA256SUMS of every release (SHA256SUMS.sig). The
// machine installer, scripts/install.sh, carries the same line; a test keeps them equal.
// To rotate it, replace it here and in install.sh in a new release, which is signed with the
// new key.
const ReleaseSigningKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIIjgmaXJsizk8HaCJYmZTwVkPW4t1928DCGf3a6dKXKv pitlane-release"

// ReleaseNamespace is the OpenSSH signature namespace (ssh-keygen -Y sign -n) of release
// signatures, and the principal (-I) the installer verifies them for.
const ReleaseNamespace = "pitlane-release"

// VerifySSHSig checks that armored, an OpenSSH signature (`ssh-keygen -Y sign`, the SSHSIG
// format of OpenSSH's PROTOCOL.sshsig), signs message in namespace with exactly the ed25519
// public key authorizedKey (one authorized_keys line). It is the same check as
//
//	ssh-keygen -Y verify -f <allowed signers with authorizedKey> -I <any> -n namespace -s sig < message
//
// in pure Go, so a server needs no ssh-keygen. Only ed25519 keys are supported: the release key
// is one.
func VerifySSHSig(authorizedKey, namespace string, message, armored []byte) error {
	want, err := parseAuthorizedKey(authorizedKey)
	if err != nil {
		return err
	}
	blob, err := unarmor(armored)
	if err != nil {
		return err
	}
	r := reader{b: blob}
	if magic := r.bytes(6); string(magic) != "SSHSIG" {
		return errors.New("signature: not an OpenSSH signature (no SSHSIG magic)")
	}
	if v := r.uint32(); v != 1 {
		return fmt.Errorf("signature: unsupported SSHSIG version %d", v)
	}
	pub, ns, reserved, hashAlg, sig := r.str(), r.str(), r.str(), r.str(), r.str()
	if r.err != nil || len(r.b) != 0 {
		return errors.New("signature: malformed SSHSIG blob")
	}
	if !bytes.Equal(pub, want.blob) {
		return errors.New("signature: made with another key than the release key")
	}
	if string(ns) != namespace {
		return fmt.Errorf("signature: namespace %q, want %q", ns, namespace)
	}
	var digest []byte
	switch string(hashAlg) {
	case "sha256":
		h := sha256.Sum256(message)
		digest = h[:]
	case "sha512":
		h := sha512.Sum512(message)
		digest = h[:]
	default:
		return fmt.Errorf("signature: unsupported hash algorithm %q", hashAlg)
	}
	sr := reader{b: sig}
	sigType, raw := sr.str(), sr.str()
	if sr.err != nil || len(sr.b) != 0 || string(sigType) != "ssh-ed25519" || len(raw) != ed25519.SignatureSize {
		return errors.New("signature: not an ssh-ed25519 signature")
	}
	var signed bytes.Buffer
	signed.WriteString("SSHSIG")
	for _, s := range [][]byte{ns, reserved, hashAlg, digest} {
		writeStr(&signed, s)
	}
	if !ed25519.Verify(want.key, signed.Bytes(), raw) {
		return errors.New("signature: does not match the signed file (tampered, or signed for another file)")
	}
	return nil
}

type edKey struct {
	blob []byte // the SSH wire encoding: string "ssh-ed25519", string key
	key  ed25519.PublicKey
}

func parseAuthorizedKey(line string) (edKey, error) {
	f := strings.Fields(line)
	if len(f) < 2 || f[0] != "ssh-ed25519" {
		return edKey{}, errors.New("release key: not an ssh-ed25519 public key")
	}
	blob, err := base64.StdEncoding.DecodeString(f[1])
	if err != nil {
		return edKey{}, fmt.Errorf("release key: %w", err)
	}
	r := reader{b: blob}
	typ, key := r.str(), r.str()
	if r.err != nil || len(r.b) != 0 || string(typ) != "ssh-ed25519" || len(key) != ed25519.PublicKeySize {
		return edKey{}, errors.New("release key: malformed ssh-ed25519 public key")
	}
	return edKey{blob: blob, key: ed25519.PublicKey(key)}, nil
}

func unarmor(armored []byte) ([]byte, error) {
	const begin, end = "-----BEGIN SSH SIGNATURE-----", "-----END SSH SIGNATURE-----"
	s := strings.TrimSpace(string(armored))
	if !strings.HasPrefix(s, begin) || !strings.HasSuffix(s, end) {
		return nil, errors.New("signature: not an armored OpenSSH signature")
	}
	body := strings.Join(strings.Fields(s[len(begin):len(s)-len(end)]), "")
	b, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		return nil, fmt.Errorf("signature: %w", err)
	}
	return b, nil
}

// reader reads the SSH wire format (RFC 4251): uint32 and length-prefixed strings.
type reader struct {
	b   []byte
	err error
}

func (r *reader) bytes(n int) []byte {
	if r.err != nil || n < 0 || len(r.b) < n {
		r.err = errors.New("short read")
		return nil
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out
}

func (r *reader) uint32() uint32 {
	b := r.bytes(4)
	if b == nil {
		return 0
	}
	return binary.BigEndian.Uint32(b)
}

func (r *reader) str() []byte {
	n := r.uint32()
	if r.err != nil || uint64(n) > uint64(len(r.b)) {
		r.err = errors.New("short read")
		return nil
	}
	return r.bytes(int(n))
}

func writeStr(w *bytes.Buffer, s []byte) {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(s)))
	w.Write(n[:])
	w.Write(s)
}

// ParseSums reads `sha256sum` output ("<hex>  <name>", or "<hex> *<name>" in binary mode) into
// name -> lowercase hex.
func ParseSums(b []byte) map[string]string {
	sums := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			sums[strings.TrimPrefix(f[1], "*")] = strings.ToLower(f[0])
		}
	}
	return sums
}

// VerifiedSums checks that sig signs sums with authorizedKey (the release key) and returns
// the checksums it lists.
func VerifiedSums(authorizedKey string, sums, sig []byte) (map[string]string, error) {
	if err := VerifySSHSig(authorizedKey, ReleaseNamespace, sums, sig); err != nil {
		return nil, err
	}
	return ParseSums(sums), nil
}
