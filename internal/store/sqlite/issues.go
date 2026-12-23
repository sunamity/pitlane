package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// Issues (architecture, "Issues"): issue_projects holds each project's claimed key and next
// number, issues one row per issue, issue_activity its changes and comments (never changed),
// issue_links its links. Attachments live in the approvals' attachments table under subject
// issue:<number>, round 0 for the body and the comment's seq for a comment.

const issueCols = `i.project, i.number, k.key, i.title, i.body, i.status, i.priority, i.labels, i.assignee, i.created_by, i.created_at,
	i.updated_at, i.closed_at, i.ext_system, i.ext_id, i.ext_url, i.revision, i.comments, i.seq`

// issueListCols leaves out the body: a list never shows it.
var issueListCols = strings.Replace(issueCols, "i.body", "''", 1)

const issueFrom = ` FROM issues i JOIN issue_projects k ON k.org = i.org AND k.project = i.project`

type issueRow struct {
	api.Issue
	seq int // the issue's last activity entry
}

func scanIssue(sc interface{ Scan(...any) error }) (issueRow, error) {
	var r issueRow
	var labels, assignee, extSystem, extID, extURL string
	var created, updated int64
	var closed sql.NullInt64
	if err := sc.Scan(&r.Project, &r.Number, &r.Key, &r.Title, &r.Body, &r.Status, &r.Priority, &labels, &assignee, &r.CreatedBy, &created,
		&updated, &closed, &extSystem, &extID, &extURL, &r.Revision, &r.Comments, &r.seq); err != nil {
		return r, err
	}
	r.Key = api.IssueID(r.Key, r.Number)
	r.Labels = emptyIfNil(fromJSON[[]string](labels))
	r.Assignee = fromJSON[*api.Assignee](assignee)
	r.CreatedAt, r.UpdatedAt, r.ClosedAt = fromMs(created), fromMs(updated), fromNullMs(closed)
	if extID != "" {
		r.External = &api.IssueExternal{System: extSystem, ID: extID, URL: extURL}
	}
	r.Links, r.BlockedBy, r.Blocks = []api.IssueLink{}, []api.IssueDep{}, []api.IssueDep{}
	return r, nil
}

func getIssue(ctx context.Context, q querier, org, project string, number int) (issueRow, error) {
	r, err := scanIssue(q.QueryRowContext(ctx, `SELECT `+issueCols+issueFrom+` WHERE i.org = ? AND i.project = ? AND i.number = ?`, org, project, number))
	if errors.Is(err, sql.ErrNoRows) {
		return r, api.E(api.CodeNotFound, "issues.list", "project %s has no issue %d", project, number)
	}
	return r, err
}

func nullMs(t *time.Time) any {
	if t == nil {
		return nil
	}
	return ms(*t)
}

// assigneeJSON is how an assignee is stored: "" for none.
func assigneeJSON(a *api.Assignee) string {
	if a == nil {
		return ""
	}
	return toJSON(a)
}

func (t *txn) insertIssue(ctx context.Context, org string, r issueRow) error {
	var ext api.IssueExternal
	if r.External != nil {
		ext = *r.External
	}
	if _, err := t.ExecContext(ctx, `INSERT INTO issues (org, project, number, title, body, status, priority, labels, assignee, created_by, created_at,
		updated_at, ext_system, ext_id, ext_url, revision, comments, seq) VALUES (?, ?, ?, '', '', '', '', '[]', '', ?, ?, 0, ?, ?, '', 0, 0, 0)`,
		org, r.Project, r.Number, r.CreatedBy, ms(r.CreatedAt), ext.System, ext.ID); err != nil {
		return err
	}
	return t.saveIssue(ctx, org, r)
}

// saveIssue writes r's fields, and what lists filter and sort it by: its status and priority
// rank, folded labels and assignee, and the text q searches.
func (t *txn) saveIssue(ctx context.Context, org string, r issueRow) error {
	var url string
	if r.External != nil {
		url = r.External.URL
	}
	if _, err := t.ExecContext(ctx, `UPDATE issues SET title = ?, body = ?, status = ?, priority = ?, labels = ?, assignee = ?, updated_at = ?, closed_at = ?,
		ext_url = ?, revision = ?, comments = ?, seq = ? WHERE org = ? AND project = ? AND number = ?`, r.Title, r.Body, r.Status, r.Priority,
		toJSON(r.Labels), assigneeJSON(r.Assignee), ms(r.UpdatedAt), nullMs(r.ClosedAt), url, r.Revision, r.Comments, r.seq, org, r.Project, r.Number); err != nil {
		return err
	}
	return t.indexIssue(ctx, org, r)
}

// indexIssue writes what lists filter and sort r by.
func (t *txn) indexIssue(ctx context.Context, org string, r issueRow) error {
	statusRank, priorityRank := store.IssueRank(r.Status, r.Priority)
	kind, fold := store.AssigneeIndex(r.Assignee)
	_, err := t.ExecContext(ctx, `UPDATE issues SET status_rank = ?, priority_rank = ?, labels_fold = ?, assignee_kind = ?, assignee_fold = ?, search = ?
		WHERE org = ? AND project = ? AND number = ?`, statusRank, priorityRank, toJSON(store.FoldLabels(r.Labels)), kind, fold,
		store.IssueSearchText(r.Key, r.Title, r.Labels), org, r.Project, r.Number)
	return err
}

// backfillIssues indexes the issues written before lists were filtered in the store (v0.6.0):
// those whose search text is still empty. It runs at every open and finds none once done. It
// reads the rows themselves, so an issue whose project's key row is missing is indexed too
// (without its id in the search text) rather than failing the open.
func (s *Store) backfillIssues(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT i.org, i.project, i.number, COALESCE(k.key, ''), i.title, i.status, i.priority, i.labels, i.assignee
		FROM issues i LEFT JOIN issue_projects k ON k.org = i.org AND k.project = i.project WHERE i.search = ''`)
	if err != nil {
		return err
	}
	type todo struct {
		org string
		r   issueRow
	}
	var all []todo
	for rows.Next() {
		var d todo
		var key, labels, assignee string
		if err := rows.Scan(&d.org, &d.r.Project, &d.r.Number, &key, &d.r.Title, &d.r.Status, &d.r.Priority, &labels, &assignee); err != nil {
			rows.Close()
			return err
		}
		if key != "" {
			d.r.Key = api.IssueID(key, d.r.Number)
		}
		d.r.Labels, d.r.Assignee = emptyIfNil(fromJSON[[]string](labels)), fromJSON[*api.Assignee](assignee)
		all = append(all, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(all) == 0 {
		return err
	}
	return s.tx(ctx, func(t *txn) error {
		for _, d := range all {
			if err := t.indexIssue(ctx, d.org, d.r); err != nil {
				return err
			}
		}
		return nil
	})
}

// addActivity appends an entry to r's activity (at now unless e.At is set) and returns it.
// The caller saves r, whose seq it advances.
func (t *txn) addActivity(ctx context.Context, org string, r *issueRow, e api.IssueActivity) (api.IssueActivity, error) {
	r.seq++
	e.Seq = r.seq
	e.At = fromMs(ms(cmp.Or(e.At, t.now)))
	data := ""
	if len(e.Data) > 0 {
		data = toJSON(e.Data)
	}
	_, err := t.ExecContext(ctx, `INSERT INTO issue_activity (org, project, number, seq, kind, by, at, body, data, external_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, org, r.Project, r.Number, e.Seq, e.Kind, e.By, ms(e.At), e.Body, data, e.ExternalID)
	return e, err
}

// issueEvent records an issue.* event. Its data names the issue and what changed, never the text
// (events are readable by every read login).
func (t *txn) issueEvent(ctx context.Context, org, typ, actor string, r issueRow, data map[string]any) error {
	if data == nil {
		data = map[string]any{}
	}
	data["key"], data["number"] = r.Key, r.Number
	return t.record(ctx, api.Event{Org: org, Type: typ, Actor: actor, Project: r.Project, Data: data})
}

// claimIssueKey is the project's issue key, claimed at its first issue: invalid_spec when its
// spec gives none, conflict when another project claimed it or names it as its issues.key.
func (t *txn) claimIssueKey(ctx context.Context, org, project string) (string, error) {
	var key string
	err := t.QueryRowContext(ctx, `SELECT key FROM issue_projects WHERE org = ? AND project = ?`, org, project).Scan(&key)
	if !errors.Is(err, sql.ErrNoRows) {
		return key, err
	}
	p, ok, err := currentProject(ctx, t, org, project)
	switch {
	case err != nil:
		return "", err
	case !ok:
		return "", unknownProject(project)
	}
	next := "set issues.key in project " + project + " (projects.apply)"
	if key = p.Spec.IssueKey(); key == "" {
		return "", api.E(api.CodeInvalidSpec, next, "project %s's name gives no issue key (2-10 of A-Z and 0-9, starting with a letter)", project)
	}
	var other string
	err = t.QueryRowContext(ctx, `SELECT project FROM issue_projects WHERE org = ? AND key = ?`, org, key).Scan(&other)
	switch {
	case err == nil:
		return "", api.E(api.CodeConflict, next, "issue key %s is project %s's", key, other)
	case !errors.Is(err, sql.ErrNoRows):
		return "", err
	}
	// Another project's spec reserves the key it names, though it has no issues yet.
	if other, err = keyNamedBy(ctx, t, org, key, project); err != nil || other != "" {
		if err == nil {
			err = api.E(api.CodeConflict, next, "issue key %s is named by project %s's issues.key", key, other)
		}
		return "", err
	}
	_, err = t.ExecContext(ctx, `INSERT INTO issue_projects (org, project, key, next_number, claimed_at) VALUES (?, ?, ?, 1, ?)`, org, project, key, ms(t.now))
	return key, err
}

// checkIssueKey refuses a project spec whose issue key differs from the one its issues have, or
// whose issues.key another project's issues have or another project's spec names.
func (t *txn) checkIssueKey(ctx context.Context, org string, spec api.ProjectSpec) error {
	key := spec.IssueKey()
	var claimed string
	err := t.QueryRowContext(ctx, `SELECT key FROM issue_projects WHERE org = ? AND project = ?`, org, spec.Project).Scan(&claimed)
	switch {
	case err == nil && claimed != key:
		return api.E(api.CodeConflict, "keep issues.key: "+claimed, "project %s has issues %s-<n>, referenced from pull requests and commits: their key cannot change to %q",
			spec.Project, claimed, key)
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return err
	}
	if spec.Issues == nil || spec.Issues.Key == "" {
		return nil // a derived key that collides is refused at the first issue
	}
	var other string
	err = t.QueryRowContext(ctx, `SELECT project FROM issue_projects WHERE org = ? AND key = ? AND project != ?`, org, key, spec.Project).Scan(&other)
	if err == nil {
		return api.E(api.CodeConflict, "choose another issues.key", "issue key %s is project %s's", key, other)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if other, err = keyNamedBy(ctx, t, org, key, spec.Project); err == nil && other != "" {
		err = api.E(api.CodeConflict, "choose another issues.key", "issue key %s is named by project %s's issues.key", key, other)
	}
	return err
}

// keyNamedBy is the project, other than except, whose current spec names key as its issues.key
// ("" when none does): an explicit key is reserved from the apply on, issues or not.
func keyNamedBy(ctx context.Context, q querier, org, key, except string) (string, error) {
	var name string
	err := q.QueryRowContext(ctx, `SELECT name FROM projects p WHERE org = ? AND name != ? AND json_extract(spec, '$.issues.key') = ?
		AND version = (SELECT MAX(version) FROM projects WHERE org = p.org AND name = p.name) LIMIT 1`, org, except, key).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

// takeNumber takes the project's next issue number, or want (> 0) and moves the next one past it.
func (t *txn) takeNumber(ctx context.Context, org, project string, want int) (int, error) {
	var next int
	if err := t.QueryRowContext(ctx, `SELECT next_number FROM issue_projects WHERE org = ? AND project = ?`, org, project).Scan(&next); err != nil {
		return 0, err
	}
	n := cmp.Or(want, next)
	_, err := t.ExecContext(ctx, `UPDATE issue_projects SET next_number = MAX(next_number, ?) WHERE org = ? AND project = ?`, n+1, org, project)
	return n, err
}

func (s *Store) CreateIssue(ctx context.Context, org string, in store.IssueInput) (api.Issue, error) {
	in, err := store.CheckIssueInput(in)
	if err != nil {
		return api.Issue{}, err
	}
	var out api.Issue
	err = s.tx(ctx, func(t *txn) error {
		key, err := t.claimIssueKey(ctx, org, in.Project)
		if err != nil {
			return err
		}
		n, err := t.takeNumber(ctx, org, in.Project, 0)
		if err != nil {
			return err
		}
		now := fromMs(ms(t.now))
		r := issueRow{Issue: api.Issue{Project: in.Project, Number: n, Key: api.IssueID(key, n), Title: in.Title, Body: in.Body, Status: in.Status,
			Priority: in.Priority, Labels: in.Labels, Assignee: in.Assignee, CreatedBy: in.Actor, CreatedAt: now, UpdatedAt: now, Revision: 1}}
		if !api.IssueOpen(r.Status) {
			r.ClosedAt = &now
		}
		if _, err := t.addActivity(ctx, org, &r, api.IssueActivity{Kind: api.ActCreated, By: in.Actor}); err != nil {
			return err
		}
		if err := t.insertIssue(ctx, org, r); err != nil {
			return err
		}
		if err := t.issueEvent(ctx, org, api.EvIssueCreated, in.Actor, r, nil); err != nil {
			return err
		}
		out, err = t.fullIssue(ctx, org, in.Project, n)
		return err
	})
	return out, err
}

func (s *Store) UpdateIssue(ctx context.Context, org, project string, number int, ch store.IssueChange, actor string) (api.Issue, error) {
	var out api.Issue
	err := s.tx(ctx, func(t *txn) error {
		r, err := getIssue(ctx, t, org, project, number)
		if err != nil {
			return err
		}
		if ch.Revision > 0 && ch.Revision != r.Revision {
			return api.E(api.CodeConflict, "issues.get, then update again", "%s changed since revision %d (it is at revision %d)", r.Key, ch.Revision, r.Revision)
		}
		fields, err := t.change(ctx, org, &r, ch, actor)
		if err != nil {
			return err
		}
		if len(fields) > 0 {
			r.Revision++
			r.UpdatedAt = t.now
			if err := t.saveIssue(ctx, org, r); err != nil {
				return err
			}
			if err := t.issueEvent(ctx, org, api.EvIssueUpdated, actor, r, map[string]any{"fields": fields}); err != nil {
				return err
			}
		}
		out, err = t.fullIssue(ctx, org, project, number)
		return err
	})
	return out, err
}

// change applies ch to r, appending an activity entry for each field that changes, and returns
// the kinds of those entries. The caller saves r.
func (t *txn) change(ctx context.Context, org string, r *issueRow, ch store.IssueChange, actor string) ([]string, error) {
	var fields []string
	note := func(kind string, data map[string]any) error {
		fields = append(fields, kind)
		_, err := t.addActivity(ctx, org, r, api.IssueActivity{Kind: kind, By: actor, Data: data})
		return err
	}
	if ch.Title != nil {
		title, err := store.CheckTitle(*ch.Title)
		if err != nil {
			return nil, err
		}
		if title != r.Title {
			if err := note(api.ActTitle, map[string]any{"from": r.Title, "to": title}); err != nil {
				return nil, err
			}
			r.Title = title
		}
	}
	if ch.Body != nil && *ch.Body != r.Body {
		if err := store.CheckMarkdown("body", *ch.Body, api.IssueBodyMax, false); err != nil {
			return nil, err
		}
		if err := note(api.ActBodyEdited, nil); err != nil {
			return nil, err
		}
		r.Body = *ch.Body
	}
	if ch.Status != nil {
		st, err := store.CheckStatus(*ch.Status, "")
		if err != nil {
			return nil, err
		}
		if st != r.Status {
			if err := note(api.ActStatus, map[string]any{"from": r.Status, "to": st}); err != nil {
				return nil, err
			}
			switch {
			case !api.IssueOpen(st) && api.IssueOpen(r.Status):
				now := fromMs(ms(t.now))
				r.ClosedAt = &now
				if err := t.blockerClosed(ctx, org, *r, actor); err != nil {
					return nil, err
				}
			case api.IssueOpen(st):
				r.ClosedAt = nil
			}
			r.Status = st
		}
	}
	if ch.Priority != nil {
		p, err := store.CheckPriority(*ch.Priority)
		if err != nil {
			return nil, err
		}
		if p != r.Priority {
			if err := note(api.ActPriority, map[string]any{"from": r.Priority, "to": p}); err != nil {
				return nil, err
			}
			r.Priority = p
		}
	}
	if ch.Labels != nil || len(ch.AddLabels) > 0 || len(ch.RemoveLabels) > 0 {
		next := r.Labels
		var err error
		if ch.Labels != nil {
			if next, err = store.NormalizeLabels(*ch.Labels); err != nil {
				return nil, err
			}
		}
		add, err := store.NormalizeLabels(ch.AddLabels)
		if err != nil {
			return nil, err
		}
		remove, err := store.NormalizeLabels(ch.RemoveLabels)
		if err != nil {
			return nil, err
		}
		var kept []string
		for _, l := range append(append([]string{}, next...), add...) {
			if !store.HasLabel(remove, l) {
				kept = append(kept, l)
			}
		}
		if next, err = store.NormalizeLabels(kept); err != nil {
			return nil, err
		}
		added, removed := []string{}, []string{}
		for _, l := range next {
			if !store.HasLabel(r.Labels, l) {
				added = append(added, l)
			}
		}
		for _, l := range r.Labels {
			if !store.HasLabel(next, l) {
				removed = append(removed, l)
			}
		}
		if len(added)+len(removed) > 0 {
			if err := note(api.ActLabels, map[string]any{"added": added, "removed": removed}); err != nil {
				return nil, err
			}
			r.Labels = next
		}
	}
	if ch.SetAssignee {
		if err := store.CheckAssignee(ch.Assignee); err != nil {
			return nil, err
		}
		if assigneeJSON(ch.Assignee) != assigneeJSON(r.Assignee) {
			if err := note(api.ActAssignee, map[string]any{"from": r.Assignee, "to": ch.Assignee}); err != nil {
				return nil, err
			}
			r.Assignee = ch.Assignee
		}
	}
	return fields, nil
}

func (s *Store) CommentIssue(ctx context.Context, org, project string, number int, body, actor string) (api.IssueActivity, error) {
	if err := store.CheckMarkdown("comment", body, api.IssueCommentMax, true); err != nil {
		return api.IssueActivity{}, err
	}
	var e api.IssueActivity
	err := s.tx(ctx, func(t *txn) error {
		r, err := getIssue(ctx, t, org, project, number)
		if err != nil {
			return err
		}
		if e, err = t.addActivity(ctx, org, &r, api.IssueActivity{Kind: api.ActComment, By: actor, Body: body}); err != nil {
			return err
		}
		r.Comments++
		r.UpdatedAt = t.now
		if err := t.saveIssue(ctx, org, r); err != nil {
			return err
		}
		return t.issueEvent(ctx, org, api.EvIssueCommented, actor, r, map[string]any{"seq": e.Seq})
	})
	return e, err
}

func (s *Store) LinkIssue(ctx context.Context, org, project string, number int, l api.IssueLink) (api.IssueLink, error) {
	ref, err := api.NormalizeLink(l.Kind, l.Ref)
	if err != nil {
		return l, err
	}
	l.Ref, l.Source = ref, cmp.Or(l.Source, api.LinkManual)
	err = s.tx(ctx, func(t *txn) error {
		r, err := getIssue(ctx, t, org, project, number)
		if err != nil {
			return err
		}
		if l.Kind == api.LinkJob {
			var p string
			table := "jobs"
			if api.IsGroupID(l.Ref) {
				table = "job_groups" // a sharded run
			}
			err := t.QueryRowContext(ctx, `SELECT project FROM `+table+` WHERE org = ? AND id = ?`, org, l.Ref).Scan(&p)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				return notFound("job", l.Ref, "jobs.list")
			case err != nil:
				return err
			case p != project:
				return api.E(api.CodeBadRequest, "", "job %s is project %s's, not %s's", l.Ref, p, project)
			}
		}
		links, err := issueLinks(ctx, t, `WHERE org = ? AND project = ? AND number = ? AND kind = ? AND ref = ?`, org, project, number, l.Kind, l.Ref)
		if err != nil || len(links) > 0 {
			if err == nil {
				l = links[0].IssueLink
			}
			return err
		}
		l.CreatedAt = fromMs(ms(t.now))
		return t.addLink(ctx, org, &r, l)
	})
	return l, err
}

// addLink stores a new link of r (its ref normalized), with its activity entry and event, and
// saves r.
func (t *txn) addLink(ctx context.Context, org string, r *issueRow, l api.IssueLink) error {
	if _, err := t.ExecContext(ctx, `INSERT INTO issue_links (org, project, number, kind, ref, source, by, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		org, r.Project, r.Number, l.Kind, l.Ref, l.Source, l.By, ms(t.now)); err != nil {
		return err
	}
	if _, err := t.addActivity(ctx, org, r, api.IssueActivity{Kind: api.ActLinked, By: l.By,
		Data: map[string]any{"kind": l.Kind, "ref": l.Ref, "source": l.Source}}); err != nil {
		return err
	}
	r.UpdatedAt = t.now
	if err := t.saveIssue(ctx, org, *r); err != nil {
		return err
	}
	return t.issueEvent(ctx, org, api.EvIssueLinked, l.By, *r, map[string]any{"kind": l.Kind})
}

func (s *Store) UnlinkIssue(ctx context.Context, org, project string, number int, kind, ref, actor string) error {
	ref, err := api.NormalizeLink(kind, ref)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(t *txn) error {
		r, err := getIssue(ctx, t, org, project, number)
		if err != nil {
			return err
		}
		res, err := t.ExecContext(ctx, `DELETE FROM issue_links WHERE org = ? AND project = ? AND number = ? AND kind = ? AND ref = ?`, org, project, number, kind, ref)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			if err == nil {
				err = api.E(api.CodeNotFound, "issues.get "+r.Key, "%s has no %s link %s", r.Key, kind, ref)
			}
			return err
		}
		if _, err := t.addActivity(ctx, org, &r, api.IssueActivity{Kind: api.ActUnlinked, By: actor, Data: map[string]any{"kind": kind, "ref": ref}}); err != nil {
			return err
		}
		r.UpdatedAt = t.now
		if err := t.saveIssue(ctx, org, r); err != nil {
			return err
		}
		return t.issueEvent(ctx, org, api.EvIssueLinked, actor, r, map[string]any{"kind": kind, "removed": true})
	})
}

func (s *Store) AttachIssue(ctx context.Context, org string, a api.Attachment, lim store.AttachLimits) (api.Attachment, error) {
	if err := store.CheckAttachment(a); err != nil {
		return a, err
	}
	number, ok := api.ParseIssueSubject(a.Subject)
	if !ok {
		return a, api.E(api.CodeBadRequest, "approvals.attach", "%s is not an issue's subject (issue:<number>)", a.Subject)
	}
	err := s.tx(ctx, func(t *txn) error {
		r, err := getIssue(ctx, t, org, a.Project, number)
		if err != nil {
			return err
		}
		where := "on its body"
		if a.Round != 0 {
			var kind string
			err := t.QueryRowContext(ctx, `SELECT kind FROM issue_activity WHERE org = ? AND project = ? AND number = ? AND seq = ?`,
				org, a.Project, number, a.Round).Scan(&kind)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if kind != api.ActComment {
				return api.E(api.CodeBadRequest, "issues.get "+r.Key, "%s has no comment %d", r.Key, a.Round)
			}
			where = fmt.Sprintf("on comment %d", a.Round)
		}
		if err := t.insertAttachment(ctx, org, &a, lim, "attachments.delete some, or attach to another comment", where); err != nil {
			return err
		}
		r.UpdatedAt = t.now
		if err := t.saveIssue(ctx, org, r); err != nil {
			return err
		}
		return t.record(ctx, api.Event{Org: org, Type: api.EvAttachmentAdded, Actor: a.UploadedBy, Project: a.Project,
			Data: map[string]any{"issue": r.Key, "attachment": a.ID, "kind": a.Kind, "round": a.Round}})
	})
	a.CreatedAt = a.CreatedAt.UTC()
	return a, err
}

// deleteIssueAttachment deletes an issue's attachment row (DeleteAttachment).
func (t *txn) deleteIssueAttachment(ctx context.Context, org string, number int, a api.Attachment, actor string) error {
	if _, err := t.ExecContext(ctx, `DELETE FROM attachments WHERE org = ? AND id = ?`, org, a.ID); err != nil {
		return err
	}
	r, err := getIssue(ctx, t, org, a.Project, number)
	if err != nil {
		return err
	}
	r.UpdatedAt = t.now
	if err := t.saveIssue(ctx, org, r); err != nil {
		return err
	}
	return t.record(ctx, api.Event{Org: org, Type: api.EvAttachmentDeleted, Actor: actor, Project: a.Project,
		Data: map[string]any{"issue": r.Key, "attachment": a.ID, "kind": a.Kind, "round": a.Round, "uploaded_by": a.UploadedBy}})
}

func (s *Store) ImportIssue(ctx context.Context, org, project string, in api.IssueImport, actor string) (api.IssueImportResult, error) {
	in, err := store.CheckImport(in)
	if err != nil {
		return api.IssueImportResult{}, err
	}
	var res api.IssueImportResult
	err = s.tx(ctx, func(t *txn) error {
		key, err := t.claimIssueKey(ctx, org, project)
		if err != nil {
			return err
		}
		var number int
		var lastRaw string
		src := importedOf(in)
		err = t.QueryRowContext(ctx, `SELECT number FROM issues WHERE org = ? AND project = ? AND ext_system = ? AND ext_id = ?`,
			org, project, in.External.System, in.External.ID).Scan(&number)
		var r issueRow
		var fields []string
		switch {
		case err == nil:
			if in.Number != 0 && in.Number != number {
				return api.E(api.CodeConflict, "", "%s %s was imported as %s, not as number %d", in.External.System, in.External.ID, api.IssueID(key, number), in.Number)
			}
			if r, err = getIssue(ctx, t, org, project, number); err != nil {
				return err
			}
			if err := t.QueryRowContext(ctx, `SELECT imported_values FROM issues WHERE org = ? AND project = ? AND number = ?`,
				org, project, number).Scan(&lastRaw); err != nil {
				return err
			}
			// Only what the source changed since the last import overwrites the issue: a change
			// made in Pitlane since (closed by a merge, reprioritized) stays until the source
			// changes that field too. Without a last import on record (imported by v0.6.2 or
			// earlier), Pitlane's values stay and the source's become the record.
			var last importedValues
			var ch store.IssueChange
			sourceClosed := false
			if lastRaw != "" && json.Unmarshal([]byte(lastRaw), &last) == nil {
				ch = importChange(in, src, last)
				sourceClosed = src.Status != last.Status || src.ClosedAt != last.ClosedAt
			}
			if fields, err = t.change(ctx, org, &r, ch, actor); err != nil {
				return err
			}
			if closed := importClosedAt(in, r.Status); sourceClosed && closed != nil && (r.ClosedAt == nil || !closed.Equal(*r.ClosedAt)) {
				r.ClosedAt, fields = closed, append(fields, "closed_at")
			}
			if r.External.URL != in.External.URL {
				r.External.URL, fields = in.External.URL, append(fields, "external")
			}
		case errors.Is(err, sql.ErrNoRows):
			if in.Number > 0 {
				var taken int
				if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM issues WHERE org = ? AND project = ? AND number = ?`, org, project, in.Number).Scan(&taken); err != nil {
					return err
				}
				if taken > 0 {
					return api.E(api.CodeConflict, "import it without number, or with a free one", "%s is another issue", api.IssueID(key, in.Number))
				}
			}
			if number, err = t.takeNumber(ctx, org, project, in.Number); err != nil {
				return err
			}
			created := fromMs(ms(in.CreatedAt))
			ext := in.External
			r = issueRow{Issue: api.Issue{Project: project, Number: number, Key: api.IssueID(key, number), Title: in.Title, Body: in.Body,
				Status: in.Status, Priority: in.Priority, Labels: in.Labels, Assignee: in.Assignee, CreatedBy: in.CreatedBy, CreatedAt: created,
				UpdatedAt: fromMs(ms(cmp.Or(in.UpdatedAt, in.CreatedAt))), Revision: 1, External: &ext}}
			if !api.IssueOpen(r.Status) {
				r.ClosedAt = cmp.Or(importClosedAt(in, r.Status), &r.UpdatedAt)
			}
			if _, err := t.addActivity(ctx, org, &r, api.IssueActivity{Kind: api.ActCreated, By: in.CreatedBy, At: created,
				Data: map[string]any{"imported_from": in.External.System}}); err != nil {
				return err
			}
			res.Created = true
		default:
			return err
		}
		for _, c := range in.Comments {
			var seen int
			if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_activity WHERE org = ? AND project = ? AND number = ? AND external_id = ?`,
				org, project, number, c.ExternalID).Scan(&seen); err != nil {
				return err
			}
			if seen > 0 {
				continue
			}
			if _, err := t.addActivity(ctx, org, &r, api.IssueActivity{Kind: api.ActComment, By: c.By, At: c.At, Body: c.Body, ExternalID: c.ExternalID}); err != nil {
				return err
			}
			r.Comments++
			res.Comments++
		}
		switch {
		case res.Created:
			if err := t.insertIssue(ctx, org, r); err != nil {
				return err
			}
			// When it came into Pitlane, its created_at being the other tracker's: no pull
			// request merged before closes it (syncIssues).
			if _, err := t.ExecContext(ctx, `UPDATE issues SET imported_at = ? WHERE org = ? AND project = ? AND number = ?`,
				ms(t.now), org, project, number); err != nil {
				return err
			}
			if err := t.issueEvent(ctx, org, api.EvIssueCreated, actor, r, map[string]any{"imported": true}); err != nil {
				return err
			}
		case len(fields) > 0 || res.Comments > 0:
			res.Fields = fields
			if len(fields) > 0 {
				r.Revision++
			}
			r.UpdatedAt = cmp.Or(in.UpdatedAt, t.now)
			if err := t.saveIssue(ctx, org, r); err != nil {
				return err
			}
			if err := t.issueEvent(ctx, org, api.EvIssueUpdated, actor, r, map[string]any{"fields": emptyIfNil(fields), "comments": res.Comments, "imported": true}); err != nil {
				return err
			}
		}
		if next := toJSON(src); next != lastRaw {
			if _, err := t.ExecContext(ctx, `UPDATE issues SET imported_values = ? WHERE org = ? AND project = ? AND number = ?`,
				next, org, project, number); err != nil {
				return err
			}
		}
		res.Issue, err = t.fullIssue(ctx, org, project, number)
		return err
	})
	return res, err
}

// importedValues are an imported issue's fields as its source had them at the last import
// (issues.imported_values): a re-import overwrites only the fields whose source value changed.
type importedValues struct {
	Title    string        `json:"title"`
	Body     string        `json:"body"`
	Status   string        `json:"status"`
	Priority string        `json:"priority"`
	Labels   []string      `json:"labels"`
	Assignee *api.Assignee `json:"assignee,omitempty"`
	ClosedAt int64         `json:"closed_at,omitempty"` // ms
}

// importedOf are the values of a checked import.
func importedOf(in api.IssueImport) importedValues {
	v := importedValues{Title: in.Title, Body: in.Body, Status: in.Status, Priority: in.Priority, Labels: emptyIfNil(in.Labels), Assignee: in.Assignee}
	if c := importClosedAt(in, in.Status); c != nil {
		v.ClosedAt = ms(*c)
	}
	return v
}

// importChange is the change a re-import makes: the fields whose source value differs from last.
func importChange(in api.IssueImport, src, last importedValues) store.IssueChange {
	var ch store.IssueChange
	if src.Title != last.Title {
		ch.Title = &in.Title
	}
	if src.Body != last.Body {
		ch.Body = &in.Body
	}
	if src.Status != last.Status {
		ch.Status = &in.Status
	}
	if src.Priority != last.Priority {
		ch.Priority = &in.Priority
	}
	same := len(src.Labels) == len(last.Labels)
	for _, l := range src.Labels {
		same = same && store.HasLabel(last.Labels, l)
	}
	if !same {
		ch.Labels = &in.Labels
	}
	if assigneeJSON(src.Assignee) != assigneeJSON(last.Assignee) {
		ch.SetAssignee, ch.Assignee = true, in.Assignee
	}
	return ch
}

// importClosedAt is when an imported issue closed: its closed_at, for a closed status only.
func importClosedAt(in api.IssueImport, status string) *time.Time {
	if in.ClosedAt == nil || api.IssueOpen(status) {
		return nil
	}
	c := fromMs(ms(*in.ClosedAt))
	return &c
}

func (s *Store) Issue(ctx context.Context, org, project string, number int, page store.ActivityPage) (api.Issue, error) {
	conn, err := s.db.Conn(ctx) // one snapshot: no write commits between the issue and its dependencies
	if err != nil {
		return api.Issue{}, err
	}
	defer conn.Close()
	r, err := getIssue(ctx, conn, org, project, number)
	if err != nil {
		return api.Issue{}, err
	}
	return issueView(ctx, conn, org, r, page)
}

// fullIssue reads an issue back in a transaction, as Issue does with the default page.
func (t *txn) fullIssue(ctx context.Context, org, project string, number int) (api.Issue, error) {
	r, err := getIssue(ctx, t, org, project, number)
	if err != nil {
		return api.Issue{}, err
	}
	return issueView(ctx, t, org, r, store.ActivityPage{})
}

func (s *Store) IssueProject(ctx context.Context, org, key string) (string, error) {
	var project string
	err := s.db.QueryRowContext(ctx, `SELECT project FROM issue_projects WHERE org = ? AND key = ?`, org, key).Scan(&project)
	if errors.Is(err, sql.ErrNoRows) {
		return "", api.E(api.CodeNotFound, "issues.list", "no project has issues with key %s", key)
	}
	return project, err
}

type linkRow struct {
	project string
	number  int
	api.IssueLink
}

func issueLinks(ctx context.Context, q querier, where string, args ...any) ([]linkRow, error) {
	rows, err := q.QueryContext(ctx, `SELECT project, number, kind, ref, source, by, created_at FROM issue_links `+where+` ORDER BY created_at, rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []linkRow
	for rows.Next() {
		var l linkRow
		var at int64
		if err := rows.Scan(&l.project, &l.number, &l.Kind, &l.Ref, &l.Source, &l.By, &at); err != nil {
			return nil, err
		}
		l.CreatedAt = fromMs(at)
		out = append(out, l)
	}
	return out, rows.Err()
}

// issueView assembles an issue in full: its links, a page of its activity and its attachments.
func issueView(ctx context.Context, q querier, org string, r issueRow, page store.ActivityPage) (api.Issue, error) {
	is := r.Issue
	links, err := issueLinks(ctx, q, `WHERE org = ? AND project = ? AND number = ?`, org, r.Project, r.Number)
	if err != nil {
		return is, err
	}
	for _, l := range links {
		is.Links = append(is.Links, l.IssueLink)
	}
	if is.Links, err = withApprovals(ctx, q, org, r.Project, is.Links); err != nil {
		return is, err
	}
	one := []api.Issue{is}
	if err := withDeps(ctx, q, org, one); err != nil {
		return is, err
	}
	is = one[0]
	limit := page.Limit
	if limit <= 0 {
		limit = api.ActivityPageDefault
	}
	limit = min(limit, api.ActivityPageMax)
	// The latest entries before page.Before, newest first, one more than shown to tell whether
	// there are earlier ones.
	rows, err := q.QueryContext(ctx, `SELECT seq, kind, by, at, body, data, external_id FROM issue_activity WHERE org = ?1 AND project = ?2 AND number = ?3
		AND (?4 <= 0 OR seq < ?4) ORDER BY seq DESC LIMIT ?5`, org, r.Project, r.Number, page.Before, limit+1)
	if err != nil {
		return is, err
	}
	defer rows.Close()
	is.Activity = []api.IssueActivity{}
	for rows.Next() {
		var e api.IssueActivity
		var at int64
		var data string
		if err := rows.Scan(&e.Seq, &e.Kind, &e.By, &at, &e.Body, &data, &e.ExternalID); err != nil {
			return is, err
		}
		e.At, e.Data = fromMs(at), fromJSON[map[string]any](data)
		is.Activity = append(is.Activity, e)
	}
	if err := rows.Err(); err != nil {
		return is, err
	}
	rows.Close()
	if len(is.Activity) > limit {
		is.Activity, is.EarlierActivity = is.Activity[:limit], true
	}
	slices.Reverse(is.Activity)
	if is.Attachments, err = attachments(ctx, q, `WHERE org = ? AND project = ? AND subject = ? ORDER BY round, created_at, rowid`,
		org, r.Project, api.IssueSubject(r.Number)); err != nil {
		return is, err
	}
	is.Notice = api.IssueNotice
	return is, nil
}

func (s *Store) Issues(ctx context.Context, org string, f store.IssueFilter) (api.IssueList, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = api.IssuesPageDefault
	}
	limit = min(limit, api.IssuesPageMax)
	q := `SELECT ` + issueListCols + issueFrom + ` WHERE i.org = ?`
	args := []any{org}
	in := func(column string, vals []string) {
		q += ` AND ` + column + ` IN (SELECT value FROM json_each(?))`
		args = append(args, toJSON(emptyIfNil(vals)))
	}
	if f.Projects != nil {
		in("i.project", f.Projects)
	}
	if len(f.Statuses) > 0 {
		in("i.status", f.Statuses)
	}
	if len(f.Priorities) > 0 {
		in("i.priority", f.Priorities)
	}
	for _, l := range f.Labels {
		q += ` AND EXISTS (SELECT 1 FROM json_each(i.labels_fold) WHERE value = ?)`
		args = append(args, api.FoldName(strings.TrimSpace(l)))
	}
	switch agent, isAgent := strings.CutPrefix(f.Assignee, "agent:"); {
	case f.Assignee == "":
	case f.Assignee == "none":
		q += ` AND i.assignee_kind = ''`
	case isAgent:
		q += ` AND i.assignee_kind = ? AND i.assignee_fold = ?`
		args = append(args, api.AssignAgent, api.FoldName(agent))
	default:
		q += ` AND i.assignee_kind = ? AND i.assignee_fold = ?`
		args = append(args, api.AssignPerson, api.FoldName(f.Assignee))
	}
	deps, err := depsFilter(f.Deps)
	if err != nil {
		return api.IssueList{}, err
	}
	q += deps
	for _, w := range strings.Fields(f.Q) {
		q += ` AND instr(i.search, ?) > 0`
		args = append(args, api.FoldName(w))
	}
	if c := f.Cursor; c != nil {
		// After the cursor in the list's order (updated_at and number descending).
		q += ` AND (i.status_rank, i.priority_rank, -i.updated_at, i.project, -i.number) > (?, ?, ?, ?, ?)`
		args = append(args, c.Status, c.Priority, -c.Updated, c.Project, -c.Number)
	}
	q += ` ORDER BY i.status_rank, i.priority_rank, i.updated_at DESC, i.project, i.number DESC LIMIT ?`
	args = append(args, limit+1)
	// The store's one connection, held for the page, its links and its dependencies, so no write
	// commits between them (a page filtered as ready shows no open blocker).
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return api.IssueList{}, err
	}
	defer conn.Close()
	rows, err := conn.QueryContext(ctx, q, args...)
	if err != nil {
		return api.IssueList{}, err
	}
	out := api.IssueList{Issues: []api.Issue{}}
	for rows.Next() {
		r, err := scanIssue(rows)
		if err != nil {
			rows.Close()
			return out, err
		}
		out.Issues = append(out.Issues, r.Issue)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	if len(out.Issues) > limit {
		out.Issues = out.Issues[:limit]
		last := out.Issues[limit-1]
		status, priority := store.IssueRank(last.Status, last.Priority)
		out.Next = store.IssueCursor{Status: status, Priority: priority, Updated: ms(last.UpdatedAt), Project: last.Project, Number: last.Number}.String()
	}
	if len(out.Issues) == 0 {
		return out, nil
	}
	// The links of this page's issues only.
	at := map[string]int{}
	var ids []string
	for i, is := range out.Issues {
		id := fmt.Sprintf("%s/%d", is.Project, is.Number) // project names hold no "/"
		at[id] = i
		ids = append(ids, id)
	}
	links, err := issueLinks(ctx, conn, `WHERE org = ? AND project || '/' || number IN (SELECT value FROM json_each(?))`, org, toJSON(ids))
	if err != nil {
		return out, err
	}
	for _, l := range links {
		if i, ok := at[fmt.Sprintf("%s/%d", l.project, l.number)]; ok {
			out.Issues[i].Links = append(out.Issues[i].Links, l.IssueLink)
		}
	}
	return out, withDeps(ctx, conn, org, out.Issues)
}

func (s *Store) IssueFacets(ctx context.Context, org string, projects, statuses []string) (api.IssueFacets, error) {
	out := api.IssueFacets{Labels: []api.LabelCount{}, Assignees: []api.AssigneeCount{}}
	where := ` WHERE i.org = ? AND i.project IN (SELECT value FROM json_each(?)) AND i.status IN (SELECT value FROM json_each(?))`
	args := []any{org, toJSON(emptyIfNil(projects)), toJSON(emptyIfNil(statuses))}
	// A label counts once per issue whatever its case (labels_fold holds labels' folded forms in
	// their order); the form shown is one of those used.
	rows, err := s.db.QueryContext(ctx, `SELECT min(l.value), count(*) FROM issues i, json_each(i.labels) l, json_each(i.labels_fold) f`+where+
		` AND l.key = f.key GROUP BY f.value ORDER BY count(*) DESC, f.value LIMIT ?`, append(args, api.IssueFacetsMax)...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var c api.LabelCount
		if err := rows.Scan(&c.Label, &c.Count); err != nil {
			rows.Close()
			return out, err
		}
		out.Labels = append(out.Labels, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	// An agent's sessions count as the agent.
	rows, err = s.db.QueryContext(ctx, `SELECT min(i.assignee), count(*) FROM issues i`+where+
		` AND i.assignee_kind != '' GROUP BY i.assignee_kind, i.assignee_fold ORDER BY count(*) DESC, i.assignee_fold LIMIT ?`, append(args, api.IssueFacetsMax)...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		var c api.AssigneeCount
		if err := rows.Scan(&raw, &c.Count); err != nil {
			return out, err
		}
		if err := json.Unmarshal([]byte(raw), &c.Assignee); err != nil {
			return out, err
		}
		if c.Assignee.Kind == api.AssignAgent {
			c.Assignee = api.Assignee{Kind: api.AssignAgent, Agent: c.Assignee.Agent}
		}
		out.Assignees = append(out.Assignees, c)
	}
	return out, rows.Err()
}

// withApprovals adds to an issue's links the approvals of its linked pull requests and branches
// (their subjects), resolved now rather than stored: an approval requested before or after the
// link shows, and one that retention deleted goes. Only that the approval exists shows, not its
// state: approvals follow vcs.expose, issues issues.expose. A stored approval link stays as it is.
func withApprovals(ctx context.Context, q querier, org, project string, links []api.IssueLink) ([]api.IssueLink, error) {
	var subjects []string
	has := map[string]bool{}
	for _, l := range links {
		switch l.Kind {
		case api.LinkPR, api.LinkBranch:
			subjects = append(subjects, l.Ref)
		case api.LinkApproval:
			has[l.Ref] = true
		}
	}
	if len(subjects) == 0 {
		return links, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT subject, created_at FROM approvals WHERE org = ? AND project = ? AND state != ?
		AND subject IN (SELECT value FROM json_each(?)) ORDER BY created_at, subject`, org, project, api.ApprovalDraft, toJSON(subjects))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var subject string
		var at int64
		if err := rows.Scan(&subject, &at); err != nil {
			return nil, err
		}
		if !has[subject] {
			links = append(links, api.IssueLink{Kind: api.LinkApproval, Ref: subject, Source: api.LinkAuto, CreatedAt: fromMs(at), Derived: true})
		}
	}
	return links, rows.Err()
}

// issueKey is the key a project's issues have ("" while it has none) and when it claimed it.
func (t *txn) issueKey(ctx context.Context, org, project string) (string, time.Time, error) {
	var key string
	var claimed int64
	err := t.QueryRowContext(ctx, `SELECT key, claimed_at FROM issue_projects WHERE org = ? AND project = ?`, org, project).Scan(&key, &claimed)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, nil
	}
	return key, fromMs(claimed), err
}

// syncIssues links a project's issues (key, claimed at claimed) to the pull requests of a VCS
// sync that mention them (store.IssueMentions), and closes those that a pull request merged
// since the last sync (before: what the store had) into the default branch says it closes.
//
//   - Only pull requests new to the store, or whose state, title, head branch or updated_at
//     (which every edit of the description moves) changed, are read: an unchanged one costs
//     nothing. So a mention of an issue filed after the pull request last changed links it only
//     at the pull request's next change.
//   - A link is added once: the sync never links an issue again to a pull request it was linked
//     to before, so issues.unlink holds.
//   - A pull request closes only issues filed (or imported) before it merged, and only when it
//     merged after the project's first issue: an older merge (the first sync of a repository,
//     an import that keeps numbers) only links.
//   - An issue that is already closed stays as it is, and one that was closed by a pull request
//     is never closed by it again (reopened, it stays open).
func (t *txn) syncIssues(ctx context.Context, org, project, key string, claimed time.Time, u store.WorkUpdate, before map[int]storedPR) error {
	base := cmp.Or(u.DefaultBranch, "main")
	for _, pr := range u.PRs {
		old, seen := before[pr.Number]
		if seen && old.state == pr.State && old.title == pr.Title && old.headRef == pr.HeadRef && old.updatedAt.Equal(pr.UpdatedAt) {
			continue
		}
		mentions := store.IssueMentions(key, pr.Title, pr.Body, pr.HeadRef)
		merged := pr.State == api.PRMerged && old.state != api.PRMerged && pr.MergedAt != nil && pr.BaseRef == base && pr.MergedAt.After(claimed)
		for _, m := range mentions {
			r, err := getIssue(ctx, t, org, project, m.Number)
			if api.IsCode(err, api.CodeNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			ref := api.PRSubject(pr.Number)
			linked, err := t.linkedBefore(ctx, org, r, ref)
			if err != nil {
				return err
			}
			if !linked {
				if err := t.addLink(ctx, org, &r, api.IssueLink{Kind: api.LinkPR, Ref: ref, Source: api.LinkAuto, By: api.VCSActor}); err != nil {
					return err
				}
			}
			if merged && m.Closes {
				filed, err := t.filedAt(ctx, org, r)
				if err != nil {
					return err
				}
				if pr.MergedAt.After(filed) {
					if err := t.closeByPR(ctx, org, &r, pr); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// filedAt is when r came into Pitlane: its created_at, or when it was imported if later (an
// imported issue keeps the other tracker's created_at).
func (t *txn) filedAt(ctx context.Context, org string, r issueRow) (time.Time, error) {
	var imported int64
	if err := t.QueryRowContext(ctx, `SELECT imported_at FROM issues WHERE org = ? AND project = ? AND number = ?`,
		org, r.Project, r.Number).Scan(&imported); err != nil {
		return time.Time{}, err
	}
	if at := fromMs(imported); imported > 0 && at.After(r.CreatedAt) {
		return at, nil
	}
	return r.CreatedAt, nil
}

// activityData is the data of r's activity entries of a kind, oldest first.
func activityData(ctx context.Context, q querier, org string, r issueRow, kind string) ([]map[string]any, error) {
	rows, err := q.QueryContext(ctx, `SELECT data FROM issue_activity WHERE org = ? AND project = ? AND number = ? AND kind = ? ORDER BY seq`,
		org, r.Project, r.Number, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		out = append(out, fromJSON[map[string]any](data))
	}
	return out, rows.Err()
}

// linkedBefore reports whether r was ever linked to the pull request ref (by anyone: a link a
// person removed stays removed).
func (t *txn) linkedBefore(ctx context.Context, org string, r issueRow, ref string) (bool, error) {
	entries, err := activityData(ctx, t, org, r, api.ActLinked)
	return slices.ContainsFunc(entries, func(d map[string]any) bool { return d["kind"] == api.LinkPR && d["ref"] == ref }), err
}

// closeByPR sets an open issue done because the merged pull request pr closes it: a status entry
// and a closed_by entry (ref, pr, merge_sha), by the sync. It leaves a closed issue, and one this
// pull request closed before, as they are.
func (t *txn) closeByPR(ctx context.Context, org string, r *issueRow, pr api.PullRequest) error {
	if !api.IssueOpen(r.Status) {
		return nil
	}
	ref := api.PRSubject(pr.Number)
	closings, err := activityData(ctx, t, org, *r, api.ActClosedBy)
	if err != nil || slices.ContainsFunc(closings, func(d map[string]any) bool { return d["ref"] == ref }) {
		return err
	}
	done := api.IssueDone
	if _, err := t.change(ctx, org, r, store.IssueChange{Status: &done}, api.VCSActor); err != nil {
		return err
	}
	if _, err := t.addActivity(ctx, org, r, api.IssueActivity{Kind: api.ActClosedBy, By: api.VCSActor,
		Data: map[string]any{"ref": ref, "pr": pr.Number, "merge_sha": pr.MergeSHA}}); err != nil {
		return err
	}
	r.Revision++
	r.UpdatedAt = t.now
	if err := t.saveIssue(ctx, org, *r); err != nil {
		return err
	}
	return t.issueEvent(ctx, org, api.EvIssueUpdated, api.VCSActor, *r, map[string]any{"fields": []string{api.ActStatus, api.ActClosedBy}, "pr": pr.Number})
}
