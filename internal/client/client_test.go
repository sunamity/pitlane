package client_test

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
	"github.com/sunamity/pitlane/internal/client/clienttest"
)

func TestOpsRoutable(t *testing.T) {
	// clienttest.New registers every op on a ServeMux; conflicting patterns would panic.
	f := clienttest.New()
	defer f.Close()
	seen := map[string]bool{}
	for _, op := range api.Ops {
		if seen[op.Name] {
			t.Errorf("duplicate op %s", op.Name)
		}
		seen[op.Name] = true
	}
}

func TestDoAndErrors(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Token = "secret"
	c := client.New(client.Config{Server: f.URL, Token: "secret"})
	ctx := context.Background()

	res, err := c.Submit(ctx, api.SubmitRequest{Project: "p", Scope: "s", Commit: "abc", Labels: map[string]string{"k": "v"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Job.State != api.StateQueued {
		t.Fatalf("state %s", res.Job.State)
	}
	if got := f.CallsOf("jobs.submit")[0].Auth; got != "Bearer secret" {
		t.Fatalf("auth %q", got)
	}
	// path params are substituted, query params are passed
	_, err = c.ListJobs(ctx, api.JobFilter{Project: "p", States: []string{"queued", "running"}})
	if err != nil {
		t.Fatal(err)
	}
	q := f.CallsOf("jobs.list")[0].Query
	if q["project"][0] != "p" || q["state"][0] != "queued,running" {
		t.Fatalf("query %v", q)
	}

	// api.Error decoding
	_, err = c.Job(ctx, "nope")
	if !api.IsCode(err, api.CodeNotFound) || api.AsError(err).Status != 404 {
		t.Fatalf("err %v", err)
	}
	bad := client.New(client.Config{Server: f.URL, Token: "wrong"})
	if _, err := bad.Job(ctx, res.Job.ID); !api.IsCode(err, api.CodeUnauthorized) {
		t.Fatalf("err %v", err)
	}
	// missing path param
	if err := c.Do(ctx, "jobs.get", nil, nil, nil, &api.Job{}); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("err %v", err)
	}
	// unreachable
	dead := client.New(client.Config{Server: "http://127.0.0.1:1"})
	if _, err := dead.Doctor(ctx); err == nil || !strings.Contains(err.Error(), "cannot reach") {
		t.Fatalf("err %v", err)
	}
	// 204 op
	if err := c.Do(ctx, "tokens.revoke", map[string]string{"name": "x"}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	// raw response op
	var b []byte
	if err := c.Do(ctx, "health", nil, url.Values{}, nil, &b); err != nil || string(b) != "ok" {
		t.Fatalf("health %q %v", b, err)
	}
}

func TestLogLongPoll(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	c := client.New(client.Config{Server: f.URL})
	ctx := context.Background()
	id := f.AddJob(api.Job{Project: "p"})
	go func() {
		time.Sleep(30 * time.Millisecond)
		f.Start(id, "m1")
		f.AppendLog(id, "hello\n")
	}()
	off := int64(0)
	var all []byte
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(string(all), "hello") && time.Now().Before(deadline) {
		ch, err := c.Log(ctx, id, off, 1000)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, ch.Data...)
		off += int64(len(ch.Data))
		if ch.State == api.StateRunning && ch.Machine != "m1" {
			t.Fatalf("machine %q", ch.Machine)
		}
	}
	if string(all) != "hello\n" {
		t.Fatalf("log %q", all)
	}
	f.Finish(id, api.StatePassed, clienttest.Exit(0), "")
	j, err := c.WaitFinal(ctx, id)
	if err != nil || j.State != api.StatePassed {
		t.Fatalf("%v %v", j.State, err)
	}
}

func TestEventsSSE(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Events = []api.Event{{Seq: 1, Type: api.EvJobQueued, JobID: "a"}, {Seq: 2, Type: api.EvJobFinished, JobID: "a", Data: map[string]any{"state": "passed"}}}
	c := client.New(client.Config{Server: f.URL})
	var got []int64
	err := c.Events(context.Background(), 1, nil, func(ev api.Event) error { got = append(got, ev.Seq); return nil })
	if err != nil || len(got) != 1 || got[0] != 2 {
		t.Fatalf("%v %v", got, err)
	}
}

func TestReadSSEMultiline(t *testing.T) {
	var got []string
	in := ": comment\nid: 1\ndata: a\ndata: b\n\ndata: c\n"
	_ = client.ReadSSE(strings.NewReader(in), func(d []byte) error { got = append(got, string(d)); return nil })
	if len(got) != 2 || got[0] != "a\nb" || got[1] != "c" {
		t.Fatalf("%q", got)
	}
}

func TestResolve(t *testing.T) {
	dir := t.TempDir()
	envs := map[string]string{}
	serveYAML := filepath.Join(dir, "serve.yaml")
	e := client.Env{Getenv: func(k string) string { return envs[k] }, Home: dir, ServeConfig: serveYAML}
	os.WriteFile(serveYAML, []byte("data_dir: "+dir+"\nport: 7421\n"), 0o644)

	if _, err := e.Resolve("", ""); err != client.ErrNoServer {
		t.Fatalf("want ErrNoServer, got %v", err)
	}
	// admin token fallback: data_dir and port from serve.yaml
	os.WriteFile(filepath.Join(dir, "admin.token"), []byte("adm\n"), 0o600)
	c, err := e.Resolve("", "")
	if err != nil || c.Server != "http://127.0.0.1:7421" || c.Token != "adm" || c.ServerSource != "admin-token" {
		t.Fatalf("%+v %v", c, err)
	}
	// a loopback listen address is used as is; listen IP:PORT overrides port
	for listen, want := range map[string]string{"127.0.0.2": "http://127.0.0.2:7421", "100.101.102.103:7500": "http://127.0.0.1:7500", "tailscale": "http://127.0.0.1:7421"} {
		os.WriteFile(serveYAML, []byte("data_dir: "+dir+"\nport: 7421\nlisten: "+listen+"\n"), 0o644)
		if c, _ := e.Resolve("", ""); c.Server != want {
			t.Errorf("listen %s: %s, want %s", listen, c.Server, want)
		}
	}
	os.WriteFile(serveYAML, []byte("data_dir: "+dir+"\n"), 0o644)
	// file beats admin token
	if err := client.SaveFile(e.ConfigPath(), client.FileConfig{Server: "file.example:7420", Token: "ftok"}); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(e.ConfigPath())
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	c, _ = e.Resolve("", "")
	if c.Server != "http://file.example:7420" || c.Token != "ftok" || c.ServerSource != "file" {
		t.Fatalf("%+v", c)
	}
	// env beats file
	envs["PITLANE_SERVER"] = "https://env.example/"
	c, _ = e.Resolve("", "")
	if c.Server != "https://env.example" || c.Token != "ftok" {
		t.Fatalf("%+v", c)
	}
	envs["PITLANE_TOKEN"] = "etok"
	// flags beat env
	c, _ = e.Resolve("http://flag.example", "")
	if c.Server != "http://flag.example" || c.Token != "etok" || c.TokenSource != "env" {
		t.Fatalf("%+v", c)
	}
	c, _ = e.Resolve("", "ftk")
	if c.Token != "ftk" || c.TokenSource != "flag" {
		t.Fatalf("%+v", c)
	}
}

func TestResolvePin(t *testing.T) {
	dir := t.TempDir()
	envs := map[string]string{}
	e := client.Env{Getenv: func(k string) string { return envs[k] }, Home: dir}
	const filePin, envPin, flagPin, agentPin = "sha256//file", "sha256//env", "sha256//flag", "sha256//agent"
	if err := client.SaveFile(e.ConfigPath(), client.FileConfig{Server: "https://a.example", Token: "t", ServerPin: filePin}); err != nil {
		t.Fatal(err)
	}
	check := func(what, flagServer, pin, wantServer, wantPin string) {
		t.Helper()
		c, err := e.ResolvePinned(flagServer, "", pin)
		if err != nil || c.Server != wantServer || c.Pin != wantPin {
			t.Errorf("%s: %+v %v, want %s with pin %q", what, c, err, wantServer, wantPin)
		}
	}
	check("file", "", "", "https://a.example", filePin)
	// A pin goes with the server from the same place: the file's pin never pins the env's server.
	envs["PITLANE_SERVER"] = "https://b.example"
	check("env server, no env pin", "", "", "https://b.example", "")
	envs["PITLANE_SERVER_PIN"] = envPin
	check("env", "", "", "https://b.example", envPin)
	check("flag server, env pin", "https://c.example", "", "https://c.example", envPin)
	check("flag", "https://c.example", flagPin, "https://c.example", flagPin)
	delete(envs, "PITLANE_SERVER_PIN")
	// The agent's pin for the same server (default port spelled out or not).
	os.WriteFile(e.AgentConfigPath(), []byte("server: https://b.example:443\nserver_pin: "+agentPin+"\ntoken: x\n"), 0o600)
	check("agent's server", "", "", "https://b.example", agentPin)
	check("other server than the agent's", "https://c.example", "", "https://c.example", "")
	check("plain http never takes a pin", "http://b.example:443", "", "http://b.example:443", "")
}

func TestSameServer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"https://x.example", "https://X.example:443/", true},
		{"x.example:80", "http://x.example", true},
		{"https://x.example", "http://x.example", false},
		{"https://x.example:8443", "https://x.example", false},
		{"https://x.example", "https://y.example", false},
	} {
		if got := client.SameServer(c.a, c.b); got != c.same {
			t.Errorf("SameServer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}
