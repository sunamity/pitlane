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
// token and their session label, else the token and their agent label, else the token alone.
type AgentSession struct {
	// Key is "session:<id>/token:<name>", "agent:<name>/token:<name>" or "token:<name>".
	Key          string    `json:"key"`
	Agent        string    `json:"agent,omitempty"`
	Session      string    `json:"session,omitempty"`
	SessionTitle string    `json:"session_title,omitempty"`
	Model        string    `json:"model,omitempty"`
	Link         string    `json:"link,omitempty"`
	Token        string    `json:"token"`            // the token that submitted its jobs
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
