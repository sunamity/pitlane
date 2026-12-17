package client

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/sunamity/pitlane/internal/server"
	"gopkg.in/yaml.v3"
)

// FileConfig is ~/.config/pitlane/config.yaml.
type FileConfig struct {
	Server string `yaml:"server"`
	Token  string `yaml:"token"`
	// ServerPin pins the server's TLS key (sha256//<base64>) for an https server with a
	// self-signed certificate; `pitlane login --pin` writes it.
	ServerPin string `yaml:"server_pin,omitempty"`
}

// Config is a resolved server address and token, with where each came from.
type Config struct {
	Server, Token             string
	ServerSource, TokenSource string // flag | env | file | admin-token
	// Pin is the server's TLS key pin, from the same place as Server (flag --pin, env
	// PITLANE_SERVER_PIN, the config file), else from the agent config when it names the same
	// server. Empty: the system's CA roots decide.
	Pin string
}

// Env is everything config resolution reads from the outside world; tests replace it.
type Env struct {
	Getenv func(string) string
	Home   string // user home; config lives in Home/.config/pitlane
	// ServeConfig is the serve.yaml of a server on this host, for its admin token (data_dir) and
	// loopback address (port). Empty: no local server fallback.
	ServeConfig string
}

// OSEnv is the real environment.
func OSEnv() Env {
	home, _ := os.UserHomeDir()
	return Env{Getenv: os.Getenv, Home: home, ServeConfig: server.DefaultConfigPath}
}

// ConfigDir is ~/.config/pitlane on every OS (not os.UserConfigDir, which differs on macOS).
func (e Env) ConfigDir() string { return filepath.Join(e.Home, ".config", "pitlane") }

// ConfigPath is the CLI config file.
func (e Env) ConfigPath() string { return filepath.Join(e.ConfigDir(), "config.yaml") }

// AgentConfigPath is where `pitlane machine join` writes the machine agent's config.
func (e Env) AgentConfigPath() string { return filepath.Join(e.ConfigDir(), "agent.yaml") }

// ErrNoServer means no server address could be resolved.
var ErrNoServer = errors.New("no server configured: run `pitlane login --server URL --token T`, or set PITLANE_SERVER and PITLANE_TOKEN")

// Resolve applies: flags > env PITLANE_SERVER/PITLANE_TOKEN > config file > (no server and a readable
// admin token) the local server with that token. The local server's admin token and loopback
// address come from its serve.yaml (data_dir, listen, port), or the serve defaults without one.
func (e Env) Resolve(flagServer, flagToken string) (Config, error) {
	return e.ResolvePinned(flagServer, flagToken, "")
}

// ResolvePinned is Resolve with a --pin flag, which goes with a --server flag. The pin comes
// from where the server came from, so a pin never applies to another source's server.
func (e Env) ResolvePinned(flagServer, flagToken, flagPin string) (Config, error) {
	var c Config
	envPin := ""
	if e.Getenv != nil {
		envPin = strings.TrimSpace(e.Getenv("PITLANE_SERVER_PIN"))
	}
	pick := func(dst, src *string, val, from string) {
		if *dst == "" && val != "" {
			*dst, *src = val, from
		}
	}
	pick(&c.Server, &c.ServerSource, flagServer, "flag")
	pick(&c.Token, &c.TokenSource, flagToken, "flag")
	if e.Getenv != nil {
		pick(&c.Server, &c.ServerSource, e.Getenv("PITLANE_SERVER"), "env")
		pick(&c.Token, &c.TokenSource, e.Getenv("PITLANE_TOKEN"), "env")
	}
	filePin := ""
	if fc, err := LoadFile(e.ConfigPath()); err == nil {
		pick(&c.Server, &c.ServerSource, fc.Server, "file")
		pick(&c.Token, &c.TokenSource, fc.Token, "file")
		filePin = fc.ServerPin
	} else if !errors.Is(err, os.ErrNotExist) {
		return c, err
	}
	switch c.ServerSource {
	case "flag":
		c.Pin = cmp.Or(flagPin, envPin)
	case "env":
		c.Pin = envPin
	case "file":
		c.Pin = filePin
	}
	if c.Server == "" && e.ServeConfig != "" {
		sc, err := server.LoadConfig(e.ServeConfig, false)
		if err != nil { // unreadable or invalid: the server's own defaults
			sc = server.DefaultConfig()
		}
		if b, err := os.ReadFile(sc.AdminTokenFile()); err == nil {
			c.Server, c.ServerSource = sc.LocalURL(), "admin-token"
			pick(&c.Token, &c.TokenSource, strings.TrimSpace(string(b)), "admin-token")
		}
	}
	if c.Server == "" {
		return c, ErrNoServer
	}
	c.Server = NormalizeServer(c.Server)
	if c.Pin == "" && strings.HasPrefix(c.Server, "https://") {
		// The machine's own agent config pins the same server: the CLI on a machine trusts what
		// its agent trusts.
		if pin := AgentPin(e.AgentConfigPath(), c.Server); pin != "" {
			c.Pin = pin
		}
	}
	return c, nil
}

// AgentPin is the server_pin of the agent config at path when its server is server (same
// scheme, host and port), else "".
func AgentPin(path, server string) string {
	var ac struct {
		Server    string `yaml:"server"`
		ServerPin string `yaml:"server_pin"`
	}
	b, err := os.ReadFile(path)
	if err != nil || yaml.Unmarshal(b, &ac) != nil || ac.ServerPin == "" {
		return ""
	}
	if SameServer(ac.Server, server) {
		return ac.ServerPin
	}
	return ""
}

// SameServer reports whether two server URLs name the same scheme, host and port.
func SameServer(a, b string) bool {
	ua, err1 := url.Parse(NormalizeServer(a))
	ub, err2 := url.Parse(NormalizeServer(b))
	if err1 != nil || err2 != nil {
		return false
	}
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	return ua.Scheme == ub.Scheme && strings.EqualFold(ua.Hostname(), ub.Hostname()) && port(ua) == port(ub)
}

// NormalizeServer adds http:// when no scheme is given and drops trailing slashes.
func NormalizeServer(s string) string {
	s = strings.TrimSpace(s)
	if s != "" && !strings.Contains(s, "://") {
		s = "http://" + s
	}
	return strings.TrimRight(s, "/")
}

// LoadFile reads a CLI config file.
func LoadFile(path string) (FileConfig, error) {
	var fc FileConfig
	b, err := os.ReadFile(path)
	if err != nil {
		return fc, err
	}
	if err := yaml.Unmarshal(b, &fc); err != nil {
		return fc, fmt.Errorf("%s: %w", path, err)
	}
	return fc, nil
}

// SaveFile writes a CLI config file with mode 0600 (the directory 0700).
func SaveFile(path string, fc FileConfig) error {
	b, err := yaml.Marshal(fc)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
