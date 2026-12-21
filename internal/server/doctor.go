package server

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/diskspace"
	"github.com/sunamity/pitlane/internal/gitrelay"
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/store"
)

const minFreeDisk = 1 << 30

func (s *Server) doctor(c *call) (any, error) {
	ctx, org := c.r.Context(), c.org()
	var checks []api.Check
	add := func(name string, ok bool, detail, next string) {
		ck := api.Check{Name: name, OK: ok, Detail: detail}
		if !ok {
			ck.Next = next
		}
		checks = append(checks, ck)
	}

	version := s.opts.Version
	if version == "" {
		version = "unknown"
	}
	add("version", true, "pitlane "+version, "")

	err := s.store.Ping(ctx)
	add("database", err == nil, errDetail(err, "writable"), "check that "+s.opts.DataDir+" is writable by the server")

	if _, free, err := diskspace.Of(s.opts.DataDir); err != nil {
		add("disk", false, err.Error(), "check "+s.opts.DataDir)
	} else {
		add("disk", free >= minFreeDisk, api.FormatMem(free)+" free in "+s.opts.DataDir, "free space on the data_dir volume (logs and git mirrors live there)")
	}

	v, err := gitrelay.Version(ctx)
	add("git", err == nil, errDetail(err, v), "install git on the server")

	projects, err := s.store.Projects(ctx, org)
	add("projects", err == nil && len(projects) > 0, fmt.Sprintf("%d project(s)", len(projects)), "projects.apply")

	machines, err := s.store.Machines(ctx, org)
	online := 0
	for _, m := range machines {
		if m.Online {
			online++
		}
	}
	add("machines", err == nil && online > 0, fmt.Sprintf("%d of %d machine(s) online", online, len(machines)),
		"machines.invite, then `pitlane machine join` on a machine")

	// Informational: without these files the one-line installer cannot download pitlane, but the
	// server works, and machines can install the binary another way.
	if missing := s.downloadsState(); len(missing) == 0 {
		add("downloads", true, "installer binaries in "+s.opts.DownloadsDir, "")
	} else {
		add("downloads", true, fmt.Sprintf("installer files missing in %s: %s; the one-line installer needs them (`pitlane release fetch` on the server)",
			s.opts.DownloadsDir, strings.Join(missing, ", ")), "")
	}

	checks = append(checks, s.imagesCheck(ctx, org), s.cachesCheck(ctx, org), s.snapshotsCheck())
	if used, err := s.attachmentsUsage(); err != nil {
		add("attachments", false, err.Error(), "check "+s.attachmentsDir())
	} else {
		settings, _ := s.store.Settings(ctx, org) // unreadable: the defaults
		_, _, total := store.AttachmentLimits(settings)
		limit := "no cap"
		if total > 0 {
			limit = "attachments_total_max " + api.FormatSize(total)
		}
		add("attachments", true, fmt.Sprintf("approval attachments take %s in %s (%s)", api.FormatSize(used), s.attachmentsDir(), limit), "")
	}

	if s.opts.Login == nil {
		// Without a proxy login, a session opened with a token may decide: an agent holding an
		// operate token could, for others' work.
		checks = append(checks, api.Check{Name: "approvals", OK: true, Warn: true,
			Detail: "decisions accept token-login sessions",
			Next:   "configure Cloudflare Access on ui_listen (serve.yaml auth.cloudflare_access) so only a person's identity can decide"})
	}
	add("clock", clockSane(), time.Now().UTC().Format(time.RFC3339), "sync the server clock (NTP)")

	if profiles, err := s.store.Profiles(ctx, org, ""); err == nil {
		checks = append(checks, costCheck(profiles))
	}
	checks = append(checks, s.vcs.Doctor(ctx, projects, api.ScopeAllows(c.p.Scopes, api.ScopeOperate))...)
	return api.Doctor{Checks: checks}, nil
}

// imagesCheck reports the disk the stored images take and each project's latest build.
func (s *Server) imagesCheck(ctx context.Context, org string) api.Check {
	used, err := s.imagesUsage()
	if err != nil {
		return api.Check{Name: "images", OK: false, Detail: err.Error(), Next: "check " + s.imagesDir()}
	}
	ims, err := s.store.Images(ctx, org, "")
	if err != nil {
		return api.Check{Name: "images", OK: false, Detail: err.Error()}
	}
	latest := map[string]api.Image{}
	building := 0
	for _, im := range ims {
		if im.State == api.ImageBuilding {
			building++
		}
		if im.BuiltAt != nil && (latest[im.Project].BuiltAt == nil || im.BuiltAt.After(*latest[im.Project].BuiltAt)) {
			latest[im.Project] = im
		}
	}
	detail := fmt.Sprintf("%s in %s", api.FormatSize(used), s.imagesDir())
	if building > 0 {
		detail += fmt.Sprintf("; %d building", building)
	}
	for _, p := range slices.Sorted(maps.Keys(latest)) {
		im := latest[p]
		detail += fmt.Sprintf("; %s: last built %s ago on %s (%s)", p, time.Since(*im.BuiltAt).Round(time.Minute), im.BuiltBy, im.Platform)
	}
	return api.Check{Name: "images", OK: true, Detail: detail}
}

func errDetail(err error, ok string) string {
	if err != nil {
		return err.Error()
	}
	return ok
}

// clockSane catches a clock left at its epoch (no RTC, no NTP yet); timestamps and lease
// expiry would be meaningless.
func clockSane() bool { return time.Now().Year() >= 2025 }

// costPadding is how far a declared cost may exceed the measured estimate before doctor warns.
const costPadding = 2.0

// costCheck warns about scopes whose declared cost is far above what their runs measure: the
// scheduler already packs by the estimate, but the declared cost is what a machine's container
// limits and the cost before a scope has sched.MinSamples runs.
func costCheck(profiles []api.Profile) api.Check {
	var padded []string
	for _, p := range profiles {
		if !p.Active {
			continue
		}
		e, d := p.Estimate, p.Declared
		if d.CPUs > costPadding*max(e.CPUs, sched.Floor.CPUs) || float64(d.Memory) > costPadding*float64(max(e.Memory, sched.Floor.Mem)) {
			name := p.Project + "/" + p.Scope
			if p.CommandHash != "" {
				name += " (command " + p.CommandHash + ")"
			}
			padded = append(padded, fmt.Sprintf("%s declares %g cpus / %s, measured %.2g / %s",
				name, d.CPUs, api.FormatMem(d.Memory), e.CPUs, api.FormatMem(e.Memory)))
		}
	}
	if len(padded) == 0 {
		return api.Check{Name: "costs", OK: true, Detail: fmt.Sprintf("declared costs are within %gx of the measured ones (%d profiles)", costPadding, len(profiles))}
	}
	detail := padded[0]
	if len(padded) > 1 {
		detail += fmt.Sprintf(" (and %d more scopes; profiles.list)", len(padded)-1)
	}
	return api.Check{Name: "costs", OK: true, Warn: true, Detail: detail, Next: "lower cost in project config"}
}
