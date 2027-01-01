package agent

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/tlspin"
	"gopkg.in/yaml.v3"
)

// Config is the machine agent's file (default ~/.config/pitlane/agent.yaml), written by
// `pitlane machine join`.
type Config struct {
	Server string `yaml:"server"` // server base URL
	// ServerPin is the pin of the server's TLS key (sha256//<base64>) for an https server with
	// a self-signed certificate: the agent then talks only to the server holding that key.
	ServerPin string     `yaml:"server_pin,omitempty"`
	Token     string     `yaml:"token"`            // machine token from machines.join
	Name      string     `yaml:"name"`             // machine name (unique per server)
	Budget    api.Budget `yaml:"budget"`           // {cpus, memory, jobs?} this machine lends to jobs
	Labels    []string   `yaml:"labels,omitempty"` // extra labels; linux and the arch are added
	// HelperImage fills mirror and workspace volumes, and is the base image builds get as
	// PITLANE_BASE. Default DefaultHelperImage(), loaded from the server.
	HelperImage string `yaml:"helper_image,omitempty"`
	DockerHost  string `yaml:"docker_host,omitempty"` // unix:///path or tcp://; default discovered
	WorkDir     string `yaml:"work_dir,omitempty"`    // default ~/.pitlane/agent
	// InstallID is this install's random id, generated at join (or on first start). Everything
	// the agent creates is labelled dev.pitlane.install=<id>, and it only ever lists or removes
	// objects carrying both its name and this id, so two installs that share a name and a
	// container runtime never touch each other's containers or volumes.
	InstallID string `yaml:"install_id,omitempty"`
	// PidsLimit caps the processes of every job, service and helper container. Default 4096.
	PidsLimit int64 `yaml:"pids_limit,omitempty"`
	// VolumeRetention: mirror and cache volumes unused for this long are removed ("14d", "336h";
	// "0" keeps them). Default 14d.
	VolumeRetention string `yaml:"volume_retention,omitempty"`
	// CgroupParent puts every container the agent creates (job, service, helper) under this
	// parent cgroup, e.g. pitlane.slice. Give that cgroup a memory limit equal to the machine's
	// budget (operations.md) and the jobs together can never take more, whatever each one does
	// between heartbeats. Default: none (the runtime's default parent).
	CgroupParent string `yaml:"cgroup_parent,omitempty"`
	// AllowUnboundedBuilds lets a Linux machine without cgroup_parent build project images.
	// Image builds run in the runtime's classic builder, which takes no pids limit, capability
	// drop or no-new-privileges; cgroup_parent (a slice with TasksMax= and MemoryMax=) is what
	// bounds them. Without either, the machine loads images others build. Logged at start.
	AllowUnboundedBuilds bool `yaml:"allow_unbounded_builds,omitempty"`
	// AvailabilityFile is the owner's pause and schedule (availability.yaml, written by
	// `pitlane availability`). Default: availability.yaml next to this config.
	AvailabilityFile string `yaml:"availability_file,omitempty"`
	// Screens (docs/screens.md): ScreensSlots > 0 makes this machine take screens.capture runs,
	// with that many warm slots per project. Off by default. Slots run the project's dev server
	// and install command on this host as the agent's user, outside containers: enable it only
	// on a machine meant for it, never on one that holds other work's secrets.
	ScreensSlots int `yaml:"screens_slots,omitempty"`
	// ScreensChrome is the headless browser (default: chrome-headless-shell, Chromium or Chrome
	// found on PATH or in Playwright's cache).
	ScreensChrome string `yaml:"screens_chrome,omitempty"`
	// ScreensTabs is how many pages it captures at once (default 4).
	ScreensTabs int `yaml:"screens_tabs,omitempty"`
	// ScreensPostgres is the DSN of the Postgres db mode copies its template on (psql must be
	// installed); without it this machine does fixtures mode only.
	ScreensPostgres string `yaml:"screens_postgres,omitempty"`
	// ScreensEnv is added to the environment of the slots' commands (e.g. PATH with node or bun).
	ScreensEnv map[string]string `yaml:"screens_env,omitempty"`
}

// Defaults for the optional config fields.
const (
	DefaultPidsLimit       = 4096
	DefaultVolumeRetention = "14d"
)

// NewInstallID returns a random install id (16 hex characters).
func NewInstallID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// volumeRetention parses VolumeRetention (0 = keep forever).
func (c *Config) volumeRetention() time.Duration {
	d, err := api.ParseDuration(c.VolumeRetention)
	if err != nil || d < 0 {
		return 14 * 24 * time.Hour
	}
	return d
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
	c, err := ReadConfig(path)
	if err != nil {
		return nil, err
	}
	c.applyDefaults()
	return c, nil
}

// ReadConfig reads a config file as written, without defaults, for changing and saving it.
func ReadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(expandHome(path))
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	c.Server = strings.TrimRight(c.Server, "/")
	if c.HelperImage == "" {
		c.HelperImage = DefaultHelperImage()
	}
	if c.WorkDir == "" {
		c.WorkDir = "~/.pitlane/agent"
	}
	if c.PidsLimit == 0 {
		c.PidsLimit = DefaultPidsLimit
	}
	if c.VolumeRetention == "" {
		c.VolumeRetention = DefaultVolumeRetention
	}
	c.WorkDir = expandHome(c.WorkDir)
}

// EnsureInstallID gives the config file at path an install_id if it has none (configs written
// before install ids existed), leaving every other field as written. It returns the id.
func EnsureInstallID(path string) (string, error) {
	raw, err := ReadConfig(path)
	if err != nil {
		return "", err
	}
	if raw.InstallID != "" {
		return raw.InstallID, nil
	}
	raw.InstallID = NewInstallID()
	return raw.InstallID, raw.Save(path)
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
	if c.ServerPin != "" {
		if err := tlspin.Valid(c.ServerPin); err != nil {
			errs = append(errs, err)
		}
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
	if c.Budget.Jobs < 0 {
		errs = append(errs, errors.New("budget.jobs must be >= 0"))
	}
	if c.PidsLimit < 0 {
		errs = append(errs, fmt.Errorf("pids_limit must be > 0, got %d", c.PidsLimit))
	}
	if c.ScreensSlots < 0 || c.ScreensSlots > 16 {
		errs = append(errs, fmt.Errorf("screens_slots must be between 0 (off) and 16, got %d", c.ScreensSlots))
	}
	if c.ScreensTabs < 0 || c.ScreensTabs > 32 {
		errs = append(errs, fmt.Errorf("screens_tabs must be between 0 (default 4) and 32, got %d", c.ScreensTabs))
	}
	if c.VolumeRetention != "" {
		if d, err := api.ParseDuration(c.VolumeRetention); err != nil || d < 0 {
			errs = append(errs, fmt.Errorf("volume_retention must be a duration like 14d or 0, got %q", c.VolumeRetention))
		}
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
