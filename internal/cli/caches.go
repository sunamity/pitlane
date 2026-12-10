package cli

import (
	"context"
	"fmt"
	"net/url"

	"github.com/sunamity/pitlane/internal/api"
)

// cmdCaches lists the synced caches the server holds (caches.list): entries, bytes and when one
// was last used or added.
func (a *App) cmdCaches(ctx context.Context, args []string) int {
	cf := a.newFlags("caches", "[--project P]")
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
	var cs []api.CacheSummary
	if err := c.Do(ctx, "caches.list", nil, q, nil, &cs); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(cs)
		return 0
	}
	if len(cs) == 0 {
		fmt.Fprintln(a.Stdout, "no synced caches (declare one with `sync` on a shared cache in a project's spec)")
		return 0
	}
	tw := a.table()
	fmt.Fprintln(tw, "PROJECT\tCACHE\tENTRIES\tSIZE\tLAST USED")
	for _, cs := range cs {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n", cs.Project, cs.Cache, cs.Entries, api.FormatSize(cs.Bytes), ago(cs.LastUsed))
	}
	tw.Flush()
	return 0
}
