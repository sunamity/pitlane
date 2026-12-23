package jsonschema

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

type inner struct {
	A int `json:"a"`
}

type sample struct {
	Name    string            `json:"name"`
	Opt     string            `json:"opt,omitempty"`
	Ptr     *int              `json:"ptr"`
	When    time.Time         `json:"when"`
	Bytes   []byte            `json:"bytes,omitempty"`
	Labels  map[string]string `json:"labels"`
	Items   []inner           `json:"items"`
	Any     any               `json:"any,omitempty"`
	Skip    string            `json:"-"`
	private int
	F       float64
	inner
}

func TestFor(t *testing.T) {
	s := For(sample{})
	b, _ := json.Marshal(s)
	var got struct {
		Type       string                    `json:"type"`
		Properties map[string]map[string]any `json:"properties"`
		Required   []string                  `json:"required"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Type != "object" {
		t.Fatalf("type %q", got.Type)
	}
	want := map[string]string{"name": "string", "opt": "string", "ptr": "integer", "when": "string",
		"bytes": "string", "labels": "object", "items": "array", "F": "number", "a": "integer"}
	for k, typ := range want {
		if got.Properties[k]["type"] != typ {
			t.Errorf("%s: type %v want %s", k, got.Properties[k]["type"], typ)
		}
	}
	if _, ok := got.Properties["any"]; !ok {
		t.Error("any missing")
	}
	if _, ok := got.Properties["Skip"]; ok {
		t.Error("json:\"-\" field present")
	}
	if got.Properties["when"]["format"] != "date-time" {
		t.Error("time.Time not date-time")
	}
	req := map[string]bool{}
	for _, r := range got.Required {
		req[r] = true
	}
	for _, r := range []string{"name", "when", "labels", "items", "F", "a"} {
		if !req[r] {
			t.Errorf("%s should be required", r)
		}
	}
	for _, r := range []string{"opt", "ptr", "bytes", "any"} {
		if req[r] {
			t.Errorf("%s should be optional", r)
		}
	}
	items := got.Properties["items"]["items"].(map[string]any)
	if items["type"] != "object" {
		t.Errorf("items elem %v", items)
	}
}

func TestNilAndEmpty(t *testing.T) {
	b, _ := json.Marshal(For(nil))
	if string(b) != `{"properties":{},"required":[],"type":"object"}` {
		t.Fatal(string(b))
	}
	b, _ = json.Marshal(For(struct{}{}))
	if string(b) != `{"properties":{},"required":[],"type":"object"}` {
		t.Fatal(string(b))
	}
}

func TestAllOpsInputs(t *testing.T) {
	for _, op := range api.Ops {
		s := Input(op)
		if s["type"] != "object" {
			t.Errorf("%s: not an object", op.Name)
		}
		if _, err := json.Marshal(s); err != nil {
			t.Errorf("%s: %v", op.Name, err)
		}
		// params and body fields must not collide
		if op.In != nil {
			body := For(op.In)["properties"].(map[string]Schema)
			for _, p := range op.Query {
				if _, dup := body[p.Name]; dup {
					t.Errorf("%s: param %s collides with a body field", op.Name, p.Name)
				}
			}
		}
	}
	// A query param the op refuses without is required too.
	if req := Input(mustOp(t, "issues.unblock"))["required"].([]string); !slices.Equal(req, []string{"key", "issue"}) {
		t.Fatalf("issues.unblock required %v", req)
	}
	for _, op := range api.Ops {
		for _, name := range op.Required {
			if !slices.ContainsFunc(op.Query, func(p api.Param) bool { return p.Name == name }) {
				t.Errorf("%s: required %s is not one of its params", op.Name, name)
			}
		}
	}
	s := Input(mustOp(t, "jobs.cancel"))
	props := s["properties"].(map[string]Schema)
	if _, ok := props["id"]; !ok {
		t.Fatal("jobs.cancel lacks id")
	}
	if _, ok := props["reason"]; !ok {
		t.Fatal("jobs.cancel lacks reason")
	}
	if req := s["required"].([]string); len(req) != 1 || req[0] != "id" {
		t.Fatalf("required %v", req)
	}
	b, _ := json.Marshal(Document("test"))
	if !json.Valid(b) || len(b) < 1000 {
		t.Fatal("document")
	}
}

func mustOp(t *testing.T, name string) api.Op {
	op, ok := api.OpByName(name)
	if !ok {
		t.Fatal(name)
	}
	return op
}
