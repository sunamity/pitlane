package cli

import (
	"context"
	"fmt"
	"net/url"

	"github.com/sunamity/pitlane/internal/api"
)

// cmdImages lists the images built from project repositories (images.list), or deletes one
// (images delete KEY [--platform P], images.delete).
func (a *App) cmdImages(ctx context.Context, args []string) int {
	if len(args) > 0 && args[0] == "delete" {
		return a.imagesDelete(ctx, args[1:])
	}
	cf := a.newFlags("images", "[--project P] | delete KEY [--platform linux-amd64|linux-arm64]")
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
	var ims []api.Image
	if err := c.Do(ctx, "images.list", nil, q, nil, &ims); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(ims)
		return 0
	}
	tw := a.table()
	fmt.Fprintln(tw, "PROJECT\tKEY\tPLATFORM\tSTATE\tSIZE\tBUILT\tLAST USED")
	for _, im := range ims {
		state, size, built := im.State, "-", "-"
		if im.State == api.ImageBuilding {
			state += " on " + im.BuildingOn
		}
		if im.BuiltAt != nil {
			size = api.FormatSize(im.Size)
			built = ago(*im.BuiltAt) + " ago on " + im.BuiltBy
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", im.Project, im.Key, im.Platform, state, size, built, ago(im.LastUsed))
	}
	tw.Flush()
	return 0
}

func (a *App) imagesDelete(ctx context.Context, args []string) int {
	cf := a.newFlags("images delete", "KEY [--platform linux-amd64|linux-arm64]")
	platform := cf.String("platform", "", "only this platform")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var q url.Values
	if *platform != "" {
		q = url.Values{"platform": {*platform}}
	}
	var removed []api.Image
	if err := c.Do(ctx, "images.delete", map[string]string{"key": pos[0]}, q, nil, &removed); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(removed)
		return 0
	}
	for _, im := range removed {
		fmt.Fprintf(a.Stdout, "deleted %s (%s, %s)\n", im.Tag, im.Platform, api.FormatSize(im.Size))
	}
	if len(removed) == 0 {
		fmt.Fprintln(a.Stdout, "no stored image with that key")
	}
	return 0
}
