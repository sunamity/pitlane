package store

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sunamity/pitlane/internal/api"
)

// Rules of issues every store shares (architecture, "Issues").

// IssueInput is an issues.create as the store sees it: Assignee resolved ("me" made a person or
// an agent session).
type IssueInput struct {
	Project, Title, Body, Status, Priority string
	Labels                                 []string
	Assignee                               *api.Assignee
	Actor                                  string
}

// IssueChange is an issues.update as the store sees it: nil fields stay. SetAssignee with a nil
// Assignee unassigns.
type IssueChange struct {
	Title, Body, Status, Priority *string
	Labels                        *[]string
	AddLabels, RemoveLabels       []string
	SetAssignee                   bool
	Assignee                      *api.Assignee
	Revision                      int // 0: no check
}

// IssueFilter selects issues: of Projects (nil: all), in Statuses (none: all), with one of
// Priorities (none: any), with every one of Labels (without case), assigned as Assignee says (""
// anyone, "none" nobody, "agent:<agent>" that agent, else a person's name; without case),
// matching every word of Q in the id, title or labels; ordered by status group, priority (urgent
// first, none last), most recently updated, project and number; a page of at most Limit
// (default api.IssuesPageDefault, at most api.IssuesPageMax) after Cursor.
type IssueFilter struct {
	Projects   []string
	Statuses   []string
	Priorities []string
	Labels     []string
	Assignee   string
	Q          string
	// Deps: "" any, api.DepsBlocked open issues with an open blocker, api.DepsReady todo issues
	// with none.
	Deps   string
	Limit  int
	Cursor *IssueCursor
}

// ActivityPage selects an issue's activity: the latest Limit entries (default
// api.ActivityPageDefault, at most api.ActivityPageMax) before seq Before (0: all).
type ActivityPage struct {
	Before, Limit int
}

// IssueStatuses reads issues.list's status filter.
func IssueStatuses(v string) ([]string, error) {
	switch v {
	case "", "open":
		return []string{api.IssueBacklog, api.IssueTodo, api.IssueInProgress, api.IssueInReview}, nil
	case "closed":
		return []string{api.IssueDone, api.IssueCancelled}, nil
	case "all":
		return nil, nil
	}
	var out []string
	for _, s := range strings.Split(v, ",") {
		s = strings.TrimSpace(s)
		if !slices.Contains(api.IssueStatuses, s) {
			return nil, api.E(api.CodeBadRequest, "", "status %q: want open, closed, all or statuses (%s)", s, strings.Join(api.IssueStatuses, ", "))
		}
		out = append(out, s)
	}
	return out, nil
}

// IssuePriorities reads issues.list's priority filter.
func IssuePriorities(v string) ([]string, error) {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		if !slices.Contains(api.IssuePriorities, p) {
			return nil, api.E(api.CodeBadRequest, "", "priority %q: want %s", p, strings.Join(api.IssuePriorities, ", "))
		}
		out = append(out, p)
	}
	return out, nil
}

func badIssue(format string, args ...any) error {
	return api.E(api.CodeBadRequest, "", format, args...)
}

// CheckStatus accepts a status ("" gives def).
func CheckStatus(s, def string) (string, error) {
	s = cmp.Or(s, def)
	if !slices.Contains(api.IssueStatuses, s) {
		return "", badIssue("status %q: want %s", s, strings.Join(api.IssueStatuses, ", "))
	}
	return s, nil
}

// CheckPriority accepts a priority ("" gives none).
func CheckPriority(p string) (string, error) {
	p = cmp.Or(p, api.PriorityNone)
	if !slices.Contains(api.IssuePriorities, p) {
		return "", badIssue("priority %q: want %s", p, strings.Join(api.IssuePriorities, ", "))
	}
	return p, nil
}

// oneLine accepts a trimmed, non-empty line of at most max bytes of UTF-8 without control
// characters.
func oneLine(what, s string, max int) (string, error) {
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return "", badIssue("%s is empty", what)
	case len(s) > max:
		return "", badIssue("%s is %d bytes; at most %d", what, len(s), max)
	case !utf8.ValidString(s) || strings.ContainsFunc(s, unicode.IsControl):
		return "", badIssue("%s must be one line of UTF-8 without control characters", what)
	}
	return s, nil
}

// CheckTitle normalizes a title: one line of at most api.IssueTitleMax bytes.
func CheckTitle(t string) (string, error) { return oneLine("title", t, api.IssueTitleMax) }

// CheckMarkdown checks a body or comment: at most max bytes of UTF-8 (empty allowed unless
// required).
func CheckMarkdown(what, s string, max int, required bool) error {
	switch {
	case required && strings.TrimSpace(s) == "":
		return badIssue("%s is empty", what)
	case len(s) > max:
		return api.E(api.CodeTooLarge, "shorten it, or attach the rest (issues.attach)", "%s is %d bytes; at most %d", what, len(s), max)
	case !utf8.ValidString(s):
		return badIssue("%s must be UTF-8", what)
	}
	return nil
}

// NormalizeLabels trims labels and drops repeats (without case: the first spelling stays):
// at most api.IssueLabelsMax of at most api.IssueLabelMax bytes, one line each.
func NormalizeLabels(ls []string) ([]string, error) {
	out := []string{}
	for _, l := range ls {
		l, err := oneLine("label", l, api.IssueLabelMax)
		if err != nil {
			return nil, err
		}
		if !HasLabel(out, l) {
			out = append(out, l)
		}
	}
	if len(out) > api.IssueLabelsMax {
		return nil, badIssue("%d labels; at most %d", len(out), api.IssueLabelsMax)
	}
	return out, nil
}

// HasLabel reports whether ls has l, without case.
func HasLabel(ls []string, l string) bool {
	return slices.ContainsFunc(ls, func(x string) bool { return strings.EqualFold(x, l) })
}

// CheckAssignee checks an assignee (nil: none).
func CheckAssignee(a *api.Assignee) error {
	if a == nil {
		return nil
	}
	switch a.Kind {
	case api.AssignPerson:
		if _, err := oneLine("assignee", a.Name, api.AssigneeMax); err != nil {
			return err
		}
		if a.Agent != "" || a.Session != "" || a.SessionTitle != "" || a.Link != "" {
			return badIssue("a person assignee has a name only")
		}
	case api.AssignAgent:
		if a.Agent == "" && a.Session == "" {
			return badIssue("an agent assignee needs agent or session")
		}
		if a.Name != "" {
			return badIssue("an agent assignee has no name: agent, session, session_title, link")
		}
		for _, v := range []string{a.Agent, a.Session, a.SessionTitle, a.Link} {
			if len(v) > api.AssigneeMax || !utf8.ValidString(v) || strings.ContainsFunc(v, unicode.IsControl) {
				return badIssue("assignee: agent fields are one line of at most %d bytes", api.AssigneeMax)
			}
		}
	default:
		return badIssue("assignee kind %q: want person or agent", a.Kind)
	}
	return nil
}

// CheckIssueInput normalizes a new issue: title, body, status (default todo), priority (default
// none), labels and assignee.
func CheckIssueInput(in IssueInput) (IssueInput, error) {
	var err error
	if in.Title, err = CheckTitle(in.Title); err != nil {
		return in, err
	}
	if err = CheckMarkdown("body", in.Body, api.IssueBodyMax, false); err != nil {
		return in, err
	}
	if in.Status, err = CheckStatus(in.Status, api.IssueTodo); err != nil {
		return in, err
	}
	if in.Priority, err = CheckPriority(in.Priority); err != nil {
		return in, err
	}
	if in.Labels, err = NormalizeLabels(in.Labels); err != nil {
		return in, err
	}
	return in, CheckAssignee(in.Assignee)
}

// CheckImport normalizes an imported issue like a new one, and checks its external id, author,
// dates and comments.
func CheckImport(in api.IssueImport) (api.IssueImport, error) {
	n, err := CheckIssueInput(IssueInput{Title: in.Title, Body: in.Body, Status: in.Status, Priority: in.Priority, Labels: in.Labels, Assignee: in.Assignee})
	if err != nil {
		return in, err
	}
	in.Title, in.Status, in.Priority, in.Labels = n.Title, n.Status, n.Priority, n.Labels
	if in.Number < 0 || in.Number > api.IssueNumberMax {
		return in, badIssue("number %d: want 1 to %d, or none for the next", in.Number, api.IssueNumberMax)
	}
	if _, err := oneLine("external.system", in.External.System, 50); err != nil {
		return in, err
	}
	if _, err := oneLine("external.id", in.External.ID, api.ExternalIDMax); err != nil {
		return in, err
	}
	if in.External.URL != "" {
		if err := api.CheckExternalURL(in.External.URL); err != nil {
			return in, badIssue("external.url: %v", err)
		}
	}
	if in.CreatedBy, err = oneLine("created_by", in.CreatedBy, api.AssigneeMax); err != nil {
		return in, err
	}
	if in.CreatedAt.IsZero() {
		return in, badIssue("created_at is required")
	}
	for i, c := range in.Comments {
		if _, err := oneLine("comments[].external_id", c.ExternalID, api.ExternalIDMax); err != nil {
			return in, err
		}
		if in.Comments[i].By, err = oneLine("comments[].by", c.By, api.AssigneeMax); err != nil {
			return in, err
		}
		if c.At.IsZero() {
			return in, badIssue("comments[].at is required")
		}
		if err := CheckMarkdown("comment", c.Body, api.IssueCommentMax, true); err != nil {
			return in, err
		}
	}
	return in, nil
}

// IssueSearchText is what issues.list's q searches, folded (api.FoldName) as the words are:
// the issue's id, title and labels.
func IssueSearchText(key, title string, labels []string) string {
	return api.FoldName(key + " " + title + " " + strings.Join(labels, " "))
}

// AssigneeIndex is how an assignee is filtered: its kind and its folded name (a person's) or
// agent (an agent session's); "" and "" for none.
func AssigneeIndex(a *api.Assignee) (kind, fold string) {
	switch {
	case a == nil:
		return "", ""
	case a.Kind == api.AssignAgent:
		return a.Kind, api.FoldName(a.Agent)
	}
	return a.Kind, api.FoldName(a.Name)
}

// FoldLabels are labels as a label filter compares them (api.FoldName).
func FoldLabels(ls []string) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = api.FoldName(l)
	}
	return out
}

// IssueRank is an issue's place in lists: its status group (api.IssueStatuses), then its
// priority (api.IssuePriorities).
func IssueRank(status, priority string) (int, int) {
	return slices.Index(api.IssueStatuses, status), slices.Index(api.IssuePriorities, priority)
}

// IssueCursor is where a page of issues.list ended: the sort key of its last issue (status and
// priority rank, updated_at in ms, project, number).
type IssueCursor struct {
	Status, Priority int
	Updated          int64
	Project          string
	Number           int
}

// String is the cursor as issues.list hands it out: opaque, URL-safe.
func (c IssueCursor) String() string {
	b, _ := json.Marshal([]any{c.Status, c.Priority, c.Updated, c.Project, c.Number})
	return base64.RawURLEncoding.EncodeToString(b)
}

// ParseIssueCursor reads a cursor issues.list handed out.
// A cursor is all of its five fields, each of its type and in range: a short or malformed one
// is refused, never read as the start of the list.
func ParseIssueCursor(s string) (IssueCursor, error) {
	var c IssueCursor
	bad := api.E(api.CodeBadRequest, "issues.list without cursor, then pass each page's next as it is", "cursor %q is not one issues.list handed out", s)
	b, err := base64.RawURLEncoding.DecodeString(s)
	var fields []json.RawMessage
	if err != nil || json.Unmarshal(b, &fields) != nil || len(fields) != 5 {
		return c, bad
	}
	for i, dst := range []any{&c.Status, &c.Priority, &c.Updated, &c.Project, &c.Number} {
		if string(fields[i]) == "null" || json.Unmarshal(fields[i], dst) != nil {
			return c, bad
		}
	}
	if c.Status < -1 || c.Status >= len(api.IssueStatuses) || c.Priority < -1 || c.Priority >= len(api.IssuePriorities) || c.Updated < 0 ||
		!ValidName(c.Project) || c.Number <= 0 {
		return c, bad
	}
	return c, nil
}
