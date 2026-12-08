package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	r.Links = []api.IssueLink{}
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
	_, err := t.ExecContext(ctx, `INSERT INTO issues (org, project, number, title, body, status, priority, labels, assignee, created_by, created_at,
		updated_at, closed_at, ext_system, ext_id, ext_url, revision, comments, seq) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		org, r.Project, r.Number, r.Title, r.Body, r.Status, r.Priority, toJSON(r.Labels), assigneeJSON(r.Assignee), r.CreatedBy, ms(r.CreatedAt),
		ms(r.UpdatedAt), nullMs(r.ClosedAt), ext.System, ext.ID, ext.URL, r.Revision, r.Comments, r.seq)
	return err
}

func (t *txn) saveIssue(ctx context.Context, org string, r issueRow) error {
	var url string
	if r.External != nil {
		url = r.External.URL
	}
	_, err := t.ExecContext(ctx, `UPDATE issues SET title = ?, body = ?, status = ?, priority = ?, labels = ?, assignee = ?, updated_at = ?, closed_at = ?,
		ext_url = ?, revision = ?, comments = ?, seq = ? WHERE org = ? AND project = ? AND number = ?`, r.Title, r.Body, r.Status, r.Priority,
		toJSON(r.Labels), assigneeJSON(r.Assignee), ms(r.UpdatedAt), nullMs(r.ClosedAt), url, r.Revision, r.Comments, r.seq, org, r.Project, r.Number)
	return err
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
// spec gives none, conflict when another project claimed it.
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
	_, err = t.ExecContext(ctx, `INSERT INTO issue_projects (org, project, key, next_number) VALUES (?, ?, ?, 1)`, org, project, key)
	return key, err
}

// checkIssueKey refuses a project spec whose issue key differs from the one its issues have, or
// whose issues.key another project's issues have.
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
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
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
			err := t.QueryRowContext(ctx, `SELECT project FROM jobs WHERE org = ? AND id = ?`, org, l.Ref).Scan(&p)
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
		if _, err := t.ExecContext(ctx, `INSERT INTO issue_links (org, project, number, kind, ref, source, by, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			org, project, number, l.Kind, l.Ref, l.Source, l.By, ms(t.now)); err != nil {
			return err
		}
		if _, err := t.addActivity(ctx, org, &r, api.IssueActivity{Kind: api.ActLinked, By: l.By,
			Data: map[string]any{"kind": l.Kind, "ref": l.Ref, "source": l.Source}}); err != nil {
			return err
		}
		r.UpdatedAt = t.now
		if err := t.saveIssue(ctx, org, r); err != nil {
			return err
		}
		return t.issueEvent(ctx, org, api.EvIssueLinked, l.By, r, map[string]any{"kind": l.Kind})
	})
	return l, err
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
			if fields, err = t.change(ctx, org, &r, store.IssueChange{Title: &in.Title, Body: &in.Body, Status: &in.Status, Priority: &in.Priority,
				Labels: &in.Labels, SetAssignee: true, Assignee: in.Assignee}, actor); err != nil {
				return err
			}
			if closed := importClosedAt(in, r.Status); closed != nil && (r.ClosedAt == nil || !closed.Equal(*r.ClosedAt)) {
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
			if err := t.issueEvent(ctx, org, api.EvIssueCreated, actor, r, map[string]any{"imported": true}); err != nil {
				return err
			}
		case len(fields) > 0 || res.Comments > 0:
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
		res.Issue, err = t.fullIssue(ctx, org, project, number)
		return err
	})
	return res, err
}

// importClosedAt is when an imported issue closed: its closed_at, for a closed status only.
func importClosedAt(in api.IssueImport, status string) *time.Time {
	if in.ClosedAt == nil || api.IssueOpen(status) {
		return nil
	}
	c := fromMs(ms(*in.ClosedAt))
	return &c
}

func (s *Store) Issue(ctx context.Context, org, project string, number int) (api.Issue, error) {
	r, err := getIssue(ctx, s.db, org, project, number)
	if err != nil {
		return api.Issue{}, err
	}
	return issueView(ctx, s.db, org, r)
}

// fullIssue reads an issue back in a transaction, as Issue does.
func (t *txn) fullIssue(ctx context.Context, org, project string, number int) (api.Issue, error) {
	r, err := getIssue(ctx, t, org, project, number)
	if err != nil {
		return api.Issue{}, err
	}
	return issueView(ctx, t, org, r)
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

// issueView assembles an issue in full: its links, activity and attachments.
func issueView(ctx context.Context, q querier, org string, r issueRow) (api.Issue, error) {
	is := r.Issue
	links, err := issueLinks(ctx, q, `WHERE org = ? AND project = ? AND number = ?`, org, r.Project, r.Number)
	if err != nil {
		return is, err
	}
	for _, l := range links {
		is.Links = append(is.Links, l.IssueLink)
	}
	rows, err := q.QueryContext(ctx, `SELECT seq, kind, by, at, body, data, external_id FROM issue_activity WHERE org = ? AND project = ? AND number = ? ORDER BY seq`,
		org, r.Project, r.Number)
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
	if is.Attachments, err = attachments(ctx, q, `WHERE org = ? AND project = ? AND subject = ? ORDER BY round, created_at, rowid`,
		org, r.Project, api.IssueSubject(r.Number)); err != nil {
		return is, err
	}
	is.Notice = api.IssueNotice
	return is, nil
}

func (s *Store) Issues(ctx context.Context, org string, f store.IssueFilter) ([]api.Issue, error) {
	q := `SELECT ` + issueListCols + issueFrom + ` WHERE i.org = ?`
	args := []any{org}
	var projects string
	if f.Projects != nil {
		projects = toJSON(f.Projects)
		q += ` AND i.project IN (SELECT value FROM json_each(?))`
		args = append(args, projects)
	}
	if len(f.Statuses) > 0 {
		q += ` AND i.status IN (` + placeholders(len(f.Statuses)) + `)`
		for _, st := range f.Statuses {
			args = append(args, st)
		}
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	out := []api.Issue{}
	for rows.Next() {
		r, err := scanIssue(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		if store.IssueMatches(r.Issue, f) {
			out = append(out, r.Issue)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	store.SortIssues(out)
	limit := f.Limit
	if limit <= 0 {
		limit = 200
	}
	out = out[:min(len(out), limit, 1000)]
	if len(out) == 0 {
		return out, nil
	}
	where, largs := `WHERE org = ?`, []any{org}
	if f.Projects != nil {
		where += ` AND project IN (SELECT value FROM json_each(?))`
		largs = append(largs, projects)
	}
	links, err := issueLinks(ctx, s.db, where, largs...)
	if err != nil {
		return nil, err
	}
	at := map[string]int{}
	for i, is := range out {
		at[fmt.Sprintf("%s\x00%d", is.Project, is.Number)] = i
	}
	for _, l := range links {
		if i, ok := at[fmt.Sprintf("%s\x00%d", l.project, l.number)]; ok {
			out[i].Links = append(out[i].Links, l.IssueLink)
		}
	}
	return out, nil
}
