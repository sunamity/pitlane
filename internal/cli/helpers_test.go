package cli

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/client"
	"github.com/sunamity/pitlane/internal/client/clienttest"
)

// syncBuf is a goroutine-safe buffer (hooks and the follower write concurrently).
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type testApp struct {
	*App
	out, errb *syncBuf
	home      string
	env       map[string]string
	mu        sync.Mutex
	system    [][]string
	pulls     []string // EnsureImage refs
	pullsAt   []int    // len(system) at each EnsureImage call, to check the order
	pullErr   error    // what EnsureImage returns
	// ImageAccess: the image is present unless imageMissing; then registryErr is the server's
	// (or registry's) answer. imageHosts records the hosts it was asked.
	imageMissing bool
	registryErr  error
	imageHosts   []string
}

func (ta *testApp) commands() []string {
	ta.mu.Lock()
	defer ta.mu.Unlock()
	var s []string
	for _, c := range ta.system {
		s = append(s, strings.Join(c, " "))
	}
	return s
}

// newTestApp wires an App to a fake server, a temp HOME and recorded host commands.
func newTestApp(t *testing.T, f *clienttest.Fake) *testApp {
	t.Helper()
	ta := &testApp{out: &syncBuf{}, errb: &syncBuf{}, home: t.TempDir(), env: map[string]string{}}
	if f != nil {
		ta.env["PITLANE_SERVER"] = f.URL
		ta.env["PITLANE_TOKEN"] = "test-token"
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"AUTHOR", "COMMITTER"} {
		t.Setenv("GIT_"+k+"_NAME", "tester")
		t.Setenv("GIT_"+k+"_EMAIL", "tester@example.invalid")
	}
	// A serve.yaml whose data_dir holds no admin token: never the host's real server.
	noServer := filepath.Join(ta.home, "serve.yaml")
	if err := os.WriteFile(noServer, []byte("data_dir: "+filepath.Join(ta.home, "no-server")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ta.App = &App{
		Stdin: strings.NewReader(""), Stdout: ta.out, Stderr: ta.errb,
		Env:        client.Env{Getenv: func(k string) string { return ta.env[k] }, Home: ta.home, ServeConfig: noServer},
		Getwd:      func() (string, error) { return ta.home, nil },
		Executable: func() (string, error) { return "/opt/pit lane/pitlane", nil },
		GOOS:       "linux", UID: 1000,
		Hostname: func() (string, error) { return "box.example.invalid", nil },
		System: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			ta.mu.Lock()
			ta.system = append(ta.system, append([]string{name}, args...))
			ta.mu.Unlock()
			if name == "sysctl" {
				return []byte("17179869184\n"), nil
			}
			return nil, nil
		},
		LookPath:      func(string) (string, error) { return "", exec.ErrNotFound },
		SystemUnitDir: t.TempDir(), DockerSockets: []string{"/nonexistent/docker.sock"},
		EnsureImage: func(ctx context.Context, host, server, pin, ref string) (string, error) {
			ta.mu.Lock()
			ta.pulls = append(ta.pulls, ref)
			ta.pullsAt = append(ta.pullsAt, len(ta.system))
			err := ta.pullErr
			ta.mu.Unlock()
			return "loaded", err
		},
		ImageAccess: func(ctx context.Context, host, server, pin, ref string) (string, error) {
			ta.mu.Lock()
			defer ta.mu.Unlock()
			ta.imageHosts = append(ta.imageHosts, host)
			if ta.imageMissing {
				return "not loaded yet; the server serves it", ta.registryErr
			}
			return "present", nil
		},
		RaceInterval: 20 * time.Millisecond, QueuedPoll: 20 * time.Millisecond, RunningPoll: 200 * time.Millisecond,
		RetryDelay: 10 * time.Millisecond, RetryMax: 3,
		ServerMain: func(context.Context, []string) error { return nil },
		AgentMain:  func(context.Context, []string) error { return nil },
		HelperMain: func(context.Context, []string) error { return nil },
	}
	return ta
}

func (ta *testApp) run(args ...string) int { return ta.Run(context.Background(), args) }

// waitFor polls cond for up to 5s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func hasJob(f *clienttest.Fake, id string) func() bool {
	return func() bool { return len(f.CallsOf("jobs.submit")) > 0 && f.Get(id).ID == id }
}
