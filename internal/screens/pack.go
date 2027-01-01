package screens

import (
	"context"
	"fmt"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitsnap"
)

// Ask is what a caller wants captured, before it becomes targets.
type Ask struct {
	Routes, Stories, States, Themes, Devices []string
	// Closures maps a route or story to its closure_hash.
	Closures map[string]string
}

// Targets expands an ask: (routes, then stories) x states x themes x devices, in that order.
// Empty states mean default; empty themes and devices mean both.
func Targets(a Ask) []api.ScreenTarget {
	states := a.States
	if len(states) == 0 {
		states = []string{"default"}
	}
	themes := a.Themes
	if len(themes) == 0 {
		themes = []string{api.ThemeLight, api.ThemeDark}
	}
	devices := a.Devices
	if len(devices) == 0 {
		devices = []string{api.DeviceDesktop, api.DeviceMobile}
	}
	type what struct{ kind, path string }
	var all []what
	for _, r := range a.Routes {
		all = append(all, what{api.ScreenRoute, r})
	}
	for _, s := range a.Stories {
		all = append(all, what{api.ScreenStory, s})
	}
	var out []api.ScreenTarget
	for _, w := range all {
		for _, st := range states {
			for _, th := range themes {
				for _, d := range devices {
					out = append(out, api.ScreenTarget{Kind: w.kind, Path: w.path, State: st, Theme: th, Device: d, ClosureHash: a.Closures[w.path]})
				}
			}
		}
	}
	return out
}

// Packed is a work tree as screens.capture takes it.
type Packed struct {
	BaseCommit     string
	Patch          string // plain unified diff ("" when the tree is the base commit)
	BaselineCommit string
	Files          []string // the files the patch touches
}

// Pack turns the work tree at dir into a base commit (the merge base of HEAD and base, or HEAD
// when base does not resolve) and the patch from it to the tree as it is (uncommitted and
// untracked files included), uploads the base (and the baseline's commit) and returns them.
func Pack(ctx context.Context, u gitsnap.Uploader, project, dir, base, baseline string) (Packed, error) {
	top, err := gitsnap.Toplevel(ctx, dir)
	if err != nil {
		return Packed{}, err
	}
	head, err := gitsnap.Head(ctx, top)
	if err != nil {
		return Packed{}, err
	}
	snap, err := gitsnap.Snapshot(ctx, top)
	if err != nil {
		return Packed{}, err
	}
	var p Packed
	p.BaseCommit = head
	if base != "" {
		if b, err := gitsnap.Resolve(ctx, top, base); err == nil {
			if mb, err := gitsnap.MergeBase(ctx, top, head, b); err == nil && mb != "" {
				p.BaseCommit = mb
			}
		}
	}
	if snap != p.BaseCommit {
		if p.Patch, err = gitsnap.Diff(ctx, top, p.BaseCommit, snap); err != nil {
			return Packed{}, err
		}
		p.Files = PatchFiles(p.Patch)
	}
	if len(p.Patch) > MaxPatch {
		return Packed{}, fmt.Errorf("the change from %.12s is %d MiB, over %d MiB: merge the base branch, or commit less", p.BaseCommit, len(p.Patch)>>20, MaxPatch>>20)
	}
	if baseline != "" {
		if p.BaselineCommit, err = gitsnap.Resolve(ctx, top, baseline); err != nil {
			return Packed{}, fmt.Errorf("--baseline: %w", err)
		}
	}
	for _, c := range []string{p.BaseCommit, p.BaselineCommit} {
		if c == "" {
			continue
		}
		if _, err := gitsnap.Upload(ctx, u, project, top, c); err != nil {
			return Packed{}, fmt.Errorf("uploading %.12s: %w", c, err)
		}
	}
	return p, nil
}

// ParseClosures reads route=hash pairs.
func ParseClosures(pairs []string) (map[string]string, error) {
	out := map[string]string{}
	for _, kv := range pairs {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("closure hash %q must be <route-or-story>=<sha256>", kv)
		}
		out[k] = v
	}
	return out, nil
}
