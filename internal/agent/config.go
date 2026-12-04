package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
	"gopkg.in/yaml.v3"
)

// DefaultHelperImage holds git and the linux pitlane binary; it fills mirror and workspace volumes.
const DefaultHelperImage = "ghcr.io/sunamity/pitlane-base:latest"

// Config is the machine agent's file (default ~/.config/pitlane/agent.yaml), written by
// `pitlane machine join`.
type Config struct {
	Server      string     `yaml:"server"`                 // server base URL
	Token       string     `yaml:"token"`                  // machine token from machines.join
	Name        string     `yaml:"name"`                   // machine name (unique per server)
	Budget      api.Budget `yaml:"budget"`                 // {cpus, memory} this machine lends to jobs
	Labels      []string   `yaml:"labels,omitempty"`       // extra labels; linux and the arch are added
	HelperImage string     `yaml:"helper_image,omitempty"` // default DefaultHelperImage
	DockerHost  string     `yaml:"docker_host,omitempty"`  // unix:///path or tcp://; default discovered
	WorkDir     string     `yaml:"work_dir,omitempty"`     // default ~/.pitlane/agent
}

// DefaultConfigPath is ~/.config/pitlane/agent.yaml.
func DefaultConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "agent.yaml"
	}
	return filepath.Join(home, ".config", "pitlane", "agent.yaml")
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// LoadConfig reads a config file and applies defaults. It does not validate (so `pitlane doctor`
// can inspect a partial config); New and Main call Validate.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(expandHome(path))
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.applyDefaults()
	return &c, nil
}

func (c *Config) applyDefaults() {
	c.Server = strings.TrimRight(c.Server, "/")
	if c.HelperImage == "" {
		c.HelperImage = DefaultHelperImage
	}
	if c.WorkDir == "" {
		c.WorkDir = "~/.pitlane/agent"
	}
	c.WorkDir = expandHome(c.WorkDir)
}

// Validate checks the fields the agent cannot run without.
func (c *Config) Validate() error {
	var errs []error
	if c.Server == "" {
		errs = append(errs, errors.New("server is required"))
	}
	if c.Token == "" {
		errs = append(errs, errors.New("token is required"))
	}
	if c.Name == "" {
		errs = append(errs, errors.New("name is required"))
	}
	if c.Budget.CPUs <= 0 {
		errs = append(errs, errors.New("budget.cpus must be > 0"))
	}
	if m, err := api.ParseSize(c.Budget.Memory); err != nil || m <= 0 {
		errs = append(errs, fmt.Errorf("budget.memory must be a size like 8GiB, got %q", c.Budget.Memory))
	}
	return errors.Join(errs...)
}

// Save writes the config with mode 0600 (it holds the machine token), creating the directory.
func (c *Config) Save(path string) error {
	path = expandHome(path)
	b, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".agent-*.yaml")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
