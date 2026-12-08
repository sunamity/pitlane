package store

import (
	"encoding/base64"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
)

// A cursor round-trips; a short, long, mistyped, out-of-range or undecodable one is bad_request
// with a next step, never the start of the list.
func TestParseIssueCursor(t *testing.T) {
	c := IssueCursor{Status: 2, Priority: 4, Updated: 1700000000000, Project: "web-app", Number: 12}
	if got, err := ParseIssueCursor(c.String()); err != nil || got != c {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for _, bad := range []string{
		"", "not-a-cursor", "!!!", enc(`[]`), enc(`[1]`), enc(`[1,2,3,"web-app"]`), enc(`[1,2,3,"web-app",12,0]`),
		enc(`{"status":1}`), enc(`[1,2,3,"web-app","12"]`), enc(`["1",2,3,"web-app",12]`), enc(`[1,2,3,"web-app",null]`),
		enc(`[null,2,3,"web-app",12]`), enc(`[1,2,3,"",12]`), enc(`[1,2,3,"web-app",0]`), enc(`[99,2,3,"web-app",12]`),
		enc(`[1,99,3,"web-app",12]`), enc(`[1,2,-3,"web-app",12]`), enc(`[1.5,2,3,"web-app",12]`),
	} {
		_, err := ParseIssueCursor(bad)
		if e := api.AsError(err); err == nil || e.Code != api.CodeBadRequest || e.Next == "" {
			t.Errorf("cursor %q: %v", bad, err)
		}
	}
}
