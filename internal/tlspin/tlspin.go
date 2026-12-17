// Package tlspin pins a server's public key: the server's TLS certificate need not chain to a
// public CA (a self-signed one on a bare IP address) as long as its public key is the one a join
// code or join link carried. A pin is "sha256//" and the standard base64 of the SHA-256 of the
// certificate's SubjectPublicKeyInfo (DER), the format of curl's --pinnedpubkey, so the installer
// passes it to curl as it is.
package tlspin

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Prefix starts every pin.
const Prefix = "sha256//"

// Of is the pin of a certificate's public key.
func Of(cert *x509.Certificate) string { return OfSPKI(cert.RawSubjectPublicKeyInfo) }

// OfSPKI is the pin of a DER SubjectPublicKeyInfo.
func OfSPKI(spki []byte) string {
	sum := sha256.Sum256(spki)
	return Prefix + base64.StdEncoding.EncodeToString(sum[:])
}

// Valid checks a pin's form: the prefix and 32 bytes in standard base64.
func Valid(pin string) error {
	b64, ok := strings.CutPrefix(pin, Prefix)
	if !ok {
		return fmt.Errorf("server pin %q must start with %s", pin, Prefix)
	}
	if b, err := base64.StdEncoding.DecodeString(b64); err != nil || len(b) != sha256.Size {
		return fmt.Errorf("server pin %q is not %s followed by a base64 SHA-256", pin, Prefix)
	}
	return nil
}

// ErrMismatch is the error of a connection to a server whose key is not the pinned one.
var ErrMismatch = errors.New("the server's TLS key does not match the pinned key (server_pin): another server, or one that changed its key")

// Config is a client TLS config that accepts exactly the server whose leaf certificate carries
// the pinned key, whatever signed it, and nil without a pin (the system's roots then decide).
// The pin replaces the chain and host name checks: it names the one key that may answer.
func Config(pin string) *tls.Config {
	if pin == "" {
		return nil
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, // replaced by VerifyConnection below
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || Of(cs.PeerCertificates[0]) != pin {
				return ErrMismatch
			}
			return nil
		},
	}
}

// Transport is an HTTP transport for one server: the pinned key when pin is set, else the
// system's roots. Proxies come from the environment, as with http.DefaultTransport.
func Transport(pin string) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = Config(pin)
	t.TLSHandshakeTimeout = 15 * time.Second
	return t
}
