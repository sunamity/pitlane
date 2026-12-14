package api

import "testing"

func TestCompareVersions(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		cmp  int
		ok   bool
	}{
		{"v1.2.0", "v1.1.9", 1, true},
		{"v1.2.0", "v1.10.0", -1, true},
		{"v2.0.0", "v2.0.0", 0, true},
		{"v1.2.0", "v1.2.0-rc.1", 1, true},
		{"v1.2.0-rc.1", "v1.2.0-rc.2", -1, true},
		{"v1.2.0-rc.10", "v1.2.0-rc.9", 1, true},
		{"v1.2.0-rc.1", "v1.2.0-rc.1.1", -1, true},
		{"v1.2.0-1", "v1.2.0-alpha", -1, true},
		{"v1.2.0", "v1.2.0+abc123", 0, true}, // a development build of the release
		{"v1.2.1", "v1.2.0+abc123", 1, true},
		{"v1.2.0", "dev", 0, false},
		{"", "v1.2.0", 0, false},
	} {
		if cmp, ok := CompareVersions(tc.a, tc.b); cmp != tc.cmp || ok != tc.ok {
			t.Errorf("CompareVersions(%q, %q) = %d %v, want %d %v", tc.a, tc.b, cmp, ok, tc.cmp, tc.ok)
		}
	}
}
