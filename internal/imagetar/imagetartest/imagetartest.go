// Package imagetartest builds docker-save style tars for tests.
package imagetartest

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// Entry is an extra tar entry: a file (Body) or, with Link set, a symlink.
type Entry struct {
	Name, Link string
	Body       []byte
}

// Tar is a docker-save style tar of one image: manifest.json naming tags and a config blob,
// an OCI index naming indexName (none when ""), a legacy repositories file and a layer blob of
// pad random bytes, then extra entries. It returns the tar and the image ID (config digest).
func Tar(tags []string, indexName string, pad int, extra ...Entry) ([]byte, string) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(name string, b []byte) {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg})
		tw.Write(b)
	}
	blob := make([]byte, pad)
	rand.Read(blob)
	layer := sha256.Sum256(blob)
	cfg := []byte(`{"architecture":"amd64","os":"linux","n":"` + hex.EncodeToString(layer[:4]) + `"}`)
	cfgSum := sha256.Sum256(cfg)
	cfgHex := hex.EncodeToString(cfgSum[:])
	tw.WriteHeader(&tar.Header{Name: "blobs/", Mode: 0o755, Typeflag: tar.TypeDir})
	tw.WriteHeader(&tar.Header{Name: "blobs/sha256/", Mode: 0o755, Typeflag: tar.TypeDir})
	add("blobs/sha256/"+hex.EncodeToString(layer[:]), blob)
	add("blobs/sha256/"+cfgHex, cfg)
	m, _ := json.Marshal([]map[string]any{{"Config": "blobs/sha256/" + cfgHex, "RepoTags": tags, "Layers": []string{}}})
	add("manifest.json", m)
	if indexName != "" {
		ix, _ := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": []map[string]any{{"digest": "sha256:" + strings.Repeat("e", 64),
			"annotations": map[string]string{"io.containerd.image.name": indexName, "org.opencontainers.image.ref.name": indexName[strings.LastIndex(indexName, ":")+1:]}}}})
		add("index.json", ix)
	}
	if len(tags) > 0 {
		i := strings.LastIndex(tags[0], ":")
		r, _ := json.Marshal(map[string]map[string]string{tags[0][:i]: {tags[0][i+1:]: cfgHex}})
		add("repositories", r)
	}
	for _, e := range extra {
		if e.Link != "" {
			tw.WriteHeader(&tar.Header{Name: e.Name, Linkname: e.Link, Mode: 0o777, Typeflag: tar.TypeSymlink})
		} else {
			add(e.Name, e.Body)
		}
	}
	tw.Close()
	return buf.Bytes(), "sha256:" + cfgHex
}
