package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"

	"github.com/sunamity/pitlane/internal/api"
)

const fingerprintFormat = "pitlane-fingerprint-v1"

type fingerprintInput struct {
	Format     string                 `json:"format"`
	Org        string                 `json:"org"`
	Project    string                 `json:"project"`
	ProjectVer int                    `json:"project_version"`
	Scope      string                 `json:"scope"`
	Tree       string                 `json:"tree"`
	Image      string                 `json:"image"`
	ImageKeys  map[string]string      `json:"image_keys,omitempty"`
	Setup      []string               `json:"setup"`
	Command    string                 `json:"command"`
	Env        map[string]string      `json:"env"`
	Services   map[string]api.Service `json:"services"`
	Caches     map[string]api.Cache   `json:"caches"`
	Requires   []string               `json:"requires"`
	Shard      int                    `json:"shard"`
	Shards     int                    `json:"shards"`
}

func CacheEnabled(p api.Project, scope string) bool {
	c := p.Spec.Scopes[scope].Cache
	return c == nil || *c
}

func Fingerprint(p api.Project, scope, tree string, spec api.JobSpec, shard, shards int) string {
	if tree == "" || !CacheEnabled(p, scope) {
		return ""
	}
	in := fingerprintInput{
		Format:     fingerprintFormat,
		Org:        orgOf(p),
		Project:    p.Name,
		ProjectVer: p.Version,
		Scope:      scope,
		Tree:       tree,
		Image:      spec.Image,
		Setup:      spec.Setup,
		Command:    spec.Command,
		Env:        spec.Env,
		Services:   spec.Services,
		Caches:     spec.Caches,
		Requires:   slices.Sorted(slices.Values(spec.Requires)),
		Shard:      shard,
		Shards:     shards,
	}
	if spec.ImageBuild != nil {
		in.ImageKeys = spec.ImageBuild.Keys
	}
	b, err := json.Marshal(in)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
