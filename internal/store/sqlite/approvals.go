package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// Approvals (architecture, "Approvals"): one row per subject in approvals, every request and
// decision in approval_entries, and attachments' rows in attachments (their files are the
// server's). A subject's round groups the evidence of one request: attachments and requests
// after a decision open the next round.

const approvalCols = `id, project, subject, pr, branch, state, round, request, title, agent, pr_state, label_seen, updated_at`

type approvalRow struct {
	id, project, subject string
	pr                   int
	branch, state        string
	round, request       int
	title, agent         string
	prState              string
	labelSeen            bool
	updated              int64
}

func scanApprovalRow(sc interface{ Scan(...any) error }) (approvalRow, error) {
	var r approvalRow
	err := sc.Scan(&r.id, &r.project, &r.subject, &r.pr, &r.branch, &r.state, &r.round, &r.request, &r.title, &r.agent, &r.prState, &r.labelSeen, &r.updated)
	return r, err
}

func getApproval(ctx context.Context, q querier, org, project, subject string) (approvalRow, bool, error) {
	r, err := scanApprovalRow(q.QueryRowContext(ctx, `SELECT `+approvalCols+` FROM approvals WHERE org = ? AND project = ? AND subject = ?`, org, project, subject))
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	return r, err == nil, err
}

// subject returns the subject's row, creating it (draft, round 1) when missing, and opens the
// next round when the current one was decided: the evidence and request that follow a decision
// are a new round.
func (t *txn) subject(ctx context.Context, org, project, subject string) (approvalRow, error) {
	r, ok, err := getApproval(ctx, t, org, project, subject)
	if err != nil {
		return r, err
	}
	if !ok {
		pr, branch, err := api.ParseSubject(subject)
		if err != nil {
			return r, err
		}
		if _, exists, err := currentProject(ctx, t, org, project); err != nil || !exists {
			if err == nil {
				err = unknownProject(project)
			}
			return r, err
		}
		r = approvalRow{id: newID("ap"), project: project, subject: subject, pr: pr, branch: branch, state: api.ApprovalDraft, round: 1}
		_, err = t.ExecContext(ctx, `INSERT INTO approvals (org, project, subject, id, pr, branch, state, round, request, title, agent, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, 1, 0, '', '', ?, ?)`, org, project, subject, r.id, pr, branch, r.state, ms(t.now), ms(t.now))
		return r, err
	}
	if api.Decided(r.state) {
		r.round++
		r.state, r.request = api.ApprovalDraft, 0
		_, err = t.ExecContext(ctx, `UPDATE approvals SET round = ?, state = ?, request = 0, updated_at = ? WHERE org = ? AND id = ?`,
			r.round, r.state, ms(t.now), org, r.id)
	}
	return r, err
}

func (t *txn) touchApproval(ctx context.Context, org, id string) error {
	_, err := t.ExecContext(ctx, `UPDATE approvals SET updated_at = ? WHERE org = ? AND id = ?`, ms(t.now), org, id)
	return err
}

// attachmentSlot matches the attachment an upload replaces: same round, kind, variant, role and
// caption.
const attachmentSlot = `org = ? AND project = ? AND subject = ? AND round = ? AND kind = ? AND variant = ? AND role = ? AND caption = ?`

func (s *Store) Attach(ctx context.Context, org string, a api.Attachment, lim store.AttachLimits, only string) (api.Attachment, []api.Attachment, error) {
	if err := store.CheckAttachment(a); err != nil {
		return a, nil, err
	}
	var replaced []api.Attachment
	err := s.tx(ctx, func(t *txn) error {
		if err := t.onlyParticipant(ctx, org, a.Project, a.Subject, only); err != nil {
			return err
		}
		r, err := t.subject(ctx, org, a.Project, a.Subject)
		if err != nil {
			return err
		}
		a.Round = r.round
		slot := []any{org, a.Project, a.Subject, a.Round, a.Kind, a.Variant, a.Role, a.Caption}
		if replaced, err = attachments(ctx, t, `WHERE `+attachmentSlot, slot...); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM attachments WHERE `+attachmentSlot, slot...); err != nil {
			return err
		}
		var inRound int
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE org = ? AND project = ? AND subject = ? AND round = ?`,
			org, a.Project, a.Subject, a.Round).Scan(&inRound); err != nil {
			return err
		}
		if inRound >= api.MaxAttachmentsPerRound {
			return api.E(api.CodeTooLarge, "attachments.delete some, or ask for approval with fewer", "%s already has %d attachments in this round", a.Subject, inRound)
		}
		if a.Stored() {
			var project, total int64
			if err := t.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN project = ? THEN size END), 0), COALESCE(SUM(size), 0) FROM attachments WHERE org = ?`,
				a.Project, org).Scan(&project, &total); err != nil {
				return err
			}
			if lim.Project > 0 && project+a.Size > lim.Project {
				return api.E(api.CodeTooLarge, "delete attachments, or raise attachments_project_max (settings.put)",
					"project %s's attachments would take %s, over attachments_project_max (%s)", a.Project, api.FormatSize(project+a.Size), api.FormatSize(lim.Project))
			}
			if lim.Total > 0 && total+a.Size > lim.Total {
				return api.E(api.CodeTooLarge, "delete attachments, or raise attachments_total_max (settings.put)",
					"the server's attachments would take %s, over attachments_total_max (%s)", api.FormatSize(total+a.Size), api.FormatSize(lim.Total))
			}
		}
		a.ID, a.CreatedAt = newID("at"), t.now
		if _, err := t.ExecContext(ctx, `INSERT INTO attachments (id, org, project, subject, round, kind, variant, role, caption, content_type, size, url, file, uploaded_by, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, a.ID, org, a.Project, a.Subject, a.Round, a.Kind, a.Variant, a.Role, a.Caption,
			a.ContentType, a.Size, a.URL, a.File, a.UploadedBy, ms(t.now)); err != nil {
			return err
		}
		if err := t.touchApproval(ctx, org, r.id); err != nil {
			return err
		}
		if err := t.record(ctx, api.Event{Org: org, Type: api.EvAttachmentAdded, Actor: a.UploadedBy, Project: a.Project,
			Data: map[string]any{"approval": r.id, "attachment": a.ID, "kind": a.Kind, "round": a.Round}}); err != nil {
			return err
		}
		return t.reissue(ctx, newHeads(t, org), &r, a.UploadedBy)
	})
	a.CreatedAt = a.CreatedAt.UTC()
	return a, replaced, err
}

func (s *Store) RequestApproval(ctx context.Context, org string, in store.ApprovalInput) (api.Approval, error) {
	if err := store.CheckApprovalInput(in); err != nil {
		return api.Approval{}, err
	}
	var out api.Approval
	err := s.tx(ctx, func(t *txn) error {
		if err := t.onlyParticipant(ctx, org, in.Project, in.Subject, in.Only); err != nil {
			return err
		}
		r, err := t.subject(ctx, org, in.Project, in.Subject)
		if err != nil {
			return err
		}
		h := newHeads(t, org)
		if err := t.request(ctx, h, &r, in); err != nil {
			return err
		}
		out, err = h.view(ctx, r, true)
		return err
	})
	return out, err
}

// request records a request in r's current round: the new pending one, replacing a pending one.
func (t *txn) request(ctx context.Context, h *heads, r *approvalRow, in store.ApprovalInput) error {
	org := h.org
	head := in.HeadSHA
	if head == "" {
		_, head, _ = h.of(ctx, *r)
	}
	seq, err := nextEntry(ctx, t, org, r.project, r.subject)
	if err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `INSERT INTO approval_entries (org, project, subject, seq, kind, round, at, by, head_sha, summary, decision, comment, source)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', ?)`, org, r.project, r.subject, seq, api.EntryRequested, r.round, ms(t.now), in.Actor, head, in.Summary, in.Source); err != nil {
		return err
	}
	r.state, r.request = api.ApprovalPending, seq
	if in.Title != "" {
		r.title = in.Title
	}
	if in.Agent != nil {
		r.agent = toJSON(in.Agent)
	}
	if _, err := t.ExecContext(ctx, `UPDATE approvals SET state = ?, request = ?, title = ?, agent = ?, updated_at = ? WHERE org = ? AND id = ?`,
		r.state, r.request, r.title, r.agent, ms(t.now), org, r.id); err != nil {
		return err
	}
	return t.record(ctx, api.Event{Org: org, Type: api.EvApprovalRequested, Actor: in.Actor, Project: r.project,
		Data: map[string]any{"approval": r.id, "request": seq, "round": r.round}})
}

// reissue makes a pending request again after its round's evidence changed, by actor: the same
// summary and commit under a new entry (source "evidence"), so a decision naming the old one is
// refused. A round that is not pending is left alone.
func (t *txn) reissue(ctx context.Context, h *heads, r *approvalRow, actor string) error {
	if r.state != api.ApprovalPending {
		return nil
	}
	var summary, head string
	if err := t.QueryRowContext(ctx, `SELECT summary, head_sha FROM approval_entries WHERE org = ? AND project = ? AND subject = ? AND seq = ?`,
		h.org, r.project, r.subject, r.request).Scan(&summary, &head); err != nil {
		return err
	}
	return t.request(ctx, h, r, store.ApprovalInput{Project: r.project, Subject: r.subject, Summary: summary, HeadSHA: head, Actor: actor, Source: "evidence"})
}

// onlyParticipant refuses (forbidden) a write by only (a caller below the project's vcs.expose,
// "" for anyone else) to a subject another name requested or attached to: taking part would let
// it read that one's approval.
func (t *txn) onlyParticipant(ctx context.Context, org, project, subject, only string) error {
	if only == "" {
		return nil
	}
	names, err := participants(ctx, t, org, project, subject, -1)
	if err != nil {
		return err
	}
	for _, n := range names {
		if !api.SameSubmitter(n, only) {
			return api.E(api.CodeForbidden, "ask an admin to set vcs.expose: read in project "+project,
				"%s %s is another's approval, which %s may not read", project, subject, only)
		}
	}
	return nil
}

// participants are the names that requested or attached to a subject, in round (-1: any).
func participants(ctx context.Context, q querier, org, project, subject string, round int) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT by FROM approval_entries WHERE org = ?1 AND project = ?2 AND subject = ?3 AND kind = 'requested' AND (?4 < 0 OR round = ?4)
		UNION SELECT uploaded_by FROM attachments WHERE org = ?1 AND project = ?2 AND subject = ?3 AND (?4 < 0 OR round = ?4)`, org, project, subject, round)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func nextEntry(ctx context.Context, q querier, org, project, subject string) (int, error) {
	var seq int
	err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM approval_entries WHERE org = ? AND project = ? AND subject = ?`, org, project, subject).Scan(&seq)
	return seq, err
}

func (s *Store) DecideApproval(ctx context.Context, org, project, subject string, d api.DecideRequest, actor string) (api.Approval, error) {
	d, err := store.CheckDecision(d)
	if err != nil {
		return api.Approval{}, err
	}
	var out api.Approval
	err = s.tx(ctx, func(t *txn) error {
		r, ok, err := getApproval(ctx, t, org, project, subject)
		switch {
		case err != nil:
			return err
		case !ok:
			return notFound("approval", project+" "+subject, "approvals.list")
		case r.state != api.ApprovalPending:
			what := "no request was made in its current round"
			if api.Decided(r.state) {
				what = "it was decided already"
			}
			return api.E(api.CodeConflict, "approvals.get", "%s %s is not pending: %s", project, subject, what)
		case d.Request != r.request:
			return api.E(api.CodeConflict, "approvals.get, then decide again", "%s %s: request %d was replaced by request %d (a new request, or changed evidence)", project, subject, d.Request, r.request)
		}
		h := newHeads(t, org)
		_, now, err := h.of(ctx, r)
		if err != nil {
			return err
		}
		if d.HeadSHA != now {
			return api.E(api.CodeConflict, "approvals.get, then decide again", "%s %s: the head moved to %s since %s", project, subject, shortSHA(now), shortSHA(d.HeadSHA))
		}
		// Nobody approves what they asked for or showed.
		names, err := participants(ctx, t, org, project, subject, r.round)
		if err != nil {
			return err
		}
		for _, n := range names {
			if api.SameSubmitter(n, actor) {
				return api.E(api.CodeForbidden, "ask another person to decide", "%s requested or attached to this round of %s %s: it may not decide it", actor, project, subject)
			}
		}
		// The decision is about the evidence: at the request's commit.
		var head string
		if err := t.QueryRowContext(ctx, `SELECT head_sha FROM approval_entries WHERE org = ? AND project = ? AND subject = ? AND seq = ?`,
			org, project, subject, r.request).Scan(&head); err != nil {
			return err
		}
		seq, err := nextEntry(ctx, t, org, project, subject)
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO approval_entries (org, project, subject, seq, kind, round, at, by, head_sha, summary, decision, comment, source)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, '')`, org, project, subject, seq, api.EntryDecided, r.round, ms(t.now), actor, head, d.Decision, d.Comment); err != nil {
			return err
		}
		r.state = d.Decision
		if _, err := t.ExecContext(ctx, `UPDATE approvals SET state = ?, decided_at = ?, updated_at = ? WHERE org = ? AND id = ?`,
			r.state, ms(t.now), ms(t.now), org, r.id); err != nil {
			return err
		}
		if err := t.record(ctx, api.Event{Org: org, Type: api.EvApprovalDecided, Actor: actor, Project: project,
			Data: map[string]any{"approval": r.id, "decision": d.Decision, "request": r.request, "round": r.round}}); err != nil {
			return err
		}
		out, err = h.view(ctx, r, true)
		return err
	})
	return out, err
}

func (s *Store) Approval(ctx context.Context, org, project, subject string) (api.Approval, error) {
	r, ok, err := getApproval(ctx, s.db, org, project, subject)
	switch {
	case err != nil:
		return api.Approval{}, err
	case !ok:
		return api.Approval{}, notFound("approval", project+" "+subject, "approvals.list")
	}
	return newHeads(s.db, org).view(ctx, r, true)
}

func (s *Store) ApprovalState(ctx context.Context, org, project, subject string) (store.ApprovalPosition, error) {
	var p store.ApprovalPosition
	err := s.db.QueryRowContext(ctx, `SELECT state, round, request FROM approvals WHERE org = ? AND project = ? AND subject = ?`, org, project, subject).Scan(&p.State, &p.Round, &p.Request)
	if errors.Is(err, sql.ErrNoRows) {
		return p, notFound("approval", project+" "+subject, "approvals.list")
	}
	return p, err
}

func (s *Store) Approvals(ctx context.Context, org string, f store.ApprovalFilter) ([]api.Approval, error) {
	q := `SELECT ` + approvalCols + ` FROM approvals WHERE org = ?`
	args := []any{org}
	if f.Project != "" {
		q += ` AND project = ?`
		args = append(args, f.Project)
	}
	if f.Subject != "" {
		q += ` AND subject = ?`
		args = append(args, f.Subject)
	}
	if f.Participant != "" {
		// Visible projects, or subjects the participant requested or attached to (names compare
		// as api.SameSubmitter does, here rather than in SQL).
		own, err := s.participantSubjects(ctx, org, f.Participant)
		if err != nil {
			return nil, err
		}
		q += ` AND (project IN (SELECT value FROM json_each(?)) OR project || char(0) || subject IN (SELECT value FROM json_each(?)))`
		args = append(args, toJSON(emptyIfNil(f.Visible)), toJSON(own))
	}
	if len(f.States) > 0 {
		q += ` AND state IN (` + placeholders(len(f.States)) + `)`
		for _, st := range f.States {
			args = append(args, st)
		}
	}
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	q += ` ORDER BY updated_at DESC, id LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var rs []approvalRow
	for rows.Next() {
		r, err := scanApprovalRow(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		rs = append(rs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]api.Approval, 0, len(rs))
	h := newHeads(s.db, org)
	for _, r := range rs {
		a, err := h.view(ctx, r, false)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func (s *Store) Participants(ctx context.Context, org, project, subject string) ([]string, error) {
	return participants(ctx, s.db, org, project, subject, -1)
}

// participantSubjects are the subjects name requested or attached to, as "project\x00subject".
func (s *Store) participantSubjects(ctx context.Context, org, name string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT project, subject, by FROM approval_entries WHERE org = ?1 AND kind = 'requested'
		UNION SELECT project, subject, uploaded_by FROM attachments WHERE org = ?1`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var p, sub, by string
		if err := rows.Scan(&p, &sub, &by); err != nil {
			return nil, err
		}
		if api.SameSubmitter(by, name) {
			out = append(out, p+"\x00"+sub)
		}
	}
	return out, rows.Err()
}

const attachmentCols = `id, project, subject, round, kind, variant, role, caption, content_type, size, url, file, uploaded_by, created_at`

func attachments(ctx context.Context, q querier, where string, args ...any) ([]api.Attachment, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+attachmentCols+` FROM attachments `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.Attachment
	for rows.Next() {
		var a api.Attachment
		var at int64
		if err := rows.Scan(&a.ID, &a.Project, &a.Subject, &a.Round, &a.Kind, &a.Variant, &a.Role, &a.Caption, &a.ContentType, &a.Size, &a.URL,
			&a.File, &a.UploadedBy, &at); err != nil {
			return nil, err
		}
		a.CreatedAt = fromMs(at)
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) AttachmentByID(ctx context.Context, org, id string) (api.Attachment, error) {
	as, err := attachments(ctx, s.db, `WHERE org = ? AND id = ?`, org, id)
	if err == nil && len(as) == 0 {
		err = notFound("attachment", id, "approvals.get")
	}
	if err != nil {
		return api.Attachment{}, err
	}
	return as[0], nil
}

func (s *Store) DeleteAttachment(ctx context.Context, org, id, actor string) (api.Attachment, error) {
	var a api.Attachment
	err := s.tx(ctx, func(t *txn) error {
		as, err := attachments(ctx, t, `WHERE org = ? AND id = ?`, org, id)
		if err != nil {
			return err
		}
		if len(as) == 0 {
			return notFound("attachment", id, "approvals.get")
		}
		a = as[0]
		if _, err := t.ExecContext(ctx, `DELETE FROM attachments WHERE org = ? AND id = ?`, org, id); err != nil {
			return err
		}
		r, ok, err := getApproval(ctx, t, org, a.Project, a.Subject)
		if err != nil || !ok {
			return err
		}
		if err := t.touchApproval(ctx, org, r.id); err != nil {
			return err
		}
		if err := t.record(ctx, api.Event{Org: org, Type: api.EvAttachmentDeleted, Actor: actor, Project: a.Project,
			Data: map[string]any{"approval": r.id, "attachment": a.ID}}); err != nil {
			return err
		}
		if a.Round != r.round {
			return nil
		}
		return t.reissue(ctx, newHeads(t, org), &r, actor)
	})
	return a, err
}

// shortSHA is a commit's first 12 digits ("none" for "").
func shortSHA(sha string) string {
	if sha == "" {
		return "none"
	}
	return sha[:min(12, len(sha))]
}

func (s *Store) PurgeApprovals(ctx context.Context, org string, before time.Time) ([]api.Attachment, int, error) {
	var files []api.Attachment
	n := 0
	err := s.tx(ctx, func(t *txn) error {
		rows, err := t.QueryContext(ctx, `SELECT project, subject FROM approvals WHERE org = ?1 AND (
			(state IN ('approved', 'changes_requested') AND decided_at < ?2) OR closed_at < ?2 OR (state = 'draft' AND updated_at < ?2))`, org, ms(before))
		if err != nil {
			return err
		}
		var subjects [][2]string
		for rows.Next() {
			var p, sub string
			if err := rows.Scan(&p, &sub); err != nil {
				rows.Close()
				return err
			}
			subjects = append(subjects, [2]string{p, sub})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, ps := range subjects {
			as, err := attachments(ctx, t, `WHERE org = ? AND project = ? AND subject = ?`, org, ps[0], ps[1])
			if err != nil {
				return err
			}
			for _, a := range as {
				if a.Stored() {
					files = append(files, a)
				}
			}
			for _, table := range []string{"attachments", "approval_entries", "approvals"} {
				if _, err := t.ExecContext(ctx, `DELETE FROM `+table+` WHERE org = ? AND project = ? AND subject = ?`, org, ps[0], ps[1]); err != nil {
					return err
				}
			}
			n++
		}
		return nil
	})
	return files, n, err
}

func (s *Store) AttachmentFiles(ctx context.Context, org string) (map[string]map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT project, file FROM attachments WHERE org = ? AND file != ''`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]bool{}
	for rows.Next() {
		var p, f string
		if err := rows.Scan(&p, &f); err != nil {
			return nil, err
		}
		if out[p] == nil {
			out[p] = map[string]bool{}
		}
		out[p][f] = true
	}
	return out, rows.Err()
}

// heads finds subjects' pull requests and head commits for one call, reading each project's
// repo once.
type heads struct {
	q     querier
	org   string
	repos map[string]string // project -> vcs repo ("" without vcs)
	found map[string]head   // project/subject -> what of found
}

type head struct {
	pr  *api.PullRequest
	sha string
}

func newHeads(q querier, org string) *heads {
	return &heads{q: q, org: org, repos: map[string]string{}, found: map[string]head{}}
}

// of is the pull request an approval is shown with (a PR subject's, or the open one of a branch
// subject's branch) and the subject's head commit: that pull request's, else the newest job's on
// the branch ("" when neither is known).
func (h *heads) of(ctx context.Context, r approvalRow) (*api.PullRequest, string, error) {
	key := r.project + "/" + r.subject
	if f, ok := h.found[key]; ok {
		return f.pr, f.sha, nil
	}
	repo, ok := h.repos[r.project]
	if !ok {
		p, _, err := currentProject(ctx, h.q, h.org, r.project)
		if err != nil {
			return nil, "", err
		}
		if p.Spec.VCS != nil {
			repo = p.Spec.VCS.Repo
		}
		h.repos[r.project] = repo
	}
	var f head
	if repo != "" {
		var body string
		var err error
		if r.pr > 0 {
			err = h.q.QueryRowContext(ctx, `SELECT body FROM vcs_prs WHERE org = ? AND project = ? AND repo = ? AND number = ?`, h.org, r.project, repo, r.pr).Scan(&body)
		} else {
			err = h.q.QueryRowContext(ctx, `SELECT body FROM vcs_prs WHERE org = ? AND project = ? AND repo = ? AND state IN ('open', 'draft')
				AND json_extract(body, '$.head_ref') = ? ORDER BY number DESC LIMIT 1`, h.org, r.project, repo, r.branch).Scan(&body)
		}
		switch {
		case err == nil:
			pr := fromJSON[api.PullRequest](body)
			f = head{pr: &pr, sha: pr.HeadSHA}
		case !errors.Is(err, sql.ErrNoRows):
			return nil, "", err
		}
	}
	if f.pr == nil && r.branch != "" {
		err := h.q.QueryRowContext(ctx, `SELECT commit_sha FROM jobs WHERE org = ? AND project = ? AND branch = ? AND branch != '' ORDER BY seq DESC LIMIT 1`,
			h.org, r.project, r.branch).Scan(&f.sha)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, "", err
		}
	}
	h.found[key] = f
	return f.pr, f.sha, nil
}

// view assembles an approval from its row: the current round's request, decision and
// attachments, the subject's pull request and head commit, and with full its history and
// earlier rounds' attachments.
func (h *heads) view(ctx context.Context, r approvalRow, full bool) (api.Approval, error) {
	q, org := h.q, h.org
	a := api.Approval{ID: r.id, Project: r.project, Subject: r.subject, PR: r.pr, Branch: r.branch, Title: r.title, PRState: r.prState,
		State: r.state, Round: r.round, Request: r.request, Attachments: []api.Attachment{}, UpdatedAt: fromMs(r.updated), RequestTitle: r.title}
	if r.agent != "" {
		a.Agent = fromJSON[*api.WorkAgent](r.agent)
	}
	// A list needs only the current round's request and decision; approvals.get everything.
	where := `WHERE org = ? AND project = ? AND subject = ?`
	if !full {
		where += ` AND (seq = ? OR (kind = 'decided' AND round = ?))`
	}
	rows, err := q.QueryContext(ctx, `SELECT seq, kind, round, at, by, head_sha, summary, decision, comment, source FROM approval_entries `+where+` ORDER BY seq`,
		org, r.project, r.subject, r.request, r.round)
	if err != nil {
		return a, err
	}
	var entries []api.ApprovalEntry
	for rows.Next() {
		var e api.ApprovalEntry
		var at int64
		if err := rows.Scan(&e.Seq, &e.Kind, &e.Round, &at, &e.By, &e.HeadSHA, &e.Summary, &e.Decision, &e.Comment, &e.Source); err != nil {
			rows.Close()
			return a, err
		}
		e.At = fromMs(at)
		entries = append(entries, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return a, err
	}
	for _, e := range entries {
		switch {
		case e.Seq == r.request:
			a.Summary, a.RequestedBy, a.RequestedAt, a.RequestSHA = e.Summary, e.By, e.At, e.HeadSHA
		case e.Kind == api.EntryDecided && e.Round == r.round && api.Decided(r.state):
			a.Decision = &api.ApprovalDecision{Decision: e.Decision, By: e.By, At: e.At, HeadSHA: e.HeadSHA, Comment: e.Comment}
		}
	}
	if full {
		a.History = entries
	}
	where = `WHERE org = ? AND project = ? AND subject = ?`
	if !full {
		where += ` AND round = ?`
	}
	as, err := attachments(ctx, q, where+` ORDER BY round, created_at, rowid`, org, r.project, r.subject, r.round)
	if err != nil {
		return a, err
	}
	for _, at := range as {
		if at.Round == r.round {
			a.Attachments = append(a.Attachments, at)
		} else if full {
			a.Earlier = append(a.Earlier, at)
		}
	}
	pr, head, err := h.of(ctx, r)
	if err != nil {
		return a, err
	}
	if pr != nil {
		a.PR, a.URL, a.PRState = pr.Number, pr.URL, pr.State
		a.Title = cmp.Or(pr.Title, a.Title)
		if a.Branch == "" {
			a.Branch = pr.HeadRef
		}
	}
	a.HeadSHA = head
	switch {
	case a.Decision != nil:
		a.Stale = head != "" && a.Decision.HeadSHA != "" && head != a.Decision.HeadSHA
	case r.state == api.ApprovalPending:
		a.Stale = head != "" && a.RequestSHA != "" && head != a.RequestSHA
	}
	if len(entries) > 0 || len(as) > 0 || r.round > 1 {
		a.Notice = api.ApprovalNotice
	}
	return a, nil
}

// syncApprovals keeps approvals in step with a VCS sync of a project's pull requests: it records
// each pull request subject's state and closing time (retention outlives the pull request's
// row), and when the project has an approval label, asks for an approval of each open pull
// request that newly carries it, unless one is pending.
func (t *txn) syncApprovals(ctx context.Context, org, project string, u store.WorkUpdate) error {
	rows, err := t.QueryContext(ctx, `SELECT `+approvalCols+` FROM approvals WHERE org = ? AND project = ? AND pr > 0`, org, project)
	if err != nil {
		return err
	}
	byPR := map[int]approvalRow{}
	for rows.Next() {
		r, err := scanApprovalRow(rows)
		if err != nil {
			rows.Close()
			return err
		}
		byPR[r.pr] = r
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, pr := range u.PRs {
		r, has := byPR[pr.Number]
		if has && r.prState != pr.State {
			var closed any
			if pr.ClosedAt != nil && (pr.State == api.PRClosed || pr.State == api.PRMerged) {
				closed = ms(*pr.ClosedAt)
			}
			if _, err := t.ExecContext(ctx, `UPDATE approvals SET pr_state = ?, closed_at = ? WHERE org = ? AND id = ?`, pr.State, closed, org, r.id); err != nil {
				return err
			}
		}
		if u.ApprovalLabel == "" || pr.State != api.PROpen && pr.State != api.PRDraft {
			continue
		}
		labeled := slices.ContainsFunc(pr.Labels, func(l string) bool { return strings.EqualFold(l, u.ApprovalLabel) }) // GitHub labels ignore case
		switch {
		case labeled && !(has && r.labelSeen):
			if !has || r.state != api.ApprovalPending {
				if r, err = t.subject(ctx, org, project, api.PRSubject(pr.Number)); err != nil {
					return err
				}
				in := store.ApprovalInput{Project: project, Subject: r.subject, Summary: strings.TrimSpace(pr.Title), HeadSHA: pr.HeadSHA,
					Actor: api.HostActor + u.ApprovalLabel, Source: "label"}
				if err := t.request(ctx, newHeads(t, org), &r, in); err != nil {
					return err
				}
			}
			if _, err := t.ExecContext(ctx, `UPDATE approvals SET label_seen = 1, pr_state = ? WHERE org = ? AND id = ?`, pr.State, org, r.id); err != nil {
				return err
			}
		case !labeled && has && r.labelSeen:
			if _, err := t.ExecContext(ctx, `UPDATE approvals SET label_seen = 0 WHERE org = ? AND id = ?`, org, r.id); err != nil {
				return err
			}
		}
	}
	return nil
}
