package imagetar_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sunamity/pitlane/internal/imagetar"
	"github.com/sunamity/pitlane/internal/imagetar/imagetartest"
)

const tag = "pitlane.local/default/app:" + "0123456789abcdef0123456789abcdef"

func TestCheck(t *testing.T) {
	good, id := imagetartest.Tar([]string{tag}, tag, 100)
	info, err := imagetar.Check(bytes.NewReader(good), tag, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Matches(id) || !info.Matches("sha256:"+strings.Repeat("e", 64)) || info.Matches("sha256:nope") || info.Size < 100 {
		t.Fatalf("info: %+v (want %s)", info, id)
	}
	if _, err := imagetar.Check(bytes.NewReader(good), tag, 50); err == nil || !strings.Contains(err.Error(), "larger than 50 bytes") {
		t.Fatalf("size guard: %v", err)
	}
	for name, tc := range map[string]struct {
		tar  []byte
		want string
	}{
		"not a tar": {[]byte("garbage, far from a 512-byte header"), "not a tar"},
		"other tag": {first(imagetartest.Tar([]string{"alpine:latest"}, "", 1)), "exactly one image tagged"},
		"two tags":  {first(imagetartest.Tar([]string{tag, "alpine:latest"}, "", 1)), "exactly one image tagged"},
		"index":     {first(imagetartest.Tar([]string{tag}, "docker.io/library/alpine:latest", 1)), "index.json names"},
		// The bypass: a symlinked directory, then a manifest.json below it that docker would
		// read through the link while a checker reading names would not.
		"below a symlink": {first(imagetartest.Tar([]string{tag}, "", 1,
			imagetartest.Entry{Name: "d", Link: "."}, imagetartest.Entry{Name: "d/manifest.json", Body: []byte(`[{"RepoTags":["alpine:latest"]}]`)})), "below the symlink"},
		"escaping link":  {first(imagetartest.Tar([]string{tag}, "", 1, imagetartest.Entry{Name: "x", Link: "../../etc/passwd"})), "points outside"},
		"absolute link":  {first(imagetartest.Tar([]string{tag}, "", 1, imagetartest.Entry{Name: "x", Link: "/etc/passwd"})), "points outside"},
		"duplicate name": {first(imagetartest.Tar([]string{tag}, "", 1, imagetartest.Entry{Name: "manifest.json", Body: []byte(`[]`)})), "appears twice"},
		"dotdot":         {first(imagetartest.Tar([]string{tag}, "", 1, imagetartest.Entry{Name: "../x", Body: []byte("x")})), "clean relative path"},
	} {
		if _, err := imagetar.Check(bytes.NewReader(tc.tar), tag, 0); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", name, tc.want, err)
		}
	}
	// A legacy docker-save symlink to a sibling layer stays inside the tar: fine.
	legacy := first(imagetartest.Tar([]string{tag}, "", 1, imagetartest.Entry{Name: "aa/layer.tar", Body: []byte("l")},
		imagetartest.Entry{Name: "bb/layer.tar", Link: "../aa/layer.tar"}))
	if _, err := imagetar.Check(bytes.NewReader(legacy), tag, 0); err != nil {
		t.Errorf("a sibling symlink: %v", err)
	}
}

func first(b []byte, _ string) []byte { return b }

// Without a tag (a release's base image tar), any one image passes, whatever its names.
func TestCheckAnyName(t *testing.T) {
	b, id := imagetartest.Tar([]string{"pitlane-base:v1.2.3"}, "docker.io/library/pitlane-base:v1.2.3", 10)
	info, err := imagetar.Check(bytes.NewReader(b), "", 0)
	if err != nil || !info.Matches(id) {
		t.Fatalf("%+v %v", info, err)
	}
	two, _ := imagetartest.Tar([]string{"a:1", "b:2"}, "", 10)
	if _, err := imagetar.Check(bytes.NewReader(two), "", 0); err != nil {
		t.Fatalf("one image with two tags: %v", err)
	}
}

// buildx writes the fully qualified name into the OCI index: docker.io/library/x:1 is x:1.
func TestCheckQualifiedIndexName(t *testing.T) {
	b, _ := imagetartest.Tar([]string{"pitlane-base:v1"}, "docker.io/library/pitlane-base:v1", 10)
	if _, err := imagetar.Check(bytes.NewReader(b), "pitlane-base:v1", 0); err != nil {
		t.Fatal(err)
	}
	other, _ := imagetartest.Tar([]string{"pitlane-base:v1"}, "docker.io/library/alpine:v1", 10)
	if _, err := imagetar.Check(bytes.NewReader(other), "pitlane-base:v1", 0); err == nil {
		t.Fatal("another name in the index passed")
	}
}
