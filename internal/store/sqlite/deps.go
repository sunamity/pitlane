package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
)

// Dependencies between issues (architecture, "Issues"): issue_deps holds one row per "issue is
// blocked by blocker", read from either side. Nothing about being blocked is stored: whether a
// blocker still blocks is its status when read, so a blocker that is done, cancelled or reopened
// needs no write here.

type issueRef struct {
	org, project string
	number       int
}

// openStatuses is the SQL list of open statuses.
var openStatuses = "'" + strings.Join([]string{api.IssueBacklog, api.IssueTodo, api.IssueInProgress, api.IssueInReview}, "', '") + "'"

// openBlockerOf is an SQL condition: the issue aliased i has a blocker that is open.
var openBlockerOf = `EXISTS (SELECT 1 FROM issue_deps d JOIN issues b ON b.org = d.org AND b.project = d.blocker_project AND b.number = d.blocker_number
	WHERE d.org = i.org AND d.project = i.project AND d.number = i.number AND b.status IN (` + openStatuses + `))`

// depsFilter is the SQL condition of issues.list's deps filter ("" for none).
func depsFilter(deps string) (string, error) {
	switch deps {
	case "":
		return "", nil
	case api.DepsBlocked:
		return ` AND i.status IN (` + openStatuses + `) AND ` + openBlockerOf, nil
	case api.DepsReady:
		return ` AND i.status = '` + api.IssueTodo + `' AND NOT ` + openBlockerOf, nil
	}
	return "", api.E(api.CodeBadRequest, "", "deps %q: want blocked or ready", deps)
}

func (s *Store) BlockIssue(ctx context.Context, org, project string, number int, blockerProject string, blockerNumber int, actor string) (api.Issue, error) {
	var out api.Issue
	err := s.tx(ctx, func(t *txn) error {
		r, b, err := t.depPair(ctx, org, project, number, blockerProject, blockerNumber)
		if err != nil {
			return err
		}
		if r.Number == b.Number {
			return api.E(api.CodeBadRequest, "", "%s cannot be blocked by itself", r.Key)
		}
		var exists bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM issue_deps WHERE org = ? AND project = ? AND number = ? AND blocker_project = ? AND blocker_number = ?)`,
			org, r.Project, r.Number, b.Project, b.Number).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			var n int
			if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_deps WHERE org = ? AND project = ? AND number = ?`, org, r.Project, r.Number).Scan(&n); err != nil {
				return err
			}
			if n >= api.IssueBlockersMax {
				return api.E(api.CodeConflict, "issues.unblock one first", "%s is blocked by %d issues already; at most %d", r.Key, n, api.IssueBlockersMax)
			}
			loop, err := t.depLoop(ctx, org, r, b)
			if err != nil {
				return err
			}
			if loop != "" {
				return api.E(api.CodeConflict, "issues.unblock to break the loop first, or leave it",
					"%s cannot be blocked by %s: that makes a loop, %s (→ is \"blocked by\")", r.Key, b.Key, loop)
			}
			if _, err := t.ExecContext(ctx, `INSERT INTO issue_deps (org, project, number, blocker_project, blocker_number, by, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				org, r.Project, r.Number, b.Project, b.Number, actor, ms(t.now)); err != nil {
				return err
			}
			if err := t.depChanged(ctx, org, &r, &b, actor, false); err != nil {
				return err
			}
		}
		out, err = t.fullIssue(ctx, org, r.Project, r.Number)
		return err
	})
	return out, err
}

func (s *Store) UnblockIssue(ctx context.Context, org, project string, number int, blockerProject string, blockerNumber int, actor string) (api.Issue, error) {
	var out api.Issue
	err := s.tx(ctx, func(t *txn) error {
		r, b, err := t.depPair(ctx, org, project, number, blockerProject, blockerNumber)
		if err != nil {
			return err
		}
		res, err := t.ExecContext(ctx, `DELETE FROM issue_deps WHERE org = ? AND project = ? AND number = ? AND blocker_project = ? AND blocker_number = ?`,
			org, r.Project, r.Number, b.Project, b.Number)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			if err == nil {
				err = api.E(api.CodeNotFound, "issues.get "+r.Key, "%s is not blocked by %s", r.Key, b.Key)
			}
			return err
		}
		if err := t.depChanged(ctx, org, &r, &b, actor, true); err != nil {
			return err
		}
		if api.IssueOpen(b.Status) {
			t.mayBeReady(issueRef{org, r.Project, r.Number}, actor)
		}
		out, err = t.fullIssue(ctx, org, r.Project, r.Number)
		return err
	})
	return out, err
}

// depPair reads both issues of a dependency: of one project (bad_request otherwise).
func (t *txn) depPair(ctx context.Context, org, project string, number int, blockerProject string, blockerNumber int) (issueRow, issueRow, error) {
	if project != blockerProject {
		return issueRow{}, issueRow{}, api.E(api.CodeBadRequest, "", "an issue of project %s can only be blocked by an issue of the same project; dependencies across projects are not supported yet", project)
	}
	r, err := getIssue(ctx, t, org, project, number)
	if err != nil {
		return r, r, err
	}
	b, err := getIssue(ctx, t, org, blockerProject, blockerNumber)
	return r, b, err
}

// depChanged records a dependency added or removed on both issues: an activity entry each,
// their updated_at (as a link does; not their revision), and an issue.linked event each.
func (t *txn) depChanged(ctx context.Context, org string, r, b *issueRow, actor string, removed bool) error {
	for _, side := range []struct {
		is          *issueRow
		kind, other string
	}{{r, api.ActBlockedBy, b.Key}, {b, api.ActBlocks, r.Key}} {
		data := map[string]any{"issue": side.other}
		if removed {
			data["removed"] = true
		}
		if _, err := t.addActivity(ctx, org, side.is, api.IssueActivity{Kind: side.kind, By: actor, Data: data}); err != nil {
			return err
		}
		side.is.UpdatedAt = t.now
		if err := t.saveIssue(ctx, org, *side.is); err != nil {
			return err
		}
		ev := map[string]any{"kind": side.kind, "ref": side.other}
		if removed {
			ev["removed"] = true
		}
		if err := t.issueEvent(ctx, org, api.EvIssueLinked, actor, *side.is, ev); err != nil {
			return err
		}
	}
	return nil
}

// depLoop is the loop that r blocked by b would close, as "R → B → … → R", or "" when there is
// none: whether r is already among b's blockers, directly or through other issues. It runs in the
// write transaction that adds the dependency, and writes are serialized, so two opposite
// dependencies added at once cannot both pass.
func (t *txn) depLoop(ctx context.Context, org string, r, b issueRow) (string, error) {
	// A breadth-first walk from b along "blocked by", remembering where each issue was reached
	// from, so the shortest path back to r names the loop.
	from := map[int]int{b.Number: 0}
	frontier := []int{b.Number}
	for len(frontier) > 0 {
		if _, found := from[r.Number]; found {
			break
		}
		rows, err := t.QueryContext(ctx, `SELECT number, blocker_number FROM issue_deps WHERE org = ? AND project = ? AND blocker_project = project
			AND number IN (SELECT value FROM json_each(?)) ORDER BY number, blocker_number`, org, b.Project, toJSON(frontier))
		if err != nil {
			return "", err
		}
		frontier = nil
		for rows.Next() {
			var n, blocker int
			if err := rows.Scan(&n, &blocker); err != nil {
				rows.Close()
				return "", err
			}
			if _, seen := from[blocker]; !seen {
				from[blocker] = n
				frontier = append(frontier, blocker)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return "", err
		}
	}
	if _, found := from[r.Number]; !found {
		return "", nil
	}
	// Walk back from r to b ([r, …, b]), then read it forward and close the loop at r.
	key, _, _ := strings.Cut(r.Key, "-")
	var chain []string
	for n := r.Number; n != b.Number; n = from[n] {
		chain = append(chain, api.IssueID(key, n))
	}
	chain = append(chain, b.Key)
	slices.Reverse(chain)
	return strings.Join(append([]string{r.Key}, chain...), " → "), nil
}

// mayBeReady notes an issue that may have become ready to start in this transaction.
func (t *txn) mayBeReady(ref issueRef, actor string) {
	if t.unblocked == nil {
		t.unblocked = map[issueRef]string{}
	}
	if _, ok := t.unblocked[ref]; !ok {
		t.unblocked[ref] = actor
	}
}

// blockerClosed notes the issues r blocks when r closes: they may have become ready.
func (t *txn) blockerClosed(ctx context.Context, org string, r issueRow, actor string) error {
	rows, err := t.QueryContext(ctx, `SELECT project, number FROM issue_deps WHERE org = ? AND blocker_project = ? AND blocker_number = ?`, org, r.Project, r.Number)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		ref := issueRef{org: org}
		if err := rows.Scan(&ref.project, &ref.number); err != nil {
			return err
		}
		t.mayBeReady(ref, actor)
	}
	return rows.Err()
}

// readyEvents records issue.ready for each issue noted by mayBeReady that is, now that the
// transaction made all its changes, todo with no open blocker: once, however many of its blockers
// closed in it.
func (t *txn) readyEvents(ctx context.Context) error {
	refs := make([]issueRef, 0, len(t.unblocked))
	for ref := range t.unblocked {
		refs = append(refs, ref)
	}
	slices.SortFunc(refs, func(a, b issueRef) int {
		return strings.Compare(fmt.Sprintf("%s/%s/%012d", a.org, a.project, a.number), fmt.Sprintf("%s/%s/%012d", b.org, b.project, b.number))
	})
	for _, ref := range refs {
		r, err := getIssue(ctx, t, ref.org, ref.project, ref.number)
		if api.IsCode(err, api.CodeNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if r.Status != api.IssueTodo {
			continue
		}
		var blocked bool
		if err := t.QueryRowContext(ctx, `SELECT `+openBlockerOf+` FROM issues i WHERE i.org = ? AND i.project = ? AND i.number = ?`,
			ref.org, ref.project, ref.number).Scan(&blocked); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if !blocked {
			if err := t.issueEvent(ctx, ref.org, api.EvIssueReady, t.unblocked[ref], r, nil); err != nil {
				return err
			}
		}
	}
	t.unblocked = nil
	return nil
}

// depRow is one dependency as a list reads it: the issue (project, number) it belongs to and the
// other side.
type depRow struct {
	project string
	number  int
	api.IssueDep
}

// issueDeps reads dependencies with the other side's key, title and status: blockedBy reads the
// blockers of the issues where selects (a condition on d), else the issues they block.
func issueDeps(ctx context.Context, q querier, blockedBy bool, where string, args ...any) ([]depRow, error) {
	mine, other := "d.project, d.number", "d.blocker_project AND o.number = d.blocker_number"
	if !blockedBy {
		mine, other = "d.blocker_project, d.blocker_number", "d.project AND o.number = d.number"
	}
	rows, err := q.QueryContext(ctx, `SELECT `+mine+`, o.project, o.number, k.key, o.title, o.status, d.by, d.created_at FROM issue_deps d
		JOIN issues o ON o.org = d.org AND o.project = `+other+` JOIN issue_projects k ON k.org = o.org AND k.project = o.project
		WHERE `+where+` ORDER BY d.created_at, d.rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []depRow
	for rows.Next() {
		var d depRow
		var at int64
		if err := rows.Scan(&d.project, &d.number, &d.Project, &d.Number, &d.Key, &d.Title, &d.Status, &d.By, &at); err != nil {
			return nil, err
		}
		d.Key, d.CreatedAt = api.IssueID(d.Key, d.Number), fromMs(at)
		out = append(out, d)
	}
	return out, rows.Err()
}

// withDeps fills the dependencies of issues (of one org) and their open blocker counts.
func withDeps(ctx context.Context, q querier, org string, issues []api.Issue) error {
	if len(issues) == 0 {
		return nil
	}
	type ref struct {
		P string `json:"p"`
		N int    `json:"n"`
	}
	at := map[string]int{}
	var refs []ref
	for i, is := range issues {
		at[fmt.Sprintf("%s/%d", is.Project, is.Number)] = i // project names hold no "/"
		refs = append(refs, ref{is.Project, is.Number})
	}
	for _, blockedBy := range []bool{true, false} {
		mine := "(d.project, d.number)"
		if !blockedBy {
			mine = "(d.blocker_project, d.blocker_number)"
		}
		// A row value against the indexed columns: one index lookup per issue, not a scan of the org.
		deps, err := issueDeps(ctx, q, blockedBy, `d.org = ? AND `+mine+` IN (SELECT json_extract(value, '$.p'), json_extract(value, '$.n') FROM json_each(?))`, org, toJSON(refs))
		if err != nil {
			return err
		}
		for _, d := range deps {
			i, ok := at[fmt.Sprintf("%s/%d", d.project, d.number)]
			if !ok {
				continue
			}
			is := &issues[i]
			if blockedBy {
				is.BlockedBy = append(is.BlockedBy, d.IssueDep)
				if d.Blocks() && api.IssueOpen(is.Status) {
					is.BlockedByOpen++
				}
			} else {
				is.Blocks = append(is.Blocks, d.IssueDep)
			}
		}
	}
	return nil
}
