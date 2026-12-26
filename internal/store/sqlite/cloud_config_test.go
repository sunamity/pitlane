package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
)

// A stored cloud config is read by the keys this server knows: one with keys a newer release
// added (warm_boot, to a server rolled back from it) loads, and one without warm_boot (stored
// before it) loads with it off.
func TestCloudConfigStoredKeys(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s, err := Open(ctx, Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, tc := range []struct {
		name, body string
		warmBoot   bool
	}{
		{"stored before warm_boot", `{"enabled":true,"providers":[{"name":"u","kind":"ubicloud","idle_timeout":"4m"}]}`, false},
		{"warm_boot on", `{"enabled":true,"providers":[{"name":"u","kind":"ubicloud","idle_timeout":"4m","warm_boot":true}]}`, true},
		{"a key from a newer release", `{"enabled":true,"providers":[{"name":"u","kind":"ubicloud","idle_timeout":"4m","not_yet_known":{"x":1}}],"also_new":2}`, false},
	} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO cloud_config (org, body) VALUES (?, ?) ON CONFLICT (org) DO UPDATE SET body = excluded.body`, api.DefaultOrg, tc.body); err != nil {
			t.Fatal(err)
		}
		c, err := s.CloudConfig(ctx, api.DefaultOrg)
		if err != nil || !c.Enabled || len(c.Providers) != 1 || c.Providers[0].IdleTimeout != "4m" || c.Providers[0].WarmBoot != tc.warmBoot {
			t.Fatalf("%s: %+v, %v", tc.name, c, err)
		}
	}
}
