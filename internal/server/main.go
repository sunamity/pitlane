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
	"regexp"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/proxyauth"
	"github.com/sunamity/pitlane/internal/vcs"
)

// joinHost is a host name with an optional port: join_url goes into commands people paste.
var joinHost = regexp.MustCompile(`^[A-Za-z0-9.-]+(:[0-9]{1,5})?$`)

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
	// ReleaseKeep is how many releases `pitlane release fetch` keeps in downloads_dir/<version>/,
	// the current one included; default api.ReleaseKeepDefault.
	ReleaseKeep int `yaml:"release_keep"`
	// UIListen is a loopback IP:PORT that serves only the web UI and /v1, for a tunnel
	// (e.g. Cloudflare Tunnel) to point at. Empty: none.
	UIListen string     `yaml:"ui_listen"`
	Auth     AuthConfig `yaml:"auth"`
	// GitHubTokenFile is a file holding the token the Work view reads GitHub with (a
	// fine-grained token with read access; operations.md). Never in the API or the database.
	GitHubTokenFile string `yaml:"github_token_file"`
	// GitHubAPIURL replaces https://api.github.com: GitHub Enterprise Server, or a test's fake.
	GitHubAPIURL string `yaml:"github_api_url"`
	// GitHubWriteTokenFile is a file holding a token that may comment on pull requests: a
	// decision on an approval is posted to its pull request. Unset (the default): no writes.
	GitHubWriteTokenFile string `yaml:"github_write_token_file"`
	// JoinURL is the server's public base URL (https), e.g. the tunnel's host name: invites
	// then carry a join link (GET /join) for computers not on the tailnet yet. Its /join paths
	// must be reachable without a login (operations.md). Empty: no join page.
	JoinURL string `yaml:"join_url"`
	// Tailscale lets the server give joining machines a one-time Tailscale auth key, so they
	// join the tailnet with no sign-in. Needs join_url.
	Tailscale *TailscaleConfig `yaml:"tailscale"`
	// TLS is the public listener: machines, the CLI and the Mac app reach the server over it
	// from anywhere, with no VPN. listen must then be set (loopback, or the tailnet as well).
	TLS *TLSConfig `yaml:"tls"`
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

// ReleasesKept is release_keep, or its default.
func (c Config) ReleasesKept() int {
	if c.ReleaseKeep > 0 {
		return c.ReleaseKeep
	}
	return api.ReleaseKeepDefault
}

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
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) && !mustExist {
		return DefaultConfig(), nil
	}
	if err != nil {
		return DefaultConfig(), err
	}
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return cfg, fmt.Errorf("%s: %w", path, err)
	}
	def := DefaultConfig()
	cfg.Port = cmp.Or(cfg.Port, def.Port)
	if cfg.Listen == "" && cfg.TLS != nil {
		// The default would be the tailnet address: say which, so adding tls never takes a
		// server off its tailnet unannounced, nor needs Tailscale where there is none.
		return cfg, fmt.Errorf("%s: with tls, set listen: 127.0.0.1 (plain http on loopback only) or listen: tailscale (keep the tailnet address too)", path)
	}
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
		if err := vcs.ValidAPIURL(cfg.GitHubAPIURL); err != nil {
			return cfg, fmt.Errorf("%s: github_api_url %q: %w", path, cfg.GitHubAPIURL, err)
		}
	}
	if cfg.JoinURL != "" {
		u, err := url.Parse(cfg.JoinURL)
		if err != nil || u.Scheme != "https" || !joinHost.MatchString(u.Host) || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return cfg, fmt.Errorf("%s: join_url %q: want the server's public https base URL, such as https://pitlane.example.com", path, cfg.JoinURL)
		}
		if cfg.PublicURL == "" {
			return cfg, fmt.Errorf("%s: join_url needs public_url: the join page tells machines the server's address", path)
		}
	}
	if t := cfg.TLS; t != nil {
		if err := t.validate(); err != nil {
			return cfg, fmt.Errorf("%s: %w", path, err)
		}
		if cfg.PublicURL == "" {
			return cfg, fmt.Errorf("%s: tls needs public_url: invites tell machines the address, e.g. https://203.0.113.7 or https://pitlane.example.com", path)
		}
	}
	if t := cfg.Tailscale; t != nil {
		if cfg.JoinURL == "" {
			return cfg, fmt.Errorf("%s: tailscale needs join_url: machines ask for their key on the public address", path)
		}
		if err := t.validate(); err != nil {
			return cfg, fmt.Errorf("%s: %w", path, err)
		}
	}
	return cfg, nil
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
	login := cfg.Auth.Login()
	if a := cfg.Auth.CloudflareAccess; a != nil && cfg.UIListen == "" && !a.ApplyOnMain {
		// It applies nowhere: as if unset, so the rules that depend on it (who decides
		// approvals) do not lock everyone out, and doctor warns as without it.
		log.Warn("auth.cloudflare_access applies to nothing: Access logins count only on ui_listen, which is not set (or set apply_on_main: true); running without it")
		login = nil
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
		Login: login, GitHubTokenFile: cfg.GitHubTokenFile, GitHubAPIURL: cfg.GitHubAPIURL,
		GitHubWriteTokenFile: cfg.GitHubWriteTokenFile, JoinURL: strings.TrimRight(cfg.JoinURL, "/"), Tailscale: cfg.Tailscale}
	if *unsafeAddr == "" {
		opts.ListenAddr = addr
	}
	var stls *serverTLS
	if t := cfg.TLS; t != nil {
		if stls, err = newServerTLS(t, cfg.DataDir, []string{hostOf(cfg.PublicURL)}); err != nil {
			return err
		}
		opts.ServerPin, opts.PublicTLS = stls.pin, true
		opts.AdminFrom, _ = t.adminFrom() // validated by LoadConfig
		opts.PublicJoinRequests = t.JoinRequests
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
	// Every listener is open before any serves: once the main address answers, ui_listen does
	// too, and a ui_listen that cannot bind stops the server before it serves anything.
	var uln, tln net.Listener
	if cfg.UIListen != "" {
		if uln, err = net.Listen("tcp", cfg.UIListen); err != nil {
			ln.Close()
			return fmt.Errorf("ui_listen: %w", err)
		}
	}
	if stls != nil {
		if tln, err = net.Listen("tcp", cfg.TLS.listen()); err != nil {
			ln.Close()
			if uln != nil {
				uln.Close()
			}
			return fmt.Errorf("tls listen: %w", err)
		}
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
	serveErr := make(chan error, 4)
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
	if uln != nil {
		uiServer = newServer(srv.UIHandler())
		go func() { serveErr <- uiServer.Serve(uln) }()
		log.Info("pitlane serve: web UI listening", "addr", uln.Addr().String(), "login", cmp.Or(loginName(opts.Login), "tokens"))
	}

	// The public listener: TLS, from anywhere (serve.yaml tls).
	var tlsServer *http.Server
	if tln != nil {
		tlsServer = newServer(srv.PublicHandler())
		tlsServer.TLSConfig = stls.config
		tlsServer.IdleTimeout = 2 * time.Minute
		go func() { serveErr <- tlsServer.ServeTLS(tln, "", "") }()
		log.Info("pitlane serve: public TLS listening", "addr", tln.Addr().String(), "public_url", cfg.PublicURL, "pin", cmp.Or(stls.pin, "none (publicly trusted certificate)"))
	}

	select {
	case <-ctx.Done():
	case err = <-serveErr:
	}
	stop()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, h := range []*http.Server{hs, uiServer, tlsServer} {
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
