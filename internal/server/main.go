package server

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/sunamity/pitlane/internal/proxyauth"
)

// DefaultConfigPath is where Main looks for serve.yaml.
const DefaultConfigPath = "/etc/pitlane/serve.yaml"

// Config is serve.yaml: the bootstrap settings. Everything else is data managed through the API.
type Config struct {
	Listen       string `yaml:"listen"` // "tailscale", "IP" or "IP:PORT"
	Port         int    `yaml:"port"`
	DataDir      string `yaml:"data_dir"`
	PublicURL    string `yaml:"public_url"`
	DownloadsDir string `yaml:"downloads_dir"` // installer binaries; default <data_dir>/downloads
	ReleaseRepo  string `yaml:"release_repo"`  // owner/name of the GitHub releases; default: the build's
	// UIListen is a loopback IP:PORT that serves only the web UI and /v1, for a tunnel
	// (e.g. Cloudflare Tunnel) to point at. Empty: none.
	UIListen string     `yaml:"ui_listen"`
	Auth     AuthConfig `yaml:"auth"`
	// GitHubTokenFile is a file holding the token the Work view reads GitHub with (a
	// fine-grained token with read access; operations.md). Never in the API or the database.
	GitHubTokenFile string `yaml:"github_token_file"`
	// GitHubAPIURL replaces https://api.github.com: GitHub Enterprise Server, or a test's fake.
	GitHubAPIURL string `yaml:"github_api_url"`
}

// AuthConfig is serve.yaml auth: logging people in through an authenticating proxy.
type AuthConfig struct {
	CloudflareAccess *proxyauth.CloudflareAccessConfig `yaml:"cloudflare_access"`
}

// Login returns the proxy login configured, or nil.
func (a AuthConfig) Login() *proxyauth.Login {
	if a.CloudflareAccess == nil {
		return nil
	}
	return a.CloudflareAccess.Login(nil)
}

// Downloads is the directory GET /dl/{file} serves from.
func (c Config) Downloads() string {
	return cmp.Or(c.DownloadsDir, DefaultDownloadsDir(c.DataDir))
}

// DefaultDownloadsDir is the downloads dir when none is configured: <data_dir>/downloads.
func DefaultDownloadsDir(dataDir string) string { return filepath.Join(dataDir, "downloads") }

// ReleaseRepoOr is the GitHub repository (owner/name) of the releases: flag, then serve.yaml
// release_repo, then the build's.
func (c Config) ReleaseRepoOr(flag, build string) string { return cmp.Or(flag, c.ReleaseRepo, build) }

// Build describes the running binary: its version and the repository its releases come from
// (both set at build time with -ldflags -X in internal/cli).
type Build struct {
	Version     string
	ReleaseRepo string
}

// DefaultConfig is serve.yaml with nothing set.
func DefaultConfig() Config {
	return Config{Listen: "tailscale", Port: 7420, DataDir: "/var/lib/pitlane"}
}

// AdminTokenFile is where serve writes the bootstrap admin token.
func (c Config) AdminTokenFile() string { return adminTokenFile(c.DataDir) }

func adminTokenFile(dataDir string) string { return filepath.Join(dataDir, "admin.token") }

// LocalURL is how a CLI on the server host reaches this server over loopback: the listen
// address if it is a loopback one, else 127.0.0.1 (serve also listens there next to a tailnet
// address) at the configured port.
func (c Config) LocalURL() string {
	listen := strings.TrimSpace(c.Listen)
	ap := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(c.Port))
	if a, err := netip.ParseAddr(listen); err == nil && a.IsLoopback() {
		ap = netip.AddrPortFrom(a, ap.Port())
	} else if lp, err := netip.ParseAddrPort(listen); err == nil {
		ap = netip.AddrPortFrom(ap.Addr(), lp.Port())
		if lp.Addr().IsLoopback() {
			ap = lp
		}
	}
	return "http://" + ap.String()
}

// LoadConfig reads serve.yaml. A missing file at the default path means all defaults.
func LoadConfig(path string, mustExist bool) (Config, error) {
	cfg := DefaultConfig()
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) && !mustExist {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return cfg, fmt.Errorf("%s: %w", path, err)
	}
	def := DefaultConfig()
	cfg.Port = cmp.Or(cfg.Port, def.Port)
	cfg.Listen = cmp.Or(cfg.Listen, def.Listen)
	cfg.DataDir = cmp.Or(cfg.DataDir, def.DataDir)
	if cfg.UIListen != "" {
		if ap, err := netip.ParseAddrPort(cfg.UIListen); err != nil || !ap.Addr().Unmap().IsLoopback() || ap.Port() == 0 {
			return cfg, fmt.Errorf("%s: ui_listen %q: want a loopback IP:PORT such as 127.0.0.1:3391 (a tunnel on this host connects to it)", path, cfg.UIListen)
		}
	}
	if a := cfg.Auth.CloudflareAccess; a != nil {
		if err := a.Validate(); err != nil {
			return cfg, fmt.Errorf("%s: %w", path, err)
		}
	}
	if cfg.GitHubAPIURL != "" {
		if err := validAPIURL(cfg.GitHubAPIURL); err != nil {
			return cfg, fmt.Errorf("%s: github_api_url %q: %w", path, cfg.GitHubAPIURL, err)
		}
	}
	return cfg, nil
}

// validAPIURL accepts an absolute https URL without credentials, query or fragment (the server
// sends its token there); plain http only to a loopback address, for tests.
func validAPIURL(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return err
	case u.Host == "" || !u.IsAbs():
		return errors.New("want an absolute URL such as https://github.example.com/api/v3")
	case u.User != nil:
		return errors.New("must not carry credentials")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return errors.New("must have no query or fragment")
	case u.Scheme == "https":
		return nil
	case u.Scheme == "http":
		if ip, err := netip.ParseAddr(u.Hostname()); (err == nil && ip.IsLoopback()) || u.Hostname() == "localhost" {
			return nil
		}
		return errors.New("http only to a loopback address (tests); use https")
	}
	return errors.New("want https")
}

var (
	tailnetV4 = netip.MustParsePrefix("100.64.0.0/10")
	tailnetV6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// ListenAddr resolves cfg.Listen to host:port and refuses anything but a tailnet or loopback address.
func ListenAddr(ctx context.Context, cfg Config) (string, error) {
	listen := strings.TrimSpace(cfg.Listen)
	if listen == "tailscale" {
		ip, err := tailscaleIP(ctx)
		if err != nil {
			return "", err
		}
		listen = ip
	}
	var ap netip.AddrPort
	if a, err := netip.ParseAddr(listen); err == nil {
		ap = netip.AddrPortFrom(a, uint16(cfg.Port))
	} else if ap, err = netip.ParseAddrPort(listen); err != nil {
		return "", fmt.Errorf("listen %q: want \"tailscale\", an IP or IP:PORT", cfg.Listen)
	}
	if !allowedListen(ap.Addr()) {
		return "", fmt.Errorf("refusing to listen on %s: only tailnet (100.64.0.0/10, fd7a:115c:a1e0::/48) and loopback addresses are allowed; use --listen-unsafe to override", ap.Addr())
	}
	return ap.String(), nil
}

func allowedListen(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsUnspecified() {
		return false
	}
	return a.IsLoopback() || tailnetAddr(a)
}

func tailnetAddr(a netip.Addr) bool {
	a = a.Unmap()
	return tailnetV4.Contains(a) || tailnetV6.Contains(a)
}

func tailscaleIP(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "tailscale", "ip", "-4").Output()
	if err != nil {
		return "", fmt.Errorf("listen: tailscale: running `tailscale ip -4`: %w (is Tailscale installed and up?)", err)
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if line == "" {
		return "", errors.New("listen: tailscale: `tailscale ip -4` printed no address")
	}
	return strings.TrimSpace(line), nil
}

// loopbackAlso returns 127.0.0.1:<port> when the server should also listen there: the main address is
// a checked, non-loopback (tailnet) one. Never for --listen-unsafe.
func loopbackAlso(addr string, unsafe bool) string {
	if unsafe {
		return ""
	}
	ap, err := netip.ParseAddrPort(addr)
	if err != nil || ap.Addr().IsLoopback() {
		return ""
	}
	return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), ap.Port()).String()
}

// Main runs `pitlane serve` until ctx is done. Flags: --config PATH, --listen-unsafe ADDR.
func Main(ctx context.Context, args []string, build Build) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	configPath := flags.String("config", DefaultConfigPath, "path to serve.yaml")
	unsafeAddr := flags.String("listen-unsafe", "", "listen on this address without the tailnet/loopback check (tests only)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	explicit := false
	flags.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "config" })
	cfg, err := LoadConfig(*configPath, explicit)
	if err != nil {
		return err
	}
	log := slog.Default()
	if a := cfg.Auth.CloudflareAccess; a != nil && cfg.UIListen == "" && !a.ApplyOnMain {
		log.Warn("auth.cloudflare_access applies to nothing: Access logins count only on ui_listen, which is not set (or set apply_on_main: true)")
	}

	addr := *unsafeAddr
	if addr == "" {
		if addr, err = ListenAddr(ctx, cfg); err != nil {
			return err
		}
	} else {
		log.Warn("listening without the tailnet/loopback check", "addr", addr)
	}

	opts := Options{DataDir: cfg.DataDir, PublicURL: cfg.PublicURL, Logger: log,
		DownloadsDir: cfg.Downloads(), Version: build.Version, ReleaseRepo: cfg.ReleaseRepoOr("", build.ReleaseRepo),
		Login: cfg.Auth.Login(), GitHubTokenFile: cfg.GitHubTokenFile, GitHubAPIURL: cfg.GitHubAPIURL}
	if *unsafeAddr == "" {
		opts.ListenAddr = addr
	}
	srv, err := New(ctx, opts)
	if err != nil {
		return err
	}
	defer srv.Close()
	created, err := srv.EnsureAdminToken(ctx)
	if err != nil {
		return fmt.Errorf("creating the admin token: %w", err)
	}
	if created {
		log.Info("created an admin token", "file", srv.AdminTokenPath())
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	// Request contexts derive from runCtx so long polls and event streams end at shutdown, which
	// also happens when Serve fails.
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	newServer := func(h http.Handler) *http.Server {
		return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return runCtx }}
	}
	hs := newServer(srv.Handler())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		srv.Run(runCtx)
	}()
	serveErr := make(chan error, 3)
	go func() { serveErr <- hs.Serve(ln) }()
	log.Info("pitlane serve listening", "addr", ln.Addr().String(), "data_dir", cfg.DataDir, "version", build.Version)
	// Also answer on loopback, so the CLI on the server host (which defaults to 127.0.0.1 with the
	// admin token file) works when the main address is the tailnet one.
	if local := loopbackAlso(addr, *unsafeAddr != ""); local != "" {
		if lln, err := net.Listen("tcp", local); err != nil {
			log.Warn("not listening on loopback", "addr", local, "err", err)
		} else {
			go func() { serveErr <- hs.Serve(lln) }()
			log.Info("pitlane serve listening", "addr", lln.Addr().String())
		}
	}

	// The web UI and /v1 only, on loopback, for a tunnel.
	var uiServer *http.Server
	if cfg.UIListen != "" {
		uln, err := net.Listen("tcp", cfg.UIListen)
		if err != nil {
			stop()
			hs.Close()
			wg.Wait()
			return fmt.Errorf("ui_listen: %w", err)
		}
		uiServer = newServer(srv.UIHandler())
		go func() { serveErr <- uiServer.Serve(uln) }()
		log.Info("pitlane serve: web UI listening", "addr", uln.Addr().String(), "login", cmp.Or(loginName(opts.Login), "tokens"))
	}

	select {
	case <-ctx.Done():
	case err = <-serveErr:
	}
	stop()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, h := range []*http.Server{hs, uiServer} {
		if h != nil && h.Shutdown(shutdown) != nil {
			h.Close()
		}
	}
	wg.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

func loginName(l *proxyauth.Login) string {
	if l == nil {
		return ""
	}
	return l.Name() + " or tokens"
}
