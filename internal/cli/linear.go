package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
)

// ---- issue import linear ----
//
// pitlane issue import linear reads a Linear team's issues and their comments over Linear's
// GraphQL API and upserts each one with issues.import, keeping its number (WEB-12 stays
// WEB-12). Images in descriptions and comments that Linear hosts (behind the API key) are copied
// in as attachments of the body or the comment; the Markdown keeps the original link. An
// attachment's caption is "linear: <source URL without its query>", which is how a re-run knows
// it is there already. Docs: operations.md, "Import from Linear".

const (
	linearAPIURL     = "https://api.linear.app/graphql"
	linearUploadsURL = "https://uploads.linear.app/"
	linearSystem     = "linear"
	// linearCaption starts the caption of an image copied from Linear; the source URL follows.
	linearCaption  = "linear: "
	linearImageMax = 25 << 20 // bytes of one downloaded image (the server's attachment_max may be lower)
	// linearCommentChunk comments go in one issues.import request (bodies are up to 16 KiB).
	linearCommentChunk = 100
	linearIssuesPage   = 25  // issues per page: comments and labels inside multiply the query's complexity
	linearCommentsPage = 100 // comments per page when an issue has more than the issues page carries
	// Linear's rate limit: at most linearAttempts tries of a request, waiting what Linear says
	// (Retry-After, else the reset of an exhausted X-RateLimit-* budget), else backing off from
	// linearBackoff with jitter; a wait over linearMaxWait stops instead.
	linearAttempts = 5
	linearBackoff  = 2 * time.Second
	linearMaxWait  = 5 * time.Minute
	// codeLinear is the error code of a failure on Linear's side (the CLI's own, never the server's).
	codeLinear = "linear"
)

// linearOpenStates and linearAllStates are the workflow state types --state open and all import.
var (
	linearOpenStates = []string{"triage", "backlog", "unstarted", "started"}
	linearAllStates  = append(slices.Clone(linearOpenStates), "completed", "canceled")
)

const linearImportUsage = "linear --team KEY [--project P] [--state open|all] [--dry-run] [--json]"

func (a *App) issueImport(ctx context.Context, args []string) int {
	if len(args) == 0 || args[0] != "linear" {
		if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
			fmt.Fprintln(a.Stdout, "Usage: pitlane issue import "+linearImportUsage)
			return 0
		}
		fmt.Fprintln(a.Stderr, "Usage: pitlane issue import "+linearImportUsage)
		fmt.Fprintln(a.Stderr, "pitlane: import from where? Linear is the one source so far: pitlane issue import linear --team KEY")
		return ExitUsage
	}
	cf := a.newFlags("issue import", linearImportUsage+"\n\nReads LINEAR_API_KEY from the environment. Needs an admin token (issues.import).")
	team := cf.String("team", "", "the Linear team's key, e.g. WEB: the project's issues.key must be the same")
	project := cf.String("project", "", "the Pitlane project (default: `project:` in ./.pitlane.yml)")
	state := cf.String("state", "open", "open (triage, backlog, unstarted, started) or all (also completed and canceled)")
	dryRun := cf.Bool("dry-run", false, "show what would be imported; write nothing")
	if _, code, ok := a.parseExact(cf, args[1:], 0); !ok {
		return code
	}
	key := strings.ToUpper(strings.TrimSpace(*team))
	if key == "" {
		return a.usageErr(cf, "--team is required: the Linear team's key (the WEB of WEB-12)")
	}
	var types []string
	switch *state {
	case "open":
		types = linearOpenStates
	case "all":
		types = linearAllStates
	default:
		return a.usageErr(cf, "--state %q: want open or all", *state)
	}
	apiKey := strings.TrimSpace(a.Env.Getenv("LINEAR_API_KEY"))
	if apiKey == "" {
		return a.usageErr(cf, "set LINEAR_API_KEY to a Linear personal API key (create one in Linear's settings)")
	}
	if *project == "" {
		wd, _ := a.Getwd()
		*project = repoProject(ctx, wd)
	}
	if *project == "" {
		return a.usageErr(cf, "--project is required (or set `project:` in .pitlane.yml)")
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var p api.Project
	if err := c.Do(ctx, "projects.get", map[string]string{"project": *project}, nil, nil, &p); err != nil {
		return a.fail(cf.c, err)
	}
	if have := p.Spec.IssueKey(); have != key {
		return a.fail(cf.c, api.E(api.CodeInvalidSpec, fmt.Sprintf("set `issues: {key: %s}` in project %s's spec and apply it (pitlane project apply), then import again", key, p.Name),
			"project %s's issue key is %s, the Linear team's is %s: imported issues keep their numbers, so the keys must be the same", p.Name, dash(have), key))
	}
	lin, err := newLinearClient(a.Env.Getenv, apiKey)
	if lin != nil {
		lin.progress = a.Stderr
		if a.Sleep != nil {
			lin.sleep = a.Sleep
		}
	}
	if err != nil {
		return a.fail(cf.c, err)
	}
	im := &linearImport{a: a, c: c, lin: lin, team: key, project: p.Name, json: cf.c.json,
		rep: linearReport{Team: key, Project: p.Name, State: *state, DryRun: *dryRun, Issues: []linearItem{}, Skipped: []linearSkip{}}}
	issues, err := lin.issues(ctx, key, types)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if *dryRun {
		return im.dryRun(issues)
	}
	for _, li := range issues {
		if err := im.importOne(ctx, li); err != nil {
			return a.fail(cf.c, err)
		}
	}
	return im.summary()
}

// linearImport is one run of the importer.
type linearImport struct {
	a       *App
	c       *client.Client
	lin     *linearClient
	team    string
	project string
	json    bool
	rep     linearReport
}

// linearReport is what the importer did (--json prints it).
type linearReport struct {
	Team        string       `json:"team"`
	Project     string       `json:"project"`
	State       string       `json:"state"`
	DryRun      bool         `json:"dry_run"`
	Issues      []linearItem `json:"issues"`
	Created     int          `json:"created"`
	Updated     int          `json:"updated"`
	Unchanged   int          `json:"unchanged"`
	Comments    int          `json:"comments"`    // added now (dry run: to import)
	Attachments int          `json:"attachments"` // added now (dry run: images found)
	Skipped     []linearSkip `json:"skipped"`
}

// linearItem is one issue of the report.
type linearItem struct {
	Key      string `json:"key"`
	LinearID string `json:"linear_id"`
	Title    string `json:"title"`
	Status   string `json:"status"`
	Priority string `json:"priority"`
	// Result: created, updated, unchanged or skipped (dry run: import).
	Result      string   `json:"result"`
	Fields      []string `json:"fields,omitempty"` // updated: what changed
	Comments    int      `json:"comments"`
	Attachments int      `json:"attachments"`
}

// linearSkip is something not imported, and why.
type linearSkip struct {
	Key    string `json:"key"`
	What   string `json:"what"` // issue, comment <id>, image <url>, label <name>
	Reason string `json:"reason"`
}

func (im *linearImport) skip(key, what, reason string) {
	im.rep.Skipped = append(im.rep.Skipped, linearSkip{Key: key, What: what, Reason: reason})
}

// progress is where per-issue lines go: stdout, or stderr when stdout carries --json.
func (im *linearImport) progress() io.Writer {
	if im.json {
		return im.a.Stderr
	}
	return im.a.Stdout
}

// prepared is a Linear issue mapped for issues.import, with its images: round 0 the body's, a
// comment's under its external id.
type prepared struct {
	in       api.IssueImport
	key      string
	body     []string
	comments map[string][]string
}

// prepare maps a Linear issue; ok is false when it cannot be imported (recorded as skipped).
func (im *linearImport) prepare(li linearIssue) (prepared, bool) {
	key := api.IssueID(im.team, int(li.Number))
	if li.Identifier != "" && !strings.EqualFold(li.Identifier, key) {
		im.skip(li.Identifier, "issue", fmt.Sprintf("its id is not %s-<number> (%s)", im.team, key))
		return prepared{}, false
	}
	status, ok := linearStatus(li.State.Type, li.State.Name)
	if !ok {
		im.skip(key, "issue", fmt.Sprintf("unknown workflow state type %q", li.State.Type))
		return prepared{}, false
	}
	body := strings.ToValidUTF8(li.Description, "\uFFFD")
	if len(body) > api.IssueBodyMax {
		im.skip(key, "issue", fmt.Sprintf("the description is %s; Pitlane keeps at most %s", api.FormatSize(int64(len(body))), api.FormatSize(api.IssueBodyMax)))
		return prepared{}, false
	}
	in := api.IssueImport{Number: int(li.Number), Title: oneLineCut(li.Title, api.IssueTitleMax), Body: body, Status: status,
		Priority: linearPriority(li.Priority), CreatedBy: cmp.Or(linearPerson(li.Creator), linearSystem), CreatedAt: li.CreatedAt, UpdatedAt: li.UpdatedAt,
		External: api.IssueExternal{System: linearSystem, ID: li.ID, URL: li.URL}}
	if in.Title == "" {
		in.Title = "(untitled)"
	}
	if api.CheckExternalURL(in.External.URL) != nil {
		in.External.URL = ""
	}
	switch status {
	case api.IssueDone:
		in.ClosedAt = li.CompletedAt
	case api.IssueCancelled:
		in.ClosedAt = li.CanceledAt
	}
	if name := linearPerson(li.Assignee); name != "" {
		in.Assignee = &api.Assignee{Kind: api.AssignPerson, Name: name}
	}
	for _, l := range li.Labels.Nodes {
		name := oneLineCut(l.Name, api.IssueLabelMax)
		switch {
		case name == "" || slices.ContainsFunc(in.Labels, func(x string) bool { return strings.EqualFold(x, name) }):
		case len(in.Labels) == api.IssueLabelsMax:
			im.skip(key, "label "+name, fmt.Sprintf("an issue has at most %d labels", api.IssueLabelsMax))
		default:
			in.Labels = append(in.Labels, name)
		}
	}
	slices.Sort(in.Labels)
	pr := prepared{in: in, key: key, body: linearImages(body, im.lin.uploads), comments: map[string][]string{}}
	cs := slices.Clone(li.Comments.Nodes)
	slices.SortStableFunc(cs, func(x, y linearComment) int { return x.CreatedAt.Compare(y.CreatedAt) })
	for _, lc := range cs {
		text := strings.ToValidUTF8(lc.Body, "\uFFFD")
		switch {
		case strings.TrimSpace(text) == "":
			im.skip(key, "comment "+lc.ID, "it has no text")
			continue
		case len(text) > api.IssueCommentMax:
			im.skip(key, "comment "+lc.ID, fmt.Sprintf("it is %s; Pitlane keeps at most %s", api.FormatSize(int64(len(text))), api.FormatSize(api.IssueCommentMax)))
			continue
		}
		by := linearPerson(lc.User)
		if by == "" && lc.BotActor != nil {
			by = oneLineCut(lc.BotActor.Name, api.AssigneeMax)
		}
		pr.in.Comments = append(pr.in.Comments, api.ImportComment{ExternalID: lc.ID, By: cmp.Or(by, linearSystem), At: lc.CreatedAt, Body: text})
		if imgs := linearImages(text, im.lin.uploads); len(imgs) > 0 {
			pr.comments[lc.ID] = imgs
		}
	}
	return pr, true
}

func (im *linearImport) dryRun(issues []linearIssue) int {
	w := im.progress()
	tw := im.a.table()
	if !im.json {
		fmt.Fprintln(tw, "ID\tSTATUS\tPRIORITY\tCOMMENTS\tIMAGES\tTITLE")
	}
	for _, li := range issues {
		pr, ok := im.prepare(li)
		if !ok {
			continue
		}
		images := len(pr.body)
		for _, imgs := range pr.comments {
			images += len(imgs)
		}
		im.rep.Issues = append(im.rep.Issues, linearItem{Key: pr.key, LinearID: li.ID, Title: pr.in.Title, Status: pr.in.Status, Priority: pr.in.Priority,
			Result: "import", Comments: len(pr.in.Comments), Attachments: images})
		im.rep.Comments += len(pr.in.Comments)
		im.rep.Attachments += images
		if !im.json {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%s\n", pr.key, pr.in.Status, pr.in.Priority, len(pr.in.Comments), images, truncate(pr.in.Title, 60))
		}
	}
	if im.json {
		im.a.printJSON(im.rep)
		return 0
	}
	tw.Flush()
	fmt.Fprintf(w, "dry run: would import %d issues of Linear team %s into %s, with %d comments and %d images; nothing was written\n",
		len(im.rep.Issues), im.team, im.project, im.rep.Comments, im.rep.Attachments)
	fmt.Fprintln(w, "issues imported before are updated, and only comments and images they lack are added")
	im.printSkipped(w)
	return 0
}

// importOne upserts one issue and copies in its images. Errors that concern only this issue are
// recorded as skipped; others (the server, the token, Linear) stop the run.
func (im *linearImport) importOne(ctx context.Context, li linearIssue) error {
	w := im.progress()
	pr, ok := im.prepare(li)
	if !ok {
		fmt.Fprintf(w, "%s skipped: %s\n", im.rep.Skipped[len(im.rep.Skipped)-1].Key, im.rep.Skipped[len(im.rep.Skipped)-1].Reason)
		return nil
	}
	item := linearItem{Key: pr.key, LinearID: li.ID, Title: pr.in.Title, Status: pr.in.Status, Priority: pr.in.Priority}
	var res api.IssueImportResult
	all := pr.in.Comments
	for i := 0; i == 0 || i < len(all); i += linearCommentChunk {
		in := pr.in
		in.Comments = all[i:min(i+linearCommentChunk, len(all))]
		var r api.IssueImportResult
		if err := im.c.Do(ctx, "issues.import", map[string]string{"project": im.project}, nil, in, &r); err != nil {
			if e := api.AsError(err); e.Code == api.CodeConflict || e.Code == api.CodeBadRequest || e.Code == api.CodeTooLarge {
				im.skip(pr.key, "issue", e.Message)
				item.Result = "skipped"
				im.rep.Issues = append(im.rep.Issues, item)
				fmt.Fprintf(w, "%s skipped: %s\n", pr.key, e.Message)
				return nil
			}
			return err
		}
		res.Issue, res.Created, res.Comments = r.Issue, res.Created || r.Created, res.Comments+r.Comments
		for _, f := range r.Fields {
			if !slices.Contains(res.Fields, f) {
				res.Fields = append(res.Fields, f)
			}
		}
	}
	item.Fields, item.Comments = res.Fields, res.Comments
	attached, err := im.attachImages(ctx, pr, res.Issue)
	if err != nil {
		return err
	}
	item.Attachments = attached
	var what []string
	if len(res.Fields) > 0 && !res.Created {
		what = append(what, strings.Join(res.Fields, ", "))
	}
	if res.Comments > 0 {
		what = append(what, plural(res.Comments, "comment"))
	}
	if attached > 0 {
		what = append(what, plural(attached, "image"))
	}
	switch {
	case res.Created:
		item.Result = "created"
		im.rep.Created++
	case len(what) > 0:
		item.Result = "updated"
		im.rep.Updated++
	default:
		item.Result = "unchanged"
		im.rep.Unchanged++
	}
	im.rep.Comments += res.Comments
	im.rep.Attachments += attached
	im.rep.Issues = append(im.rep.Issues, item)
	if len(what) > 0 {
		fmt.Fprintf(w, "%s %s: %s\n", pr.key, item.Result, strings.Join(what, "; "))
	} else {
		fmt.Fprintf(w, "%s %s\n", pr.key, item.Result)
	}
	return nil
}

// attachImages copies the issue's Linear-hosted images it does not have yet: the body's to the
// body (round 0), a comment's to that comment (its seq). It returns how many it attached.
func (im *linearImport) attachImages(ctx context.Context, pr prepared, is api.Issue) (int, error) {
	type place struct {
		round  int
		source string
	}
	have := map[place]bool{}
	for _, at := range is.Attachments {
		if src, ok := strings.CutPrefix(at.Caption, linearCaption); ok {
			have[place{at.Round, src}] = true
		}
	}
	seqs := map[string]int{}
	for _, e := range is.Activity {
		if e.Kind == api.ActComment && e.ExternalID != "" {
			seqs[e.ExternalID] = e.Seq
		}
	}
	type todo struct {
		round int
		url   string
		what  string
	}
	var list []todo
	for _, u := range pr.body {
		list = append(list, todo{0, u, "image " + u})
	}
	for _, c := range pr.in.Comments {
		seq, ok := seqs[c.ExternalID]
		for _, u := range pr.comments[c.ExternalID] {
			if !ok {
				im.skip(pr.key, "image "+u, "its comment "+c.ExternalID+" is not on the issue")
				continue
			}
			list = append(list, todo{seq, u, "image " + u})
		}
	}
	n := 0
	for _, t := range list {
		p := place{t.round, linearSource(t.url)}
		caption := linearCaption + p.source
		if have[p] {
			continue
		}
		if len(caption) > api.CaptionMax {
			im.skip(pr.key, t.what, "its URL is too long for a caption, which is how re-runs find it")
			continue
		}
		data, err := im.lin.download(ctx, t.url)
		if err != nil {
			im.skip(pr.key, t.what, err.Error())
			continue
		}
		q := url.Values{"kind": {api.AttachImage}, "caption": {caption}}
		if t.round > 0 {
			q.Set("comment", strconv.Itoa(t.round))
		}
		var at api.Attachment
		if err := im.c.Do(ctx, "issues.attach", issuePath(pr.key), q, bytes.NewReader(data), &at); err != nil {
			e := api.AsError(err)
			if e.Code == api.CodeBadRequest || e.Code == api.CodeTooLarge || e.Code == api.CodeUnsupportedType {
				im.skip(pr.key, t.what, e.Message)
				continue
			}
			return n, err
		}
		have[p] = true
		n++
	}
	return n, nil
}

func (im *linearImport) summary() int {
	w := im.progress()
	r := im.rep
	if im.json {
		im.a.printJSON(r)
	} else {
		fmt.Fprintf(w, "imported Linear team %s into %s: %d created, %d updated, %d unchanged; %s and %s added\n",
			im.team, im.project, r.Created, r.Updated, r.Unchanged, plural(r.Comments, "comment"), plural(r.Attachments, "image"))
		im.printSkipped(w)
	}
	for _, it := range r.Issues {
		if it.Result == "skipped" {
			return ExitFailed
		}
	}
	for _, s := range r.Skipped {
		if s.What == "issue" {
			return ExitFailed
		}
	}
	return 0
}

func (im *linearImport) printSkipped(w io.Writer) {
	if len(im.rep.Skipped) == 0 {
		return
	}
	fmt.Fprintf(w, "skipped %d:\n", len(im.rep.Skipped))
	for _, s := range im.rep.Skipped {
		fmt.Fprintf(w, "  %s %s: %s\n", s.Key, s.What, s.Reason)
	}
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return strconv.Itoa(n) + " " + what + "s"
}

// ---- mapping ----

// linearStatus maps a Linear workflow state (its type, and its name for review states).
func linearStatus(typ, name string) (string, bool) {
	switch typ {
	case "triage", "backlog":
		return api.IssueBacklog, true
	case "unstarted":
		return api.IssueTodo, true
	case "started":
		if strings.Contains(strings.ToLower(name), "review") {
			return api.IssueInReview, true
		}
		return api.IssueInProgress, true
	case "completed":
		return api.IssueDone, true
	case "canceled":
		return api.IssueCancelled, true
	}
	return "", false
}

// linearPriority maps Linear's priority number (0 none, 1 urgent ... 4 low).
func linearPriority(p float64) string {
	switch p {
	case 1:
		return api.PriorityUrgent
	case 2:
		return api.PriorityHigh
	case 3:
		return api.PriorityMedium
	case 4:
		return api.PriorityLow
	}
	return api.PriorityNone
}

// linearPerson is how Pitlane names a Linear user: the email, else the name ("" for none).
func linearPerson(u *linearUser) string {
	if u == nil {
		return ""
	}
	for _, s := range []string{u.Email, u.Name, u.DisplayName} {
		if s = oneLineCut(s, api.AssigneeMax); s != "" {
			return s
		}
	}
	return ""
}

// oneLineCut makes s one line of valid UTF-8 (control characters become spaces) of at most max
// bytes, cut at a character with "…" when it is longer.
func oneLineCut(s string, max int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s))
	if len(s) <= max {
		return s
	}
	cut := max - len("…")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut]) + "…"
}

// mdImage is a Markdown image: ![alt](url "title"), the url optionally in <>.
var mdImage = regexp.MustCompile(`!\[[^\]]*\]\(\s*<?([^\s)<>]+)>?(?:\s+"[^"]*")?\s*\)`)

// linearImages are the distinct images of md hosted on Linear's upload host, in order.
func linearImages(md string, uploads *url.URL) []string {
	var out []string
	for _, m := range mdImage.FindAllStringSubmatch(md, -1) {
		if u, err := url.Parse(m[1]); err == nil && isUpload(u, uploads) && !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

// isUpload reports whether u is on Linear's upload host (scheme and host exactly, under its path):
// only such URLs get the API key.
func isUpload(u, uploads *url.URL) bool {
	return u.Scheme == uploads.Scheme && strings.EqualFold(u.Host, uploads.Host) && u.User == nil && strings.HasPrefix(u.Path, uploads.Path)
}

// linearSource is an upload URL without its query and fragment (signatures that may change).
func linearSource(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.RawQuery, u.Fragment = "", ""
	return u.String()
}

// ---- Linear's API ----

type linearUser struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Email       string `json:"email"`
}

type linearPageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

type linearComment struct {
	ID        string      `json:"id"`
	Body      string      `json:"body"`
	CreatedAt time.Time   `json:"createdAt"`
	User      *linearUser `json:"user"`
	BotActor  *struct {
		Name string `json:"name"`
	} `json:"botActor"`
}

type linearComments struct {
	Nodes    []linearComment `json:"nodes"`
	PageInfo linearPageInfo  `json:"pageInfo"`
}

type linearIssue struct {
	ID          string     `json:"id"`
	Identifier  string     `json:"identifier"`
	Number      float64    `json:"number"` // a Float in Linear's schema
	Title       string     `json:"title"`
	Description string     `json:"description"`
	URL         string     `json:"url"`
	Priority    float64    `json:"priority"` // a Float: 0 none, 1 urgent ... 4 low
	CreatedAt   time.Time  `json:"createdAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
	CompletedAt *time.Time `json:"completedAt"`
	CanceledAt  *time.Time `json:"canceledAt"`
	State       struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"state"`
	Labels struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
	Assignee *linearUser    `json:"assignee"`
	Creator  *linearUser    `json:"creator"`
	Comments linearComments `json:"comments"`
}

const linearCommentFields = `nodes { id body createdAt user { name displayName email } botActor { name } } pageInfo { hasNextPage endCursor }`

var linearIssuesQuery = `query PitlaneIssues($team: String!, $types: [String!], $after: String) {
  team(id: $team) {
    issues(first: ` + strconv.Itoa(linearIssuesPage) + `, after: $after, orderBy: createdAt, filter: { state: { type: { in: $types } } }) {
      nodes {
        id identifier number title description url priority createdAt updatedAt completedAt canceledAt
        state { name type }
        labels(first: 50) { nodes { name } }
        assignee { name displayName email }
        creator { name displayName email }
        comments(first: 20) { ` + linearCommentFields + ` }
      }
      pageInfo { hasNextPage endCursor }
    }
  }
}`

var linearCommentsQuery = `query PitlaneComments($issue: String!, $after: String) {
  issue(id: $issue) { comments(first: ` + strconv.Itoa(linearCommentsPage) + `, after: $after) { ` + linearCommentFields + ` } }
}`

const linearTeamsQuery = `query PitlaneTeams { teams(first: 250) { nodes { id key name } } }`

// linearClient talks to Linear's GraphQL API and its upload host with a personal API key, which
// it never prints and never sends anywhere else.
type linearClient struct {
	http     *http.Client
	api      string
	key      string
	uploads  *url.URL
	progress io.Writer                                  // where waits for the rate limit are announced
	sleep    func(context.Context, time.Duration) error // waits them out
}

// sleepCtx waits d, or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// linearEndpoint reads an endpoint override: https, or http on a loopback host (tests), so the
// key never crosses a network in the clear.
func linearEndpoint(name, raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return nil, api.E(api.CodeBadRequest, "", "%s is not a URL", name)
	}
	h := u.Hostname()
	ip := net.ParseIP(h)
	if u.Scheme != "https" && !(u.Scheme == "http" && (h == "localhost" || ip != nil && ip.IsLoopback())) {
		return nil, api.E(api.CodeBadRequest, "unset "+name+", or give an https URL", "%s must be https (plain http only to a loopback host): it carries the API key", name)
	}
	return u, nil
}

// newLinearClient reads the endpoints (PITLANE_LINEAR_URL and PITLANE_LINEAR_UPLOADS_URL override
// them, for tests) and keeps the key.
func newLinearClient(getenv func(string) string, key string) (*linearClient, error) {
	apiURL, err := linearEndpoint("PITLANE_LINEAR_URL", cmp.Or(getenv("PITLANE_LINEAR_URL"), linearAPIURL))
	if err != nil {
		return nil, err
	}
	up, err := linearEndpoint("PITLANE_LINEAR_UPLOADS_URL", cmp.Or(getenv("PITLANE_LINEAR_UPLOADS_URL"), linearUploadsURL))
	if err != nil {
		return nil, err
	}
	l := &linearClient{api: apiURL.String(), key: key, uploads: up, progress: io.Discard, sleep: sleepCtx}
	l.http = &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		// The key goes to the upload host only (Go drops it on a redirect to another host too).
		if !isUpload(req.URL, l.uploads) {
			req.Header.Del("Authorization")
		}
		return nil
	}}
	return l, nil
}

// query runs a GraphQL query and decodes its data into out.
func (l *linearClient) query(ctx context.Context, q string, vars map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{"query": q, "variables": vars})
	if err != nil {
		return err
	}
	resp, raw, err := l.send(ctx, "API", 64<<20, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "POST", l.api, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", l.key) // a personal API key goes bare, without Bearer
		return req, nil
	})
	if err != nil {
		if api.IsCode(err, codeLinear) || errors.Is(err, context.Canceled) {
			return err
		}
		return api.E(codeLinear, "", "Linear: %v", err)
	}
	var r struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	jerr := json.Unmarshal(raw, &r)
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return api.E(api.CodeUnauthorized, "create a personal API key in Linear's settings and set LINEAR_API_KEY to it",
			"Linear refused the API key (HTTP %d)", resp.StatusCode)
	case len(r.Errors) > 0:
		return api.E(codeLinear, "", "Linear: %s", r.Errors[0].Message)
	case resp.StatusCode != http.StatusOK || jerr != nil:
		return api.E(codeLinear, "", "Linear answered HTTP %d", resp.StatusCode)
	}
	return json.Unmarshal(r.Data, out)
}

// issues reads the team's issues of the given state types with all their comments, by number.
func (l *linearClient) issues(ctx context.Context, teamKey string, types []string) ([]linearIssue, error) {
	var teams struct {
		Teams struct {
			Nodes []struct{ ID, Key, Name string } `json:"nodes"`
		} `json:"teams"`
	}
	if err := l.query(ctx, linearTeamsQuery, nil, &teams); err != nil {
		return nil, err
	}
	teamID := ""
	var keys []string
	for _, t := range teams.Teams.Nodes {
		keys = append(keys, t.Key)
		if strings.EqualFold(t.Key, teamKey) {
			teamID = t.ID
		}
	}
	if teamID == "" {
		return nil, api.E(api.CodeNotFound, "--team "+strings.Join(keys, " or --team "), "the Linear API key sees no team %s", teamKey)
	}
	var out []linearIssue
	after := ""
	for {
		var page struct {
			Team struct {
				Issues struct {
					Nodes    []linearIssue  `json:"nodes"`
					PageInfo linearPageInfo `json:"pageInfo"`
				} `json:"issues"`
			} `json:"team"`
		}
		vars := map[string]any{"team": teamID, "types": types}
		if after != "" {
			vars["after"] = after
		}
		if err := l.query(ctx, linearIssuesQuery, vars, &page); err != nil {
			return nil, err
		}
		for _, li := range page.Team.Issues.Nodes {
			if li.Comments.PageInfo.HasNextPage {
				more, err := l.comments(ctx, li.ID, li.Comments.PageInfo.EndCursor)
				if err != nil {
					return nil, err
				}
				li.Comments.Nodes = append(li.Comments.Nodes, more...)
			}
			out = append(out, li)
		}
		pi := page.Team.Issues.PageInfo
		if !pi.HasNextPage || pi.EndCursor == "" || pi.EndCursor == after {
			break
		}
		after = pi.EndCursor
	}
	slices.SortFunc(out, func(x, y linearIssue) int { return cmp.Compare(x.Number, y.Number) })
	return out, nil
}

// comments reads an issue's comments after a cursor.
func (l *linearClient) comments(ctx context.Context, issueID, after string) ([]linearComment, error) {
	var out []linearComment
	for {
		var page struct {
			Issue struct {
				Comments linearComments `json:"comments"`
			} `json:"issue"`
		}
		if err := l.query(ctx, linearCommentsQuery, map[string]any{"issue": issueID, "after": after}, &page); err != nil {
			return nil, err
		}
		out = append(out, page.Issue.Comments.Nodes...)
		pi := page.Issue.Comments.PageInfo
		if !pi.HasNextPage || pi.EndCursor == "" || pi.EndCursor == after {
			return out, nil
		}
		after = pi.EndCursor
	}
}

// download fetches an image from the upload host with the API key: at most linearImageMax
// bytes, and only PNG, JPEG, GIF or WebP (by its bytes).
func (l *linearClient) download(ctx context.Context, raw string) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil || !isUpload(u, l.uploads) {
		return nil, errors.New("not on Linear's upload host")
	}
	resp, data, err := l.send(ctx, "image", linearImageMax+1, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", l.key)
		return req, nil
	})
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		if api.IsCode(err, codeLinear) {
			return nil, errors.New(api.AsError(err).Message)
		}
		return nil, fmt.Errorf("download: %v", err)
	}
	switch {
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("download: HTTP %d", resp.StatusCode)
	case len(data) > linearImageMax:
		return nil, fmt.Errorf("larger than %s", api.FormatSize(linearImageMax))
	}
	switch typ := http.DetectContentType(data); typ {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return data, nil
	default:
		return nil, fmt.Errorf("not a PNG, JPEG, GIF or WebP image (%s)", typ)
	}
}

// send sends the request mk makes and reads at most limit bytes of the answer, waiting out
// Linear's rate limit (HTTP 429, or a GraphQL error RATELIMITED): at most linearAttempts tries,
// announced on progress.
func (l *linearClient) send(ctx context.Context, what string, limit int64, mk func() (*http.Request, error)) (*http.Response, []byte, error) {
	for attempt := 1; ; attempt++ {
		req, err := mk()
		if err != nil {
			return nil, nil, err
		}
		resp, err := l.http.Do(req)
		if err != nil {
			return nil, nil, err
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, limit))
		resp.Body.Close()
		if err != nil {
			return nil, nil, err
		}
		if !linearRateLimited(resp, raw) {
			return resp, raw, nil
		}
		next := "run the import again later: it picks up where it stopped"
		if attempt == linearAttempts {
			return nil, nil, api.E(codeLinear, next, "Linear's rate limit: still limited after %d attempts", attempt)
		}
		wait := linearWait(resp.Header, attempt, time.Now())
		if wait > linearMaxWait {
			return nil, nil, api.E(codeLinear, next, "Linear's rate limit: it resets at %s, in %s", time.Now().Add(wait).Format(time.RFC3339), wait.Round(time.Second))
		}
		fmt.Fprintf(l.progress, "Linear's rate limit (%s): waiting %s, then attempt %d of %d\n", what, wait.Round(time.Second), attempt+1, linearAttempts)
		if err := l.sleep(ctx, wait); err != nil {
			return nil, nil, err
		}
	}
}

// linearRateLimited reports whether an answer is Linear's rate limit: HTTP 429, or a GraphQL
// error with extensions.code RATELIMITED (Linear answers those with 400).
func linearRateLimited(resp *http.Response, raw []byte) bool {
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if !bytes.Contains(raw, []byte("RATELIMITED")) {
		return false
	}
	var r struct {
		Errors []struct {
			Extensions struct {
				Code string `json:"code"`
			} `json:"extensions"`
		} `json:"errors"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return false
	}
	for _, e := range r.Errors {
		if e.Extensions.Code == "RATELIMITED" {
			return true
		}
	}
	return false
}

// linearWait is how long to wait before attempt+1: Retry-After (seconds or a date), else until
// the latest reset (epoch milliseconds) of an exhausted X-RateLimit-* budget, else
// linearBackoff doubled per attempt plus up to half again of jitter. At least a second.
func linearWait(h http.Header, attempt int, now time.Time) time.Duration {
	var wait time.Duration
	if ra := strings.TrimSpace(h.Get("Retry-After")); ra != "" {
		if n, err := strconv.Atoi(ra); err == nil {
			wait = time.Duration(n) * time.Second
		} else if t, err := http.ParseTime(ra); err == nil {
			wait = t.Sub(now)
		}
	}
	if wait <= 0 {
		for _, b := range []string{"Requests", "Complexity", "Endpoint-Requests"} {
			reset, err := strconv.ParseInt(h.Get("X-RateLimit-"+b+"-Reset"), 10, 64)
			if err == nil && strings.TrimSpace(h.Get("X-RateLimit-"+b+"-Remaining")) == "0" {
				wait = max(wait, time.UnixMilli(reset).Sub(now))
			}
		}
	}
	if wait <= 0 {
		d := linearBackoff << (attempt - 1)
		wait = d + rand.N(d/2)
	}
	return max(wait, time.Second)
}
