package cli

import (
	"context"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
)

// ---- issues: issue create|list|ready|view|update|comment|attach|link|unlink|block|unblock ----

const issueUsage = `Usage: pitlane issue <command> [flags]   (pitlane issue <command> --help)

  create   file an issue
  list     list issues (open ones by default)
  ready    list issues ready to start: todo, with no open blocker
  view     show an issue with its body, links, attachments and activity
  update   change an issue's title, body, status, priority, labels or assignee
  comment  comment on an issue
  attach   attach screenshots, videos or preview links to an issue or a comment
  link     link an issue to a pull request, branch, job or approval
  unlink   remove such a link
  block    record that an issue waits for others: pitlane issue block KEY --by OTHER
  unblock  remove such a dependency
  import   import issues from Linear: pitlane issue import linear --team KEY`

func (a *App) cmdIssue(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(a.Stderr, issueUsage)
		return ExitUsage
	}
	sub := map[string]func(context.Context, []string) int{
		"create": a.issueCreate, "list": a.issueList, "view": a.issueView, "update": a.issueUpdate,
		"comment": a.issueComment, "attach": a.issueAttach, "link": a.issueLink(false), "unlink": a.issueLink(true),
		"import": a.issueImport, "ready": a.issueReady, "block": a.issueBlock(false), "unblock": a.issueBlock(true),
	}
	if run, ok := sub[args[0]]; ok {
		return run(ctx, args[1:])
	}
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Fprintln(a.Stdout, issueUsage)
		return 0
	}
	fmt.Fprintf(a.Stderr, "pitlane: unknown issue command %q\n", args[0])
	return ExitUsage
}

func issuePath(key string) map[string]string { return map[string]string{"key": key} }

// bodyFlags are --body and --body-file (- for stdin).
type bodyFlags struct{ body, file *string }

func addBodyFlags(cf *cmdFlags, what string) bodyFlags {
	return bodyFlags{
		body: cf.String("body", "", what+" (markdown)"),
		file: cf.String("body-file", "", "read the "+what+" from a file (- for stdin)"),
	}
}

// read returns the text and whether either flag was given.
func (bf bodyFlags) read(a *App, max int) (string, bool, error) {
	switch {
	case *bf.body != "" && *bf.file != "":
		return "", false, fmt.Errorf("--body and --body-file are exclusive")
	case *bf.file != "":
		b, err := a.readFileArg(*bf.file, int64(max))
		if err != nil {
			return "", false, fmt.Errorf("--body-file: %w", err)
		}
		return string(b), true, nil
	}
	return *bf.body, *bf.body != "", nil
}

// given reports which flags were set on the command line.
func given(cf *cmdFlags) map[string]bool {
	set := map[string]bool{}
	cf.Visit(func(f *flag.Flag) { set[f.Name] = true })
	return set
}

func (a *App) issueCreate(ctx context.Context, args []string) int {
	cf := a.newFlags("issue create", "[--project P] --title T [--body MD | --body-file FILE] [--status S] [--priority P] [--label L]... [--assignee me|none|NAME]")
	project := cf.String("project", "", "project (default: `project:` in ./.pitlane.yml)")
	title := cf.String("title", "", "one line, at most 200 bytes")
	bf := addBodyFlags(cf, "body")
	status := cf.String("status", "", "backlog, todo (default), in_progress, in_review, done or cancelled")
	priority := cf.String("priority", "", "urgent, high, medium, low or none (default)")
	labels := &multi{split: true}
	cf.Var(labels, "label", "a label (repeatable or comma-separated)")
	assignee := cf.String("assignee", "", "me (your agent session, from PITLANE_AGENT/PITLANE_SESSION, else your token), a person's name or email, or none")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	body, _, err := bf.read(a, api.IssueBodyMax)
	if err != nil {
		return a.usageErr(cf, "%v", err)
	}
	if strings.TrimSpace(*title) == "" {
		return a.usageErr(cf, "--title is required")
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
	req := api.IssueCreate{Title: *title, Body: body, Status: *status, Priority: *priority, Labels: labels.vals, Assignee: *assignee,
		AgentLabels: api.WithAgentLabels(nil, a.Env.Getenv)}
	var is api.Issue
	if err := c.Do(ctx, "issues.create", map[string]string{"project": *project}, nil, req, &is); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(is)
		return 0
	}
	fmt.Fprintf(a.Stdout, "created %s: %s\n", is.Key, is.Title)
	fmt.Fprintf(a.Stdout, "mention %s in the branch, commits and pull request; pitlane run --issue %s links jobs\n", is.Key, is.Key)
	return 0
}

func (a *App) issueList(ctx context.Context, args []string) int {
	return a.listIssues(ctx, "issue list", args, "")
}

// issueReady is issue list --ready.
func (a *App) issueReady(ctx context.Context, args []string) int {
	return a.listIssues(ctx, "issue ready", args, api.DepsReady)
}

func (a *App) listIssues(ctx context.Context, name string, args []string, deps string) int {
	usage := "[--project P] [--status open|closed|all|S,S] [--blocked | --ready] [--priority P,P] [--label L]... [--assignee me|none|agent:A|NAME] [--search WORDS] [--limit N] [--cursor C | --all]"
	if deps != "" {
		usage = "[--project P] [--priority P,P] [--label L]... [--assignee me|none|agent:A|NAME] [--search WORDS] [--limit N] [--cursor C | --all]"
	}
	cf := a.newFlags(name, usage)
	project := cf.String("project", "", "only this project (default: every project you may read)")
	status := cf.String("status", "", "open (default), closed, all, or comma-separated statuses")
	priority := cf.String("priority", "", "comma-separated priorities")
	labels := &multi{split: true}
	cf.Var(labels, "label", "only issues with this label (repeatable: all must match)")
	assignee := cf.String("assignee", "", "me, none, agent:<agent> or a person's name")
	search := cf.String("search", "", "words that must all appear in the title, id or labels")
	limit := cf.Int("limit", 0, "issues per page (default 100, at most 500)")
	cursor := cf.String("cursor", "", "the page after this cursor (next, from the page before)")
	all := cf.Bool("all", false, "every page")
	blocked, ready := new(bool), new(bool)
	if deps == "" {
		blocked = cf.Bool("blocked", false, "only open issues with an open blocker (issue block)")
		ready = cf.Bool("ready", false, "only issues ready to start: todo, with no open blocker (as issue ready)")
	}
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	if *all && *cursor != "" {
		return a.usageErr(cf, "--cursor and --all are exclusive")
	}
	switch {
	case *blocked && *ready:
		return a.usageErr(cf, "--blocked and --ready are exclusive")
	case *blocked:
		deps = api.DepsBlocked
	case *ready:
		deps = api.DepsReady
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	q := url.Values{}
	for k, v := range map[string]string{"project": *project, "status": *status, "priority": *priority, "assignee": api.ListAssignee(*assignee, a.Env.Getenv), "q": *search, "deps": deps} {
		if v != "" {
			q.Set(k, v)
		}
	}
	if len(labels.vals) > 0 {
		q.Set("label", strings.Join(labels.vals, ","))
	}
	if *limit > 0 {
		q.Set("limit", strconv.Itoa(*limit))
	}
	if *cursor != "" {
		q.Set("cursor", *cursor)
	}
	var list api.IssueList
	for {
		var page api.IssueList
		if err := c.Do(ctx, "issues.list", nil, q, nil, &page); err != nil {
			return a.fail(cf.c, err)
		}
		list.Issues, list.Next = append(list.Issues, page.Issues...), page.Next
		if !*all || page.Next == "" {
			break
		}
		q.Set("cursor", page.Next)
	}
	if list.Issues == nil {
		list.Issues = []api.Issue{}
	}
	if cf.c.json {
		a.printJSON(list)
		return 0
	}
	tw := a.table()
	fmt.Fprintln(tw, "ID\tSTATUS\tPRIORITY\tTITLE\tLABELS\tASSIGNEE\tBLOCKED BY\tUPDATED")
	for _, is := range list.Issues {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", is.Key, is.Status, is.Priority, truncate(is.Title, 60), dash(strings.Join(is.Labels, ",")),
			assigneeText(is.Assignee), dash(strings.Join(openBlockers(is), ",")), ago(is.UpdatedAt))
	}
	tw.Flush()
	if list.Next != "" {
		fmt.Fprintf(a.Stdout, "\nmore: the same with --cursor %s, or --all\n", list.Next)
	}
	return 0
}

// openBlockers are the keys of an open issue's open blockers.
func openBlockers(is api.Issue) []string {
	var out []string
	if !api.IssueOpen(is.Status) {
		return nil
	}
	for _, d := range is.BlockedBy {
		if d.Blocks() {
			out = append(out, d.Key)
		}
	}
	return out
}

// assigneeText is an assignee as a table shows it: a person's name, or agent/session.
func assigneeText(as *api.Assignee) string {
	switch {
	case as == nil:
		return "-"
	case as.Kind == api.AssignAgent:
		return strings.Trim(as.Agent+"/"+as.Session, "/")
	}
	return as.Name
}

func (a *App) issueView(ctx context.Context, args []string) int {
	cf := a.newFlags("issue view", "KEY [--before SEQ] [--activity-limit N]")
	before := cf.Int("before", 0, "activity before this entry (#seq) only: the earlier entries")
	activity := cf.Int("activity-limit", 0, "activity entries (default 100, at most 500)")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	q := url.Values{}
	if *before > 0 {
		q.Set("before", strconv.Itoa(*before))
	}
	if *activity > 0 {
		q.Set("activity_limit", strconv.Itoa(*activity))
	}
	var is api.Issue
	if err := c.Do(ctx, "issues.get", issuePath(pos[0]), q, nil, &is); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(is)
		return 0
	}
	a.printIssue(is)
	return 0
}

func (a *App) printIssue(is api.Issue) {
	w := a.Stdout
	fmt.Fprintf(w, "%s · %s\n", is.Key, is.Title)
	fmt.Fprintf(w, "status %s · priority %s · labels %s · assignee %s\n", is.Status, is.Priority, dash(strings.Join(is.Labels, ", ")), assigneeText(is.Assignee))
	line := fmt.Sprintf("created by %s %s ago · updated %s ago · revision %d", is.CreatedBy, ago(is.CreatedAt), ago(is.UpdatedAt), is.Revision)
	if is.ClosedAt != nil {
		line += fmt.Sprintf(" · closed %s ago", ago(*is.ClosedAt))
	}
	fmt.Fprintln(w, line)
	if x := is.External; x != nil {
		fmt.Fprintf(w, "imported from %s %s %s\n", x.System, x.ID, x.URL)
	}
	if is.Body != "" {
		fmt.Fprintf(w, "\n%s\n", indent(is.Body))
	}
	if len(is.Links) > 0 {
		fmt.Fprintln(w, "\nlinks:")
		for _, l := range is.Links {
			fmt.Fprintf(w, "  %s %s (%s, by %s)\n", l.Kind, l.Ref, l.Source, l.By)
		}
	}
	for _, side := range []struct {
		what string
		deps []api.IssueDep
	}{{"blocked by", is.BlockedBy}, {"blocks", is.Blocks}} {
		if len(side.deps) == 0 {
			continue
		}
		head := side.what + ":"
		if side.what == "blocked by" && is.BlockedByOpen > 0 {
			head = fmt.Sprintf("blocked by (%d open):", is.BlockedByOpen)
		}
		fmt.Fprintln(w, "\n"+head)
		for _, d := range side.deps {
			fmt.Fprintf(w, "  %s  %s · %s\n", d.Key, d.Status, d.Title)
		}
	}
	if len(is.Attachments) > 0 {
		fmt.Fprintln(w, "\nattachments:")
		for _, at := range is.Attachments {
			where := "body"
			if at.Round > 0 {
				where = "comment #" + strconv.Itoa(at.Round)
			}
			fmt.Fprintf(w, "  %s  %s (%s)\n", at.ID, attachmentText(at), where)
		}
	}
	if len(is.Activity) > 0 {
		fmt.Fprintln(w, "\nactivity:")
		if is.EarlierActivity {
			fmt.Fprintf(w, "  (earlier entries: pitlane issue view %s --before %d)\n", is.Key, is.Activity[0].Seq)
		}
		for _, e := range is.Activity {
			fmt.Fprintf(w, "  #%d %s by %s %s ago\n", e.Seq, activityText(e), e.By, ago(e.At))
			if e.Body != "" {
				fmt.Fprintf(w, "%s\n", indent(indent(e.Body)))
			}
		}
	}
}

// activityText says what an activity entry did.
func activityText(e api.IssueActivity) string {
	str := func(k string) string {
		switch v := e.Data[k].(type) {
		case nil:
			return "-"
		case string:
			return v
		case map[string]any:
			if v["kind"] == api.AssignAgent {
				return strings.Trim(fmt.Sprint(v["agent"])+"/"+fmt.Sprint(v["session"]), "/")
			}
			return fmt.Sprint(v["name"])
		case []any:
			parts := make([]string, len(v))
			for i, x := range v {
				parts[i] = fmt.Sprint(x)
			}
			return dash(strings.Join(parts, ","))
		}
		return fmt.Sprint(e.Data[k])
	}
	switch e.Kind {
	case api.ActStatus, api.ActPriority, api.ActAssignee, api.ActTitle:
		return fmt.Sprintf("%s %s → %s", e.Kind, str("from"), str("to"))
	case api.ActLabels:
		return fmt.Sprintf("labels +%s -%s", str("added"), str("removed"))
	case api.ActLinked, api.ActUnlinked:
		return fmt.Sprintf("%s %s %s", e.Kind, str("kind"), str("ref"))
	case api.ActClosedBy:
		return "closed by " + str("ref")
	case api.ActBlockedBy, api.ActBlocks:
		verb := strings.ReplaceAll(e.Kind, "_", " ")
		if e.Data["removed"] == true {
			return "no longer " + verb + " " + str("issue")
		}
		return verb + " " + str("issue")
	}
	return e.Kind
}

func (a *App) issueUpdate(ctx context.Context, args []string) int {
	cf := a.newFlags("issue update", "KEY [--title T] [--body MD | --body-file FILE] [--status S] [--priority P] [--label L]... [--add-label L]... [--remove-label L]... [--assignee me|none|NAME]")
	title := cf.String("title", "", "a new title")
	bf := addBodyFlags(cf, "new body")
	status := cf.String("status", "", "backlog, todo, in_progress, in_review, done or cancelled")
	priority := cf.String("priority", "", "urgent, high, medium, low or none")
	labels, add, remove := &multi{split: true}, &multi{split: true}, &multi{split: true}
	cf.Var(labels, "label", "replace the labels with these (repeatable or comma-separated)")
	cf.Var(add, "add-label", "add a label (repeatable)")
	cf.Var(remove, "remove-label", "remove a label (repeatable)")
	assignee := cf.String("assignee", "", "me, a person's name or email, or none")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	set := given(cf)
	body, hasBody, err := bf.read(a, api.IssueBodyMax)
	if err != nil {
		return a.usageErr(cf, "%v", err)
	}
	req := api.IssueUpdate{AddLabels: add.vals, RemoveLabels: remove.vals, AgentLabels: api.WithAgentLabels(nil, a.Env.Getenv)}
	// Only the flags given change the issue.
	if set["title"] {
		req.Title = title
	}
	if set["status"] {
		req.Status = status
	}
	if set["priority"] {
		req.Priority = priority
	}
	if set["assignee"] {
		req.Assignee = assignee
	}
	if hasBody || set["body"] {
		req.Body = &body
	}
	if set["label"] {
		req.Labels = &labels.vals
	}
	if req.Title == nil && req.Body == nil && req.Status == nil && req.Priority == nil && req.Assignee == nil && req.Labels == nil && len(add.vals)+len(remove.vals) == 0 {
		return a.usageErr(cf, "nothing to change: give --title, --body, --status, --priority, --label, --add-label, --remove-label or --assignee")
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var is api.Issue
	if err := c.Do(ctx, "issues.update", issuePath(pos[0]), nil, req, &is); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(is)
		return 0
	}
	fmt.Fprintf(a.Stdout, "updated %s: %s · %s · %s (revision %d)\n", is.Key, is.Status, is.Priority, assigneeText(is.Assignee), is.Revision)
	a.warnBlocked(is, req.Status)
	return 0
}

func (a *App) issueComment(ctx context.Context, args []string) int {
	cf := a.newFlags("issue comment", "KEY (--body MD | --body-file FILE)")
	bf := addBodyFlags(cf, "comment")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	body, _, err := bf.read(a, api.IssueCommentMax)
	if err != nil {
		return a.usageErr(cf, "%v", err)
	}
	if strings.TrimSpace(body) == "" {
		return a.usageErr(cf, "give --body or --body-file")
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var e api.IssueActivity
	if err := c.Do(ctx, "issues.comment", issuePath(pos[0]), nil, api.IssueComment{Body: body}, &e); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(e)
		return 0
	}
	fmt.Fprintf(a.Stdout, "commented on %s: #%d\n", pos[0], e.Seq)
	fmt.Fprintf(a.Stdout, "attach screenshots to it: pitlane issue attach %s --comment %d --image FILE\n", pos[0], e.Seq)
	return 0
}

func (a *App) issueAttach(ctx context.Context, args []string) int {
	cf := a.newFlags("issue attach", "KEY (--image FILE | --video FILE | --preview-url URL)... [--variant light|dark] [--role before|after] [--caption TEXT] [--comment SEQ]")
	var images, videos, previews multi
	cf.Var(&images, "image", "a screenshot (png, jpeg, webp or gif); repeat for several")
	cf.Var(&videos, "video", "a video (mp4 or webm); repeat for several")
	cf.Var(&previews, "preview-url", "an https link to a running preview; repeat for several")
	variant := cf.String("variant", "", "light or dark: the theme the screenshots show")
	role := cf.String("role", "", "before or after: the screenshots show the change's before or after")
	caption := cf.String("caption", "", "what the attachments show (plain text)")
	comment := cf.Int("comment", 0, "attach to this comment (its #seq) instead of the issue's body")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	if len(images.vals)+len(videos.vals)+len(previews.vals) == 0 {
		return a.usageErr(cf, "give --image, --video or --preview-url")
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var out []api.Attachment
	for _, g := range []struct {
		kind string
		vals []string
	}{{api.AttachImage, images.vals}, {api.AttachVideo, videos.vals}, {api.AttachPreview, previews.vals}} {
		for _, v := range g.vals {
			q := url.Values{"kind": {g.kind}}
			for k, val := range map[string]string{"variant": *variant, "role": *role, "caption": *caption} {
				if val != "" {
					q.Set(k, val)
				}
			}
			if *comment > 0 {
				q.Set("comment", strconv.Itoa(*comment))
			}
			at, err := a.attachToIssue(ctx, c, pos[0], q, g.kind, v)
			if err != nil {
				return a.fail(cf.c, fmt.Errorf("%s: %w", v, err))
			}
			out = append(out, at)
		}
	}
	if cf.c.json {
		a.printJSON(out)
		return 0
	}
	for _, at := range out {
		fmt.Fprintf(a.Stdout, "attached %s to %s: %s\n", attachmentText(at), pos[0], at.ID)
	}
	return 0
}

// attachToIssue uploads one file, or sends one link, to an issue.
func (a *App) attachToIssue(ctx context.Context, c *client.Client, key string, q url.Values, kind, v string) (api.Attachment, error) {
	var at api.Attachment
	if kind == api.AttachPreview {
		q.Set("url", v)
		return at, c.Do(ctx, "issues.attach", issuePath(key), q, nil, &at)
	}
	f, err := os.Open(v)
	if err != nil {
		return at, api.E(api.CodeBadRequest, "", "%v", err)
	}
	defer f.Close()
	return at, c.Do(ctx, "issues.attach", issuePath(key), q, f, &at)
}

// issueLink is issue link (or with remove, issue unlink).
func (a *App) issueLink(remove bool) func(context.Context, []string) int {
	return func(ctx context.Context, args []string) int {
		name := "issue link"
		if remove {
			name = "issue unlink"
		}
		cf := a.newFlags(name, "KEY (--pr N | --branch B | --job ID | --approval SUBJECT)")
		pr := cf.Int("pr", 0, "a pull request number")
		branch := cf.String("branch", "", "a branch")
		job := cf.String("job", "", "a job id of the issue's project")
		approval := cf.String("approval", "", "an approval's subject: pr:<number> or branch:<name>")
		pos, code, ok := a.parseExact(cf, args, 1)
		if !ok {
			return code
		}
		var l api.IssueLinkRequest
		n := 0
		if *pr > 0 {
			l, n = api.IssueLinkRequest{Kind: api.LinkPR, Ref: api.PRSubject(*pr)}, n+1
		}
		for _, k := range [][2]string{{api.LinkBranch, *branch}, {api.LinkJob, *job}, {api.LinkApproval, *approval}} {
			if k[1] != "" {
				l, n = api.IssueLinkRequest{Kind: k[0], Ref: k[1]}, n+1
			}
		}
		if n != 1 {
			return a.usageErr(cf, "give one of --pr, --branch, --job or --approval")
		}
		c, err := a.client(cf.c)
		if err != nil {
			return a.fail(cf.c, err)
		}
		if remove {
			if err := c.Do(ctx, "issues.unlink", issuePath(pos[0]), url.Values{"kind": {l.Kind}, "ref": {l.Ref}}, nil, nil); err != nil {
				return a.fail(cf.c, err)
			}
			if cf.c.json {
				a.printJSON(map[string]any{"unlinked": l})
			} else {
				fmt.Fprintf(a.Stdout, "unlinked %s from %s %s\n", pos[0], l.Kind, l.Ref)
			}
			return 0
		}
		var out api.IssueLink
		if err := c.Do(ctx, "issues.link", issuePath(pos[0]), nil, l, &out); err != nil {
			return a.fail(cf.c, err)
		}
		if cf.c.json {
			a.printJSON(out)
		} else {
			fmt.Fprintf(a.Stdout, "linked %s to %s %s\n", pos[0], out.Kind, out.Ref)
		}
		return 0
	}
}

// warnBlocked warns when an issue was moved on (in progress, in review) while it is still blocked:
// allowed, but likely a mistake.
func (a *App) warnBlocked(is api.Issue, status *string) {
	if status == nil || (*status != api.IssueInProgress && *status != api.IssueInReview) || is.BlockedByOpen == 0 {
		return
	}
	fmt.Fprintf(a.Stderr, "warning: %s is still blocked by %s (pitlane issue view %s)\n", is.Key, strings.Join(openBlockers(is), ", "), is.Key)
}

// issueBlock is issue block (or with remove, issue unblock).
func (a *App) issueBlock(remove bool) func(context.Context, []string) int {
	return func(ctx context.Context, args []string) int {
		name, verb := "issue block", "the issue it waits for (e.g. WEB-3); repeat for several"
		if remove {
			name, verb = "issue unblock", "the blocker to remove; repeat for several"
		}
		cf := a.newFlags(name, "KEY --by OTHER [--by OTHER]...")
		by := &multi{split: true}
		cf.Var(by, "by", verb)
		pos, code, ok := a.parseExact(cf, args, 1)
		if !ok {
			return code
		}
		if len(by.vals) == 0 {
			return a.usageErr(cf, "give --by: the blocking issue")
		}
		c, err := a.client(cf.c)
		if err != nil {
			return a.fail(cf.c, err)
		}
		var is api.Issue
		for _, other := range by.vals {
			if remove {
				err = c.Do(ctx, "issues.unblock", issuePath(pos[0]), url.Values{"issue": {other}}, nil, &is)
			} else {
				err = c.Do(ctx, "issues.block", issuePath(pos[0]), nil, api.IssueBlockRequest{Issue: other}, &is)
			}
			if err != nil {
				return a.fail(cf.c, err)
			}
		}
		if cf.c.json {
			a.printJSON(is)
			return 0
		}
		if remove {
			fmt.Fprintf(a.Stdout, "%s no longer waits for %s\n", is.Key, strings.Join(by.vals, ", "))
		} else {
			fmt.Fprintf(a.Stdout, "%s waits for %s\n", is.Key, strings.Join(by.vals, ", "))
		}
		switch open := openBlockers(is); {
		case len(open) > 0:
			fmt.Fprintf(a.Stdout, "blocked by %d open: %s\n", len(open), strings.Join(open, ", "))
		case is.Status == api.IssueTodo:
			fmt.Fprintf(a.Stdout, "%s is ready to start\n", is.Key)
		}
		return 0
	}
}

// addIssueFlag adds --issue to run and submit.
func addIssueFlag(cf *cmdFlags) *string {
	return cf.String("issue", "", "the issue the job is for (e.g. WEB-12): the job carries the label issue and is linked to it")
}

// issueLabel checks --issue of run and submit: the issue exists, is project's and the caller may
// see it. It returns the issue's id for the job's issue label, which links the job to it.
func (a *App) issueLabel(ctx context.Context, c *client.Client, project, key string) (string, error) {
	var is api.Issue
	if err := c.Do(ctx, "issues.get", issuePath(key), nil, nil, &is); err != nil {
		return "", err
	}
	if is.Project != project {
		return "", api.E(api.CodeBadRequest, "issue list --project "+project, "%s is project %s's issue, not %s's: only jobs of its project link to it", is.Key, is.Project, project)
	}
	return is.Key, nil
}
