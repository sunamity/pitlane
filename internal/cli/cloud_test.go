package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client/clienttest"
)

// The token comes from stdin, lands on the named provider only, and the rest of the config is
// sent back unchanged.
func TestCloudCredential(t *testing.T) {
	f := clienttest.New()
	t.Cleanup(f.Close)
	cfg := api.CloudConfig{Enabled: true, Providers: []api.CloudProvider{
		{Name: "a", Kind: "ubicloud", CredentialSet: true, Ubicloud: &api.UbicloudConfig{ProjectID: "pj1"}},
		{Name: "b", Kind: "ubicloud", Ubicloud: &api.UbicloudConfig{ProjectID: "pj2"}},
	}}
	f.Canned["cloud.config_get"] = cfg
	f.Canned["cloud.config_put"] = cfg
	ta := newTestApp(t, f)
	ta.Stdin = strings.NewReader("pat-secret\n")
	if code := ta.run("cloud", "credential", "b"); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.errb)
	}
	if strings.Contains(ta.out.String()+ta.errb.String(), "pat-secret") {
		t.Fatal("token printed")
	}
	puts := f.CallsOf("cloud.config_put")
	if len(puts) != 1 {
		t.Fatalf("puts: %d", len(puts))
	}
	var got api.CloudConfig
	if err := json.Unmarshal(puts[0].Body, &got); err != nil {
		t.Fatal(err)
	}
	if !got.Enabled || got.Providers[0].Credential != "" || got.Providers[1].Credential != "pat-secret" || got.Providers[1].Ubicloud.ProjectID != "pj2" {
		t.Fatalf("put: %+v", got)
	}

	ta = newTestApp(t, f)
	if code := ta.run("cloud", "credential", "b"); code == 0 {
		t.Fatal("empty stdin accepted")
	}
	ta = newTestApp(t, f)
	ta.Stdin = strings.NewReader("x\n")
	if code := ta.run("cloud", "credential", "nope"); code == 0 || !strings.Contains(ta.errb.String(), "no provider") {
		t.Fatalf("unknown provider: %d %s", code, ta.errb)
	}
}

// cloud warm build|delete PROVIDER PROJECT call their own ops with both; status shows a failed
// build and a failed listing each as an error of its own.
func TestCloudWarm(t *testing.T) {
	f := clienttest.New()
	t.Cleanup(f.Close)
	st := api.CloudStatus{Providers: []api.ProviderStatus{{Name: "u", Kind: "ubicloud", Warm: []api.WarmDisk{
		{Project: "web", Versions: []api.WarmDiskVersion{}, Build: "build of abc failed x", BuildError: "its job j1 ended failed", ListError: "list timed out"}}}}}
	f.Canned["cloud.warm_build"], f.Canned["cloud.warm_delete"], f.Canned["cloud.status"] = st, st, st
	for _, c := range []struct{ cmd, op, out string }{
		{"build", "cloud.warm_build", "building the prepared disk of web on u"},
		{"delete", "cloud.warm_delete", "deleted the prepared disk of web on u"},
	} {
		ta := newTestApp(t, f)
		if code := ta.run("cloud", "warm", c.cmd, "u", "web"); code != 0 || !strings.Contains(ta.out.String(), c.out) {
			t.Fatalf("%s: exit %d: %s %s", c.cmd, code, ta.out, ta.errb)
		}
		calls := f.CallsOf(c.op)
		var got api.CloudWarmRequest
		if len(calls) != 1 || json.Unmarshal(calls[0].Body, &got) != nil || got != (api.CloudWarmRequest{Provider: "u", Project: "web"}) {
			t.Fatalf("%s: calls %+v", c.cmd, calls)
		}
	}
	for _, args := range [][]string{{"warm"}, {"warm", "nope", "u", "web"}, {"warm", "build", "u"}} {
		if code := newTestApp(t, f).run(append([]string{"cloud"}, args...)...); code != ExitUsage {
			t.Fatalf("%v: exit %d", args, code)
		}
	}
	ta := newTestApp(t, f)
	ta.run("cloud")
	if e := ta.errb.String(); !strings.Contains(e, "prepared disk of web: build of abc failed x: its job j1 ended failed") ||
		!strings.Contains(e, "prepared disk of web: listing: list timed out") {
		t.Fatalf("status errors: %s", e)
	}
	// warm_boot off (the default) says why a ready disk is not booted from; on, nothing.
	if o := ta.out.String(); !strings.Contains(o, "warm_boot off: new workers boot from the release image, not a prepared disk") {
		t.Fatalf("status with warm_boot off: %s", o)
	}
	st.Providers[0].WarmBoot = true
	f.Canned["cloud.status"] = st
	ta = newTestApp(t, f)
	ta.run("cloud")
	if o := ta.out.String(); strings.Contains(o, "warm_boot") {
		t.Fatalf("status with warm_boot on: %s", o)
	}
}
