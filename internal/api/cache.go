package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Cache is a named volume mounted at Path. In a spec it is written as just the path
// (`deps: /root/.cache/deps`), or as {path, per_job} for a per-job one.
//
// A shared cache (the default) is the project's volume of that name on the machine: every job of
// the project mounts the same one, concurrently, and it is kept across jobs (until
// volume_retention), so it must only hold data that can be re-created: package and build caches,
// downloaded runtimes. A per-job cache (PerJob) is a fresh, empty volume for each job, removed
// with the job: e.g. a service's data directory, which two concurrent jobs must not share.
//
// A shared cache may name a synced subdirectory (Sync, relative to Path): the files under it are
// copied between machines through the server (architecture §4, Caches). They must be
// content-addressed: a name is never rewritten with other contents, and new names only appear.
type Cache struct {
	Path   string `json:"path" yaml:"path"`
	PerJob bool   `json:"per_job,omitempty" yaml:"per_job,omitempty"`
	Sync   string `json:"sync,omitempty" yaml:"sync,omitempty"`
}

// ReservedPaths are the directories a cache may not be at or under: the kernel's filesystems and
// the agent's own mounts in the job container (git mirror, inputs, outputs).
var ReservedPaths = []string{"/proc", "/sys", "/dev", "/git", "/in", "/pitlane"}

// ReservedMounts are paths a cache may not be at, though it may be under them: the checkout is
// mounted at /workspace, and a cache inside it (node_modules, .turbo) is a common, safe choice.
var ReservedMounts = []string{"/workspace"}

// cacheObject is Cache's object form, without its methods.
type cacheObject Cache

// JSONSchema describes both forms (see internal/jsonschema).
func (Cache) JSONSchema() map[string]any {
	return map[string]any{"oneOf": []any{
		map[string]any{"type": "string", "description": "absolute path; a shared cache"},
		map[string]any{"type": "object", "required": []string{"path"}, "additionalProperties": false,
			"properties": map[string]any{"path": map[string]any{"type": "string"}, "per_job": map[string]any{"type": "boolean"},
				"sync": map[string]any{"type": "string", "description": "subdirectory of path whose files are synced between machines through the server (content-addressed files only)"}}},
	}}
}

// MarshalJSON writes a shared cache as its path, as before per-job caches existed, so frozen
// specs and their hashes stay as they were.
func (c Cache) MarshalJSON() ([]byte, error) {
	if !c.PerJob && c.Sync == "" {
		return json.Marshal(c.Path)
	}
	return json.Marshal(cacheObject(c))
}

func (c *Cache) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		*c = Cache{}
		return json.Unmarshal(b, &c.Path)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var o cacheObject
	if err := dec.Decode(&o); err != nil {
		return fmt.Errorf("cache: %w", err)
	}
	*c = Cache(o)
	return nil
}

func (c Cache) MarshalYAML() (any, error) {
	if !c.PerJob && c.Sync == "" {
		return c.Path, nil
	}
	return cacheObject(c), nil
}

func (c *Cache) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*c = Cache{}
		return n.Decode(&c.Path)
	}
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: a cache is a path or {path, per_job, sync}", n.Line)
	}
	for i := 0; i+1 < len(n.Content); i += 2 { // node.Decode does not honour KnownFields
		if k := n.Content[i].Value; k != "path" && k != "per_job" && k != "sync" {
			return fmt.Errorf("line %d: field %s not found in a cache (path, per_job, sync)", n.Content[i].Line, k)
		}
	}
	var o cacheObject
	if err := n.Decode(&o); err != nil {
		return err
	}
	*c = Cache(o)
	return nil
}

var (
	cacheSegRE   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._+=@,-]{0,127}$`)
	cacheSyncRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	maxCacheName = 240
)

// MaxCacheDepth is how many path segments a synced entry's name may have (turbo's are flat;
// content stores like sccache nest two levels).
const MaxCacheDepth = 4

// ValidCacheSync reports whether s is usable as Cache.Sync: one to three plain directory names.
func ValidCacheSync(s string) bool {
	parts := strings.Split(s, "/")
	if len(parts) > 3 {
		return false
	}
	for _, p := range parts {
		if !cacheSyncRE.MatchString(p) || p == "." || p == ".." {
			return false
		}
	}
	return true
}

// ValidCacheEntryName reports whether s is a safe name of a synced entry: a relative path of at
// most MaxCacheDepth segments of plain characters, none hidden, none "." or "..", no empty ones,
// no backslash. The server and the agents check every name they get from the other side.
func ValidCacheEntryName(s string) bool {
	if s == "" || len(s) > maxCacheName {
		return false
	}
	parts := strings.Split(s, "/")
	if len(parts) > MaxCacheDepth {
		return false
	}
	for _, p := range parts {
		if !cacheSegRE.MatchString(p) {
			return false
		}
	}
	return true
}

// CacheEntry is one file of a synced cache: its name below the synced directory and its size.
type CacheEntry struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// CacheListing is machine.cache_list: the entries the server holds of one project cache.
type CacheListing struct {
	Entries []CacheEntry `json:"entries"`
}

// CachePutResult is machine.cache_put: Created is false when the server already had the entry
// (an upload is then a no-op).
type CachePutResult struct {
	Created bool `json:"created"`
}

// CacheSummary is one project cache in caches.list.
type CacheSummary struct {
	Project  string    `json:"project"`
	Cache    string    `json:"cache"`
	Entries  int       `json:"entries"`
	Bytes    int64     `json:"bytes"`
	LastUsed time.Time `json:"last_used"`
}
