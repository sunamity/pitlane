package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/tlspin"
)

// TLSConfig is serve.yaml tls: the public listener. Machines, the CLI and the Mac app reach the
// server over it from anywhere, encrypted, with no VPN; plain http stays on loopback and
// tailnet addresses (listen). The certificate comes from exactly one of self_signed (generated
// once and kept in data_dir; invites and join links carry its key's pin), cert_file and key_file
// (reloaded when they change), or acme (Let's Encrypt, TLS-ALPN-01 on port 443).
type TLSConfig struct {
	Listen     string      `yaml:"listen"` // IP:PORT; default 0.0.0.0:443
	SelfSigned bool        `yaml:"self_signed"`
	CertFile   string      `yaml:"cert_file"`
	KeyFile    string      `yaml:"key_file"`
	ACME       *ACMEConfig `yaml:"acme"`
	// AdminFrom lists the addresses (CIDRs) whose admin operations the public listener serves.
	// Empty (the default): none; admins use the web UI behind its login, or the server host.
	AdminFrom []string `yaml:"admin_from"`
	// JoinRequests serves join requests (joining without a code, for an admin to approve) on
	// the public listener too. Default false: only join codes join there.
	JoinRequests bool `yaml:"join_requests"`
}

// ACMEConfig gets the certificate from an ACME CA (Let's Encrypt by default).
type ACMEConfig struct {
	Domains      []string `yaml:"domains"`
	Email        string   `yaml:"email"`
	DirectoryURL string   `yaml:"directory_url"` // default Let's Encrypt
}

// DefaultTLSListen is tls.listen when unset.
const DefaultTLSListen = "0.0.0.0:443"

func (c *TLSConfig) validate() error {
	n := 0
	if c.SelfSigned {
		n++
	}
	if c.CertFile != "" || c.KeyFile != "" {
		n++
		if c.CertFile == "" || c.KeyFile == "" {
			return errors.New("tls: cert_file and key_file go together")
		}
	}
	if c.ACME != nil {
		n++
		if len(c.ACME.Domains) == 0 {
			return errors.New("tls: acme needs domains")
		}
	}
	if n != 1 {
		return errors.New("tls: set exactly one of self_signed: true, cert_file and key_file, or acme")
	}
	if _, err := netip.ParseAddrPort(c.listen()); err != nil {
		return fmt.Errorf("tls: listen %q: want IP:PORT, e.g. %s", c.Listen, DefaultTLSListen)
	}
	if _, err := c.adminFrom(); err != nil {
		return err
	}
	return nil
}

func (c *TLSConfig) listen() string {
	if c.Listen == "" {
		return DefaultTLSListen
	}
	return c.Listen
}

func (c *TLSConfig) adminFrom() ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range c.AdminFrom {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			a, aerr := netip.ParseAddr(s)
			if aerr != nil {
				return nil, fmt.Errorf("tls: admin_from %q: want a CIDR like 203.0.113.0/24 or an address", s)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// serverTLS is the public listener's certificate source and the pin invites carry ("" when the
// certificate is publicly trusted: acme, or files the admin provides).
type serverTLS struct {
	config *tls.Config
	pin    string
}

// newServerTLS loads or creates the certificate. hosts go into a self-signed certificate's
// names (they do not matter to pinned clients, only to a browser's warning).
func newServerTLS(c *TLSConfig, dataDir string, hosts []string) (*serverTLS, error) {
	base := &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"}}
	switch {
	case c.SelfSigned:
		cert, pin, err := selfSigned(filepath.Join(dataDir, "tls"), hosts, time.Now())
		if err != nil {
			return nil, err
		}
		base.Certificates = []tls.Certificate{cert}
		return &serverTLS{config: base, pin: pin}, nil
	case c.CertFile != "":
		r := &certReloader{certFile: c.CertFile, keyFile: c.KeyFile}
		if _, err := r.get(time.Now()); err != nil {
			return nil, err
		}
		base.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return r.get(time.Now()) }
		return &serverTLS{config: base}, nil
	default:
		m := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(c.ACME.Domains...),
			Cache:      autocert.DirCache(filepath.Join(dataDir, "acme")),
			Email:      c.ACME.Email,
		}
		if c.ACME.DirectoryURL != "" {
			m.Client = &acme.Client{DirectoryURL: c.ACME.DirectoryURL}
		}
		base.GetCertificate = m.GetCertificate
		base.NextProtos = append(base.NextProtos, acme.ALPNProto)
		return &serverTLS{config: base}, nil
	}
}

// selfSigned loads dir/key.pem and dir/cert.pem, creating the key once (P-256) and the
// certificate whenever it is missing or has less than 30 days left. The pin is the key's, so a
// new certificate keeps it: only a new key (a deleted key.pem) changes the pin.
func selfSigned(dir string, hosts []string, now time.Time) (tls.Certificate, string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return tls.Certificate{}, "", err
	}
	keyPath, certPath := filepath.Join(dir, "key.pem"), filepath.Join(dir, "cert.pem")
	key, err := loadOrCreateECKey(keyPath)
	if err != nil {
		return tls.Certificate{}, "", fmt.Errorf("tls: %s: %w", keyPath, err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	pin := tlspin.OfSPKI(spki)
	if cert, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil && cert.Leaf != nil &&
		now.Add(30*24*time.Hour).Before(cert.Leaf.NotAfter) && tlspin.Of(cert.Leaf) == pin {
		return cert, pin, nil
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "pitlane"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(5 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else if h != "" {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	if err := writeFileAtomic(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return tls.Certificate{}, "", err
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	return cert, pin, err
}

func loadOrCreateECKey(path string) (*ecdsa.PrivateKey, error) {
	if b, err := os.ReadFile(path); err == nil {
		blk, _ := pem.Decode(b)
		if blk == nil {
			return nil, errors.New("no PEM key")
		}
		k, err := x509.ParseECPrivateKey(blk.Bytes)
		if err != nil {
			return nil, err
		}
		return k, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		return nil, err
	}
	return k, writeFileAtomic(path, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600)
}

func writeFileAtomic(path string, b []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// certReloader serves cert_file and key_file, loading them again when either file changes
// (checked at most once a minute), so a renewal by another tool needs no restart.
type certReloader struct {
	certFile, keyFile string

	mu      sync.Mutex
	cert    *tls.Certificate
	stamp   string
	checked time.Time
}

func (r *certReloader) get(now time.Time) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cert != nil && now.Sub(r.checked) < time.Minute {
		return r.cert, nil
	}
	r.checked = now
	stamp := ""
	for _, p := range []string{r.certFile, r.keyFile} {
		fi, err := os.Stat(p)
		if err != nil {
			if r.cert != nil {
				return r.cert, nil
			}
			return nil, fmt.Errorf("tls: %w", err)
		}
		stamp += fmt.Sprintf("%d/%d;", fi.ModTime().UnixNano(), fi.Size())
	}
	if r.cert != nil && stamp == r.stamp {
		return r.cert, nil
	}
	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		if r.cert != nil {
			return r.cert, nil // a renewal half written: keep serving the old pair
		}
		return nil, fmt.Errorf("tls: %w", err)
	}
	r.cert, r.stamp = &cert, stamp
	return r.cert, nil
}

// hostOf is the host name or address of a URL ("" when it has none).
func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// Limits of the public listener, per source address (its /64 for IPv6): requests without a
// token, and requests whose token the server refused.
const (
	publicAnonBurst  = 120
	publicAnonRefill = time.Second / 2
	publicAuthBurst  = 20
	publicAuthRefill = 6 * time.Second
)

type publicListenerKey struct{}

// onPublic reports whether the request came in on the public TLS listener (PublicHandler).
func onPublic(r *http.Request) bool {
	p, _ := r.Context().Value(publicListenerKey{}).(bool)
	return p
}

// PublicHandler serves the public TLS listener (serve.yaml tls): every operation, as on the main
// listener, with three differences, since anyone on the internet can reach it. Requests without
// a token and requests with a refused one are rate-limited per source address; admin operations
// are served only to tls.admin_from; join requests only with tls.join_requests.
func (s *Server) PublicHandler() http.Handler {
	h := s.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), publicListenerKey{}, true)))
	})
}

// publicGuard is the public listener's check of an operation before it authenticates.
func (s *Server) publicGuard(r *http.Request, op api.Op) error {
	if op.Name == "machines.request" || op.Name == "machines.request_status" {
		if !s.opts.PublicJoinRequests {
			return api.E(api.CodeJoinRequestsOff, "join with a code from `pitlane machine invite` (or the join link)",
				"join requests are not served on the public address (serve.yaml tls.join_requests)")
		}
	}
	if op.Scope == api.ScopeNone && op.Name != "health" {
		if !s.publicAnon.take(bucketKey(sourceAddr(r)), s.now()) {
			return api.E(api.CodeBusy, "retry in a minute", "too many requests from %s", sourceAddr(r))
		}
	}
	return nil
}

// publicAdmin refuses an admin operation on the public listener to anyone outside tls.admin_from.
func (s *Server) publicAdmin(r *http.Request, op api.Op) error {
	if op.Scope != api.ScopeAdmin {
		return nil
	}
	if a, err := netip.ParseAddr(sourceAddr(r)); err == nil {
		for _, p := range s.opts.AdminFrom {
			if p.Contains(a) {
				return nil
			}
		}
	}
	return api.E(api.CodeForbidden, "use the web UI, or the CLI on the server host; or add this address to serve.yaml tls.admin_from",
		"admin operations are not served on the public address to %s", sourceAddr(r))
}

// publicAuthFailed spends one of a source's tries after the public listener refused its token,
// reporting false when it had none left.
func (s *Server) publicAuthFailed(r *http.Request) bool {
	return s.publicAuth.take(bucketKey(sourceAddr(r)), s.now())
}

// ServerPin is the pin of the public listener's key that invites carry ("" without one).
func (s *Server) ServerPin() string { return s.opts.ServerPin }

// direct reports whether machines reach the server at serverURL over the public TLS listener,
// with no tailnet (an https URL on a tailnet, e.g. `tailscale serve`, is not that).
func (s *Server) direct(serverURL string) bool {
	return s.opts.PublicTLS && strings.HasPrefix(serverURL, "https://")
}

// pinFor is the pin invites carry for a server URL: the public listener's, for an https URL.
func (s *Server) pinFor(serverURL string) string {
	if s.opts.ServerPin == "" || !strings.HasPrefix(serverURL, "https://") {
		return ""
	}
	return s.opts.ServerPin
}
