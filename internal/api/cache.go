package api

import (
	"bytes"
	"encoding/json"
	"fmt"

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
type Cache struct {
	Path   string `json:"path" yaml:"path"`
	PerJob bool   `json:"per_job,omitempty" yaml:"per_job,omitempty"`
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
			"properties": map[string]any{"path": map[string]any{"type": "string"}, "per_job": map[string]any{"type": "boolean"}}},
	}}
}

// MarshalJSON writes a shared cache as its path, as before per-job caches existed, so frozen
// specs and their hashes stay as they were.
func (c Cache) MarshalJSON() ([]byte, error) {
	if !c.PerJob {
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
	if !c.PerJob {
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
		return fmt.Errorf("line %d: a cache is a path or {path, per_job}", n.Line)
	}
	for i := 0; i+1 < len(n.Content); i += 2 { // node.Decode does not honour KnownFields
		if k := n.Content[i].Value; k != "path" && k != "per_job" {
			return fmt.Errorf("line %d: field %s not found in a cache (path, per_job)", n.Content[i].Line, k)
		}
	}
	var o cacheObject
	if err := n.Decode(&o); err != nil {
		return err
	}
	*c = Cache(o)
	return nil
}
