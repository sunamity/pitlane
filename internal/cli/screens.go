package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
	"github.com/sunamity/pitlane/internal/screens"
)

// ExitUnavailable: pitlane screens found no screens machine online, or none with the project warm
// yet (no_screen_worker, screens_warming): take the screenshots another way, or retry later.
const ExitUnavailable = 5

const screensUsage = "--route PATH... | --story ID... [--state S]... [--theme light|dark]... [--device desktop|mobile]... [--mode auto|fixtures|db] [--baseline REF] [--flow FILE] [--no-cache] [--out DIR]"

func (a *App) cmdScreens(ctx context.Context, args []string) int {
	cf := a.newFlags("screens", screensUsage)
	project := cf.String("project", "", "project (default: `project:` in ./.pitlane.yml)")
	var routes, stories, states, themes, devices, closures multi
	cf.Var(&routes, "route", "a route to capture, e.g. /dashboard/invoices (repeatable)")
	cf.Var(&stories, "story", "a story id to capture (repeatable)")
	cf.Var(&states, "state", "the app's data state: default, empty, error, … (repeatable; default: default)")
	cf.Var(&themes, "theme", "light or dark (repeatable; default: both)")
	cf.Var(&devices, "device", "desktop (1440x960) or mobile (390x844) (repeatable; default: both)")
	cf.Var(&closures, "closure-hash", "ROUTE-OR-STORY=SHA256: the target's import-closure hash, which the cache then keys on (repeatable)")
	mode := cf.String("mode", api.ScreensAuto, "auto (fixtures, db when the change touches the project's db_paths), fixtures or db")
	baseline := cf.String("baseline", "", "compare each picture with the same target at this ref (e.g. origin/main): diff_pct and a diff picture")
	base := cf.String("base", "origin/main", "the change is sent as a patch on the merge base of HEAD and this ref (HEAD when it does not resolve)")
	flowFile := cf.String("flow", "", "a JavaScript file run in each page before its capture (the body of an async function: click, type, wait)")
	noCache := cf.Bool("no-cache", false, "capture again even when the same inputs were captured before")
	out := cf.String("out", "", "also save the pictures in this directory")
	repo := cf.String("repo", "", "the git work tree (default: the current directory)")
	wait := cf.Int("wait", 0, "seconds to wait for the screens machine (default 120)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	if len(routes.vals)+len(stories.vals) == 0 {
		return a.usageErr(cf, "give --route or --story")
	}
	dir := *repo
	if dir == "" {
		dir, _ = a.Getwd()
	}
	if *project == "" {
		*project = repoProject(ctx, dir)
	}
	if *project == "" {
		return a.usageErr(cf, "--project is required (or set `project:` in .pitlane.yml)")
	}
	closureMap, err := screens.ParseClosures(closures.vals)
	if err != nil {
		return a.usageErr(cf, "%v", err)
	}
	var flow string
	if *flowFile != "" {
		b, err := os.ReadFile(*flowFile)
		if err != nil {
			return a.usageErr(cf, "--flow: %v", err)
		}
		flow = string(b)
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	packed, err := screens.Pack(ctx, c, *project, dir, *base, *baseline)
	if err != nil {
		return a.fail(cf.c, err)
	}
	req := api.ScreensRequest{Project: *project, BaseCommit: packed.BaseCommit, Patch: screens.EncodePatch(packed.Patch),
		Targets: screens.Targets(screens.Ask{Routes: routes.vals, Stories: stories.vals, States: states.vals, Themes: themes.vals,
			Devices: devices.vals, Closures: closureMap}),
		Mode: *mode, BaselineRef: *baseline, BaselineCommit: packed.BaselineCommit, NoCache: *noCache, Flow: flow, WaitS: *wait}
	// Captures beyond the free slots wait their turn: say so, with the wait, before waiting.
	if q, err := c.ScreensQueue(ctx, *project); err == nil && q.WaitEstimateMs > 0 {
		fmt.Fprintf(a.Stderr, "pitlane screens: %d runs ahead on %d slots of %s, about %.0f s of waiting\n",
			q.Running+q.Queued, q.Slots, *project, float64(q.WaitEstimateMs)/1000)
	}
	res, err := c.Screens(ctx, req)
	if err != nil {
		code := a.fail(cf.c, err)
		if e := api.AsError(err); e.Code == api.CodeNoScreenWorker || e.Code == api.CodeScreensWarming {
			return ExitUnavailable
		}
		return code
	}
	failed := 0
	for _, s := range res.Screens {
		if s.Error != nil {
			failed++
		}
	}
	if *out != "" {
		if err := a.saveScreens(ctx, c, *out, res); err != nil {
			return a.fail(cf.c, err)
		}
	}
	if cf.c.json {
		a.printJSON(res)
	} else {
		a.printScreens(res, *out)
	}
	if failed > 0 {
		return ExitFailed
	}
	return ExitOK
}

// screenFile is a picture's file name under --out.
func screenFile(s api.Screen, suffix string) string {
	name := strings.Trim(strings.NewReplacer("/", "_", "?", "_", "&", "_", "=", "-", ":", "_").Replace(s.Path), "_")
	if name == "" {
		name = "root"
	}
	return fmt.Sprintf("%s-%s-%s-%s-%s%s.png", s.Kind, name, s.State, s.Theme, s.Device, suffix)
}

// saveScreens downloads each picture (and its diff) into dir.
func (a *App) saveScreens(ctx context.Context, c *client.Client, dir string, res api.ScreensResult) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, s := range res.Screens {
		for _, f := range []struct{ id, suffix string }{{s.ArtifactID, ""}, {artifactOf(s.DiffArtifactURL), "-diff"}} {
			if f.id == "" {
				continue
			}
			file, err := os.Create(filepath.Join(dir, screenFile(s, f.suffix)))
			if err != nil {
				return err
			}
			err = c.Artifact(ctx, f.id, file)
			if cerr := file.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return fmt.Errorf("downloading %s: %w", f.id, err)
			}
		}
	}
	return nil
}

// artifactOf is the artifact id at the end of an artifact URL.
func artifactOf(u string) string {
	if i := strings.LastIndex(u, "/v1/artifacts/"); i >= 0 {
		return u[i+len("/v1/artifacts/"):]
	}
	return ""
}

func (a *App) printScreens(res api.ScreensResult, out string) {
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TARGET\tSTATE\tTHEME\tDEVICE\tCACHED\tDIFF\tPICTURE")
	for _, s := range res.Screens {
		diff := "-"
		if s.DiffPct != nil {
			diff = fmt.Sprintf("%.2f%%", *s.DiffPct)
		}
		pic := s.ArtifactURL
		if out != "" && s.Error == nil {
			pic = filepath.Join(out, screenFile(s, ""))
		}
		if s.Error != nil {
			pic = "error: " + *s.Error
		}
		fmt.Fprintf(tw, "%s %s\t%s\t%s\t%s\t%v\t%s\t%s\n", s.Kind, s.Path, s.State, s.Theme, s.Device, s.Cached, diff, pic)
	}
	tw.Flush()
	t := res.TimingsMs
	worker := res.Worker
	if worker == "" {
		worker = "cache"
	}
	fmt.Fprintf(a.Stdout, "%d screens in %.1f s on %s (%s mode): patch sync %d ms, compile %d ms, data %d ms, capture %d ms, diff and upload %d ms\n",
		len(res.Screens), float64(res.ElapsedMs)/1000, worker, res.ModeUsed, t.PatchSync, t.Compile, t.DataSetup, t.Capture, t.DiffAndUpload)
	if res.QueuedMs > 0 {
		fmt.Fprintf(a.Stdout, "waited %.1f s in the queue behind %d runs (estimated %.1f s)\n", float64(res.QueuedMs)/1000, res.QueuePosition, float64(res.WaitEstimateMs)/1000)
	}
}
