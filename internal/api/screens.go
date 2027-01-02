package api

import "time"

// Screens: screenshots of a project's routes and stories, taken by a machine that keeps warm
// copies of the project (slots) with its dev server running, so a small patch is on screen in
// seconds. A project opts in with the `screens:` block of its spec; a machine with
// screens_slots in its agent config takes the work (docs/screens.md).

// ScreensSpec is a project's screens block (ProjectSpec.Screens). Every command runs in web_dir of
// a slot's checkout on the screens machine, as that machine's screens user.
type ScreensSpec struct {
	// WebDir is where the commands run, relative to the repository root (default ".").
	WebDir string `json:"web_dir,omitempty" yaml:"web_dir,omitempty"`
	// DevCmd starts the dev server that stays up in each slot; {port} is the port it must listen
	// on, on 127.0.0.1. Required.
	DevCmd string `json:"dev_cmd" yaml:"dev_cmd"`
	// StorybookCmd starts a story server the same way, only once a story is asked for. Optional.
	StorybookCmd string `json:"storybook_cmd,omitempty" yaml:"storybook_cmd,omitempty"`
	// HealthPath is fetched until it answers below 500 before the server counts as up (default "/").
	HealthPath string `json:"health_path,omitempty" yaml:"health_path,omitempty"`
	// AuthSeed is a path each capture opens first, in its own fresh browser context, so the app
	// can set the cookies a signed-in page needs. Optional.
	AuthSeed string `json:"auth_seed,omitempty" yaml:"auth_seed,omitempty"`
	// InstallCmd installs dependencies: when a slot is made, and whenever a file of InstallOn
	// differs from what the slot last installed (the dev server then restarts). Optional.
	InstallCmd string `json:"install_cmd,omitempty" yaml:"install_cmd,omitempty"`
	// InstallOn lists repository-relative files whose content decides a reinstall. Default:
	// package.json and the usual lockfiles, at the root and in web_dir.
	InstallOn []string `json:"install_on,omitempty" yaml:"install_on,omitempty"`
	// Env is set on the dev and story servers in every mode.
	Env map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
	// FixtureEnv is added in fixtures mode (the app answers from fixtures, no database).
	FixtureEnv map[string]string `json:"fixture_env,omitempty" yaml:"fixture_env,omitempty"`
	// DBTemplate is the database db mode copies for each run (CREATE DATABASE ... TEMPLATE) on the
	// screens machine's Postgres. Without it a project has fixtures mode only.
	DBTemplate string `json:"db_template,omitempty" yaml:"db_template,omitempty"`
	// DBPaths are globs (** for any directories) of repository paths: mode auto picks db when the
	// patch touches one, fixtures otherwise.
	DBPaths []string `json:"db_paths,omitempty" yaml:"db_paths,omitempty"`
	// Headers are sent with every request of a capture; values may use {state}, {theme} and
	// {db}. A header using {db} is sent in db mode only. Default: X-Pitlane-Screen-State,
	// X-Pitlane-Screen-Theme and X-Pitlane-Screen-Db.
	Headers map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	// Query adds URL parameters to each captured page, with the same placeholders. Optional.
	Query map[string]string `json:"query,omitempty" yaml:"query,omitempty"`
	// StoryPath is a story's page on the story server; {story} is its id. Default
	// /iframe.html?id={story}&viewMode=story.
	StoryPath string `json:"story_path,omitempty" yaml:"story_path,omitempty"`
	// WaitFor is a CSS selector a route must show before it is captured. Default: the page has
	// loaded, its fonts are ready and no request has been open for a moment. Routes only: a
	// story is ready when Storybook has rendered it.
	WaitFor string `json:"wait_for,omitempty" yaml:"wait_for,omitempty"`
	// ReadySelector is a CSS selector that must match an element before a route is captured
	// (e.g. the app's loaded sidebar). Optional; wait_for works the same way. Routes only.
	ReadySelector string `json:"ready_selector,omitempty" yaml:"ready_selector,omitempty"`
	// LoadingSelector matches what a route shows while it still loads; no visible element may
	// match it when the page is captured (routes only: a story may show a loading state). It replaces the built-in markers
	// (screens.DefaultLoadingSelector: aria-busy, data-loading, animate-pulse skeletons,
	// indeterminate progress bars).
	LoadingSelector string `json:"loading_selector,omitempty" yaml:"loading_selector,omitempty"`
	// ReadyTimeoutMs is how long a page may take to become ready (default 15000, at most
	// 60000). A page not ready by then is opened again once; still not ready, its picture fails.
	ReadyTimeoutMs int `json:"ready_timeout_ms,omitempty" yaml:"ready_timeout_ms,omitempty"`
	// PrimeRoutes are opened on each slot after its dev server starts, so their modules are
	// compiled before a capture needs them. The routes captured lately on the machine are
	// primed too. Optional.
	PrimeRoutes []string `json:"prime_routes,omitempty" yaml:"prime_routes,omitempty"`
	// SettleMs is how long a slot waits after writing a patch, for the dev server's file
	// watcher to see it (default 200, at most 5000).
	SettleMs int `json:"settle_ms,omitempty" yaml:"settle_ms,omitempty"`
}

// Screen target kinds, modes, themes and devices.
const (
	ScreenRoute = "route"
	ScreenStory = "story"

	ScreensAuto     = "auto"
	ScreensFixtures = "fixtures"
	ScreensDB       = "db"

	ThemeLight = "light"
	ThemeDark  = "dark"

	DeviceDesktop = "desktop"
	DeviceMobile  = "mobile"
)

// ScreenDevices are the viewports of the devices a target may name.
var ScreenDevices = map[string]Viewport{
	DeviceDesktop: {Width: 1440, Height: 960},
	DeviceMobile:  {Width: 390, Height: 844},
}

// Viewport is a capture's size in CSS pixels.
type Viewport struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// ScreenTarget is one screenshot to take.
type ScreenTarget struct {
	Kind     string    `json:"kind"`               // route or story
	Path     string    `json:"path"`               // a route's path (with query) or a story's id
	State    string    `json:"state"`              // the app's data state, e.g. default, empty, error
	Theme    string    `json:"theme"`              // light or dark
	Device   string    `json:"device"`             // desktop or mobile
	Viewport *Viewport `json:"viewport,omitempty"` // default: the device's
	// ClosureHash is the sha256 of every file the target is built from, as the caller knows it:
	// the cache then keys on it instead of the base commit and patch.
	ClosureHash string `json:"closure_hash,omitempty"`
}

// ScreensRequest is screens.capture's body.
type ScreensRequest struct {
	Project    string `json:"project"`
	BaseCommit string `json:"base_commit"` // a full commit the server has (git.negotiate + git.upload)
	// Patch is the change on top of base_commit: a unified git diff (binary hunks included),
	// plain, or gzip then base64. Empty: the base commit as it is.
	Patch   string         `json:"patch,omitempty"`
	Targets []ScreenTarget `json:"targets"`
	Mode    string         `json:"mode,omitempty"` // auto (default), fixtures or db
	// BaselineRef names what to compare with (e.g. origin/main), as shown; BaselineCommit is
	// that ref's commit, which the server must have. Without a commit nothing is compared.
	BaselineRef    string `json:"baseline_ref,omitempty"`
	BaselineCommit string `json:"baseline_commit,omitempty"`
	NoCache        bool   `json:"no_cache,omitempty"`
	// Flow is JavaScript run in each page after it loaded and before the capture, as the body of
	// an async function (await works; document and window are the page's). Optional.
	Flow string `json:"flow,omitempty"`
	// WaitS bounds the wait for a machine's answer (default 120, at most 600).
	WaitS int `json:"wait_s,omitempty"`
}

// ScreensResult is screens.capture's answer.
type ScreensResult struct {
	RunID     string        `json:"run_id"`
	Commit    string        `json:"commit"`
	ModeUsed  string        `json:"mode_used"`
	Worker    string        `json:"worker"` // the machine that captured; "" when every screen came from the cache
	ElapsedMs int64         `json:"elapsed_ms"`
	TimingsMs ScreenTimings `json:"timings_ms"`
	Screens   []Screen      `json:"screens"`
	// QueuePosition is how many runs of the project were ahead of this one (running or queued)
	// when it was queued; WaitEstimateMs the wait that suggested; QueuedMs how long it waited
	// until a machine took it. 0 for an answer from the cache.
	QueuePosition  int   `json:"queue_position"`
	WaitEstimateMs int64 `json:"wait_estimate_ms"`
	QueuedMs       int64 `json:"queued_ms"`
}

// ScreensQueue is a project's screens queue now: what a new capture would wait for.
type ScreensQueue struct {
	Project string `json:"project"`
	// Slots: ready slots of the project on online screens machines.
	Slots   int `json:"slots"`
	Running int `json:"running"`
	Queued  int `json:"queued"`
	// AvgRunMs: the recent average run of the project (a guess until some ran).
	AvgRunMs int64 `json:"avg_run_ms"`
	// WaitEstimateMs: how long a capture queued now would wait before a slot takes it.
	WaitEstimateMs int64 `json:"wait_estimate_ms"`
}

// ScreenTimings splits a run's time, in ms. patch_sync: bringing a slot to the base commit and
// applying the patch; compile: until each page had loaded (the dev server transforming what
// changed); data_setup: the run's database; capture: the screenshots; diff_and_upload: the
// baseline comparison and storing the pictures.
type ScreenTimings struct {
	PatchSync     int64 `json:"patch_sync"`
	Compile       int64 `json:"compile"`
	DataSetup     int64 `json:"data_setup"`
	Capture       int64 `json:"capture"`
	DiffAndUpload int64 `json:"diff_and_upload"`
}

// Screen is one captured target.
type Screen struct {
	Kind        string   `json:"kind"`
	Path        string   `json:"path"`
	State       string   `json:"state"`
	Theme       string   `json:"theme"`
	Device      string   `json:"device"`
	Cached      bool     `json:"cached"`
	CacheKey    string   `json:"cache_key"`
	ArtifactURL string   `json:"artifact_url,omitempty"`
	ArtifactID  string   `json:"artifact_id,omitempty"`
	Width       int      `json:"width,omitempty"`  // of the PNG, in device pixels
	Height      int      `json:"height,omitempty"` // of the PNG
	DiffPct     *float64 `json:"diff_pct"`         // percent of pixels that differ from the baseline; null without one
	// DiffArtifactURL shows what changed (only when something did); BaselineArtifactURL is the
	// baseline's picture.
	DiffArtifactURL     string  `json:"diff_artifact_url,omitempty"`
	BaselineArtifactURL string  `json:"baseline_artifact_url,omitempty"`
	Error               *string `json:"error"`
}

// ScreenArtifact is a stored screenshot (artifacts.get serves its PNG).
type ScreenArtifact struct {
	ID        string    `json:"id"` // art_...
	Project   string    `json:"project"`
	Width     int       `json:"width"`
	Height    int       `json:"height"`
	Size      int64     `json:"size"`
	SHA256    string    `json:"sha256"`
	CreatedAt time.Time `json:"created_at"`
}

// Machine protocol of screens.

// ScreensLeaseRequest is a screens machine's long poll for work.
type ScreensLeaseRequest struct {
	Slots  int   `json:"slots"`   // slots this machine keeps per project
	WaitMs int64 `json:"wait_ms"` // <= 60000
	// Free: how many more runs the machine takes now. 0 makes the poll a heartbeat: the server
	// hands it nothing, and keeps counting the machine and its runs as alive.
	Free int `json:"free"`
	// Running: the ids of the runs the machine has now (each one's heartbeat).
	Running []string `json:"running,omitempty"`
	// Warm lists the projects with a slot ready now (warm and idle or busy), with the commit
	// each ready slot has; the server sends work where a slot is warm.
	Warm []ScreensWarm `json:"warm,omitempty"`
	// Postgres: the machine can run db mode.
	Postgres bool `json:"postgres,omitempty"`
}

// ScreensWarm is one project a machine keeps warm.
type ScreensWarm struct {
	Project string `json:"project"`
	Ready   int    `json:"ready"` // slots up (dev server answering)
	Busy    int    `json:"busy"`  // of them capturing now
}

// ScreensWork is a run handed to a screens machine (204 instead: nothing before wait_ms).
type ScreensWork struct {
	RunID      string      `json:"run_id"`
	Project    string      `json:"project"`
	Version    int         `json:"version"` // the project's spec version
	Spec       ScreensSpec `json:"spec"`
	BaseCommit string      `json:"base_commit"`
	// BaselineCommit is where the targets marked baseline are captured, without the patch.
	BaselineCommit string `json:"baseline_commit,omitempty"`
	// Patch is the plain unified diff (decoded by the server).
	Patch string `json:"patch,omitempty"`
	Mode  string `json:"mode"` // fixtures or db (the server resolved auto)
	// Targets to capture, each with its index in the run (Screen i of machine.screens_put).
	Targets []WorkTarget `json:"targets"`
	Flow    string       `json:"flow,omitempty"`
	// WarmOnly: bring a slot up at base_commit and capture nothing (the project had no warm slot).
	WarmOnly   bool  `json:"warm_only,omitempty"`
	DeadlineMs int64 `json:"deadline_ms"` // how long the server waits for the report
}

// WorkTarget is a target with its viewport resolved and its index in the run. Baseline: capture
// it at the baseline commit without the patch (the patch's picture has its own index).
type WorkTarget struct {
	Index    int      `json:"index"`
	Kind     string   `json:"kind"`
	Path     string   `json:"path"`
	State    string   `json:"state"`
	Theme    string   `json:"theme"`
	Device   string   `json:"device"`
	Viewport Viewport `json:"viewport"`
	Baseline bool     `json:"baseline,omitempty"`
}

// ScreensReport finishes a screens run: the pictures were uploaded (machine.screens_put) before.
type ScreensReport struct {
	Timings ScreenTimings     `json:"timings_ms"`
	Errors  map[string]string `json:"errors,omitempty"` // target index (decimal) -> why it has no picture
	Error   string            `json:"error,omitempty"`  // the whole run failed (no slot, patch did not apply)
}
