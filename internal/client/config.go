package client

import (
	"errors"
	"fmt"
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
}

// Config is a resolved server address and token, with where each came from.
type Config struct {
	Server, Token             string
	ServerSource, TokenSource string // flag | env | file | admin-token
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
	var c Config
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
	if fc, err := LoadFile(e.ConfigPath()); err == nil {
		pick(&c.Server, &c.ServerSource, fc.Server, "file")
		pick(&c.Token, &c.TokenSource, fc.Token, "file")
	} else if !errors.Is(err, os.ErrNotExist) {
		return c, err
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
	return c, nil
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
