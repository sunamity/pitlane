package server

import (
	"fmt"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay"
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

	if free, err := freeBytes(s.opts.DataDir); err != nil {
		add("disk", false, err.Error(), "check "+s.opts.DataDir)
	} else {
		add("disk", free >= minFreeDisk, api.FormatSize(free)+" free in "+s.opts.DataDir, "free space on the data_dir volume (logs and git mirrors live there)")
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

	add("clock", clockSane(), time.Now().UTC().Format(time.RFC3339), "sync the server clock (NTP)")
	return api.Doctor{Checks: checks}, nil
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
