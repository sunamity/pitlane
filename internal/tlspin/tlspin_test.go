package tlspin

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPinnedTransport(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	defer srv.Close()
	pin := Of(srv.Certificate())
	if err := Valid(pin); err != nil {
		t.Fatal(err)
	}

	// The right pin: a self-signed certificate (not in any root store) is accepted.
	resp, err := (&http.Client{Transport: Transport(pin)}).Get(srv.URL)
	if err != nil {
		t.Fatalf("pinned: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "ok" {
		t.Fatalf("body %q", b)
	}

	// Another key's pin: refused.
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	_, err = (&http.Client{Transport: Transport(OfSPKI(der))}).Get(srv.URL)
	if err == nil || !errors.Is(err, ErrMismatch) && !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("wrong pin: %v", err)
	}

	// No pin: the system roots, which do not know the test certificate.
	if _, err := (&http.Client{Transport: Transport("")}).Get(srv.URL); err == nil {
		t.Fatal("no pin accepted a self-signed certificate")
	}
	if Config("") != nil {
		t.Fatal("Config without a pin")
	}
	var _ *tls.Config = Config(pin)
}

func TestValid(t *testing.T) {
	for _, bad := range []string{"", "sha256/abc", "sha256//abc", "md5//" + strings.Repeat("A", 44), Prefix + "!!"} {
		if Valid(bad) == nil {
			t.Errorf("Valid(%q) = nil", bad)
		}
	}
}
