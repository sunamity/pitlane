// Package cli implements the `pitlane` command: thin commands over the API client, plus the
// entry points of the server, machine agent, helper and MCP server built into the same binary.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/sunamity/pitlane/internal/agent"
	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
	"github.com/sunamity/pitlane/internal/helper"
	"github.com/sunamity/pitlane/internal/mcp"
	"github.com/sunamity/pitlane/internal/server"
	"github.com/sunamity/pitlane/internal/tlspin"
)

// Version is set at build time: -ldflags "-X github.com/sunamity/pitlane/internal/cli.Version=v0.1.0".
var Version = "dev"

// The agent reports this binary's version and runs the base image of the same release
// (pitlane-base:<version>), which the linker sets only here.
func init() { agent.Version = Version }

// ReleaseRepo is the GitHub repository (owner/name) whose releases carry the binaries and
// install.sh, set at build time like Version (the release workflow passes its own repository).
// `pitlane release fetch` and the server's invites use it unless configured otherwise.
var ReleaseRepo = ""

// Process exit codes (see `pitlane help exit-codes`).
const (
	ExitOK           = 0
	ExitFailed       = 1        // a job failed without an exit code, or doctor checks failed
	ExitUsage        = 2        // bad usage, or a server/client error (and job state error)
	ExitDeclined     = 3        // not taken: declined or withdrawn
	ExitLost         = 4        // the job was lost (lease expired too often)
	ExitApprovalGone = ExitLost // the approval `approvals --wait` waited on was deleted (retention)
	ExitCancelled    = 130      // cancelled, or interrupted by SIGINT/SIGTERM
)

// App holds everything a command touches outside the process, so tests can replace it.
type App struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Env            client.Env
	Getwd          func() (string, error)
	Executable     func() (string, error)
	GOOS           string
	UID            int
	Hostname       func() (string, error)
	// System runs a host command (launchctl, systemctl, docker, tailscale) and returns its output.
	System   func(ctx context.Context, name string, args ...string) ([]byte, error)
	LookPath func(string) (string, error)
	// SystemUnitDir is where root installs the systemd unit (/etc/systemd/system).
	SystemUnitDir string
	// CgroupRoot is where doctor reads cgroup_parent's pids.max (default /sys/fs/cgroup).
	CgroupRoot string
	// DockerSockets overrides the default container runtime sockets doctor tries.
	DockerSockets []string
	// EnsureImage makes sure the helper image ref is present on the Docker daemon at host (""
	// = discover) the way the agent does (agent.BaseLoader: loaded from server's downloads,
	// built for a development build, else pulled), and says how.
	EnsureImage func(ctx context.Context, host, server, pin, ref string) (how string, err error)
	// ReleaseKey is the public key release signatures must verify with (default
	// build.ReleaseSigningKey).
	ReleaseKey string
	// ImageAccess reports whether the helper image ref is present on the Docker daemon at host
	// ("present"), and if it is not, how the agent would get it, without getting it; an error
	// when it could not.
	ImageAccess func(ctx context.Context, host, server, pin, ref string) (string, error)

	RaceInterval time.Duration // --race-cmd period (2s)
	QueuedPoll   time.Duration // log long-poll while queued (2s)
	RunningPoll  time.Duration // log long-poll while running (30s)
	RetryDelay   time.Duration // after a transient server error (1s)
	RetryMax     int           // consecutive transient errors before giving up
	// Sleep waits out a rate limit (issue import linear); nil: a real wait.
	Sleep func(ctx context.Context, d time.Duration) error

	ServerMain, AgentMain, HelperMain func(ctx context.Context, args []string) error
}

// NewApp returns an App wired to the real process environment.
func NewApp() *App {
	return &App{
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
		Env: client.OSEnv(), Getwd: os.Getwd, Executable: os.Executable,
		GOOS: runtime.GOOS, UID: os.Getuid(), Hostname: os.Hostname,
		System: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).CombinedOutput()
		},
		LookPath: exec.LookPath, SystemUnitDir: "/etc/systemd/system",
		RaceInterval: 2 * time.Second, QueuedPoll: 2 * time.Second, RunningPoll: 30 * time.Second,
		RetryDelay: time.Second, RetryMax: 120,
		EnsureImage: ensureImage, ImageAccess: imageAccess,
		ServerMain: func(ctx context.Context, args []string) error {
			return server.Main(ctx, args, server.Build{Version: Version, ReleaseRepo: ReleaseRepo})
		},
		AgentMain: agent.Main, HelperMain: helper.Main,
	}
}

// Main is the process entry point: it returns the exit code. SIGINT/SIGTERM cancel ctx.
func Main(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return NewApp().Run(ctx, args)
}

type command struct {
	name    string
	summary string
	run     func(a *App, ctx context.Context, args []string) int
}

func commands() []command {
	return []command{
		{"run", "Snapshot the work tree, run a command or scope remotely, stream the log, exit with its code", (*App).cmdRun},
		{"submit", "Submit a job with hand-off controls (if-idle, claim timeout, race, result file)", (*App).cmdSubmit},
		{"wait", "Wait for a job; exit with its result", (*App).cmdWait},
		{"logs", "Print a job's log (-f to follow)", (*App).cmdLogs},
		{"jobs", "List jobs", (*App).cmdJobs},
		{"groups", "List sharded runs, each with its shards", (*App).cmdGroups},
		{"retry", "Run a finished job again, or the shards of a sharded run that did not pass (--shard N: one)", (*App).cmdRetry},
		{"job", "Show one job", (*App).cmdJob},
		{"cancel", "Cancel a job, or every job matching labels", (*App).cmdCancel},
		{"withdraw", "Take back a queued hand-off job", (*App).cmdWithdraw},
		{"prioritize", "Move a queued job to the front", (*App).cmdPrioritize},
		{"outputs", "Download a job's output files", (*App).cmdOutputs},
		{"machines", "List machines", (*App).cmdMachines},
		{"machine", "invite | join | leave | drain | pause | resume | budget | remove", (*App).cmdMachine},
		{"projects", "List projects", (*App).cmdProjects},
		{"project", "get | apply | history | rollback", (*App).cmdProject},
		{"settings", "Show or change server settings (settings set ...)", (*App).cmdSettings},
		{"tokens", "List API tokens", (*App).cmdTokens},
		{"token", "create | revoke", (*App).cmdToken},
		{"events", "List or follow (-f) the event stream", (*App).cmdEvents},
		{"usage", "Metered usage", (*App).cmdUsage},
		{"availability", "On a machine: its owner's pause and weekly schedule (status | pause [--finish] | resume | schedule SPEC)", (*App).cmdAvailability},
		{"savings", "Hosted-runner equivalent cost of the runs, less what the machines cost (savings config | machine | rate)", (*App).cmdSavings},
		{"cloud", "Overflow workers at cloud providers (cloud config | credential | bake | remove)", (*App).cmdCloud},
		{"profiles", "Learned usage per scope against the declared cost", (*App).cmdProfiles},
		{"caches", "Synced caches the server holds, per project: entries, size, last used", (*App).cmdCaches},
		{"snapshots", "Snapshot caches the server holds, per project and platform (snapshots delete to remove entries)", (*App).cmdSnapshots},
		{"images", "Images built from project repositories (images delete KEY to remove one)", (*App).cmdImages},
		{"agents", "Agent sessions and their recent jobs", (*App).cmdAgents},
		{"work", "Pull requests and branches by stage, synced with the VCS", (*App).cmdWork},
		{"approvals", "List approvals, inspect one with --pr/--branch, --wait for a decision, or withdraw a request", (*App).cmdApprovals},
		{"screens", "Screenshots of routes or stories of the work tree in seconds, from a machine that keeps the project warm (--json for agents)", (*App).cmdScreens},
		{"attach", "Attach screenshots, videos or preview links to a pull request or branch for approval", (*App).cmdAttach},
		{"request-approval", "Ask a person to approve a pull request or branch from its attachments", (*App).cmdRequestApproval},
		{"attachment", "get ID [--decision SEQ] -o FILE: save an attachment, or a screenshot marked by a decision; delete ID: remove one", (*App).cmdAttachment},
		{"issue", "create | list | ready | view | update | comment | attach | link | unlink | block | unblock | import: the projects' issues", (*App).cmdIssue},
		{"doctor", "Check the local setup and the server", (*App).cmdDoctor},
		{"login", "Save the server address and token", (*App).cmdLogin},
		{"mcp", "Serve the MCP protocol on stdin/stdout", (*App).cmdMCP},
		{"upgrade", "On the server host: fetch a release, install it, restart the server; machines then upgrade one at a time", (*App).cmdUpgrade},
		{"release", "fetch: put release binaries into the server's downloads dir (for the installer)", (*App).cmdRelease},
		{"schema", "Print operations, event types and error codes as JSON (no server needed)", (*App).cmdSchema},
		{"serve", "Run the server", func(a *App, ctx context.Context, args []string) int { return a.entry(ctx, a.ServerMain, args) }},
		{"agent", "Run the machine agent", func(a *App, ctx context.Context, args []string) int { return a.entry(ctx, a.AgentMain, args) }},
		{"helper", "In-container git helper (used by the agent)", func(a *App, ctx context.Context, args []string) int { return a.entry(ctx, a.HelperMain, args) }},
		{"version", "Print the version", func(a *App, ctx context.Context, args []string) int {
			fmt.Fprintf(a.Stdout, "pitlane %s %s/%s\n", Version, runtime.GOOS, runtime.GOARCH)
			return 0
		}},
		{"help", "Help for a command, or `help exit-codes`", (*App).cmdHelp},
	}
}

// Run dispatches args (without the program name).
func (a *App) Run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		a.printHelp(a.Stderr)
		return ExitUsage
	}
	name := args[0]
	switch name {
	case "-h", "--help":
		a.printHelp(a.Stdout)
		return 0
	case "-v", "--version":
		name = "version"
	}
	for _, c := range commands() {
		if c.name == name {
			return c.run(a, ctx, args[1:])
		}
	}
	fmt.Fprintf(a.Stderr, "pitlane: unknown command %q (see `pitlane help`)\n", name)
	return ExitUsage
}

func (a *App) entry(ctx context.Context, fn func(context.Context, []string) error, args []string) int {
	if err := fn(ctx, args); err != nil {
		fmt.Fprintln(a.Stderr, "pitlane:", err)
		return 1
	}
	return 0
}

func (a *App) printHelp(w io.Writer) {
	fmt.Fprintln(w, "pitlane: self-hosted test runner for teams and their AI agents. Usage: pitlane <command> [flags]")
	fmt.Fprintln(w)
	for _, c := range commands() {
		fmt.Fprintf(w, "  %-11s %s\n", c.name, c.summary)
	}
	fmt.Fprintln(w, "\nEvery command that prints data takes --json. Connection: --server/--token, PITLANE_SERVER/PITLANE_TOKEN,")
	fmt.Fprintln(w, "or ~/.config/pitlane/config.yaml (`pitlane login`). Exit codes: `pitlane help exit-codes`.")
}

const exitCodesHelp = `Exit codes of pitlane run, submit and wait:

  0..255  the job ran: its own exit code (a failed job without one gives 1;
          a job the machine timed out reports its exit code, typically 124)
  2       usage error, server or client error, or the job ended in state "error"
  3       not taken: declined (--if-idle found no idle machine, --claim-timeout,
          --race-cmd won, --decline-on-requeue) or the job was withdrawn
  4       lost: the job's lease expired more often than max_attempts
  130     cancelled, or interrupted with Ctrl-C/SIGTERM (the job is cancelled,
          or withdrawn if it was still queued; a job the submission joined is
          left running for its other submitters: result "error detached")

A sharded run (a scope with shards) exits 0 when every shard passed. Otherwise
it exits with the code of the worst shard: a shard's own exit code (the lowest
shard that failed), else 2 (a shard ended in "error"), 4 (lost) or 130 (every
other shard was cancelled). Interrupting it cancels every shard.

A job's own exit code can collide with 2, 3, 4 or 130. Hand-off callers should
read --result-file instead, which holds exactly one line:

  exit <n>            the job ran and exited with n
  declined <reason>   not taken (no_idle_machine, no_capacity, claim_timeout,
                      race, requeued, withdrawn)
  lost                the lease expired too often
  cancelled           cancelled (by anyone, or by a signal to pitlane)
  error <reason>      pitlane or the machine failed (upload, server, job error);
                      "error detached": a signal stopped following a job this
                      submission joined, which keeps running (exit 130)

pitlane approvals --wait (and request-approval --wait), for the round it waits on
(a person decides it in the web UI):
  0       approved at the current head
  1       approved at an older commit: new commits since; request approval again
  2       error, or nothing to wait for (no request yet: a draft)
  3       changes requested: read the comment
  4       the approval was deleted (approval_retention)

pitlane screens:
  0       every picture taken (or from the cache)
  1       some pictures failed: their error is in the table (or the JSON)
  2       usage error, server or client error, screens_timeout
  5       unavailable: no screens machine online (no_screen_worker), or none has
          the project warm yet (screens_warming): retry later, or take the
          screenshots another way

Other commands: 0 success, 1 doctor found failing checks, 2 error.
`

func (a *App) cmdHelp(ctx context.Context, args []string) int {
	if len(args) == 0 {
		a.printHelp(a.Stdout)
		return 0
	}
	if args[0] == "exit-codes" {
		fmt.Fprint(a.Stdout, exitCodesHelp)
		return 0
	}
	for _, c := range commands() {
		if c.name == args[0] && c.name != "help" {
			return c.run(a, ctx, []string{"--help"})
		}
	}
	fmt.Fprintf(a.Stderr, "pitlane: no help for %q\n", args[0])
	return ExitUsage
}

// ---- flags ----

// common are the flags every server-talking command takes.
type common struct {
	server, token string
	pin           string // --pin, on the commands that take it (login, machine join)
	json          bool
}

type cmdFlags struct {
	*flag.FlagSet
	c     common
	usage string
}

func (a *App) newFlags(name, usage string) *cmdFlags {
	fs := flag.NewFlagSet("pitlane "+name, flag.ContinueOnError)
	cf := &cmdFlags{FlagSet: fs, usage: usage}
	fs.SetOutput(a.Stderr)
	fs.StringVar(&cf.c.server, "server", "", "server URL (default: PITLANE_SERVER, then config file)")
	fs.StringVar(&cf.c.token, "token", "", "API token (default: PITLANE_TOKEN, then config file)")
	fs.BoolVar(&cf.c.json, "json", false, "print JSON")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: pitlane %s %s\n", name, usage)
		fs.PrintDefaults()
	}
	return cf
}

// pinFlag adds --pin: the server's TLS key pin, for an https server with a self-signed
// certificate (invites and join links carry it).
func (cf *cmdFlags) pinFlag() {
	cf.StringVar(&cf.c.pin, "pin", "", "the server's TLS key pin (sha256//…) from the invite, for a server with a self-signed certificate (default: PITLANE_SERVER_PIN)")
}

// pin is --pin, else PITLANE_SERVER_PIN, checked.
func (a *App) pin(cf *cmdFlags) (string, error) {
	pin := cf.c.pin
	if pin == "" && a.Env.Getenv != nil {
		pin = a.Env.Getenv("PITLANE_SERVER_PIN")
	}
	pin = strings.TrimSpace(pin)
	if pin == "" {
		return "", nil
	}
	return pin, tlspin.Valid(pin)
}

// parse parses interspersed flags and positionals. Everything after "--" is positional. With
// stopAtPositional, flag parsing stops at the first positional (for commands that take a command line).
func (cf *cmdFlags) parse(args []string, stopAtPositional bool) (pos []string, dashdash bool, err error) {
	var flags []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return append(pos, args[i+1:]...), true, cf.FlagSet.Parse(flags)
		}
		if len(arg) > 1 && arg[0] == '-' {
			name, _, hasVal := strings.Cut(strings.TrimLeft(arg, "-"), "=")
			if name == "h" || name == "help" {
				cf.Usage()
				return nil, false, flag.ErrHelp
			}
			f := cf.Lookup(name)
			if f == nil {
				err := fmt.Errorf("unknown flag %s", arg)
				fmt.Fprintln(cf.Output(), "pitlane:", err)
				cf.Usage()
				return nil, false, err
			}
			flags = append(flags, arg)
			if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !hasVal && !(ok && bf.IsBoolFlag()) {
				if i+1 >= len(args) {
					err := fmt.Errorf("flag %s needs a value", arg)
					fmt.Fprintln(cf.Output(), "pitlane:", err)
					return nil, false, err
				}
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		pos = append(pos, arg)
		if stopAtPositional {
			return append(pos, args[i+1:]...), false, cf.FlagSet.Parse(flags)
		}
	}
	return pos, false, cf.FlagSet.Parse(flags)
}

// parseExact parses and requires exactly n positionals; returns ok=false with an exit code otherwise.
func (a *App) parseExact(cf *cmdFlags, args []string, n int) ([]string, int, bool) {
	pos, _, err := cf.parse(args, false)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, 0, false
		}
		return nil, ExitUsage, false
	}
	if n >= 0 && len(pos) != n {
		fmt.Fprintf(a.Stderr, "pitlane: expected %d argument(s), got %d\n", n, len(pos))
		cf.Usage()
		return nil, ExitUsage, false
	}
	return pos, 0, true
}

// multi is a repeatable string flag (also splits on commas when split is set).
type multi struct {
	vals  []string
	split bool
}

func (m *multi) String() string { return strings.Join(m.vals, ",") }
func (m *multi) Set(s string) error {
	if m.split {
		for _, p := range strings.Split(s, ",") {
			if p = strings.TrimSpace(p); p != "" {
				m.vals = append(m.vals, p)
			}
		}
		return nil
	}
	m.vals = append(m.vals, s)
	return nil
}

// kv is a repeatable k=v flag.
type kv map[string]string

func (m kv) String() string {
	keys := make([]string, 0, len(m))
	for k, v := range m {
		keys = append(keys, k+"="+v)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}
func (m kv) Set(s string) error {
	for _, p := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(p, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return fmt.Errorf("want k=v, got %q", p)
		}
		m[strings.TrimSpace(k)] = v
	}
	return nil
}

// ---- connection and output ----

func (a *App) client(c common) (*client.Client, error) {
	cfg, err := a.Env.ResolvePinned(c.server, c.token, c.pin)
	if err != nil {
		return nil, err
	}
	cl := client.New(cfg)
	cl.UserAgent = "pitlane-cli/" + Version
	return cl, nil
}

func (a *App) printJSON(v any) {
	enc := json.NewEncoder(a.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// fail reports err (as JSON on stdout with --json) and returns ExitUsage.
func (a *App) fail(c common, err error) int {
	if errors.Is(err, context.Canceled) {
		fmt.Fprintln(a.Stderr, "pitlane: interrupted")
		return ExitCancelled
	}
	e := api.AsError(err)
	if errors.Is(err, client.ErrNoServer) {
		e = &api.Error{Code: "no_server", Message: err.Error(), Next: "pitlane login --server URL --token T"}
	}
	if c.json {
		a.printJSON(map[string]any{"error": e})
	} else {
		fmt.Fprintf(a.Stderr, "pitlane: %s: %s\n", e.Code, e.Message)
		if e.Next != "" {
			fmt.Fprintf(a.Stderr, "next: %s\n", e.Next)
		}
	}
	return ExitUsage
}

func (a *App) usageErr(cf *cmdFlags, format string, args ...any) int {
	fmt.Fprintf(a.Stderr, "pitlane: "+format+"\n", args...)
	cf.Usage()
	return ExitUsage
}

func (a *App) cmdMCP(ctx context.Context, args []string) int {
	cf := a.newFlags("mcp", "(serves MCP over stdin/stdout; configure it as a stdio MCP server)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	srv := &mcp.Server{
		Version: Version,
		Client: func() (*client.Client, error) {
			return a.client(cf.c)
		},
		Log: a.Stderr,
	}
	if err := srv.Serve(ctx, a.Stdin, a.Stdout); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(a.Stderr, "pitlane mcp:", err)
		return 1
	}
	return 0
}

// getenv reads the environment the App was given ("" without one).
func (a *App) getenv(k string) string {
	if a.Env.Getenv == nil {
		return ""
	}
	return a.Env.Getenv(k)
}
