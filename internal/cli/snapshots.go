package cli

import (
	"context"
	"fmt"
	"net/url"

	"github.com/sunamity/pitlane/internal/api"
)

// cmdSnapshots lists the projects' snapshot caches (snapshots.list), or deletes entries
// (snapshots delete --project P [--platform X] [--key K], snapshots.delete).
func (a *App) cmdSnapshots(ctx context.Context, args []string) int {
	if len(args) > 0 && args[0] == "delete" {
		return a.snapshotsDelete(ctx, args[1:])
	}
	cf := a.newFlags("snapshots", "[--project P] | delete --project P [--platform linux/amd64|linux/arm64] [--key K]")
	project := cf.String("project", "", "only this project")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var q url.Values
	if *project != "" {
		q = url.Values{"project": {*project}}
	}
	var ss []api.SnapshotSummary
	if err := c.Do(ctx, "snapshots.list", nil, q, nil, &ss); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(ss)
		return 0
	}
	if len(ss) == 0 {
		fmt.Fprintln(a.Stdout, "no snapshot entries (a project needs a snapshots block and a trusted producer: architecture §4, Snapshots)")
		return 0
	}
	tw := a.table()
	fmt.Fprintln(tw, "PROJECT\tPLATFORM\tKEY\tSIZE\tPUBLISHED\tJOB\tCOMMIT")
	for _, s := range ss {
		if len(s.Entries) == 0 {
			fmt.Fprintf(tw, "%s\t-\t-\t-\t-\t%d waiting for their gate\t-\n", s.Project, s.Pending)
			continue
		}
		for _, e := range s.Entries {
			fmt.Fprintf(tw, "%s\t%s\t%.12s\t%s\t%s ago\t%s\t%.12s\n", s.Project, s.Platform, e.Key, api.FormatSize(e.Size), ago(e.Published), e.Job, e.Commit)
		}
	}
	tw.Flush()
	return 0
}

func (a *App) snapshotsDelete(ctx context.Context, args []string) int {
	cf := a.newFlags("snapshots delete", "--project P [--platform linux/amd64|linux/arm64] [--key K]")
	project := cf.String("project", "", "the project (required)")
	platform := cf.String("platform", "", "only this platform")
	key := cf.String("key", "", "only this key")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	if *project == "" {
		return a.usageErr(cf, "--project is required")
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var res api.SnapshotDeleteResult
	req := api.SnapshotDeleteRequest{Project: *project, Platform: *platform, Key: *key}
	if err := c.Do(ctx, "snapshots.delete", nil, nil, req, &res); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(res)
		return 0
	}
	fmt.Fprintf(a.Stdout, "removed %d entries\n", res.Removed)
	return 0
}
