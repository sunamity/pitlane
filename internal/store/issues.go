package store

import (
	"cmp"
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
// Priorities (none: any), with every one of Labels, assigned as Assignee says ("" anyone,
// "none" nobody, "agent:<agent>" that agent, else a person's name), matching every word of Q in
// the title, key or labels; at most Limit (default 200, maximum 1000).
type IssueFilter struct {
	Projects   []string
	Statuses   []string
	Priorities []string
	Labels     []string
	Assignee   string
	Q          string
	Limit      int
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
	if in.Number < 0 {
		return in, badIssue("number %d: want a positive number, or none for the next", in.Number)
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

// IssueMatches reports whether an issue passes f's priority, label, assignee and text filters
// (the store selects projects and statuses).
func IssueMatches(is api.Issue, f IssueFilter) bool {
	if len(f.Priorities) > 0 && !slices.Contains(f.Priorities, is.Priority) {
		return false
	}
	for _, l := range f.Labels {
		if !HasLabel(is.Labels, l) {
			return false
		}
	}
	a := is.Assignee
	switch agent, isAgent := strings.CutPrefix(f.Assignee, "agent:"); {
	case f.Assignee == "":
	case f.Assignee == "none":
		if a != nil {
			return false
		}
	case isAgent:
		if a == nil || a.Kind != api.AssignAgent || !strings.EqualFold(a.Agent, agent) {
			return false
		}
	default:
		if a == nil || a.Kind != api.AssignPerson || !api.SameSubmitter(a.Name, f.Assignee) {
			return false
		}
	}
	text := strings.ToLower(is.Key + " " + is.Title + " " + strings.Join(is.Labels, " "))
	for _, w := range strings.Fields(strings.ToLower(f.Q)) {
		if !strings.Contains(text, w) {
			return false
		}
	}
	return true
}

// SortIssues orders issues as lists show them: by status group (api.IssueStatuses), then by
// priority (urgent first, none last), then most recently updated, then by project and number.
func SortIssues(is []api.Issue) {
	slices.SortStableFunc(is, func(a, b api.Issue) int {
		return cmp.Or(
			cmp.Compare(slices.Index(api.IssueStatuses, a.Status), slices.Index(api.IssueStatuses, b.Status)),
			cmp.Compare(slices.Index(api.IssuePriorities, a.Priority), slices.Index(api.IssuePriorities, b.Priority)),
			b.UpdatedAt.Compare(a.UpdatedAt),
			cmp.Compare(a.Project, b.Project),
			cmp.Compare(b.Number, a.Number),
		)
	})
}
