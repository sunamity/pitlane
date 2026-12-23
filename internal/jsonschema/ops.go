package jsonschema

import (
	"slices"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
)

// IsPathParam reports whether a param of op is a path parameter.
func IsPathParam(op api.Op, name string) bool { return strings.Contains(op.Path, "{"+name+"}") }

// Input is the flat argument schema of an op: its path and query params plus the fields of its JSON
// body (Op.In). Path params are required; body fields follow their json tags.
func Input(op api.Op) Schema {
	props := map[string]Schema{}
	var req []string
	if op.In != nil {
		body := For(op.In)
		for k, v := range body["properties"].(map[string]Schema) {
			props[k] = v
		}
		req = append(req, body["required"].([]string)...)
	}
	for _, p := range op.Query {
		props[p.Name] = Schema{"type": p.Type, "description": p.Doc}
		if IsPathParam(op, p.Name) || slices.Contains(op.Required, p.Name) {
			req = append(req, p.Name)
		}
	}
	return Object(props, req)
}

// Output is the schema of an op's JSON result (nil for none or raw bytes).
func Output(op api.Op) Schema {
	if op.Out == nil {
		return nil
	}
	return For(op.Out)
}

// Document is what `pitlane schema` prints: every operation, the event types and the error codes.
func Document(version string) map[string]any {
	ops := make([]map[string]any, 0, len(api.Ops))
	for _, op := range api.Ops {
		params := []map[string]any{}
		for _, p := range op.Query {
			in := "query"
			if IsPathParam(op, p.Name) {
				in = "path"
			}
			param := map[string]any{"name": p.Name, "type": p.Type, "doc": p.Doc, "in": in}
			if in == "query" && slices.Contains(op.Required, p.Name) {
				param["required"] = true
			}
			params = append(params, param)
		}
		body := op.Body
		if body == "" {
			body = "json"
		}
		d := map[string]any{
			"name": op.Name, "method": op.Method, "path": op.Path, "scope": op.Scope, "summary": op.Summary,
			"body": body, "mcp": op.MCP, "params": params,
		}
		if op.People {
			d["people"] = true // a person's web session only, never a bearer token
		}
		if op.MCP {
			d["mcp_tool"] = strings.ReplaceAll(op.Name, ".", "_")
		}
		if op.In != nil {
			d["input"] = For(op.In)
		}
		if out := Output(op); out != nil {
			d["output"] = out
		}
		ops = append(ops, d)
	}
	codes := make([]map[string]any, 0, len(api.ErrorCodes))
	for _, c := range api.ErrorCodes {
		codes = append(codes, map[string]any{"code": c, "status": api.StatusOf(c)})
	}
	return map[string]any{
		"version":     version,
		"operations":  ops,
		"event_types": api.EventTypes,
		"event":       For(api.Event{}),
		"error":       For(api.Error{}),
		"error_codes": codes,
		"job_states":  []string{api.StateQueued, api.StateRunning, api.StatePassed, api.StateFailed, api.StateCancelled, api.StateWithdrawn, api.StateLost, api.StateError},
	}
}
