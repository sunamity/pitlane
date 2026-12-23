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
