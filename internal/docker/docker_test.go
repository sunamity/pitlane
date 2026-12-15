package docker

import (
	"bytes"
	"context"
	"errors"
	"github.com/sunamity/pitlane/internal/testutil/dockertest"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestDemuxKeepsOrderAndSplitsStreams(t *testing.T) {
	var in bytes.Buffer
	in.Write(Frame(StreamStdout, []byte("out1\n")))
	in.Write(Frame(StreamStderr, []byte("err1\n")))
	in.Write(Frame(StreamStdout, []byte("")))
	in.Write(Frame(StreamStdout, bytes.Repeat([]byte("x"), 70000))) // larger than the copy buffer
	in.Write(Frame(StreamStderr, []byte("err2")))

	var both bytes.Buffer
	if err := Demux(bytes.NewReader(in.Bytes()), &both, &both); err != nil {
		t.Fatal(err)
	}
	want := "out1\nerr1\n" + strings.Repeat("x", 70000) + "err2"
	if both.String() != want {
		t.Fatalf("combined stream mismatch (len %d, want %d)", both.Len(), len(want))
	}

	var out, errb bytes.Buffer
	// One byte per Read exercises partial headers and payloads.
	if err := Demux(iotest.OneByteReader(bytes.NewReader(in.Bytes())), &out, &errb); err != nil {
		t.Fatal(err)
	}
	if errb.String() != "err1\nerr2" || !strings.HasPrefix(out.String(), "out1\nxxx") || out.Len() != 5+70000 {
		t.Fatalf("split: stdout %d bytes, stderr %q", out.Len(), errb.String())
	}

	// nil writers drop a stream.
	out.Reset()
	if err := Demux(bytes.NewReader(in.Bytes()), nil, &out); err != nil || out.String() != "err1\nerr2" {
		t.Fatalf("nil stdout: %q %v", out.String(), err)
	}
}

func TestDemuxErrors(t *testing.T) {
	f := Frame(StreamStdout, []byte("hello"))
	if err := Demux(bytes.NewReader(f[:5]), io.Discard, io.Discard); err == nil {
		t.Fatal("truncated header: want error")
	}
	if err := Demux(bytes.NewReader(f[:10]), io.Discard, io.Discard); err == nil {
		t.Fatal("truncated payload: want error")
	}
	bad := append([]byte(nil), f...)
	bad[0] = 7
	if err := Demux(bytes.NewReader(bad), io.Discard, io.Discard); err == nil {
		t.Fatal("bad stream id: want error")
	}
	if err := Demux(bytes.NewReader(nil), io.Discard, io.Discard); err != nil {
		t.Fatalf("empty stream: %v", err)
	}
}

func TestDemuxRawStream(t *testing.T) {
	var out bytes.Buffer
	if err := Demux(&rawStream{io.NopCloser(strings.NewReader("tty bytes"))}, &out, nil); err != nil || out.String() != "tty bytes" {
		t.Fatalf("raw: %q %v", out.String(), err)
	}
}

func TestSplitRef(t *testing.T) {
	for _, c := range []struct{ ref, name, tag string }{
		{"alpine", "alpine", "latest"},
		{"alpine:3.20", "alpine", "3.20"},
		{"registry.example:5000/team/img", "registry.example:5000/team/img", "latest"},
		{"registry.example:5000/team/img:v1", "registry.example:5000/team/img", "v1"},
		{"img@sha256:abc", "img", "sha256:abc"},
	} {
		n, tg := SplitRef(c.ref)
		if n != c.name || tg != c.tag {
			t.Errorf("SplitRef(%q) = %q, %q; want %q, %q", c.ref, n, tg, c.name, c.tag)
		}
	}
}

func TestGoArchAndAuthErrors(t *testing.T) {
	if GoArch("x86_64") != "amd64" || GoArch("aarch64") != "arm64" {
		t.Fatal("GoArch mapping")
	}
	if !IsAuthError(&Error{500, "pull access denied for x, repository does not exist or may require 'docker login'"}) {
		t.Fatal("denied pull should count as an auth error")
	}
	if IsAuthError(&Error{500, "manifest unknown"}) || IsAuthError(nil) {
		t.Fatal("not an auth error")
	}
}

// DistributionInspect asks the daemon's distribution endpoint, which pulls nothing.
func TestDistributionInspectRequest(t *testing.T) {
	f := &fakeDaemon{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	c, err := New("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.DistributionInspect(context.Background(), "ghcr.io/example-org/base:v1"); err != nil {
		t.Fatal(err)
	}
	if r := f.requests(); len(r) != 1 || r[0] != "GET /distribution/ghcr.io/example-org/base:v1/json?" {
		t.Fatalf("requests %q", r)
	}
}

// ImageRefs lists a repository's tags newest first, as Docker or Podman spells them, and no
// other repository's.
func TestImageRefs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/json" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `[
			{"RepoTags": ["pitlane-base:1.0.0"], "Created": 100},
			{"RepoTags": ["other/pitlane-base:9", "pitlane-base-x:1", "alpine:3"], "Created": 400},
			{"RepoTags": ["localhost/pitlane-base:1.2.0"], "Created": 300},
			{"RepoTags": null, "Created": 500},
			{"RepoTags": ["pitlane-base:1.1.0", "pitlane-base:latest"], "Created": 200}]`)
	}))
	defer srv.Close()
	c, err := New("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	refs, err := c.ImageRefs(context.Background(), "pitlane-base")
	want := []string{"localhost/pitlane-base:1.2.0", "pitlane-base:1.1.0", "pitlane-base:latest", "pitlane-base:1.0.0"}
	if err != nil || !slices.Equal(refs, want) {
		t.Fatalf("refs %q %v, want %q", refs, err, want)
	}
}

// testClient returns a client for the local daemon or skips.
func testClient(t *testing.T) *Client {
	t.Helper()
	c, err := New(dockertest.Host(t))
	if err != nil {
		t.Skipf("no Docker: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Ping(ctx); err != nil {
		t.Skipf("no Docker: %v", err)
	}
	return c
}

// TestPullFallback checks that a refused anonymous pull goes on to the docker CLI (whose stored
// credentials would apply). With a repository that exists nowhere, the CLI fails as well.
func TestPullFallback(t *testing.T) {
	c := testClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ref := "pitlane-test-no-such-repo-" + dockertest.Suffix() + "/none:never"
	var progress bytes.Buffer
	_, err := c.EnsureImage(ctx, ref, &progress)
	if err == nil {
		t.Fatal("pull of a missing image succeeded")
	}
	if dockerCLI() == "" {
		if !strings.Contains(err.Error(), "no docker CLI") {
			t.Fatalf("without a CLI: %v", err)
		}
		return
	}
	if !strings.Contains(progress.String(), "retrying with") || !strings.Contains(err.Error(), "docker pull "+ref) {
		t.Fatalf("fallback not taken: err %v; progress %q", err, progress.String())
	}
}

// A repository that exists nowhere is refused like a private one, and nothing is pulled.
func TestDistributionInspect(t *testing.T) {
	c := testClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ref := "pitlane-test-no-such-repo-" + dockertest.Suffix() + "/none:never"
	err := c.DistributionInspect(ctx, ref)
	if err == nil {
		t.Fatal("the registry served a repository that does not exist")
	}
	t.Logf("registry answer: %v (auth error: %v)", err, IsAuthError(err))
	if ok, _ := c.ImageExists(ctx, ref); ok {
		t.Fatal("DistributionInspect pulled the image")
	}
}

func TestDockerLifecycle(t *testing.T) {
	c := testClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	labels := map[string]string{"dev.pitlane.test": "1", LabelAgent: "docker-test-" + dockertest.Suffix(),
		LabelInstall: "test"}
	sel, err := Select(labels)
	if err != nil {
		t.Fatal(err)
	}
	cleanup := func() {
		cs, _ := c.ContainerList(context.Background(), sel)
		for _, x := range cs {
			c.ContainerRemove(context.Background(), sel, x.ID)
		}
		ns, _ := c.NetworkList(context.Background(), sel)
		for _, x := range ns {
			c.NetworkRemove(context.Background(), sel, x.ID)
		}
		vs, _ := c.VolumeList(context.Background(), sel)
		for _, x := range vs {
			c.VolumeRemove(context.Background(), sel, x.Name)
		}
	}
	t.Cleanup(cleanup)

	const img = "alpine:3.20"
	if _, err := c.EnsureImage(ctx, img, nil); err != nil {
		t.Fatal(err)
	}
	info, err := c.Info(ctx)
	if err != nil || info.Architecture == "" {
		t.Fatalf("info: %+v %v", info, err)
	}

	vol := "pitlane-test-vol-" + labels["dev.pitlane.agent"]
	if err := c.VolumeCreate(ctx, vol, labels); err != nil {
		t.Fatal(err)
	}
	if err := c.VolumeCreate(ctx, vol, labels); err != nil { // idempotent
		t.Fatalf("second create: %v", err)
	}
	netID, err := c.NetworkCreate(ctx, "pitlane-test-net-"+labels["dev.pitlane.agent"], labels)
	if err != nil {
		t.Fatal(err)
	}

	init := true
	id, err := c.ContainerCreate(ctx, "", ContainerConfig{
		Image:      img,
		Entrypoint: []string{},
		Cmd:        []string{"sh", "-c", "echo one; echo two >&2; echo three; echo data > /v/f; exit 7"},
		Labels:     labels,
		HostConfig: HostConfig{
			Mounts:      []Mount{{Type: "volume", Source: vol, Target: "/v"}},
			NetworkMode: "pitlane-test-net-" + labels["dev.pitlane.agent"],
			Init:        &init,
			Memory:      64 << 20,
			NanoCPUs:    5e8,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ContainerStart(ctx, id); err != nil {
		t.Fatal(err)
	}
	code, err := c.ContainerWait(ctx, id)
	if err != nil || code != 7 {
		t.Fatalf("wait: %d %v", code, err)
	}
	rc, err := c.ContainerLogs(ctx, id, true)
	if err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if err := Demux(rc, &out, &errb); err != nil {
		t.Fatal(err)
	}
	rc.Close()
	if out.String() != "one\nthree\n" || errb.String() != "two\n" {
		t.Fatalf("logs: stdout %q stderr %q", out.String(), errb.String())
	}

	cs, err := c.ContainerList(ctx, sel)
	if err != nil || len(cs) != 1 || cs[0].ID != id {
		t.Fatalf("list: %+v %v", cs, err)
	}
	if err := c.ContainerKill(ctx, id, "KILL"); err != nil { // exited: not an error
		t.Fatalf("kill exited: %v", err)
	}
	// Another install of the same agent name owns nothing here.
	other := sel.With(LabelInstall, "other")
	if err := c.ContainerRemove(ctx, other, id); !errors.Is(err, ErrNotOwned) {
		t.Fatalf("remove with another install's selector: %v", err)
	}
	if err := c.VolumeRemove(ctx, other, vol); !errors.Is(err, ErrNotOwned) {
		t.Fatalf("volume remove with another install's selector: %v", err)
	}
	if err := c.ContainerRemove(ctx, sel, id); err != nil {
		t.Fatal(err)
	}
	if err := c.ContainerRemove(ctx, sel, id); err != nil { // gone: not an error
		t.Fatalf("remove twice: %v", err)
	}
	if err := c.NetworkRemove(ctx, sel, netID); err != nil {
		t.Fatal(err)
	}
	if vs, _ := c.VolumeList(ctx, sel); len(vs) != 1 {
		t.Fatalf("volumes: %+v", vs)
	}
	if err := c.VolumeRemove(ctx, sel, vol); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ImageInspect(ctx, "pitlane-test-no-such-image:never"); !IsNotFound(err) {
		t.Fatalf("missing image: %v", err)
	}
	cleanup()
	cs, _ = c.ContainerList(ctx, sel)
	ns, _ := c.NetworkList(ctx, sel)
	vs, _ := c.VolumeList(ctx, sel)
	if len(cs)+len(ns)+len(vs) != 0 {
		t.Fatalf("leftovers: %d containers, %d networks, %d volumes", len(cs), len(ns), len(vs))
	}
}

func TestDockerExecAndLogTail(t *testing.T) {
	c := testClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	labels := map[string]string{"dev.pitlane.test": "1", LabelAgent: "docker-exec-" + dockertest.Suffix(),
		LabelInstall: "test"}
	sel, err := Select(labels)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cs, _ := c.ContainerList(context.Background(), sel)
		for _, x := range cs {
			c.ContainerRemove(context.Background(), sel, x.ID)
		}
	})
	const img = "alpine:3.20"
	if _, err := c.EnsureImage(ctx, img, nil); err != nil {
		t.Fatal(err)
	}
	id, err := c.ContainerCreate(ctx, "", ContainerConfig{
		Image: img, Entrypoint: []string{}, Labels: labels,
		Cmd: []string{"sh", "-c", "for i in $(seq 1 100); do echo line$i; done; exec sleep 300"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ContainerStart(ctx, id); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		cmd  []string
		code int
	}{{[]string{"true"}, 0}, {[]string{"sh", "-c", "sleep 0.3; exit 3"}, 3}} {
		if code, err := c.ContainerExec(ctx, sel, id, tc.cmd, nil); err != nil || code != tc.code {
			t.Errorf("exec %v: %d %v, want %d", tc.cmd, code, err, tc.code)
		}
	}
	// With a writer, its stdout and stderr come back too (the two streams' relative order is not
	// guaranteed).
	var execOut bytes.Buffer
	if code, err := c.ContainerExec(ctx, sel, id, []string{"sh", "-c", "echo to-out; echo to-err >&2; exit 4"}, &execOut); err != nil || code != 4 ||
		!strings.Contains(execOut.String(), "to-out\n") || !strings.Contains(execOut.String(), "to-err\n") || execOut.Len() != len("to-out\nto-err\n") {
		t.Errorf("exec with output: %d %v %q", code, err, execOut.String())
	}
	// A missing program fails at start (an error from the daemon), never as a success.
	if code, err := c.ContainerExec(ctx, sel, id, []string{"/no/such/program"}, nil); err == nil && code == 0 {
		t.Error("exec of a missing program succeeded")
	}
	// A deadline ends the wait for a long exec.
	short, scancel := context.WithTimeout(ctx, 300*time.Millisecond)
	if _, err := c.ContainerExec(short, sel, id, []string{"sleep", "30"}, nil); err == nil {
		t.Error("exec past its deadline returned no error")
	}
	scancel()
	if _, err := c.ContainerExec(ctx, sel.With(LabelInstall, "other"), id, []string{"true"}, nil); !errors.Is(err, ErrNotOwned) {
		t.Errorf("exec in a container of another install: %v", err)
	}

	var out bytes.Buffer
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(out.String(), "line100"); {
		if time.Now().After(deadline) {
			t.Fatalf("log tail: %q", out.String())
		}
		out.Reset()
		rc, err := c.ContainerLogTail(ctx, id, 3)
		if err != nil {
			t.Fatal(err)
		}
		Demux(rc, &out, &out)
		rc.Close()
	}
	if out.String() != "line98\nline99\nline100\n" {
		t.Errorf("tail 3: %q", out.String())
	}
}
