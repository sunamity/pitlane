package api

import (
	"maps"
	"time"
)

// Standard optional job labels saying which coding agent session submitted a job. Pitlane does
// not interpret them; agents.list groups by them and the web UI shows them. The CLI and
// `pitlane mcp` fill them from the environment (AgentLabelEnv) unless they are given.
const (
	LabelAgent        = "agent"         // the agent, e.g. "coder"
	LabelSession      = "session"       // its session or thread id
	LabelSessionTitle = "session_title" // what the session is about, for people
	LabelModel        = "model"         // the model it runs on
	LabelLink         = "link"          // an http(s) URL of the session
)

// AgentFromLabels is the agent session the standard agent labels name (nil when none of the
// agent and session labels is set).
func AgentFromLabels(l map[string]string) *WorkAgent {
	if l[LabelAgent] == "" && l[LabelSession] == "" {
		return nil
	}
	return &WorkAgent{Agent: l[LabelAgent], Session: l[LabelSession], SessionTitle: l[LabelSessionTitle], Model: l[LabelModel], Link: l[LabelLink]}
}

// AgentLabelEnv maps each standard agent label to the environment variable it defaults from.
var AgentLabelEnv = [][2]string{
	{LabelAgent, "PITLANE_AGENT"},
	{LabelSession, "PITLANE_SESSION"},
	{LabelSessionTitle, "PITLANE_SESSION_TITLE"},
	{LabelModel, "PITLANE_MODEL"},
	{LabelLink, "PITLANE_LINK"},
}

// WithAgentLabels returns labels plus each standard agent label that labels lack and whose
// environment variable is set. labels itself is not modified.
func WithAgentLabels(labels map[string]string, getenv func(string) string) map[string]string {
	out := maps.Clone(labels)
	for _, le := range AgentLabelEnv {
		if _, given := labels[le[0]]; !given {
			if v := getenv(le[1]); v != "" {
				if out == nil {
					out = map[string]string{}
				}
				out[le[0]] = v
			}
		}
	}
	return out
}

// AgentSession is one agent session's recent jobs (agents.list): jobs grouped by the submitting
// token and their session label, else their agent label, else the submitting token.
type AgentSession struct {
	// Key is "session:<id>/token:<name>", "agent:<name>" or "token:<name>".
	Key          string    `json:"key"`
	Agent        string    `json:"agent,omitempty"`
	Session      string    `json:"session,omitempty"`
	SessionTitle string    `json:"session_title,omitempty"`
	Model        string    `json:"model,omitempty"`
	Link         string    `json:"link,omitempty"`
	Token        string    `json:"token"`            // the token of its newest job
	Branch       string    `json:"branch,omitempty"` // of its newest job
	LastActivity time.Time `json:"last_activity"`
	// Current is its running job, else its oldest queued one.
	Current *AgentJob  `json:"current,omitempty"`
	Passed  int        `json:"passed"`
	Failed  int        `json:"failed"` // failed, error or lost
	Running int        `json:"running"`
	Queued  int        `json:"queued"`
	Jobs    []AgentJob `json:"jobs"` // the newest AgentJobsMax
}

// AgentJob is a job in an AgentSession.
type AgentJob struct {
	ID         string     `json:"id"`
	Seq        int64      `json:"seq"`
	Project    string     `json:"project"`
	Scope      string     `json:"scope"`
	Title      string     `json:"title,omitempty"`
	State      string     `json:"state"`
	Branch     string     `json:"branch,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// AgentJobsMax is how many jobs an AgentSession lists.
const AgentJobsMax = 5

// DefaultSupersedeKey is the supersede key `pitlane run` and MCP jobs_run send: the checkout's
// branch and the session label, so each agent session replaces only its own stale runs. ""
// (supersede nothing) without a session label, which could otherwise match another person's run
// on a branch of the same name with the same token, or without a branch (a detached HEAD).
func DefaultSupersedeKey(branch string, labels map[string]string) string {
	s := labels[LabelSession]
	if branch == "" || s == "" {
		return ""
	}
	return "branch=" + branch + " session=" + s
}
