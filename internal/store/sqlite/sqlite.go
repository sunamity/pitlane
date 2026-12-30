// Package sqlite is the SQLite Store (modernc.org/sqlite, no cgo). It uses a single connection,
// so every transaction is serialized: a claim is atomic without row locks. Job logs are files
// under the log directory, written inside the same transaction that fences them.
package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
	_ "modernc.org/sqlite"
)

// Options configure Open.
type Options struct {
	Path    string            // database file
	LogDir  string            // job logs: <LogDir>/<org>/<job>.log
	Now     func() time.Time  // clock; tests inject a fake one
	Waiting store.WaitingFunc // machines with an open lease poll (nil: none)
	// UpgradeComing says whether a machine's upgrade is coming, for release holds (nil: while
	// agent_upgrades is on).
	UpgradeComing store.UpgradeComingFunc
}

type Store struct {
	db          *sql.DB
	logDir      string
	now         func() time.Time
	waiting     store.WaitingFunc
	coming      store.UpgradeComingFunc
	notify      *store.Notifier // every change
	schedNotify *store.Notifier // scheduling changes

	writes atomic.Int64 // write transactions begun, for tests of what does not take the write lock

	mu    sync.Mutex
	gen   uint64                              // scheduling changes so far; cached snapshots are valid for one
	cache map[string]*schedCache              // per org
	host  map[string]map[string]api.HostStats // org -> machine -> latest host sample (host.go)
	low   map[string]map[string]bool          // org -> machine -> its disk_low column, once read (host.go)
	sick  map[string]map[string]bool          // org -> machine -> its unhealthy column, once read (health.go)

	stall stallWatch // how long the server itself could not take requests (stall.go)
}

var _ store.Store = (*Store)(nil)

const schema = `
CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS tokens (
	org TEXT NOT NULL, name TEXT NOT NULL, hash TEXT NOT NULL UNIQUE, scopes TEXT NOT NULL,
	machine TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, PRIMARY KEY (org, name));
CREATE TABLE IF NOT EXISTS projects (
	org TEXT NOT NULL, name TEXT NOT NULL, version INTEGER NOT NULL, spec TEXT NOT NULL,
	applied_by TEXT NOT NULL, applied_at INTEGER NOT NULL, PRIMARY KEY (org, name, version));
CREATE TABLE IF NOT EXISTS settings (org TEXT PRIMARY KEY, body TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS jobs (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE, org TEXT NOT NULL, project TEXT NOT NULL, scope TEXT NOT NULL,
	commit_sha TEXT NOT NULL, project_ver INTEGER NOT NULL, spec TEXT NOT NULL, labels TEXT NOT NULL,
	priority INTEGER NOT NULL, dedupe_key TEXT NOT NULL, handoff INTEGER NOT NULL, state TEXT NOT NULL,
	attempt INTEGER NOT NULL DEFAULT 0, machine TEXT NOT NULL DEFAULT '', lease_id TEXT NOT NULL DEFAULT '',
	lease_expires INTEGER NOT NULL DEFAULT 0, exit_code INTEGER, reason TEXT NOT NULL DEFAULT '',
	submitted_by TEXT NOT NULL, created_at INTEGER NOT NULL, started_at INTEGER, finished_at INTEGER,
	cancel_req INTEGER NOT NULL DEFAULT 0, -- v0.1; unused since stop, kept so v0.1 can still open the database
	class TEXT NOT NULL, cpus REAL NOT NULL, mem INTEGER NOT NULL,
	requires TEXT NOT NULL, attempt_bytes INTEGER NOT NULL DEFAULT 0, log_size INTEGER NOT NULL DEFAULT 0,
	outputs TEXT NOT NULL DEFAULT '{}', -- up to v0.12; now in job_outputs (outputs.go), kept so v0.12 can still open the database
	log_dropped INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS jobs_state ON jobs (org, state);
CREATE INDEX IF NOT EXISTS jobs_dedupe ON jobs (org, dedupe_key) WHERE dedupe_key != '';
CREATE INDEX IF NOT EXISTS jobs_finished ON jobs (org, finished_at);
CREATE INDEX IF NOT EXISTS jobs_created ON jobs (org, created_at);
CREATE TABLE IF NOT EXISTS job_outputs (job TEXT PRIMARY KEY, files TEXT NOT NULL); -- jobs.id; JSON name -> base64
-- A trigger, so that a release from before job_outputs deletes them with the job too.
CREATE TRIGGER IF NOT EXISTS job_outputs_purge AFTER DELETE ON jobs BEGIN DELETE FROM job_outputs WHERE job = OLD.id; END;
CREATE TABLE IF NOT EXISTS job_groups (
	seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, org TEXT NOT NULL, project TEXT NOT NULL,
	scope TEXT NOT NULL, commit_sha TEXT NOT NULL, project_ver INTEGER NOT NULL, labels TEXT NOT NULL,
	priority INTEGER NOT NULL, dedupe_key TEXT NOT NULL, submitted_by TEXT NOT NULL, created_at INTEGER NOT NULL,
	shards INTEGER NOT NULL, title TEXT NOT NULL, description TEXT NOT NULL, branch TEXT NOT NULL, repo TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS job_groups_dedupe ON job_groups (org, dedupe_key) WHERE dedupe_key != '';
CREATE TABLE IF NOT EXISTS requests (
	org TEXT NOT NULL, token TEXT NOT NULL, request_id TEXT NOT NULL, job_id TEXT NOT NULL,
	joined INTEGER NOT NULL, PRIMARY KEY (org, token, request_id));
CREATE TABLE IF NOT EXISTS machines (
	org TEXT NOT NULL, name TEXT NOT NULL, cpus REAL NOT NULL, memory TEXT NOT NULL, labels TEXT NOT NULL,
	platform TEXT NOT NULL, version TEXT NOT NULL, state TEXT NOT NULL, last_seen INTEGER NOT NULL,
	joined_at INTEGER NOT NULL, PRIMARY KEY (org, name));
CREATE TABLE IF NOT EXISTS invites (
	hash TEXT PRIMARY KEY, org TEXT NOT NULL, expires_at INTEGER NOT NULL, labels TEXT NOT NULL,
	created_by TEXT NOT NULL, used_at INTEGER);
CREATE TABLE IF NOT EXISTS join_requests (
	id TEXT PRIMARY KEY, org TEXT NOT NULL, verify TEXT NOT NULL, secret_hash TEXT NOT NULL, state TEXT NOT NULL,
	name TEXT NOT NULL, cpus REAL NOT NULL, memory TEXT NOT NULL, labels TEXT NOT NULL, platform TEXT NOT NULL,
	version TEXT NOT NULL, install_id TEXT NOT NULL, source TEXT NOT NULL, created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL, decided_by TEXT NOT NULL DEFAULT '', token_hash TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS join_requests_org ON join_requests (org, state);
CREATE TABLE IF NOT EXISTS events (
	seq INTEGER PRIMARY KEY AUTOINCREMENT, org TEXT NOT NULL, type TEXT NOT NULL, at INTEGER NOT NULL,
	actor TEXT NOT NULL, job_id TEXT NOT NULL, machine TEXT NOT NULL, project TEXT NOT NULL,
	labels TEXT NOT NULL, data TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS events_org ON events (org, seq);
CREATE INDEX IF NOT EXISTS events_job ON events (org, job_id, seq) WHERE job_id != '';
CREATE TABLE IF NOT EXISTS fair_usage (
	org TEXT NOT NULL, key TEXT NOT NULL, value REAL NOT NULL, at INTEGER NOT NULL, PRIMARY KEY (org, key));
CREATE TABLE IF NOT EXISTS sessions (
	id_hash TEXT PRIMARY KEY, org TEXT NOT NULL, token_hash TEXT NOT NULL, created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS sessions_token ON sessions (token_hash);
CREATE TABLE IF NOT EXISTS devices (
	org TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL, platform TEXT NOT NULL, person TEXT NOT NULL,
	token_name TEXT NOT NULL, scopes TEXT NOT NULL, created_at INTEGER NOT NULL, last_seen INTEGER,
	push_token TEXT NOT NULL DEFAULT '', push_env TEXT NOT NULL DEFAULT '', push_at INTEGER, notify TEXT NOT NULL,
	PRIMARY KEY (org, id));
CREATE UNIQUE INDEX IF NOT EXISTS devices_token ON devices (org, token_name);
CREATE TABLE IF NOT EXISTS device_pairings (
	code_hash TEXT PRIMARY KEY, org TEXT NOT NULL, person TEXT NOT NULL, scopes TEXT NOT NULL,
	created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS images (
	org TEXT NOT NULL, key TEXT NOT NULL, platform TEXT NOT NULL, project TEXT NOT NULL, tag TEXT NOT NULL,
	size INTEGER NOT NULL DEFAULT 0, sha256 TEXT NOT NULL DEFAULT '', built_by TEXT NOT NULL DEFAULT '',
	built_job TEXT NOT NULL DEFAULT '', built_at INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL,
	last_used INTEGER NOT NULL, lease_machine TEXT NOT NULL DEFAULT '', lease_job TEXT NOT NULL DEFAULT '',
	lease_id TEXT NOT NULL DEFAULT '', image_ids TEXT NOT NULL DEFAULT '', file TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (org, key, platform));
CREATE INDEX IF NOT EXISTS images_project ON images (org, project);
CREATE TABLE IF NOT EXISTS vcs_prs (
	org TEXT NOT NULL, project TEXT NOT NULL, repo TEXT NOT NULL, number INTEGER NOT NULL, state TEXT NOT NULL,
	closed_at INTEGER, body TEXT NOT NULL, synced_at INTEGER NOT NULL, PRIMARY KEY (org, project, repo, number));
CREATE TABLE IF NOT EXISTS vcs_release (
	org TEXT NOT NULL, project TEXT NOT NULL, repo TEXT NOT NULL, body TEXT NOT NULL, synced_at INTEGER NOT NULL,
	PRIMARY KEY (org, project));
CREATE TABLE IF NOT EXISTS approvals (
	org TEXT NOT NULL, project TEXT NOT NULL, subject TEXT NOT NULL, id TEXT NOT NULL UNIQUE, pr INTEGER NOT NULL,
	branch TEXT NOT NULL, state TEXT NOT NULL, round INTEGER NOT NULL, request INTEGER NOT NULL, evidence INTEGER NOT NULL DEFAULT 0, title TEXT NOT NULL,
	agent TEXT NOT NULL, pr_state TEXT NOT NULL DEFAULT '', closed_at INTEGER, label_seen INTEGER NOT NULL DEFAULT 0,
	decided_at INTEGER, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, PRIMARY KEY (org, project, subject));
CREATE INDEX IF NOT EXISTS approvals_updated ON approvals (org, updated_at);
CREATE TABLE IF NOT EXISTS approval_entries (
	org TEXT NOT NULL, project TEXT NOT NULL, subject TEXT NOT NULL, seq INTEGER NOT NULL, kind TEXT NOT NULL,
	round INTEGER NOT NULL, at INTEGER NOT NULL, by TEXT NOT NULL, by_fold TEXT NOT NULL, head_sha TEXT NOT NULL, summary TEXT NOT NULL,
	decision TEXT NOT NULL, comment TEXT NOT NULL, source TEXT NOT NULL, PRIMARY KEY (org, project, subject, seq));
CREATE INDEX IF NOT EXISTS approval_entries_by ON approval_entries (org, by_fold) WHERE kind = 'requested';
CREATE TABLE IF NOT EXISTS attachments (
	id TEXT PRIMARY KEY, org TEXT NOT NULL, project TEXT NOT NULL, subject TEXT NOT NULL, round INTEGER NOT NULL,
	kind TEXT NOT NULL, variant TEXT NOT NULL, role TEXT NOT NULL, caption TEXT NOT NULL, content_type TEXT NOT NULL,
	size INTEGER NOT NULL, url TEXT NOT NULL, file TEXT NOT NULL, uploaded_by TEXT NOT NULL, uploaded_by_fold TEXT NOT NULL,
	created_at INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS attachments_by ON attachments (org, uploaded_by_fold);
CREATE INDEX IF NOT EXISTS attachments_subject ON attachments (org, project, subject, round);
CREATE TABLE IF NOT EXISTS approval_marked (
	org TEXT NOT NULL, project TEXT NOT NULL, subject TEXT NOT NULL, seq INTEGER NOT NULL, attachment TEXT NOT NULL,
	screenshot TEXT NOT NULL, marks TEXT NOT NULL, file TEXT NOT NULL, size INTEGER NOT NULL,
	PRIMARY KEY (org, project, subject, seq, attachment));
CREATE INDEX IF NOT EXISTS approval_marked_attachment ON approval_marked (org, attachment);
CREATE TABLE IF NOT EXISTS issue_projects (
	org TEXT NOT NULL, project TEXT NOT NULL, key TEXT NOT NULL, next_number INTEGER NOT NULL,
	PRIMARY KEY (org, project), UNIQUE (org, key));
CREATE TABLE IF NOT EXISTS issues (
	org TEXT NOT NULL, project TEXT NOT NULL, number INTEGER NOT NULL, title TEXT NOT NULL, body TEXT NOT NULL,
	status TEXT NOT NULL, priority TEXT NOT NULL, labels TEXT NOT NULL, assignee TEXT NOT NULL, created_by TEXT NOT NULL,
	created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, closed_at INTEGER, ext_system TEXT NOT NULL, ext_id TEXT NOT NULL,
	ext_url TEXT NOT NULL, revision INTEGER NOT NULL, comments INTEGER NOT NULL, seq INTEGER NOT NULL,
	PRIMARY KEY (org, project, number));
CREATE INDEX IF NOT EXISTS issues_status ON issues (org, project, status);
CREATE UNIQUE INDEX IF NOT EXISTS issues_external ON issues (org, project, ext_system, ext_id) WHERE ext_id != '';
CREATE TABLE IF NOT EXISTS issue_activity (
	org TEXT NOT NULL, project TEXT NOT NULL, number INTEGER NOT NULL, seq INTEGER NOT NULL, kind TEXT NOT NULL,
	by TEXT NOT NULL, at INTEGER NOT NULL, body TEXT NOT NULL, data TEXT NOT NULL, external_id TEXT NOT NULL,
	PRIMARY KEY (org, project, number, seq));
CREATE UNIQUE INDEX IF NOT EXISTS issue_activity_external ON issue_activity (org, project, number, external_id) WHERE external_id != '';
CREATE TABLE IF NOT EXISTS issue_links (
	org TEXT NOT NULL, project TEXT NOT NULL, number INTEGER NOT NULL, kind TEXT NOT NULL, ref TEXT NOT NULL,
	source TEXT NOT NULL, by TEXT NOT NULL, created_at INTEGER NOT NULL, PRIMARY KEY (org, project, number, kind, ref));
-- An issue (project, number) blocked by another (blocker_project, blocker_number): one row per
-- dependency, read from either side, so "blocked by" and "blocks" always agree.
CREATE TABLE IF NOT EXISTS issue_deps (
	org TEXT NOT NULL, project TEXT NOT NULL, number INTEGER NOT NULL, blocker_project TEXT NOT NULL, blocker_number INTEGER NOT NULL,
	by TEXT NOT NULL, created_at INTEGER NOT NULL, PRIMARY KEY (org, project, number, blocker_project, blocker_number));
CREATE INDEX IF NOT EXISTS issue_deps_blocker ON issue_deps (org, blocker_project, blocker_number);
CREATE TABLE IF NOT EXISTS run_days (
	org TEXT NOT NULL, day TEXT NOT NULL, machine TEXT NOT NULL, cpus REAL NOT NULL, mem INTEGER NOT NULL,
	jobs INTEGER NOT NULL, minutes INTEGER NOT NULL, PRIMARY KEY (org, day, machine, cpus, mem));
CREATE TABLE IF NOT EXISTS savings_config (org TEXT PRIMARY KEY, body TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS cloud_config (org TEXT PRIMARY KEY, body TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS cloud_workers (
	org TEXT NOT NULL, name TEXT NOT NULL, created_at INTEGER NOT NULL, body TEXT NOT NULL, PRIMARY KEY (org, name));
`

// Open opens (creating if needed) the database in WAL mode.
func Open(ctx context.Context, o Options) (*Store, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if err := os.MkdirAll(o.LogDir, 0o750); err != nil {
		return nil, err
	}
	dsn := "file:" + o.Path + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection: transactions never interleave. Never query s.db while a tx is open.
	db.SetMaxOpenConns(1)
	if o.Waiting == nil {
		o.Waiting = func(string) []string { return nil }
	}
	s := &Store{db: db, logDir: o.LogDir, now: o.Now, waiting: o.Waiting, coming: o.UpgradeComing, notify: store.NewNotifier(),
		schedNotify: store.NewNotifier(), cache: map[string]*schedCache{}, host: map[string]map[string]api.HostStats{}, low: map[string]map[string]bool{},
		sick: map[string]map[string]bool{}}
	if err := s.init(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) init(ctx context.Context) error {
	var mode string
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return err
	}
	if !strings.EqualFold(mode, "wal") {
		return fmt.Errorf("sqlite: journal_mode is %q, want wal", mode)
	}
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return err
	}
	return s.migrate(ctx)
}

// columns added after the first release: CREATE TABLE IF NOT EXISTS leaves an existing table as
// it was, so each is added here when missing, and fill fills it from the old columns in the
// same transaction.
var addedColumns = []struct{ table, column, def, fill string }{
	{"invites", "tailnet_keys", "INTEGER NOT NULL DEFAULT 0", ""}, // Tailscale auth keys got with the code (join.tailnet_key)
	{"jobs", "log_dropped", "INTEGER NOT NULL DEFAULT 0", ""},     // machine log bytes dropped past log_max
	// Smart scheduling.
	{"jobs", "queued_at", "INTEGER NOT NULL DEFAULT 0", ""},   // when it last entered the queue (see repairs)
	{"jobs", "profile_key", "TEXT NOT NULL DEFAULT ''", ""},   // project/scope[/command hash]
	{"jobs", "fair_key", "TEXT NOT NULL DEFAULT ''", ""},      // requester label or token
	{"jobs", "preemptible", "INTEGER NOT NULL DEFAULT 0", ""}, //
	{"jobs", "preemptions", "INTEGER NOT NULL DEFAULT 0", ""}, // not counted against max_attempts
	{"jobs", "sched_cpus", "REAL NOT NULL DEFAULT 0", ""},     // scheduling cost frozen at lease (0: declared)
	{"jobs", "sched_mem", "INTEGER NOT NULL DEFAULT 0", ""},   //
	{"jobs", "usage", "TEXT NOT NULL DEFAULT ''", ""},         // api.JobUsage of the last report
	{"jobs", "u_samples", "INTEGER NOT NULL DEFAULT 0", ""},   // measured usage, for profiles
	{"jobs", "u_peak", "INTEGER NOT NULL DEFAULT 0", ""},      //
	{"jobs", "u_cpu", "REAL NOT NULL DEFAULT 0", ""},          //
	{"jobs", "u_ms", "INTEGER NOT NULL DEFAULT 0", ""},        //
	{"jobs", "mem_now", "INTEGER NOT NULL DEFAULT 0", ""},     // memory its containers use (last heartbeat)
	// A stop request on a running job: cancel, or preempt for the queued job stop_for.
	// stop_sent: a preempt was delivered to the machine (it can no longer be withdrawn).
	{"jobs", "stop", "TEXT NOT NULL DEFAULT ''", "UPDATE jobs SET stop = 'cancel' WHERE cancel_req = 1"},
	{"jobs", "stop_for", "TEXT NOT NULL DEFAULT ''", ""},
	{"jobs", "stop_sent", "INTEGER NOT NULL DEFAULT 0", ""},
	// Killed for memory below its declared limit and requeued: not counted against
	// max_attempts, and from then on scheduled at its declared memory.
	{"jobs", "oom_retries", "INTEGER NOT NULL DEFAULT 0", ""},
	// Join requests: the hash of the token the machine made (tables of pre-release builds lack it).
	{"join_requests", "token_hash", "TEXT NOT NULL DEFAULT ''", ""},
	// Job title and description (SubmitRequest).
	{"jobs", "title", "TEXT NOT NULL DEFAULT ''", ""},
	{"jobs", "description", "TEXT NOT NULL DEFAULT ''", ""},
	{"jobs", "branch", "TEXT NOT NULL DEFAULT ''", ""}, // SubmitRequest.Branch
	{"jobs", "repo", "TEXT NOT NULL DEFAULT ''", ""},   // SubmitRequest.Repo
	{"jobs", "phase", "TEXT NOT NULL DEFAULT ''", ""},  // what the running attempt does (api.Phase*)
	{"jobs", "image", "TEXT NOT NULL DEFAULT ''", ""},  // api.JobImage of the last report
	// Sharded runs (api.Group): the group a shard job belongs to, its place (1..shards) and the count.
	{"jobs", "group_id", "TEXT NOT NULL DEFAULT ''", ""},
	{"jobs", "shard", "INTEGER NOT NULL DEFAULT 0", ""},
	{"jobs", "shards", "INTEGER NOT NULL DEFAULT 0", ""},
	// A machine budget set on the server (machines.set_budget), NULL when none: it wins over the
	// cpus/memory the machine reports (its own budget, which stay as reported).
	{"machines", "cpus_override", "REAL", ""},
	{"machines", "memory_override", "TEXT", ""},
	{"machines", "job_limit", "INTEGER NOT NULL DEFAULT 0", ""},
	{"machines", "job_limit_override", "INTEGER", ""},
	// Class limits set on the server for one machine (machines.set_budget limits), JSON class ->
	// count; '' for none. They stand in for the settings limits on that machine.
	{"machines", "class_limits", "TEXT NOT NULL DEFAULT ''", ""},
	{"join_requests", "job_limit", "INTEGER NOT NULL DEFAULT 0", ""},
	// 1: the machine's last lease poll said its agent applies a budget set on the server.
	{"machines", "server_budget", "INTEGER NOT NULL DEFAULT 0", ""},
	// What a web session was opened with (store.SessionFromToken, SessionFromAccess).
	{"sessions", "origin", "TEXT NOT NULL DEFAULT 'token'", ""},
	// What issues.list filters, orders and pages by (v0.6.0 did it in Go): the status and priority
	// rank, folded labels and assignee, and the text q searches. backfillIssues fills them for
	// rows written before (search is never empty once filled: it holds the id).
	{"issues", "status_rank", "INTEGER NOT NULL DEFAULT 0", ""},
	{"issues", "priority_rank", "INTEGER NOT NULL DEFAULT 0", ""},
	{"issues", "labels_fold", "TEXT NOT NULL DEFAULT '[]'", ""},
	{"issues", "assignee_kind", "TEXT NOT NULL DEFAULT ''", ""},
	{"issues", "assignee_fold", "TEXT NOT NULL DEFAULT ''", ""},
	{"issues", "search", "TEXT NOT NULL DEFAULT ''", ""},
	// When the project's first issue claimed its key: the VCS sync closes issues only by pull
	// requests merged after it. A key claimed before (v0.6.0) counts from the upgrade, so no
	// older merge closes anything.
	{"issue_projects", "claimed_at", "INTEGER NOT NULL DEFAULT 0",
		"UPDATE issue_projects SET claimed_at = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)"},
	// When an imported issue was imported (0: filed in Pitlane): the VCS sync closes it only by
	// pull requests merged after. Issues imported before (v0.6.1) count from the upgrade.
	{"issues", "imported_at", "INTEGER NOT NULL DEFAULT 0",
		"UPDATE issues SET imported_at = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) WHERE ext_id != ''"},
	// An imported issue's fields as the source had them at its last import (JSON; '' for none):
	// a re-import overwrites only what the source changed since (ImportIssue).
	{"issues", "imported_values", "TEXT NOT NULL DEFAULT ''", ""},
	// A decision's marks on the round's screenshots (JSON []api.ApprovalMark; '' for none). The
	// screenshots rendered with them are rows of approval_marked, a table of its own.
	{"approval_entries", "marks", "TEXT NOT NULL DEFAULT ''", ""},
	{"approval_entries", "reason", "TEXT NOT NULL DEFAULT ''", ""},
	{"jobs", "fingerprint", "TEXT NOT NULL DEFAULT ''", ""},
	{"jobs", "cached_from", "TEXT NOT NULL DEFAULT ''", ""},
	// 1: the machine's disk for jobs is low (machine.disk_low was the last of its disk events),
	// so a server restart does not tell it again.
	{"machines", "disk_low", "INTEGER NOT NULL DEFAULT 0", ""},
	// The cloud worker an invite was made for, and the machine that joined with it ('' for none).
	{"invites", "cloud_worker", "TEXT NOT NULL DEFAULT ''", ""},
	{"machines", "cloud_worker", "TEXT NOT NULL DEFAULT ''", ""},
	// A measured run's p95 CPU (u_cpu is its average), which profiles learn CPU from. Runs
	// recorded before have it in their usage JSON; 0 where they do not (learning falls back to
	// the average).
	{"jobs", "u_p95", "REAL NOT NULL DEFAULT 0",
		"UPDATE jobs SET u_p95 = COALESCE(json_extract(usage, '$.p95_cpus'), 0) WHERE u_samples > 0 AND json_valid(usage)"},
	// 1: the machine's container runtime was unhealthy at its last health event (machine.unhealthy
	// was the last), so a server restart does not tell it again.
	{"machines", "unhealthy", "INTEGER NOT NULL DEFAULT 0", ""},
	// Infrastructure errors in a row, and the quarantine they led to (health.go): since 0 when
	// not quarantined; until is when it gets a trial job; wait the current wait, ms.
	{"machines", "infra_streak", "INTEGER NOT NULL DEFAULT 0", ""},
	{"machines", "quarantine_since", "INTEGER NOT NULL DEFAULT 0", ""},
	{"machines", "quarantine_until", "INTEGER NOT NULL DEFAULT 0", ""},
	{"machines", "quarantine_wait", "INTEGER NOT NULL DEFAULT 0", ""},
	{"machines", "quarantine_reason", "TEXT NOT NULL DEFAULT ''", ""},
	// Who last set the machine's state (pause, resume, drain) and when (ms; 0: nobody yet).
	{"machines", "state_by", "TEXT NOT NULL DEFAULT ''", ""},
	{"machines", "state_at", "INTEGER NOT NULL DEFAULT 0", ""},
	// Retries after infrastructure errors, and the machines that failed the job so (JSON list).
	{"jobs", "infra_retries", "INTEGER NOT NULL DEFAULT 0", ""},
	{"jobs", "infra_excluded", "TEXT NOT NULL DEFAULT ''", ""},
	// Machines the job is held from until they run another release (JSON: machine ->
	// store.ReleaseHold, api.YieldRelease).
	{"jobs", "release_holds", "TEXT NOT NULL DEFAULT ''", ""},
	// store.SupersedeKey of the submission ('' for none): a newer one cancels it while queued.
	{"jobs", "supersede_key", "TEXT NOT NULL DEFAULT ''", ""},
	// 1: a job with the same fingerprint ran with the opposite result (api.Job.Flaky).
	{"jobs", "flaky", "INTEGER NOT NULL DEFAULT 0", ""},
	// 1: another submission joined the job (dedupe), so a supersede by its first submitter
	// leaves it: someone else waits for it.
	{"jobs", "shared", "INTEGER NOT NULL DEFAULT 0", ""},
	// The machine the server pinned the job to (api.Job.Pin), '' for none.
	{"jobs", "pin", "TEXT NOT NULL DEFAULT ''", ""},
	// How long it waited in the queue before it last entered it (ms): earlier attempts' waits,
	// added at each lease. With queued_at, the time it has waited in all (sched.Job.Waited).
	{"jobs", "waited_ms", "INTEGER NOT NULL DEFAULT 0", ""},
	// The job this one retries (jobs.retry, groups.retry), '' for none (api.Job.RetryOf).
	{"jobs", "retry_of", "TEXT NOT NULL DEFAULT ''", ""},
}

// droppedColumns are columns of unreleased versions that are no longer used, dropped once
// addedColumns has carried their data over. (Released columns stay, unused, so the release can
// still open the database.)
var droppedColumns = []struct{ table, column string }{
	{"jobs", "preempt_for"}, // pre-release: now stop = 'preempt' and stop_for
}

// repairs run at every open: queued jobs written before a column existed, or by a pre-release
// build. Only queued ones (found by the jobs_state index) use queued_at, and looking at every
// job's would read the whole table before the server answers.
const repairs = `UPDATE jobs SET queued_at = created_at WHERE queued_at = 0
	AND seq IN (SELECT seq FROM jobs WHERE state = 'queued');`

// indexes on added columns, created after migrate added them.
const addedIndexes = `
DROP INDEX IF EXISTS jobs_profile;
DROP INDEX IF EXISTS jobs_profile_passed;
CREATE INDEX IF NOT EXISTS jobs_group ON jobs (org, group_id) WHERE group_id != '';
CREATE INDEX IF NOT EXISTS jobs_commit ON jobs (org, commit_sha);
CREATE INDEX IF NOT EXISTS jobs_branch ON jobs (org, project, branch, seq) WHERE branch != '';
CREATE INDEX IF NOT EXISTS jobs_profile_runs ON jobs (org, profile_key, finished_at) WHERE u_samples > 0 AND state IN ('passed', 'failed');
CREATE INDEX IF NOT EXISTS jobs_profile_samples ON jobs (org, profile_key, finished_at, state, u_samples, u_peak, u_cpu, u_p95, u_ms)
	WHERE ` + profileRuns + `;
CREATE INDEX IF NOT EXISTS jobs_pin ON jobs (org, pin) WHERE pin != '';
CREATE INDEX IF NOT EXISTS issues_list ON issues (org, status_rank, priority_rank, updated_at);
CREATE INDEX IF NOT EXISTS jobs_fingerprint ON jobs (org, fingerprint, finished_at) WHERE fingerprint != '' AND state = 'passed' AND cached_from = '';
CREATE INDEX IF NOT EXISTS jobs_fingerprint_failed ON jobs (org, fingerprint) WHERE fingerprint != '' AND cached_from = '' AND state = 'failed';
CREATE INDEX IF NOT EXISTS jobs_supersede ON jobs (org, supersede_key) WHERE supersede_key != '' AND state = 'queued';
`

func (s *Store) migrate(ctx context.Context) error {
	has := func(table, column string) (bool, error) {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n)
		return n > 0, err
	}
	for _, c := range addedColumns {
		ok, err := has(c.table, c.column)
		if err != nil || ok {
			if err != nil {
				return err
			}
			continue
		}
		err = s.tx(ctx, func(t *txn) error {
			if _, err := t.ExecContext(ctx, `ALTER TABLE `+c.table+` ADD COLUMN `+c.column+` `+c.def); err != nil {
				return err
			}
			if c.fill != "" {
				_, err := t.ExecContext(ctx, c.fill)
				return err
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("sqlite: adding %s.%s: %w", c.table, c.column, err)
		}
	}
	for _, c := range droppedColumns {
		ok, err := has(c.table, c.column)
		if err != nil {
			return err
		}
		if ok {
			if _, err := s.db.ExecContext(ctx, `ALTER TABLE `+c.table+` DROP COLUMN `+c.column); err != nil {
				return fmt.Errorf("sqlite: dropping %s.%s: %w", c.table, c.column, err)
			}
		}
	}
	if _, err := s.db.ExecContext(ctx, repairs+addedIndexes); err != nil {
		return err
	}
	if err := s.backfillIssues(ctx); err != nil {
		return err
	}
	return s.rerankIssues(ctx)
}

// issueRanks names the order issues' stored status and priority ranks follow (meta
// issue_ranks): when api.IssueStatuses or api.IssuePriorities change, the next open recomputes
// every issue's ranks.
func issueRanks() string {
	return strings.Join(api.IssueStatuses, ",") + ";" + strings.Join(api.IssuePriorities, ",")
}

// rerankIssues recomputes issues' status_rank and priority_rank when they were stored in another
// order than this build's (or by a build that did not record one), in one statement.
func (s *Store) rerankIssues(ctx context.Context) error {
	var stored string
	err := s.db.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'issue_ranks'`).Scan(&stored)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if stored == issueRanks() {
		return nil
	}
	rank := func(column string, order []string, args *[]any) string {
		q := `CASE ` + column
		for i, v := range order {
			q += ` WHEN ? THEN ?`
			*args = append(*args, v, i)
		}
		return q + ` ELSE -1 END` // as store.IssueRank ranks a value it does not know
	}
	var args []any
	q := `UPDATE issues SET status_rank = ` + rank("status", api.IssueStatuses, &args) + `, priority_rank = ` + rank("priority", api.IssuePriorities, &args)
	return s.tx(ctx, func(t *txn) error {
		if _, err := t.ExecContext(ctx, q, args...); err != nil {
			return err
		}
		_, err := t.ExecContext(ctx, `INSERT INTO meta (k, v) VALUES ('issue_ranks', ?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`, issueRanks())
		return err
	})
}

func (s *Store) Close() error                  { return s.db.Close() }
func (s *Store) Changes() <-chan struct{}      { return s.notify.C() }
func (s *Store) SchedChanges() <-chan struct{} { return s.schedNotify.C() }
func (s *Store) Ping(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO meta (k, v) VALUES ('ping', ?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`,
		s.now().UTC().Format(time.RFC3339Nano))
	return err
}

// txn is a write transaction. Methods that change observable state set changed (emit does it),
// and waiters are woken only after a successful commit of such a transaction.
type txn struct {
	*sql.Tx
	s       *Store
	now     time.Time
	changed bool
	sched   bool // a change the scheduler decides on: drops cached snapshots, wakes lease polls
	learned bool // measured usage or settings changed: drops cached estimates too
	// Issues that may have become ready to start in this transaction (a blocker of theirs closed,
	// or one was removed), by who: readyEvents checks them once all its changes are made.
	unblocked map[issueRef]string
}

func (s *Store) tx(ctx context.Context, fn func(t *txn) error) error {
	s.writes.Add(1)
	asked := s.stall.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	s.stall.waited(s.stall.now().Sub(asked))
	t := &txn{Tx: tx, s: s, now: s.now()}
	if err := fn(t); err != nil {
		tx.Rollback()
		return err
	}
	if err := t.readyEvents(ctx); err != nil {
		tx.Rollback()
		return err
	}
	// Caches are dropped while this transaction still holds the only connection, so no reader
	// can load state from before the commit after it.
	if t.sched || t.learned {
		s.invalidate(t.learned)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if t.sched {
		s.schedNotify.Broadcast()
	}
	if t.changed || t.sched {
		s.notify.Broadcast()
	}
	return nil
}

// querier is *sql.DB or *txn, so read helpers work in and out of transactions.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func ms(t time.Time) int64 { return t.UnixMilli() }

func fromMs(v int64) time.Time { return time.UnixMilli(v).UTC() }

func fromNullMs(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := fromMs(v.Int64)
	return &t
}

func toJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only plain data is marshalled here
	}
	return string(b)
}

func fromJSON[T any](s string) T {
	var v T
	if s != "" {
		_ = json.Unmarshal([]byte(s), &v)
	}
	return v
}

func emptyIfNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

var idEncoding = base32.NewEncoding("0123456789abcdefghijklmnopqrstuv").WithPadding(base32.NoPadding)

// newID returns prefix + 16 random base32 characters.
func newID(prefix string) string {
	b := make([]byte, 10)
	rand.Read(b) // never returns an error: crypto/rand crashes the program instead (Go 1.24+)
	return prefix + idEncoding.EncodeToString(b)
}

func notFound(what, name, next string) error {
	return api.E(api.CodeNotFound, next, "%s %q not found", what, name)
}

func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint")
}
