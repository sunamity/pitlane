package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
	"github.com/sunamity/pitlane/internal/jsonschema"
	"github.com/sunamity/pitlane/internal/screens"
)

var screensTool = tool{
	Name: "pitlane_screens",
	Description: "Screenshots of routes or stories of a local git work tree (uncommitted and untracked files included) in seconds, from a Pitlane machine that keeps the project warm: no local dev server or database. " +
		"Targets are (routes, then stories) x states x themes x devices; themes and devices default to both. Returns screens.capture's result (run_id, timings_ms, screens with artifact_url, cached, diff_pct, error); " +
		"with out_dir each picture is also saved there (file) to read. Pictures with the same inputs come from the cache at once. " +
		"An error no_screen_worker or screens_warming means no machine can take it now: take the screenshots another way, or retry in a minute. " +
		"Attach a picture to an approval with approvals_attach and artifact (no upload). (token scope: submit)",
	InputSchema: jsonschema.Object(map[string]jsonschema.Schema{
		"project":        {"type": "string", "description": "project name (its spec needs a screens block)"},
		"routes":         {"type": "array", "items": map[string]any{"type": "string"}, "description": "routes, e.g. [\"/dashboard/invoices\"]"},
		"stories":        {"type": "array", "items": map[string]any{"type": "string"}, "description": "story ids"},
		"states":         {"type": "array", "items": map[string]any{"type": "string"}, "description": "data states (default [\"default\"]), e.g. empty, error"},
		"themes":         {"type": "array", "items": map[string]any{"type": "string", "enum": []string{"light", "dark"}}, "description": "default both"},
		"devices":        {"type": "array", "items": map[string]any{"type": "string", "enum": []string{"desktop", "mobile"}}, "description": "desktop 1440x960, mobile 390x844; default both"},
		"mode":           {"type": "string", "enum": []string{"auto", "fixtures", "db"}, "description": "auto (default): fixtures, db when the change touches the project's db_paths"},
		"baseline":       {"type": "string", "description": "a ref to compare with, e.g. origin/main (diff_pct, diff_artifact_url)"},
		"base":           {"type": "string", "description": "the change is a patch on the merge base of HEAD and this ref (default origin/main)"},
		"flow":           {"type": "string", "description": "JavaScript run in each page before its capture, as the body of an async function (click, type, await)"},
		"closure_hashes": {"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "route or story -> sha256 of its import closure, which the cache keys on"},
		"no_cache":       {"type": "boolean", "description": "capture again even when the same inputs were captured before"},
		"repo_path":      {"type": "string", "description": "path to the git work tree (default: the MCP server's working directory)"},
		"out_dir":        {"type": "string", "description": "save the pictures (and diffs) in this local directory"},
		"wait_seconds":   {"type": "integer", "description": "how long the server waits for the screens machine (default 120, max 600)"},
	}, []string{"project"}),
	call: screensRun,
}

func strList(v any) []string {
	var out []string
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			if s := str(e); s != "" {
				out = append(out, s)
			}
		}
	case []string:
		out = x
	case string:
		if x != "" {
			out = []string{x}
		}
	}
	return out
}

func screensRun(ctx context.Context, c *client.Client, args map[string]any) (any, error) {
	project := str(args["project"])
	if project == "" {
		return nil, api.E(api.CodeBadRequest, "projects_list", "project is required")
	}
	ask := screens.Ask{Routes: strList(args["routes"]), Stories: strList(args["stories"]), States: strList(args["states"]),
		Themes: strList(args["themes"]), Devices: strList(args["devices"]), Closures: map[string]string{}}
	if len(ask.Routes)+len(ask.Stories) == 0 {
		return nil, api.E(api.CodeBadRequest, "", "give routes or stories")
	}
	if m, ok := args["closure_hashes"].(map[string]any); ok {
		for k, v := range m {
			ask.Closures[k] = str(v)
		}
	}
	repo := str(args["repo_path"])
	if repo == "" {
		repo, _ = os.Getwd()
	}
	base := str(args["base"])
	if base == "" {
		base = "origin/main"
	}
	packed, err := screens.Pack(ctx, c, project, repo, base, str(args["baseline"]))
	if err != nil {
		return nil, api.E(api.CodeBadRequest, "", "%v", err)
	}
	req := api.ScreensRequest{Project: project, BaseCommit: packed.BaseCommit, Patch: screens.EncodePatch(packed.Patch),
		Targets: screens.Targets(ask), Mode: str(args["mode"]), BaselineRef: str(args["baseline"]), BaselineCommit: packed.BaselineCommit,
		NoCache: args["no_cache"] == true, Flow: str(args["flow"]), WaitS: int(intArg(args, "wait_seconds", 0))}
	res, err := c.Screens(ctx, req)
	if err != nil {
		return nil, err
	}
	dir := str(args["out_dir"])
	if dir == "" {
		return res, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	type saved struct {
		api.Screen
		File     string `json:"file,omitempty"`
		DiffFile string `json:"diff_file,omitempty"`
	}
	out := map[string]any{"run_id": res.RunID, "commit": res.Commit, "mode_used": res.ModeUsed, "worker": res.Worker,
		"elapsed_ms": res.ElapsedMs, "timings_ms": res.TimingsMs}
	var list []saved
	for i, s := range res.Screens {
		sv := saved{Screen: s}
		for _, f := range []struct {
			id   string
			dst  *string
			tail string
		}{{s.ArtifactID, &sv.File, ""}, {artifactID(s.DiffArtifactURL), &sv.DiffFile, "-diff"}} {
			if f.id == "" {
				continue
			}
			p := filepath.Join(dir, fmt.Sprintf("%02d-%s-%s-%s%s.png", i+1, s.State, s.Theme, s.Device, f.tail))
			file, err := os.Create(p)
			if err != nil {
				return nil, err
			}
			err = c.Artifact(ctx, f.id, file)
			if cerr := file.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return nil, err
			}
			*f.dst = p
		}
		list = append(list, sv)
	}
	out["screens"] = list
	return out, nil
}

func artifactID(u string) string {
	if i := strings.LastIndex(u, "/v1/artifacts/"); i >= 0 {
		return u[i+len("/v1/artifacts/"):]
	}
	return ""
}
