package api

import "testing"

func TestWithAgentLabels(t *testing.T) {
	env := map[string]string{"PITLANE_AGENT": "coder", "PITLANE_SESSION": "s-1", "PITLANE_MODEL": ""}
	getenv := func(k string) string { return env[k] }
	given := map[string]string{"agent": "explicit", "pr": "7"}
	got := WithAgentLabels(given, getenv)
	if len(got) != 3 || got["agent"] != "explicit" || got["session"] != "s-1" || got["pr"] != "7" {
		t.Fatalf("labels %v", got)
	}
	if len(given) != 2 {
		t.Fatalf("the given labels were modified: %v", given)
	}
	if got := WithAgentLabels(nil, func(string) string { return "" }); got != nil {
		t.Fatalf("nothing set: %v", got)
	}
}
