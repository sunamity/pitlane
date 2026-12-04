package cli

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
)

// ---- work ----

func (a *App) cmdWork(ctx context.Context, args []string) int {
	cf := a.newFlags("work", "[--project P]")
	project := cf.String("project", "", "project (default: the first with vcs)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	w, err := c.Work(ctx, *project)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(w)
		return 0
	}
	fmt.Fprintf(a.Stdout, "%s%s\n", w.Project, vcsLine(w.Status))
	tw := a.table()
	fmt.Fprintln(tw, "STAGE\tITEM\tTITLE\tAUTHOR\tCHECKS\tREVIEW\tJOBS\tWHY\tUPDATED")
	for _, s := range w.Stages {
		for _, it := range s.Items {
			item := "#" + fmt.Sprint(it.Number)
			if it.Number == 0 {
				item = it.Branch
			}
			author := it.Author
			if ag := it.Agent; ag != nil {
				author = cmp.Or(ag.Agent, ag.Session, author) // as the web UI shows it
			}
			var jobs []string
			for _, j := range it.Jobs {
				jobs = append(jobs, j.Scope+" "+j.State)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.Stage, item, truncate(it.Title, 48), dash(author), checksText(it.Checks),
				dash(it.Review), dash(strings.Join(jobs, ", ")), dash(it.Reason), ago(it.UpdatedAt))
		}
	}
	tw.Flush()
	return 0
}

// vcsLine is the sync status after the project name: the repository, and why it is not
// connected.
func vcsLine(st api.VCSStatus) string {
	switch {
	case !st.Configured:
		return " (no vcs: Pitlane's own jobs only; add vcs to the project)"
	case !st.Connected:
		provider := st.Provider
		if provider == api.VCSGitHub {
			provider = "GitHub"
		}
		return fmt.Sprintf(" · %s · %s not connected: %s", st.Repo, provider, st.Detail)
	}
	s := " · " + st.Repo
	if st.SyncedAt != nil {
		s += " · synced " + ago(*st.SyncedAt) + " ago"
	}
	if st.StatusesOnly {
		s += " · commit statuses only (the token cannot read check runs)"
	}
	if st.Truncated {
		s += " · more pull requests than the sync reads: the most recently updated shown"
	}
	return s
}

func checksText(c *api.Checks) string {
	if c == nil || c.State == api.ChecksNone {
		return "-"
	}
	switch c.State {
	case api.ChecksFailing:
		return fmt.Sprintf("%d failing", c.Failing)
	case api.ChecksPending:
		return fmt.Sprintf("%d pending", c.Pending)
	}
	return fmt.Sprintf("%d passing", c.Passing)
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// ---- release next ----

func (a *App) releaseNext(ctx context.Context, args []string) int {
	cf := a.newFlags("release next", "[--project P]")
	project := cf.String("project", "", "project (default: the first with vcs)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if *project == "" {
		if *project, err = defaultWorkProject(ctx, c); err != nil {
			return a.fail(cf.c, err)
		}
	}
	r, err := c.NextRelease(ctx, *project)
	if err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(r)
		return 0
	}
	fmt.Fprintf(a.Stdout, "%s%s\n", r.Project, vcsLine(r.Status))
	if !r.Status.Configured {
		return 0
	}
	next := cmp.Or(r.Next, r.NextNote, "?")
	if r.NextAtLeast {
		next = "≥ " + next
	}
	fmt.Fprintf(a.Stdout, "%s → %s (%s)\n", cmp.Or(r.LatestTag, "no release yet"), next, r.Convention)
	if p := r.ReleasePR; p != nil {
		fmt.Fprintf(a.Stdout, "release PR #%d %s (%s) %s\n", p.Number, p.Title, p.State, p.URL)
	}
	for _, g := range []struct {
		name    string
		changes []api.Change
	}{{"feat", r.Waiting.Feat}, {"fix", r.Waiting.Fix}, {"other", r.Waiting.Other}} {
		if len(g.changes) == 0 {
			continue
		}
		fmt.Fprintf(a.Stdout, "\n%s (%d)\n", g.name, len(g.changes))
		for _, ch := range g.changes {
			ref := "#" + fmt.Sprint(ch.Number)
			if ch.Number == 0 {
				ref = short(ch.SHA)
			}
			breaking := ""
			if ch.Breaking {
				breaking = " (breaking)"
			}
			fmt.Fprintf(a.Stdout, "  %s %s%s\n", ref, ch.Title, breaking)
		}
	}
	if r.Capped {
		fmt.Fprintf(a.Stdout, "\n(more than %d commits since the latest tag; the oldest are not listed)\n", api.ReleaseCommitsMax)
	}
	for i, rel := range r.Released {
		if i == 0 {
			fmt.Fprintln(a.Stdout)
		}
		fmt.Fprintf(a.Stdout, "released %s: %d pull request(s)\n", rel.Tag, len(rel.PRs))
	}
	return 0
}

// defaultWorkProject is the project the server's work.list uses when none is named.
func defaultWorkProject(ctx context.Context, c *client.Client) (string, error) {
	var ps []api.Project
	if err := c.Do(ctx, "projects.list", nil, nil, nil, &ps); err != nil {
		return "", err
	}
	p, ok := api.WorkProject(ps)
	if !ok {
		return "", api.E(api.CodeUnknownProject, "projects.apply", "there are no projects yet")
	}
	return p.Name, nil
}
