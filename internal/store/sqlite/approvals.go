package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// Approvals (architecture, "Approvals"): one row per subject in approvals, each request,
// withdrawal and decision in approval_entries, and attachments' rows in attachments (their files are the
// server's). A subject's round groups the evidence of one request: attachments and requests
// after a decision open the next round.

const approvalCols = `id, project, subject, pr, branch, state, round, request, evidence, title, agent, pr_state, label_seen, updated_at`

type approvalRow struct {
	id, project, subject string
	pr                   int
	branch, state        string
	round, request       int
	evidence             int // changes to the round's attachments
	title, agent         string
	prState              string
	labelSeen            bool
	updated              int64
}

func scanApprovalRow(sc interface{ Scan(...any) error }) (approvalRow, error) {
	var r approvalRow
	err := sc.Scan(&r.id, &r.project, &r.subject, &r.pr, &r.branch, &r.state, &r.round, &r.request, &r.evidence, &r.title, &r.agent, &r.prState, &r.labelSeen, &r.updated)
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
		r.evidence = 0
		_, err = t.ExecContext(ctx, `UPDATE approvals SET round = ?, state = ?, request = 0, evidence = 0, updated_at = ? WHERE org = ? AND id = ?`,
			r.round, r.state, ms(t.now), org, r.id)
	}
	return r, err
}

// insertAttachment stores a's row in its subject's round, refusing past
// api.MaxAttachmentsPerRound (with next, and where saying which round) and past the project's
// and the server's caps (lim), and fills in its id and time.
func (t *txn) insertAttachment(ctx context.Context, org string, a *api.Attachment, lim store.AttachLimits, next, where string) error {
	var inRound int
	if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE org = ? AND project = ? AND subject = ? AND round = ?`,
		org, a.Project, a.Subject, a.Round).Scan(&inRound); err != nil {
		return err
	}
	if inRound >= api.MaxAttachmentsPerRound {
		return api.E(api.CodeTooLarge, next, "%s already has %d attachments %s", a.Subject, inRound, where)
	}
	if a.Stored() {
		project, total, err := attachmentUsage(ctx, t, org, a.Project)
		if err != nil {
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
	_, err := t.ExecContext(ctx, `INSERT INTO attachments (id, org, project, subject, round, kind, variant, role, caption, content_type, size, url, file,
		uploaded_by, uploaded_by_fold, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, a.ID, org, a.Project, a.Subject, a.Round, a.Kind,
		a.Variant, a.Role, a.Caption, a.ContentType, a.Size, a.URL, a.File, a.UploadedBy, api.FoldName(a.UploadedBy), ms(t.now))
	return err
}

// attachmentUsage is the bytes org's stored attachment files take, and those of project: the
// uploads and the marked screenshots drawn from them.
func attachmentUsage(ctx context.Context, q querier, org, project string) (inProject, total int64, err error) {
	err = q.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN project = ? THEN size END), 0), COALESCE(SUM(size), 0)
		FROM (SELECT project, size FROM attachments WHERE org = ? UNION ALL SELECT project, size FROM approval_marked WHERE org = ?)`,
		project, org, org).Scan(&inProject, &total)
	return inProject, total, err
}

// withinLimits are the marked screenshots of marked that fit under the project's and the
// server's caps (lim) with what is stored, in order; the others get no row.
func withinLimits(ctx context.Context, q querier, org, project string, marked []api.MarkedImage, lim store.AttachLimits) ([]api.MarkedImage, error) {
	if len(marked) == 0 || (lim.Project <= 0 && lim.Total <= 0) {
		return marked, nil
	}
	inProject, total, err := attachmentUsage(ctx, q, org, project)
	if err != nil {
		return nil, err
	}
	var out []api.MarkedImage
	for _, m := range marked {
		if (lim.Project > 0 && inProject+m.Size > lim.Project) || (lim.Total > 0 && total+m.Size > lim.Total) {
			continue
		}
		inProject, total = inProject+m.Size, total+m.Size
		out = append(out, m)
	}
	return out, nil
}

// evidenceChanged records a change to the current round's attachments: a decision on what was
// shown before is refused (DecideApproval).
func (t *txn) evidenceChanged(ctx context.Context, org, id string) error {
	_, err := t.ExecContext(ctx, `UPDATE approvals SET evidence = evidence + 1, updated_at = ? WHERE org = ? AND id = ?`, ms(t.now), org, id)
	return err
}

func (s *Store) Attach(ctx context.Context, org string, a api.Attachment, lim store.AttachLimits, only string) (api.Attachment, error) {
	if err := store.CheckAttachment(a); err != nil {
		return a, err
	}
	if _, issue := api.ParseIssueSubject(a.Subject); issue {
		return a, api.E(api.CodeBadRequest, "issues.attach", "%s is an issue's subject, not an approval's", a.Subject)
	}
	err := s.tx(ctx, func(t *txn) error {
		if err := t.onlyParticipant(ctx, org, a.Project, a.Subject, only); err != nil {
			return err
		}
		r, err := t.subject(ctx, org, a.Project, a.Subject)
		if err != nil {
			return err
		}
		a.Round = r.round
		if err := t.insertAttachment(ctx, org, &a, lim, "attachments.delete some, or ask for approval with fewer", "in this round"); err != nil {
			return err
		}
		if err := t.evidenceChanged(ctx, org, r.id); err != nil {
			return err
		}
		return t.record(ctx, api.Event{Org: org, Type: api.EvAttachmentAdded, Actor: a.UploadedBy, Project: a.Project,
			Data: map[string]any{"approval": r.id, "attachment": a.ID, "kind": a.Kind, "round": a.Round}})
	})
	a.CreatedAt = a.CreatedAt.UTC()
	return a, err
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
	pr, current, err := h.of(ctx, *r)
	if err != nil {
		return err
	}
	state := r.prState
	if pr != nil {
		state = pr.State
	}
	if state == api.PRClosed || state == api.PRMerged {
		return api.E(api.CodeConflict, "approvals.get", "%s %s is %s", r.project, r.subject, state)
	}
	head := cmp.Or(in.HeadSHA, current)
	seq, err := nextEntry(ctx, t, org, r.project, r.subject)
	if err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `INSERT INTO approval_entries (org, project, subject, seq, kind, round, at, by, by_fold, head_sha, summary, decision, comment, source)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', ?)`, org, r.project, r.subject, seq, api.EntryRequested, r.round, ms(t.now), in.Actor, api.FoldName(in.Actor),
		head, in.Summary, in.Source); err != nil {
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

func (s *Store) WithdrawApproval(ctx context.Context, org, project, subject string, req api.WithdrawRequest, actor string, admin bool) (api.Approval, error) {
	if len(req.Reason) > api.ApprovalCommentMax || !utf8.ValidString(req.Reason) {
		return api.Approval{}, api.E(api.CodeBadRequest, "", "reason must be UTF-8 and at most %d bytes", api.ApprovalCommentMax)
	}
	var out api.Approval
	err := s.tx(ctx, func(t *txn) error {
		r, ok, err := getApproval(ctx, t, org, project, subject)
		switch {
		case err != nil:
			return err
		case !ok:
			return notFound("approval", project+" "+subject, "approvals.list")
		case r.state != api.ApprovalPending:
			return api.E(api.CodeConflict, "approvals.get", "%s %s has no pending request", project, subject)
		}
		if !admin {
			var by string
			if err := t.QueryRowContext(ctx, `SELECT by FROM approval_entries WHERE org = ? AND project = ? AND subject = ? AND seq = ?`, org, project, subject, r.request).Scan(&by); err != nil {
				return err
			}
			if !api.SameSubmitter(by, actor) {
				return api.E(api.CodeForbidden, "ask the requester or an admin to withdraw it", "%s did not request the pending approval of %s %s", actor, project, subject)
			}
		}
		if req.Request != 0 && req.Request != r.request {
			return api.E(api.CodeConflict, "approvals.get", "%s %s: request %d was replaced by request %d", project, subject, req.Request, r.request)
		}
		if err := t.withdrawApproval(ctx, org, &r, actor, req.Reason); err != nil {
			return err
		}
		out, err = newHeads(t, org).view(ctx, r, true)
		return err
	})
	return out, err
}

// withdrawApproval clears only the pending request, keeping the round's evidence intact.
func (t *txn) withdrawApproval(ctx context.Context, org string, r *approvalRow, actor, reason string) error {
	request := r.request
	seq, err := nextEntry(ctx, t, org, r.project, r.subject)
	if err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `INSERT INTO approval_entries (org, project, subject, seq, kind, round, at, by, by_fold, head_sha, summary, decision, comment, source, reason)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', '', '', '', ?)`, org, r.project, r.subject, seq, api.EntryWithdrawn, r.round, ms(t.now), actor, api.FoldName(actor), reason); err != nil {
		return err
	}
	r.state, r.request, r.updated = api.ApprovalDraft, 0, ms(t.now)
	if _, err := t.ExecContext(ctx, `UPDATE approvals SET state = ?, request = 0, updated_at = ? WHERE org = ? AND id = ?`, r.state, r.updated, org, r.id); err != nil {
		return err
	}
	return t.record(ctx, api.Event{Org: org, Type: api.EvApprovalWithdrawn, Actor: actor, Project: r.project,
		Data: map[string]any{"approval": r.id, "request": request, "round": r.round}})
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
	if slices.ContainsFunc(names, func(n string) bool { return !api.SameSubmitter(n, only) }) {
		return api.E(api.CodeForbidden, "ask an admin to set vcs.expose: read in project "+project,
			"%s %s is another's approval, which %s may not read", project, subject, only)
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

func (s *Store) DecideApproval(ctx context.Context, org, project, subject string, d api.DecideRequest, lim store.AttachLimits, actor string) (api.Approval, error) {
	d, err := store.CheckDecision(d)
	if err != nil {
		return api.Approval{}, err
	}
	var out api.Approval
	err = s.tx(ctx, func(t *txn) error {
		r, h, err := t.decidable(ctx, org, project, subject, d, actor)
		if err != nil {
			return err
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
		marks, marked, err := t.checkMarks(ctx, org, r, d, seq)
		if err != nil {
			return err
		}
		if marked, err = withinLimits(ctx, t, org, project, marked, lim); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO approval_entries (org, project, subject, seq, kind, round, at, by, by_fold, head_sha, summary, decision, comment, source, marks)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, '', ?)`, org, project, subject, seq, api.EntryDecided, r.round, ms(t.now), actor, api.FoldName(actor),
			head, d.Decision, d.Comment, marks); err != nil {
			return err
		}
		for _, m := range marked {
			if _, err := t.ExecContext(ctx, `INSERT INTO approval_marked (org, project, subject, seq, attachment, screenshot, marks, file, size) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				org, project, subject, seq, m.Attachment, m.Screenshot, toJSON(m.Marks), m.File, m.Size); err != nil {
				return err
			}
		}
		r.state = d.Decision
		if _, err := t.ExecContext(ctx, `UPDATE approvals SET state = ?, decided_at = ?, updated_at = ? WHERE org = ? AND id = ?`,
			r.state, ms(t.now), ms(t.now), org, r.id); err != nil {
			return err
		}
		if err := t.record(ctx, api.Event{Org: org, Type: api.EvApprovalDecided, Actor: actor, Project: project,
			Data: map[string]any{"approval": r.id, "decision": d.Decision, "request": r.request, "round": r.round, "marks": len(d.Marks)}}); err != nil {
			return err
		}
		out, err = h.view(ctx, r, true)
		return err
	})
	return out, err
}

// decidable checks that actor may decide the approval now with d: it is pending, at d's request,
// evidence and head, and actor took no part in its round. It returns the approval's row and the
// heads it was checked against.
func (t *txn) decidable(ctx context.Context, org, project, subject string, d api.DecideRequest, actor string) (approvalRow, *heads, error) {
	r, ok, err := getApproval(ctx, t, org, project, subject)
	switch {
	case err != nil:
		return r, nil, err
	case !ok:
		return r, nil, notFound("approval", project+" "+subject, "approvals.list")
	case r.state != api.ApprovalPending:
		what := "there is no active request in its current round"
		if api.Decided(r.state) {
			what = "it was decided already"
		}
		return r, nil, api.E(api.CodeConflict, "approvals.get", "%s %s is not pending: %s", project, subject, what)
	case d.Request != r.request:
		return r, nil, api.E(api.CodeConflict, "approvals.get, then decide again", "%s %s: request %d was replaced by request %d", project, subject, d.Request, r.request)
	case d.Evidence != r.evidence:
		return r, nil, api.E(api.CodeConflict, "approvals.get, then decide again", "%s %s: its attachments changed since", project, subject)
	}
	h := newHeads(t, org)
	_, now, err := h.of(ctx, r)
	if err != nil {
		return r, nil, err
	}
	if d.HeadSHA != now {
		return r, nil, api.E(api.CodeConflict, "approvals.get, then decide again", "%s %s: the head moved to %s since %s", project, subject, cmp.Or(short(now), "none"), cmp.Or(short(d.HeadSHA), "none"))
	}
	// Nobody approves what they asked for or showed.
	names, err := participants(ctx, t, org, project, subject, r.round)
	if err != nil {
		return r, nil, err
	}
	if slices.ContainsFunc(names, func(n string) bool { return api.SameSubmitter(n, actor) }) {
		return r, nil, api.E(api.CodeForbidden, "ask another person to decide", "%s requested or attached to this round of %s %s: it may not decide it", actor, project, subject)
	}
	return r, h, nil
}

// CheckDecide runs DecideApproval's checks, marks' screenshots included, and records nothing.
func (s *Store) CheckDecide(ctx context.Context, org, project, subject string, d api.DecideRequest, actor string) error {
	d, err := store.CheckDecision(d)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(t *txn) error {
		r, _, err := t.decidable(ctx, org, project, subject, d, actor)
		if err != nil {
			return err
		}
		_, _, err = t.checkMarks(ctx, org, r, d, 0)
		return err
	})
}

// checkMarks checks that a decision's marks (store.CheckMarks) name image files of r's round,
// and returns them as stored (JSON, ” for none), each naming its screenshot, with the marked
// screenshots d carries: only of screenshots marked, each with the numbers drawn on it.
func (t *txn) checkMarks(ctx context.Context, org string, r approvalRow, d api.DecideRequest, seq int) (string, []api.MarkedImage, error) {
	if len(d.Marks) == 0 {
		return "", nil, nil
	}
	as, err := attachments(ctx, t, `WHERE org = ? AND project = ? AND subject = ? AND round = ?`, org, r.project, r.subject, r.round)
	if err != nil {
		return "", nil, err
	}
	byID := map[string]api.Attachment{}
	for _, a := range as {
		byID[a.ID] = a
	}
	numbers := map[string][]int{}
	for i, m := range d.Marks {
		a, ok := byID[m.Attachment]
		switch {
		case !ok:
			return "", nil, api.E(api.CodeBadRequest, "approvals.get", "mark %d: %s is not an attachment of round %d of %s %s", m.N, m.Attachment, r.round, r.project, r.subject)
		case a.Kind != api.AttachImage || !a.Stored():
			return "", nil, api.E(api.CodeBadRequest, "", "mark %d: attachment %s is not a screenshot (an image file)", m.N, m.Attachment)
		}
		d.Marks[i].Screenshot = api.ScreenshotName(a)
		numbers[a.ID] = append(numbers[a.ID], m.N)
	}
	var marked []api.MarkedImage
	for _, m := range d.Marked {
		if numbers[m.Attachment] == nil || m.File == "" {
			continue
		}
		m.Screenshot, m.Marks, m.Path = api.ScreenshotName(byID[m.Attachment]), numbers[m.Attachment], api.MarkedPath(m.Attachment, seq)
		marked = append(marked, m)
	}
	return toJSON(d.Marks), marked, nil
}

func (s *Store) MarkedImages(ctx context.Context, org, attachment string) ([]api.MarkedImage, error) {
	return markedImages(ctx, s.db, `WHERE org = ? AND attachment = ?`, org, attachment)
}

// markedImages reads approval_marked rows, in the order they were written, with the seq of the
// decision of each.
func markedImages(ctx context.Context, q querier, where string, args ...any) ([]api.MarkedImage, error) {
	rows, err := q.QueryContext(ctx, `SELECT project, seq, attachment, screenshot, marks, file, size FROM approval_marked `+where+` ORDER BY rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.MarkedImage
	for rows.Next() {
		var m api.MarkedImage
		var project, marks string
		var seq int
		if err := rows.Scan(&project, &seq, &m.Attachment, &m.Screenshot, &marks, &m.File, &m.Size); err != nil {
			return nil, err
		}
		m.Marks, m.Path = fromJSON[[]int](marks), api.MarkedPath(m.Attachment, seq)
		out = append(out, m)
	}
	return out, rows.Err()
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
	err := s.db.QueryRowContext(ctx, `SELECT state, round, request, evidence FROM approvals WHERE org = ? AND project = ? AND subject = ?`, org, project, subject).Scan(&p.State, &p.Round, &p.Request, &p.Evidence)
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
	if f.Before != "" {
		var at int64
		err := s.db.QueryRowContext(ctx, `SELECT updated_at FROM approvals WHERE org = ? AND id = ?`, org, f.Before).Scan(&at)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notFound("approval", f.Before, "approvals.list")
		}
		if err != nil {
			return nil, err
		}
		q += ` AND (updated_at < ? OR updated_at = ? AND id > ?)`
		args = append(args, at, at, f.Before)
	}
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	// Derive staleness before counting a row toward the limit. Use the same SQLite
	// connection for the open cursor and its nested reads.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	rows, err := conn.QueryContext(ctx, q+` ORDER BY updated_at DESC, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.Approval{}
	h := newHeads(conn, org)
	pending := len(f.States) == 1 && f.States[0] == api.ApprovalPending
	for len(out) < limit && rows.Next() {
		r, err := scanApprovalRow(rows)
		if err != nil {
			return nil, err
		}
		a, err := h.view(ctx, r, false)
		if err != nil {
			return nil, err
		}
		if pending {
			// Filtering must not reveal a hidden pull request or its head.
			visible := f.Participant == "" || slices.Contains(f.Visible, r.project)
			closed := visible && (a.PRState == api.PRClosed || a.PRState == api.PRMerged)
			stale := visible && a.Stale
			if closed || stale != f.StaleOnly {
				continue
			}
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) Participants(ctx context.Context, org, project, subject string) ([]string, error) {
	return participants(ctx, s.db, org, project, subject, -1)
}

// participantSubjects are the subjects name requested or attached to, as "project\x00subject"
// (by the folded names, indexed, which compare as api.SameSubmitter does).
func (s *Store) participantSubjects(ctx context.Context, org, name string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT project, subject FROM approval_entries WHERE org = ?1 AND by_fold = ?2 AND kind = 'requested'
		UNION SELECT project, subject FROM attachments WHERE org = ?1 AND uploaded_by_fold = ?2`, org, api.FoldName(name))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var p, sub string
		if err := rows.Scan(&p, &sub); err != nil {
			return nil, err
		}
		out = append(out, p+"\x00"+sub)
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

func (s *Store) DeleteAttachment(ctx context.Context, org, id, actor string, openOnly bool) (api.Attachment, error) {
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
		if number, issue := api.ParseIssueSubject(a.Subject); issue {
			// An issue's attachment: no rounds to decide, so openOnly does not apply.
			return t.deleteIssueAttachment(ctx, org, number, a, actor)
		}
		r, ok, err := getApproval(ctx, t, org, a.Project, a.Subject)
		if err != nil {
			return err
		}
		if openOnly && (!ok || a.Round != r.round || api.Decided(r.state)) {
			return api.E(api.CodeConflict, "attach anew: the next round starts empty; deleting from a decided round needs operate scope",
				"attachment %s belongs to %s's round %d, which is decided", a.ID, a.Subject, a.Round)
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM attachments WHERE org = ? AND id = ?`, org, id); err != nil {
			return err
		}
		// Its marked copies show what it shows (the caller removes their files).
		if _, err := t.ExecContext(ctx, `DELETE FROM approval_marked WHERE org = ? AND attachment = ?`, org, id); err != nil {
			return err
		}
		if !ok {
			return nil
		}
		if a.Round == r.round {
			if err := t.evidenceChanged(ctx, org, r.id); err != nil {
				return err
			}
		}
		return t.record(ctx, api.Event{Org: org, Type: api.EvAttachmentDeleted, Actor: actor, Project: a.Project,
			Data: map[string]any{"approval": r.id, "attachment": a.ID, "kind": a.Kind, "round": a.Round, "uploaded_by": a.UploadedBy}})
	})
	return a, err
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
			ms, err := markedImages(ctx, t, `WHERE org = ? AND project = ? AND subject = ?`, org, ps[0], ps[1])
			if err != nil {
				return err
			}
			for _, m := range ms {
				files = append(files, api.Attachment{Project: ps[0], Subject: ps[1], File: m.File})
			}
			for _, table := range []string{"attachments", "approval_marked", "approval_entries", "approvals"} {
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
	rows, err := s.db.QueryContext(ctx, `SELECT project, file FROM attachments WHERE org = ?1 AND file != ''
		UNION ALL SELECT project, file FROM approval_marked WHERE org = ?1`, org)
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
		State: r.state, Round: r.round, Request: r.request, Evidence: r.evidence, Attachments: []api.Attachment{}, UpdatedAt: fromMs(r.updated), RequestTitle: r.title}
	if r.agent != "" {
		a.Agent = fromJSON[*api.WorkAgent](r.agent)
	}
	// A list needs only the current round's request and decision; approvals.get everything.
	where := `WHERE org = ? AND project = ? AND subject = ?`
	if !full {
		where += ` AND (seq = ? OR (kind = 'decided' AND round = ?))`
	}
	rows, err := q.QueryContext(ctx, `SELECT seq, kind, round, at, by, head_sha, summary, decision, comment, source, marks, reason FROM approval_entries `+where+` ORDER BY seq`,
		org, r.project, r.subject, r.request, r.round)
	if err != nil {
		return a, err
	}
	var entries []api.ApprovalEntry
	marked := false
	for rows.Next() {
		var e api.ApprovalEntry
		var at int64
		var marks string
		if err := rows.Scan(&e.Seq, &e.Kind, &e.Round, &at, &e.By, &e.HeadSHA, &e.Summary, &e.Decision, &e.Comment, &e.Source, &marks, &e.Reason); err != nil {
			rows.Close()
			return a, err
		}
		e.At = fromMs(at)
		if marks != "" {
			e.Marks, marked = fromJSON[[]api.ApprovalMark](marks), true
		}
		entries = append(entries, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return a, err
	}
	if marked {
		ms, err := markedImages(ctx, q, `WHERE org = ? AND project = ? AND subject = ?`, org, r.project, r.subject)
		if err != nil {
			return a, err
		}
		for i, e := range entries {
			for _, m := range ms {
				if len(e.Marks) > 0 && m.Path == api.MarkedPath(m.Attachment, e.Seq) {
					entries[i].Marked = append(entries[i].Marked, m)
				}
			}
		}
	}
	for _, e := range entries {
		switch {
		case e.Seq == r.request:
			a.Summary, a.RequestedBy, a.RequestedAt, a.RequestSHA = e.Summary, e.By, e.At, e.HeadSHA
		case e.Kind == api.EntryDecided && e.Round == r.round && api.Decided(r.state):
			a.Decision = &api.ApprovalDecision{Decision: e.Decision, By: e.By, At: e.At, HeadSHA: e.HeadSHA, Comment: e.Comment, Marks: e.Marks, Marked: e.Marked}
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
// closures, withdraws pending requests on closed PRs and requests approval on a new label.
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
		if has && r.state == api.ApprovalPending && (pr.State == api.PRClosed || pr.State == api.PRMerged) {
			reason := "pull request closed"
			if pr.State == api.PRMerged {
				reason = "merged"
			}
			if err := t.withdrawApproval(ctx, org, &r, api.HostActor+"sync", reason); err != nil {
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
