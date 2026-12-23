package ubicloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/cloud"
)

// fakeAPI is the slice of Ubicloud's API the connector uses, in memory, checked against the
// request shapes of openapi.yml (additionalProperties: false on every body).
type fakeAPI struct {
	t  *testing.T
	mu sync.Mutex

	vms       map[string]map[string]any // by name
	firewalls map[string]map[string]any
	subnets   map[string]map[string]any
	versions  map[string][]map[string]any // image name -> versions; absent: no image
	serial    map[string]string           // vm id -> console output
	pending   int                         // serial-log reads still answered "created", without output
	n         int
	calls     []string
	onCreate  func(vm map[string]any)
	failVMDel bool // a VM's DELETE answers 500
}

func newFake(t *testing.T) (*fakeAPI, *httptest.Server) {
	f := &fakeAPI{t: t, vms: map[string]map[string]any{}, firewalls: map[string]map[string]any{}, subnets: map[string]map[string]any{},
		versions: map[string][]map[string]any{}, serial: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeAPI) id(prefix string) string {
	f.n++
	return fmt.Sprintf("%s%024d", prefix, f.n)
}

func (f *fakeAPI) byRef(ref string) (string, map[string]any) {
	for name, v := range f.vms {
		if name == ref || v["id"] == ref {
			return name, v
		}
	}
	return "", nil
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"error":{"code":401,"type":"InvalidCredentials","message":"There was an error logging in"}}`)
		return
	}
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	var body map[string]any
	if r.Body != nil {
		json.NewDecoder(r.Body).Decode(&body)
	}
	allowed := func(keys ...string) {
		for k := range body {
			found := false
			for _, a := range keys {
				found = found || k == a
			}
			if !found {
				f.t.Errorf("%s %s: field %q is not in the API", r.Method, r.URL.Path, k)
			}
		}
	}
	out := func(v any) { json.NewEncoder(w).Encode(v) }
	notFound := func() {
		w.WriteHeader(404)
		fmt.Fprint(w, `{"error":{"code":404,"type":"ResourceNotFound","message":"Sorry, we couldn’t find the resource you’re looking for."}}`)
	}
	const base = "/project/pj1/location/eu-central-h1"
	p, ok := strings.CutPrefix(r.URL.Path, base)
	if !ok {
		notFound()
		return
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case parts[0] == "firewall" && len(parts) == 2 && r.Method == "GET":
		if fw, ok := f.firewalls[parts[1]]; ok {
			out(fw)
		} else {
			notFound()
		}
	case parts[0] == "firewall" && len(parts) == 2 && r.Method == "POST":
		allowed("description")
		fw := map[string]any{"id": f.id("fw"), "name": parts[1], "firewall_rules": []any{}, "location": "eu-central-h1", "description": body["description"]}
		f.firewalls[parts[1]] = fw
		out(fw)
	case parts[0] == "private-subnet" && len(parts) == 2 && r.Method == "GET":
		if ps, ok := f.subnets[parts[1]]; ok {
			out(ps)
		} else {
			notFound()
		}
	case (parts[0] == "private-subnet" || parts[0] == "firewall") && len(parts) == 2 && r.Method == "DELETE":
		m := f.subnets
		if parts[0] == "firewall" {
			m = f.firewalls
		}
		if _, ok := m[parts[1]]; !ok {
			notFound()
			return
		}
		delete(m, parts[1])
		w.WriteHeader(http.StatusNoContent)
	case parts[0] == "private-subnet" && len(parts) == 2 && r.Method == "POST":
		allowed("firewall_id", "ipv4_range")
		ps := map[string]any{"id": f.id("ps"), "name": parts[1], "firewall_id": body["firewall_id"], "firewalls": []any{}}
		for _, fw := range f.firewalls {
			if fw["id"] == body["firewall_id"] {
				ps["firewalls"] = []any{fw}
			}
		}
		f.subnets[parts[1]] = ps
		out(ps)
	case parts[0] == "vm" && len(parts) == 1 && r.Method == "GET":
		items := []any{}
		for _, v := range f.vms {
			items = append(items, v)
		}
		out(map[string]any{"items": items, "count": len(items)})
	case parts[0] == "vm" && len(parts) == 2 && r.Method == "POST":
		allowed("boot_image", "init_script", "enable_ip4", "private_subnet_id", "public_key", "size", "storage_size", "gpu", "unix_user")
		if _, taken := f.vms[parts[1]]; taken {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"code":400,"type":"InvalidRequest","message":"name taken"}}`)
			return
		}
		if s, _ := body["init_script"].(string); len(s) > MaxScript {
			w.WriteHeader(400)
			return
		}
		v := map[string]any{"id": f.id("vm"), "name": parts[1], "state": "creating", "size": body["size"], "boot_image": body["boot_image"],
			"init_script": body["init_script"], "private_subnet_id": body["private_subnet_id"], "public_key": body["public_key"]}
		f.vms[parts[1]] = v
		if f.onCreate != nil {
			f.onCreate(v)
		}
		out(v)
	case parts[0] == "vm" && len(parts) == 2 && r.Method == "GET":
		if _, v := f.byRef(parts[1]); v != nil {
			out(v)
		} else {
			notFound()
		}
	case parts[0] == "vm" && len(parts) == 2 && r.Method == "DELETE":
		if f.failVMDel {
			w.WriteHeader(500)
			return
		}
		if name, v := f.byRef(parts[1]); v != nil {
			delete(f.vms, name)
			w.WriteHeader(204)
		} else {
			notFound()
		}
	case parts[0] == "vm" && len(parts) == 3 && parts[2] == "stop":
		if _, v := f.byRef(parts[1]); v != nil {
			v["state"] = "stopped"
			out(v)
		} else {
			notFound()
		}
	case parts[0] == "vm" && len(parts) == 3 && parts[2] == "serial-log":
		_, v := f.byRef(parts[1])
		if v == nil {
			notFound()
			return
		}
		if f.pending > 0 {
			f.pending--
			out(map[string]any{"status": "created", "output": nil})
			return
		}
		s := f.serial[v["id"].(string)]
		out(map[string]any{"status": "succeeded", "output": s, "timestamp": time.Now()})
	case parts[0] == "machine-image" && len(parts) == 3 && parts[2] == "version" && r.Method == "GET":
		vs, ok := f.versions[parts[1]]
		if !ok {
			notFound()
			return
		}
		out(map[string]any{"items": vs, "count": len(vs)})
	case parts[0] == "machine-image" && (len(parts) == 2 || len(parts) == 4) && r.Method == "POST":
		name := parts[1]
		if len(parts) == 2 {
			allowed("vm", "version", "destroy_source")
			if _, ok := f.versions[name]; ok {
				w.WriteHeader(400)
				return
			}
			f.versions[name] = []map[string]any{}
		} else {
			allowed("vm", "destroy_source")
			body["version"] = parts[3]
		}
		vmName, v := f.byRef(body["vm"].(string))
		if v == nil || v["state"] != "stopped" {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"code":400,"type":"InvalidRequest","message":"VM must be stopped"}}`)
			return
		}
		if body["destroy_source"] == true {
			delete(f.vms, vmName)
		}
		f.versions[name] = append(f.versions[name], map[string]any{"id": f.id("mv"), "version": body["version"], "state": "ready", "latest": true,
			"archive_size_mib": 6144})
		out(map[string]any{"id": f.id("m1"), "name": name})
	case parts[0] == "machine-image" && len(parts) == 4 && parts[2] == "version" && r.Method == "DELETE":
		vs := f.versions[parts[1]]
		i := slices.IndexFunc(vs, func(v map[string]any) bool { return v["version"] == parts[3] })
		if i < 0 {
			notFound()
			return
		}
		f.versions[parts[1]] = slices.Delete(vs, i, i+1)
		w.WriteHeader(204)
	default:
		f.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		notFound()
	}
}

func conn(t *testing.T, srv *httptest.Server) *Conn {
	p, err := New(cloud.Config{Provider: api.CloudProvider{Name: "ubi", Kind: Kind,
		Ubicloud: &api.UbicloudConfig{ProjectID: "pj1", APIURL: srv.URL}}, Credential: "tok", Prefix: "pitlane-abc123-", HTTP: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	c := p.(*Conn)
	c.Poll = time.Millisecond
	return c
}

func TestWorkerLifecycle(t *testing.T) {
	f, srv := newFake(t)
	c := conn(t, srv)
	ctx := context.Background()
	w, err := c.Provision(ctx, cloud.WorkerSpec{Name: "pitlane-abc123-wone", Size: "standard-4", Script: "#!/bin/sh\necho hi\n"})
	if err != nil {
		t.Fatal(err)
	}
	if w.State != cloud.StateStarting || w.Name != "pitlane-abc123-wone" {
		t.Fatalf("worker: %+v", w)
	}
	// The VM went into the workers' subnet, whose firewall has no rules.
	v := f.vms["pitlane-abc123-wone"]
	ps := f.subnets["pitlane-abc123-net"]
	fw := f.firewalls["pitlane-abc123-closed"]
	if ps == nil || fw == nil || v["private_subnet_id"] != ps["id"] || ps["firewall_id"] != fw["id"] {
		t.Fatalf("network: vm %v subnet %v firewall %v", v, ps, fw)
	}
	if v["boot_image"] != DefaultBootImage || !strings.HasPrefix(v["public_key"].(string), "ssh-ed25519 ") {
		t.Fatalf("vm: %v", v)
	}
	// A second worker reuses the network.
	if _, err := c.Provision(ctx, cloud.WorkerSpec{Name: "pitlane-abc123-wtwo", Size: "standard-2", Image: "pitlane-worker@v1.0.0", Script: "x"}); err != nil {
		t.Fatal(err)
	}
	if f.vms["pitlane-abc123-wtwo"]["boot_image"] != "pitlane-worker@v1.0.0" || len(f.subnets) != 1 {
		t.Fatalf("second: %v", f.vms["pitlane-abc123-wtwo"])
	}
	// List: only this server's prefix.
	f.vms["someone-else"] = map[string]any{"id": "vmx", "name": "someone-else", "state": "running"}
	ws, err := c.List(ctx)
	if err != nil || len(ws) != 2 {
		t.Fatalf("list: %+v %v", ws, err)
	}
	f.vms["pitlane-abc123-wone"]["state"] = "running"
	st, err := c.Status(ctx, w.ID)
	if err != nil || st.State != cloud.StateRunning {
		t.Fatalf("status: %+v %v", st, err)
	}
	if err := c.Destroy(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.Destroy(ctx, w.ID); err != nil {
		t.Fatalf("destroying a gone worker: %v", err)
	}
	if st, err := c.Status(ctx, w.ID); err != nil || st.State != cloud.StateGone {
		t.Fatalf("status of a deleted worker: %+v %v", st, err)
	}
	// A connector that finds the subnet uses it only with the closed firewall, still without rules.
	fw["firewall_rules"] = []any{map[string]any{"cidr": "0.0.0.0/0"}}
	if _, err := conn(t, srv).Provision(ctx, cloud.WorkerSpec{Name: "pitlane-abc123-wopen", Size: "standard-2", Script: "x"}); err == nil ||
		!strings.Contains(err.Error(), "without rules") {
		t.Fatalf("a subnet whose firewall has rules was used: %v", err)
	}
	// An answer without the rules is not one without rules.
	delete(fw, "firewall_rules")
	if _, err := conn(t, srv).Provision(ctx, cloud.WorkerSpec{Name: "pitlane-abc123-wnone", Size: "standard-2", Script: "x"}); err == nil ||
		!strings.Contains(err.Error(), "without rules") {
		t.Fatalf("a subnet whose firewall rules were not listed was used: %v", err)
	}
	fw["firewall_rules"] = []any{}
	if _, err := conn(t, srv).Provision(ctx, cloud.WorkerSpec{Name: "pitlane-abc123-wok", Size: "standard-2", Script: "x"}); err != nil {
		t.Fatalf("the closed subnet found again: %v", err)
	}
	// Too long a script, and a name without the prefix, are refused before any request.
	if _, err := c.Provision(ctx, cloud.WorkerSpec{Name: "pitlane-abc123-w3", Size: "standard-2", Script: strings.Repeat("x", 2001)}); err == nil {
		t.Fatal("2001-byte script accepted")
	}
	if _, err := c.Provision(ctx, cloud.WorkerSpec{Name: "other-w3", Size: "standard-2"}); err == nil {
		t.Fatal("name without the prefix accepted")
	}
}

func TestBadToken(t *testing.T) {
	_, srv := newFake(t)
	c := conn(t, srv)
	c.token = "wrong"
	_, err := c.List(context.Background())
	var e *Error
	if !errors.As(err, &e) || e.Status != 401 || !strings.Contains(err.Error(), "InvalidCredentials") {
		t.Fatalf("bad token: %v", err)
	}
}

func TestBake(t *testing.T) {
	f, srv := newFake(t)
	c := conn(t, srv)
	ctx := context.Background()
	if img, err := c.Image(ctx, "v1.2.3"); err != nil || img != "" {
		t.Fatalf("no image yet: %q %v", img, err)
	}
	// The bake VM prints its marker and keeps running: the connector stops it, then captures it.
	// The traced script names both markers; only a marker on a line of its own counts.
	f.onCreate = func(v map[string]any) {
		if !strings.Contains(v["init_script"].(string), cloud.BakeDone) {
			t.Errorf("bake VM without the bake script")
		}
		v["state"] = "running"
		f.serial[v["id"].(string)] = "+ trap 'echo " + cloud.BakeFailed + "' EXIT\r\n... docker load ...\r\n" + cloud.BakeDone + "\r\n"
	}
	script := cloud.BakeScript("https://p.example.com", "", "v1.2.3")
	var ids []string
	started := func(id string) { ids = append(ids, id) }
	img, err := c.Bake(ctx, "pitlane-abc123-bake-1", "v1.2.3", script, started)
	if err != nil || img != "pitlane-worker@v1.2.3" {
		t.Fatalf("bake: %q %v", img, err)
	}
	// The VM's id is reported as soon as it is made: the server records it.
	if len(ids) != 1 || !strings.HasPrefix(ids[0], "vm") || c.BakeSize() != "standard-2" {
		t.Fatalf("started: %v, size %s", ids, c.BakeSize())
	}
	if len(f.vms) != 0 {
		t.Fatalf("bake VM left behind: %v", f.vms)
	}
	if got, _ := c.Image(ctx, "v1.2.3"); got != img {
		t.Fatalf("image after the bake: %q", got)
	}
	// The next release adds a version to the same image.
	if img, err := c.Bake(ctx, "pitlane-abc123-bake-2", "v1.2.4", script, started); err != nil || img != "pitlane-worker@v1.2.4" || len(f.versions["pitlane-worker"]) != 2 {
		t.Fatalf("second bake: %q %v %v", img, err, f.versions)
	}
	// A failing script: the error carries the lines before the marker, not cloud-init's noise
	// after it, and the VM is deleted.
	f.onCreate = func(v map[string]any) {
		v["state"] = "running"
		f.serial[v["id"].(string)] = "+ curl ...\r\ncurl: (22) 404\r\n" + cloud.BakeFailed + "\r\n[\x1b[0;1;31mFAILED\x1b[0m] Failed to start cloud-final.service\r\n"
	}
	_, err = c.Bake(ctx, "pitlane-abc123-bake-3", "v1.2.5", script, started)
	if err == nil || !strings.HasSuffix(err.Error(), "+ curl ...\ncurl: (22) 404") || errors.Is(err, cloud.ErrCleanup) {
		t.Fatalf("failed bake: %v", err)
	}
	if len(f.vms) != 0 {
		t.Fatalf("failed bake VM left behind: %v", f.vms)
	}
	// Its delete fails too: reported, not dropped, for the server to retry.
	f.failVMDel = true
	_, err = c.Bake(ctx, "pitlane-abc123-bake-4", "v1.2.5", script, started)
	if !errors.Is(err, cloud.ErrCleanup) || !strings.Contains(err.Error(), "pitlane-abc123-bake-4") || len(f.vms) != 1 {
		t.Fatalf("failed delete after a failed bake: %v (%d VMs)", err, len(f.vms))
	}
	f.failVMDel = false
	clear(f.vms)
	// A name the server did not make is refused before anything is made.
	if _, err := c.Bake(ctx, "pitlane-abc123-w1", "v1.2.5", script, started); !errors.Is(err, cloud.ErrRefused) || len(f.vms) != 0 {
		t.Fatalf("bake under a worker's name: %v", err)
	}
	// A script that powers off without a marker the console shows: the stopped VM counts.
	f.onCreate = func(v map[string]any) { v["state"] = "stopped" }
	if img, err := c.Bake(ctx, "pitlane-abc123-bake-5", "v1.2.6", script, started); err != nil || img != "pitlane-worker@v1.2.6" {
		t.Fatalf("bake by poweroff: %q %v", img, err)
	}
}

// A prepared disk boots from the release image, is captured only when the server says yes,
// gets a machine image of its own per key, and its versions are listed and deleted.
func TestBakeWarm(t *testing.T) {
	f, srv := newFake(t)
	c := conn(t, srv)
	ctx := context.Background()
	var from string
	marker := cloud.BakeDone
	f.onCreate = func(v map[string]any) {
		from, _ = v["boot_image"].(string)
		v["state"] = "stopped"
		f.serial[v["id"].(string)] = "+ cleanup ...\r\n" + marker + "\r\n"
	}
	key := cloud.WarmKey("default", "demo")
	if vs, err := c.WarmImages(ctx, key); err != nil || len(vs) != 0 {
		t.Fatalf("none yet: %v %v", vs, err)
	}
	b := cloud.WarmBake{Name: "pitlane-abc123-bake-1", From: "pitlane-worker@v1.2.3", Script: "x", Key: key, Version: "v1.2.3-1",
		Started: func(string) {}, Capture: func(context.Context) error { return errors.New("the job did not pass") }}
	if _, err := c.BakeWarm(ctx, b); err == nil || !strings.Contains(err.Error(), "did not pass") || len(f.vms) != 0 {
		t.Fatalf("refused capture: %v, %d VMs left", err, len(f.vms))
	}
	if from != "pitlane-worker@v1.2.3" {
		t.Fatalf("booted from %q", from)
	}
	// A VM that stopped without its script's end marker is not captured: it may not be clean.
	marker = "+ poweroff"
	captures := 0
	b.Capture = func(context.Context) error { captures++; return nil }
	if _, err := c.BakeWarm(ctx, b); err == nil || !strings.Contains(err.Error(), "end marker") || captures != 0 || len(f.vms) != 0 {
		t.Fatalf("no marker: %v, %d captures, %d VMs left", err, captures, len(f.vms))
	}
	if vs, _ := c.WarmImages(ctx, key); len(vs) != 0 {
		t.Fatalf("captured without the marker: %+v", vs)
	}
	// The console is fetched in the background: reads answered "created" are retried, and a
	// marker sharing its line with a login prompt still counts.
	marker = "pitlane-abc123-bake-1 login: " + cloud.BakeDone
	f.pending = 3
	ref, err := c.BakeWarm(ctx, b)
	if err != nil || ref != "pitlane-worker-"+key+"@v1.2.3-1" || len(f.vms) != 0 {
		t.Fatalf("bake: %q %v", ref, err)
	}
	vs, err := c.WarmImages(ctx, key)
	if err != nil || len(vs) != 1 || vs[0].Ref != ref || !vs[0].Ready || vs[0].MiB != 6144 {
		t.Fatalf("versions: %+v %v", vs, err)
	}
	if err := c.DeleteWarm(ctx, key, "v1.2.3-1"); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteWarm(ctx, key, "v1.2.3-1"); err != nil { // gone is no error
		t.Fatal(err)
	}
	if vs, _ := c.WarmImages(ctx, key); len(vs) != 0 {
		t.Fatalf("after delete: %+v", vs)
	}
	// Without a capture check, its release image or a bake name, nothing is made.
	for _, bad := range []cloud.WarmBake{{Name: b.Name, From: b.From, Key: key, Version: "v"}, {Name: b.Name, Key: key, Version: "v", Capture: b.Capture},
		{Name: "pitlane-abc123-w1", From: b.From, Key: key, Version: "v", Capture: b.Capture}} {
		if _, err := c.BakeWarm(ctx, bad); !errors.Is(err, cloud.ErrRefused) || len(f.vms) != 0 {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
}

// Tidy deletes the workers' subnet and firewall, and a later worker makes them again.
func TestTidy(t *testing.T) {
	f, srv := newFake(t)
	c := conn(t, srv)
	ctx := context.Background()
	if gone, err := c.Tidy(ctx); err != nil || len(gone) != 0 {
		t.Fatalf("nothing to tidy: %v %v", gone, err)
	}
	if _, err := c.Provision(ctx, cloud.WorkerSpec{Name: "pitlane-abc123-w1", Size: "standard-2", Script: "x"}); err != nil {
		t.Fatal(err)
	}
	gone, err := c.Tidy(ctx)
	if err != nil || len(gone) != 2 || len(f.subnets)+len(f.firewalls) != 0 {
		t.Fatalf("tidy: %v %v (%v %v)", gone, err, f.subnets, f.firewalls)
	}
	if _, err := c.Provision(ctx, cloud.WorkerSpec{Name: "pitlane-abc123-w2", Size: "standard-2", Script: "x"}); err != nil || len(f.subnets) != 1 {
		t.Fatalf("network after tidy: %v %v", err, f.subnets)
	}
}

func TestSizes(t *testing.T) {
	s := Sizes()
	if s[2].Name != "standard-8" || s[2].CPUs != 8 || s[2].Mem != 30*gib || s[2].CostPerHour < 0.25 || s[2].CostPerHour > 0.26 {
		t.Fatalf("standard-8: %+v", s[2])
	}
}

func TestCheckAPIURL(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://api.ubicloud.com": true, "http://127.0.0.1:8080": true, "http://localhost:1": true,
		"http://api.ubicloud.com": false, "http://10.0.0.1": false, "ftp://x": false, "nope": false,
		"https://user:pw@api.ubicloud.com": false,
	} {
		if err := checkAPIURL(raw); (err == nil) != ok {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

type failingTransport struct{ err error }

func (f failingTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

// A transport error that quotes the token (a proxy's answer, say) reaches no log or status with it.
func TestTransportErrorScrubbed(t *testing.T) {
	const token = "ubicloud-secret-token-1234"
	p, err := New(cloud.Config{Provider: api.CloudProvider{Name: "ubi", Kind: Kind, Ubicloud: &api.UbicloudConfig{ProjectID: "pj1"}},
		Credential: token, Prefix: "pitlane-abc123-",
		HTTP: &http.Client{Transport: failingTransport{errors.New("proxy refused Authorization: Bearer " + token)}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.List(context.Background())
	if err == nil || strings.Contains(err.Error(), token) {
		t.Fatalf("error: %v", err)
	}
}

// A VM being deleted is still there, and billed: deleting, not gone.
func TestDeletingIsNotGone(t *testing.T) {
	for state, want := range map[string]string{"deleting": cloud.StateDeleting, "destroying": cloud.StateDeleting, "destroyed": cloud.StateGone} {
		if got := (vm{State: state}).worker().State; got != want {
			t.Errorf("%s: %s, want %s", state, got, want)
		}
	}
}
