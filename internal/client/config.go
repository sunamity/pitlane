package client

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Defaults for the server-host convenience: a CLI on the server's own host with a readable
// bootstrap token talks to the local server without any config.
const (
	LocalServer    = "http://127.0.0.1:7420"
	AdminTokenPath = "/var/lib/pitlane/admin.token"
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
	Getenv         func(string) string
	Home           string // user home; config lives in Home/.config/pitlane
	AdminTokenPath string
}

// OSEnv is the real environment.
func OSEnv() Env {
	home, _ := os.UserHomeDir()
	return Env{Getenv: os.Getenv, Home: home, AdminTokenPath: AdminTokenPath}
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
// admin token) the local server with that token.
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
	if c.Server == "" && e.AdminTokenPath != "" {
		if b, err := os.ReadFile(e.AdminTokenPath); err == nil {
			c.Server, c.ServerSource = LocalServer, "admin-token"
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
