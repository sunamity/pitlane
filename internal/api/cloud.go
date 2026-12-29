package api

import (
	"fmt"
	"time"
)

// CloudConfig is an org's cloud overflow settings (cloud.config_get, cloud.config_put): the
// providers the server may start workers with when the queue backs up, and the rules for when.
// Durations are Go durations ("90s", "10m"); empty means the default.
type CloudConfig struct {
	// Enabled turns overflow on. Off, the server starts no worker and its workers take no new
	// job: each is deleted once the jobs it runs have ended, and then the provider's network.
	Enabled bool `json:"enabled"`
	// MaxWorkers caps the org's cloud workers at once, over all providers (default 2).
	MaxWorkers int `json:"max_workers,omitempty"`
	// ScaleUpWhenWaitExceeds makes a queued job an overflow job when no machine of the org's own
	// is predicted to start it before it has waited this long (the time it waited so far
	// counted), or none could run it (default 1h). Only
	// overflow jobs start workers; a worker that is up takes any queued job it can run, by
	// priority, however long that job waited.
	ScaleUpWhenWaitExceeds string `json:"scale_up_when_wait_exceeds,omitempty"`
	// Cooldown is the least time between two scale-ups (default 3m): a queue that bounces must
	// not create and delete workers over and over. MinLifetime is the least time a worker lives
	// once started (default 0: none).
	Cooldown    string `json:"cooldown,omitempty"`
	MinLifetime string `json:"min_lifetime,omitempty"`
	// Providers, tried by priority (lower first), then by the cost of the size the demand needs.
	Providers []CloudProvider `json:"providers"`
}

// CloudProvider is one provider account. The generic fields apply to every kind; the block named
// by Kind holds that kind's own settings.
type CloudProvider struct {
	Name     string `json:"name"` // unique in the org; a machine label of its workers
	Kind     string `json:"kind"` // "ubicloud"
	Priority int    `json:"priority,omitempty"`
	// MaxWorkers caps this provider's workers at once (default: the org's max_workers).
	// MaxCPUs caps the vCPUs of its workers together, e.g. the account's quota (0: no cap):
	// a worker that would pass it is not asked for, or a smaller size that fits is.
	MaxWorkers int `json:"max_workers,omitempty"`
	MaxCPUs    int `json:"max_cpus,omitempty"`
	// IdleTimeout: a worker with no job for this long is removed (default 1m). BootTimeout: a
	// worker that has not joined this long after it was started is removed (default 10m).
	IdleTimeout string `json:"idle_timeout,omitempty"`
	BootTimeout string `json:"boot_timeout,omitempty"`
	// Labels are machine labels of its workers, besides "cloud" and the provider's name: jobs
	// whose requires are all among them can run there.
	Labels []string `json:"labels,omitempty"`
	// WarmBoot lets new workers boot from a ready prepared disk of their jobs' project (off by
	// default, and when missing): off, every worker boots from the release image, while prepared
	// disks are still built, listed and deleted. Changing it affects only workers started later.
	WarmBoot bool `json:"warm_boot,omitempty"`
	// Sizes limits the sizes used (default: all the kind offers) and may set a size's cost per
	// hour (default: the kind's list price), which orders providers and sizes.
	Sizes []CloudSize `json:"sizes,omitempty"`
	// Credential is write-only: cloud.config_put takes it, and an empty one keeps the stored
	// credential; cloud.config_get never returns it, only CredentialSet.
	Credential    string `json:"credential,omitempty"`
	CredentialSet bool   `json:"credential_set"`

	Ubicloud *UbicloudConfig `json:"ubicloud,omitempty"`
}

// CloudSize is a worker size a provider offers: what one worker of it gives jobs, and what it
// costs.
type CloudSize struct {
	Name        string  `json:"name"`
	CPUs        float64 `json:"cpus,omitempty"`
	Memory      string  `json:"memory,omitempty"` // e.g. 32GiB
	CostPerHour float64 `json:"cost_per_hour,omitempty"`
	// Limits are class limits for workers of this size, class -> the most jobs of it running on
	// one at once (0: never). They stand in for the settings limits on such a worker, but a
	// class the settings hold (limit 0) stays held. A change applies to running workers too.
	Limits map[string]int `json:"limits,omitempty"`
}

// UbicloudConfig is a Ubicloud provider's own settings. The credential is a personal access token.
type UbicloudConfig struct {
	ProjectID string `json:"project_id"`           // pj...
	Location  string `json:"location,omitempty"`   // default eu-central-h1 (Germany)
	BootImage string `json:"boot_image,omitempty"` // stock image for baking and fallback, default ubuntu-noble
	// MachineImage is the name of the machine image the server bakes per release (default
	// pitlane-worker): workers boot from <name>@<release>, with Docker, pitlane and the base
	// image on disk. Bake: false never bakes; workers then install everything at boot.
	MachineImage string `json:"machine_image,omitempty"`
	Bake         *bool  `json:"bake,omitempty"`
	APIURL       string `json:"api_url,omitempty"` // default https://api.ubicloud.com; tests replace it
}

// Cloud worker states. A worker is recorded as creating before the provider is asked, so a VM
// is never started without a record.
const (
	WorkerCreating = "creating" // being created at the provider
	WorkerStarting = "starting" // created, not joined yet
	WorkerJoined   = "joined"   // its machine joined
	WorkerDraining = "draining" // takes no new jobs; removed once its jobs end
	WorkerGone     = "gone"     // removed (kept a while for its history)
)

// CloudWorker is a worker the server started.
type CloudWorker struct {
	Name     string `json:"name"` // also its machine's name
	Provider string `json:"provider"`
	Size     string `json:"size"`
	ID       string `json:"id,omitempty"`    // the provider's id
	Image    string `json:"image,omitempty"` // what it booted from: a baked image, or the stock one (slower)
	State    string `json:"state"`
	// Bake marks the VM of an image bake: it counts against the caps until it is gone, like a
	// worker. It never joins, but for a prepared disk's build (Warm): that one joins and runs
	// only its one pinned job (Job.Pin).
	Bake bool `json:"bake,omitempty"`
	// Warm is the project of a prepared disk (WarmSpec): the one a bake builds it for, or the
	// one whose disk a worker booted from (Image). "" for none.
	Warm   string `json:"warm,omitempty"`
	Reason string `json:"reason,omitempty"` // why it was started, drained or removed
	// LastError is why its last lookup or delete at the provider failed: a draining worker
	// with one still costs money; the loop retries each pass.
	LastError string `json:"last_error,omitempty"`
	// The budget it joins with, and its cost per hour.
	CPUs        float64 `json:"cpus"`
	Memory      int64   `json:"memory"`
	CostPerHour float64 `json:"cost_per_hour,omitempty"`

	CreatedAt    time.Time  `json:"created_at"`
	JoinedAt     *time.Time `json:"joined_at,omitempty"`
	FirstLeaseAt *time.Time `json:"first_lease_at,omitempty"`
	IdleSince    *time.Time `json:"idle_since,omitempty"`
	EndsAt       *time.Time `json:"ends_at,omitempty"` // the provider takes it back then (spot)
	GoneAt       *time.Time `json:"gone_at,omitempty"`
	// UnclearAt is when its create call answered without a clear yes or no (a timeout): the VM
	// may still appear for a while after.
	UnclearAt *time.Time `json:"unclear_at,omitempty"`
	// BootS is seconds from its creation to its join, FirstLeaseS to its first job.
	BootS       float64 `json:"boot_s,omitempty"`
	FirstLeaseS float64 `json:"first_lease_s,omitempty"`
	// Jobs are the queued jobs it was started for; WaitS the longest they would have waited for
	// the org's own machines (0: none of those could run them).
	Jobs  []string `json:"jobs,omitempty"`
	WaitS float64  `json:"wait_s,omitempty"`
	// RemoveAt (cloud.status only) is when the loop removes it if nothing changes: at its
	// boot_timeout while it has not joined, at its idle_timeout while it is idle.
	RemoveAt *time.Time `json:"remove_at,omitempty"`
	// HeldUntil (cloud.status only): the provider never confirmed its VM (its create had no
	// clear answer, or the server restarted during it). Until then a VM may still appear, so
	// the worker keeps its slot in the caps, and it is only taken for gone after.
	HeldUntil *time.Time `json:"held_until,omitempty"`
}

// CloudStatus is cloud.status: the workers (live ones, then recently gone), each provider's bake
// state, and what the control loop decided last.
type CloudStatus struct {
	Enabled bool `json:"enabled"`
	// WaitExceeds and MaxWorkers are the config's, defaults applied.
	WaitExceeds string        `json:"wait_exceeds"`
	MaxWorkers  int           `json:"max_workers"`
	Workers     []CloudWorker `json:"workers"`
	// Removed counts the workers gone in the last 7 days and RemovedCost adds up what they cost
	// (list price), also those that removed= left out of Workers.
	Removed     int              `json:"removed,omitempty"`
	RemovedCost float64          `json:"removed_cost,omitempty"`
	Providers   []ProviderStatus `json:"providers"`
	// Decision is the loop's last answer in words, e.g. "3 jobs need 6 cpus / 12GiB: starting
	// standard-8 on ubicloud" or "1 job waits; the org's machines start it before it has waited scale_up_when_wait_exceeds (1h0m0s)".
	Decision  string     `json:"decision,omitempty"`
	DecidedAt *time.Time `json:"decided_at,omitempty"`
	BootS     float64    `json:"boot_median_s,omitempty"` // the median creation-to-join time of the latest workers
	LastError string     `json:"last_error,omitempty"`
	Notes     []string   `json:"notes,omitempty"` // config problems, e.g. no credential
	// Actions is what the loop last deleted at the providers and why (oldest first, at most 20,
	// since the server started): workers past their timeouts, orphan VMs, the network once off.
	Actions []CloudAction `json:"actions,omitempty"`
}

// CloudAction is one thing the cloud loop did at a provider.
type CloudAction struct {
	At   time.Time `json:"at"`
	Text string    `json:"text"`
}

// DefaultWaitExceeds is scale_up_when_wait_exceeds by default.
const DefaultWaitExceeds = time.Hour

// WaitExceeds is scale_up_when_wait_exceeds, parsed, its default applied.
func (c CloudConfig) WaitExceeds() (time.Duration, error) {
	if c.ScaleUpWhenWaitExceeds == "" {
		return DefaultWaitExceeds, nil
	}
	d, err := ParseDuration(c.ScaleUpWhenWaitExceeds)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("scale_up_when_wait_exceeds %q: want a positive duration like 1h", c.ScaleUpWhenWaitExceeds)
	}
	return d, nil
}

// ProviderStatus is one provider in cloud.status.
type ProviderStatus struct {
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	Region        string `json:"region,omitempty"`
	CredentialSet bool   `json:"credential_set"`
	IdleTimeout   string `json:"idle_timeout"` // defaults applied
	Workers       int    `json:"workers"`
	// CPUs are its live workers' vCPUs together; MaxCPUs its max_cpus (0: no cap).
	CPUs    float64 `json:"cpus,omitempty"`
	MaxCPUs int     `json:"max_cpus,omitempty"`
	// Sizes are the sizes its workers may have (its sizes setting, else all its kind offers),
	// Offered all its kind offers; smallest first, memory as jobs get it.
	Sizes   []CloudSize `json:"sizes,omitempty"`
	Offered []CloudSize `json:"offered,omitempty"`
	// Image is the baked image workers boot from now ("" while none is ready); Bake says what
	// baking does: "", "baking <release> since <time>", or "bake of <release> failed <time>",
	// with the provider's answer in BakeError.
	Image     string `json:"image,omitempty"`
	Bake      string `json:"bake,omitempty"`
	BakeError string `json:"bake_error,omitempty"`
	// Warm are the prepared disks of the projects with a warm block, and of those built here.
	Warm []WarmDisk `json:"warm,omitempty"`
	// WarmBoot is its warm_boot: whether new workers boot from a ready version of Warm.
	WarmBoot     bool       `json:"warm_boot"`
	BackoffUntil *time.Time `json:"backoff_until,omitempty"` // after failures to start a worker
	LastError    string     `json:"last_error,omitempty"`
}

// CloudBakeRequest is cloud.bake: bake the provider's machine image for this server's release now.
type CloudBakeRequest struct {
	Provider string `json:"provider"`
}

// CloudWarmRequest is cloud.warm_build (build the project's prepared disk, WarmSpec, at the
// provider from its release image) and cloud.warm_delete (delete every version of that disk).
type CloudWarmRequest struct {
	Provider string `json:"provider"`
	Project  string `json:"project"`
}

// WarmDisk is a project's prepared disk at a provider (ProviderStatus.Warm): its versions as last
// listed, and its build running or failed in this server, like ProviderStatus.Bake.
type WarmDisk struct {
	Project  string            `json:"project"`
	Versions []WarmDiskVersion `json:"versions"`
	// ListedAt is when the versions were listed (nil: not yet).
	ListedAt   *time.Time `json:"listed_at,omitempty"`
	Build      string     `json:"build,omitempty"` // "building <commit> since <time>", or "build of <commit> failed <time>"
	BuildError string     `json:"build_error,omitempty"`
	ListError  string     `json:"list_error,omitempty"` // why the last listing of its versions failed
}

// WarmDiskVersion is one version of a prepared disk.
type WarmDiskVersion struct {
	Version string `json:"version"`
	Ready   bool   `json:"ready"`
	MiB     int64  `json:"mib,omitempty"`    // the stored size the provider bills, 0 while unknown
	Commit  string `json:"commit,omitempty"` // the 12-hex prefix it was built at
}

// CloudRemoveRequest is cloud.worker_remove.
type CloudRemoveRequest struct {
	Name string `json:"name"`
	// Force deletes it even while it runs jobs (they are requeued). Without it a busy worker is
	// drained and deleted once its jobs end.
	Force bool `json:"force,omitempty"`
}

// JoinCodePrefix starts every one-time join code (machine invites and cloud workers' codes).
const JoinCodePrefix = "plj_"

// BootImage says what a worker booted from: "prepared PROJECT" (that project's prepared disk),
// "release" (the release image) or "stock" (the kind's own image: it installs at boot); "" for a
// bake's VM.
func (w CloudWorker) BootImage() string {
	switch {
	case w.Bake:
		return ""
	case w.Warm != "":
		return "prepared " + w.Warm
	case w.Image != "":
		return "release"
	}
	return "stock"
}

// Kind says what a cloud VM is for: "worker", or "bake" for an image bake (paid time too).
func (w CloudWorker) Kind() string {
	if w.Bake {
		return "bake"
	}
	return "worker"
}
