// Package screens holds what the server, the screens machine and the CLI share about
// screenshots of a project (api.ScreensSpec): the spec's defaults and checks, the patch format,
// how mode auto resolves, the cache key, the request a page gets and the baseline comparison.
package screens

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
)

// Defaults.
const (
	DefaultHealthPath = "/"
	DefaultStoryPath  = "/iframe.html?id={story}&viewMode=story"
	DefaultSettleMs   = 200
	MaxSettleMs       = 5000
	MaxTargets        = 64
	MaxPatch          = 32 << 20 // a decoded patch
	MaxFlow           = 64 << 10

	DefaultReadyTimeoutMs = 15000
	MaxReadyTimeoutMs     = 60000
	MaxPrimeRoutes        = 16
)

// DefaultLoadingSelector matches what pages commonly show while they load: a busy region,
// a data-loading flag, a Tailwind animate-pulse skeleton (also motion-safe:animate-pulse) and a
// progress bar without a value. Only visible matches count.
const DefaultLoadingSelector = `[aria-busy="true"], [data-loading]:not([data-loading="false"]), [class*="animate-pulse"], [role="progressbar"]:not([aria-valuenow])`

// DefaultHeaders are sent when a spec names none.
var DefaultHeaders = map[string]string{
	"X-Pitlane-Screen-State": "{state}",
	"X-Pitlane-Screen-Theme": "{theme}",
	"X-Pitlane-Screen-Db":    "{db}",
}

// lockfiles decide a reinstall when the spec lists no install_on.
var lockfiles = []string{"package.json", "bun.lock", "bun.lockb", "package-lock.json", "pnpm-lock.yaml", "yarn.lock"}

// WithDefaults returns spec with every default filled in.
func WithDefaults(s api.ScreensSpec) api.ScreensSpec {
	s.WebDir = path.Clean(cmpOr(s.WebDir, "."))
	s.HealthPath = cmpOr(s.HealthPath, DefaultHealthPath)
	s.StoryPath = cmpOr(s.StoryPath, DefaultStoryPath)
	if s.SettleMs == 0 {
		s.SettleMs = DefaultSettleMs
	}
	if s.ReadyTimeoutMs == 0 {
		s.ReadyTimeoutMs = DefaultReadyTimeoutMs
	}
	s.LoadingSelector = cmpOr(s.LoadingSelector, DefaultLoadingSelector)
	if len(s.Headers) == 0 {
		s.Headers = maps.Clone(DefaultHeaders)
	}
	if len(s.InstallOn) == 0 {
		for _, dir := range slices.Compact([]string{".", s.WebDir}) {
			for _, f := range lockfiles {
				s.InstallOn = append(s.InstallOn, path.Join(dir, f))
			}
		}
	}
	return s
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

var (
	identRE  = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
	headerRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)
	envRE    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	stateRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	storyRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,199}$`)
)

// ValidIdent reports whether s is a plain lowercase SQL identifier (db_template, a run's database).
func ValidIdent(s string) bool { return identRE.MatchString(s) }

// CheckSpec lists what is wrong with a screens block.
func CheckSpec(s api.ScreensSpec) []string {
	var errs []string
	bad := func(format string, a ...any) { errs = append(errs, fmt.Sprintf(format, a...)) }
	if strings.TrimSpace(s.DevCmd) == "" {
		bad("dev_cmd is required (it starts the dev server; {port} is where it listens)")
	} else if !strings.Contains(s.DevCmd, "{port}") {
		bad("dev_cmd must use {port}: each slot's server listens on a port of its own")
	}
	if s.StorybookCmd != "" && !strings.Contains(s.StorybookCmd, "{port}") {
		bad("storybook_cmd must use {port}")
	}
	if s.WebDir != "" && !relPath(s.WebDir) {
		bad("web_dir %q must be a relative path inside the repository", s.WebDir)
	}
	for _, f := range s.InstallOn {
		if !relPath(f) || f == "." {
			bad("install_on %q must be a file path inside the repository", f)
		}
	}
	for what, p := range map[string]string{"health_path": s.HealthPath, "auth_seed": s.AuthSeed, "story_path": s.StoryPath} {
		if p != "" && !strings.HasPrefix(p, "/") {
			bad("%s %q must be a path starting with /", what, p)
		}
	}
	if s.StoryPath != "" && !strings.Contains(s.StoryPath, "{story}") {
		bad("story_path must use {story}")
	}
	if s.DBTemplate != "" && !ValidIdent(s.DBTemplate) {
		bad("db_template %q must be a plain lowercase identifier (%s)", s.DBTemplate, identRE)
	}
	for _, g := range s.DBPaths {
		if g == "" || strings.HasPrefix(g, "/") {
			bad("db_paths %q must be a relative glob", g)
		} else if _, err := path.Match(strings.ReplaceAll(g, "**", "x"), ""); err != nil {
			bad("db_paths %q: %v", g, err)
		}
	}
	for _, m := range []struct {
		what string
		env  map[string]string
	}{{"env", s.Env}, {"fixture_env", s.FixtureEnv}} {
		for k := range m.env {
			if !envRE.MatchString(k) || strings.HasPrefix(k, "PITLANE_") {
				bad("%s: %q is not an environment variable name (PITLANE_ names are the runner's)", m.what, k)
			}
		}
	}
	for k := range s.Headers {
		if !headerRE.MatchString(k) {
			bad("headers: %q is not a header name", k)
		}
	}
	for k := range s.Query {
		if k == "" {
			bad("query: empty parameter name")
		}
	}
	if s.ReadyTimeoutMs < 0 || s.ReadyTimeoutMs > MaxReadyTimeoutMs {
		bad("ready_timeout_ms %d must be between 0 (default %d) and %d", s.ReadyTimeoutMs, DefaultReadyTimeoutMs, MaxReadyTimeoutMs)
	}
	for what, sel := range map[string]string{"ready_selector": s.ReadySelector, "loading_selector": s.LoadingSelector, "wait_for": s.WaitFor} {
		if len(sel) > 1024 || strings.ContainsAny(sel, "\x00\n") {
			bad("%s must be one CSS selector list of at most 1024 characters", what)
		}
	}
	if len(s.PrimeRoutes) > MaxPrimeRoutes {
		bad("prime_routes lists %d routes; at most %d", len(s.PrimeRoutes), MaxPrimeRoutes)
	}
	for _, r := range s.PrimeRoutes {
		if t := (api.ScreenTarget{Kind: api.ScreenRoute, Path: r}); !strings.HasPrefix(r, "/") || CheckTargetPath(t) != nil {
			bad("prime_routes %q must be a path on the app, starting with /", r)
		}
	}
	if s.SettleMs < 0 || s.SettleMs > MaxSettleMs {
		bad("settle_ms %d must be between 0 and %d", s.SettleMs, MaxSettleMs)
	}
	slices.Sort(errs)
	return errs
}

func relPath(p string) bool {
	c := path.Clean(p)
	return !path.IsAbs(c) && c != ".." && !strings.HasPrefix(c, "../") && !strings.Contains(p, "\\")
}

// DecodePatch reads a request's patch: a plain unified diff, or gzip then base64.
func DecodePatch(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	t := strings.TrimSpace(s)
	if strings.HasPrefix(t, "diff --git ") || strings.HasPrefix(t, "--- ") {
		if len(s) > MaxPatch {
			return "", fmt.Errorf("the patch is larger than %d MiB", MaxPatch>>20)
		}
		return s, nil
	}
	raw, err := base64.StdEncoding.DecodeString(t)
	if err != nil {
		return "", fmt.Errorf("the patch is neither a unified diff nor gzip+base64: %v", err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return "", fmt.Errorf("the patch is base64 but not gzip: %v", err)
	}
	out, err := io.ReadAll(io.LimitReader(zr, MaxPatch+1))
	if err != nil {
		return "", fmt.Errorf("the patch's gzip: %v", err)
	}
	if len(out) > MaxPatch {
		return "", fmt.Errorf("the patch is larger than %d MiB", MaxPatch>>20)
	}
	return string(out), nil
}

// EncodePatch gzips and base64-encodes a diff for a request.
func EncodePatch(diff string) string {
	if diff == "" {
		return ""
	}
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	zw.Write([]byte(diff))
	zw.Close()
	return base64.StdEncoding.EncodeToString(b.Bytes())
}

// PatchFiles lists the repository paths a unified git diff touches (both sides of a rename).
func PatchFiles(diff string) []string {
	seen := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || p == "/dev/null" {
			return
		}
		if uq, err := strconv.Unquote(p); err == nil && strings.HasPrefix(p, `"`) {
			p = uq
		}
		for _, pre := range []string{"a/", "b/"} {
			if rest, ok := strings.CutPrefix(p, pre); ok {
				p = rest
				break
			}
		}
		seen[p] = true
	}
	for line := range strings.Lines(diff) {
		line = strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(line, "+++ "), strings.HasPrefix(line, "--- "):
			f := line[4:]
			if i := strings.IndexByte(f, '\t'); i >= 0 {
				f = f[:i]
			}
			add(f)
		case strings.HasPrefix(line, "rename from "), strings.HasPrefix(line, "rename to "),
			strings.HasPrefix(line, "copy from "), strings.HasPrefix(line, "copy to "):
			_, f, _ := strings.Cut(line, " ")
			_, f, _ = strings.Cut(f, " ")
			add("a/" + f)
		case strings.HasPrefix(line, "Binary files "):
			// "Binary files a/x and b/y differ"
			mid := strings.TrimSuffix(strings.TrimPrefix(line, "Binary files "), " differ")
			if a, b, ok := strings.Cut(mid, " and "); ok {
				add(a)
				add(b)
			}
		case strings.HasPrefix(line, "diff --git "):
			// "diff --git a/x b/x": reliable only without spaces in the names; the +++/--- lines
			// (or rename lines) name them anyway, except for a mode-only change.
			f := strings.Fields(line)
			if len(f) == 4 {
				add(f[2])
				add(f[3])
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// MatchGlob reports whether a repository path matches a glob where ** matches any number of
// directories (also none) and the rest is path.Match.
func MatchGlob(glob, p string) bool {
	return matchParts(strings.Split(glob, "/"), strings.Split(p, "/"))
}

func matchParts(g, p []string) bool {
	for len(g) > 0 {
		if g[0] == "**" {
			for i := 0; i <= len(p); i++ {
				if matchParts(g[1:], p[i:]) {
					return true
				}
			}
			return false
		}
		if len(p) == 0 {
			return false
		}
		if ok, _ := path.Match(g[0], p[0]); !ok {
			return false
		}
		g, p = g[1:], p[1:]
	}
	return len(p) == 0
}

// ResolveMode turns a request's mode into fixtures or db: auto picks db when a patched file
// matches db_paths. db needs db_template.
func ResolveMode(mode string, s api.ScreensSpec, files []string) (string, error) {
	switch mode {
	case "", api.ScreensAuto:
		for _, f := range files {
			for _, g := range s.DBPaths {
				if MatchGlob(g, f) {
					if s.DBTemplate == "" {
						return "", fmt.Errorf("%s matches db_paths %q, but the project's screens block has no db_template", f, g)
					}
					return api.ScreensDB, nil
				}
			}
		}
		return api.ScreensFixtures, nil
	case api.ScreensFixtures:
		return mode, nil
	case api.ScreensDB:
		if s.DBTemplate == "" {
			return "", fmt.Errorf("mode db needs db_template in the project's screens block")
		}
		return mode, nil
	}
	return "", fmt.Errorf("mode %q must be auto, fixtures or db", mode)
}

// CheckTarget validates a target and fills its defaults (state default, viewport of its device).
func CheckTarget(t *api.ScreenTarget) error {
	switch t.Kind {
	case api.ScreenRoute:
		if err := CheckTargetPath(*t); err != nil {
			return err
		}
	case api.ScreenStory:
		if !storyRE.MatchString(t.Path) {
			return fmt.Errorf("story %q must be a story id (%s)", t.Path, storyRE)
		}
	default:
		return fmt.Errorf("kind %q must be route or story", t.Kind)
	}
	if t.State == "" {
		t.State = "default"
	}
	if !stateRE.MatchString(t.State) {
		return fmt.Errorf("state %q must match %s", t.State, stateRE)
	}
	if t.Theme != api.ThemeLight && t.Theme != api.ThemeDark {
		return fmt.Errorf("theme %q must be light or dark", t.Theme)
	}
	vp, ok := api.ScreenDevices[t.Device]
	if !ok {
		return fmt.Errorf("device %q must be desktop or mobile", t.Device)
	}
	if t.Viewport == nil {
		t.Viewport = &vp
	}
	if w, h := t.Viewport.Width, t.Viewport.Height; w < 200 || h < 200 || w > 3840 || h > 4320 {
		return fmt.Errorf("viewport %dx%d must be between 200x200 and 3840x4320", w, h)
	}
	if h := t.ClosureHash; h != "" && (len(strings.TrimPrefix(h, "sha256:")) != 64 || !isHex(strings.TrimPrefix(h, "sha256:"))) {
		return fmt.Errorf("closure_hash %q must be a sha256 in hex", h)
	}
	return nil
}

// CheckTargetPath checks a route's path: a path on the app, starting with /.
func CheckTargetPath(t api.ScreenTarget) error {
	u, err := url.Parse(t.Path)
	if err != nil || !strings.HasPrefix(t.Path, "/") || strings.HasPrefix(t.Path, "//") || u.Host != "" || len(t.Path) > 2048 {
		return fmt.Errorf("route %q must be a path on the app, starting with /", t.Path)
	}
	return nil
}

func isHex(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil
}

// KeyInputs is what decides a picture: equal inputs give an equal picture, so the cache serves it.
type KeyInputs struct {
	Project string
	Version int // the project's spec version: a changed dev_cmd or fixture_env is a new picture
	Target  api.ScreenTarget
	Mode    string
	Flow    string
	// Content is the target's closure_hash, else what the checkout holds: the base commit and
	// the patch.
	BaseCommit, Patch string
}

// CacheKey is the content address of a picture ("sha256:<hex>"). Each field is length-prefixed,
// so no choice of values collides with another.
func CacheKey(in KeyInputs) string {
	t := in.Target
	content := t.ClosureHash
	if content == "" {
		ph := sha256.Sum256([]byte(in.Patch))
		content = "commit:" + in.BaseCommit + ":patch:" + hex.EncodeToString(ph[:])
	} else {
		content = "closure:" + strings.TrimPrefix(content, "sha256:")
	}
	fh := sha256.Sum256([]byte(in.Flow))
	var vw, vh int
	if t.Viewport != nil {
		vw, vh = t.Viewport.Width, t.Viewport.Height
	}
	h := sha256.New()
	for _, f := range []string{"pitlane-screens-v2", in.Project, strconv.Itoa(in.Version), t.Kind, t.Path, t.State, t.Theme, t.Device,
		strconv.Itoa(vw) + "x" + strconv.Itoa(vh), in.Mode, hex.EncodeToString(fh[:]), content} {
		fmt.Fprintf(h, "%d:%s;", len(f), f)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// Vars are the placeholders of headers and query values.
type Vars struct{ State, Theme, DB string }

func (v Vars) expand(s string) string {
	return strings.NewReplacer("{state}", v.State, "{theme}", v.Theme, "{db}", v.DB).Replace(s)
}

// Headers are the request headers a capture sends: a header using {db} only when there is a
// database (db mode).
func Headers(s api.ScreensSpec, v Vars) map[string]string {
	out := map[string]string{}
	for k, tmpl := range s.Headers {
		if strings.Contains(tmpl, "{db}") && v.DB == "" {
			continue
		}
		out[k] = v.expand(tmpl)
	}
	return out
}

// PageURL is the URL a capture opens on a server at base (http://127.0.0.1:port).
func PageURL(base string, s api.ScreensSpec, t api.WorkTarget, v Vars) string {
	p := t.Path
	if t.Kind == api.ScreenStory {
		p = strings.ReplaceAll(s.StoryPath, "{story}", url.QueryEscape(t.Path))
	}
	u, err := url.Parse(base + p)
	if err != nil {
		return base + p
	}
	if len(s.Query) > 0 {
		q := u.Query()
		for _, k := range slices.Sorted(maps.Keys(s.Query)) {
			tmpl := s.Query[k]
			if strings.Contains(tmpl, "{db}") && v.DB == "" {
				continue
			}
			q.Set(k, v.expand(tmpl))
		}
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// DBName is a run's database in db mode: prefix (the machine's) plus the run id, as an identifier.
func DBName(prefix, runID string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(prefix + runID) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
