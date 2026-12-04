// Package jsonschema generates JSON Schemas from Go types by reflection, for the MCP tool list and
// `pitlane schema`. It covers what the wire contract uses: structs (json tags, omitempty), maps,
// slices, pointers, time.Time, []byte, basic types and types that describe themselves (Describer).
package jsonschema

import (
	"reflect"
	"strings"
	"time"
)

// Schema is a JSON Schema object (a map so it marshals with only the keys set).
type Schema = map[string]any

var timeType = reflect.TypeOf(time.Time{})

// Describer is a type that gives its own schema, e.g. one with a custom JSON form.
type Describer interface{ JSONSchema() map[string]any }

var describerType = reflect.TypeOf((*Describer)(nil)).Elem()

// For returns the schema of v's type; nil v gives an empty object schema.
func For(v any) Schema {
	if v == nil {
		return Object(nil, nil)
	}
	return of(reflect.TypeOf(v), map[reflect.Type]bool{})
}

// Object builds an object schema; required is never null.
func Object(props map[string]Schema, required []string) Schema {
	if props == nil {
		props = map[string]Schema{}
	}
	if required == nil {
		required = []string{}
	}
	return Schema{"type": "object", "properties": props, "required": required}
}

func of(t reflect.Type, seen map[reflect.Type]bool) Schema {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == timeType {
		return Schema{"type": "string", "format": "date-time"}
	}
	if t.Implements(describerType) {
		return reflect.Zero(t).Interface().(Describer).JSONSchema()
	}
	switch t.Kind() {
	case reflect.Bool:
		return Schema{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return Schema{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return Schema{"type": "number"}
	case reflect.String:
		return Schema{"type": "string"}
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return Schema{"type": "string", "contentEncoding": "base64"}
		}
		return Schema{"type": "array", "items": of(t.Elem(), seen)}
	case reflect.Map:
		return Schema{"type": "object", "additionalProperties": of(t.Elem(), seen)}
	case reflect.Interface:
		return Schema{}
	case reflect.Struct:
		if seen[t] { // recursive type: stop
			return Schema{"type": "object"}
		}
		seen[t] = true
		defer delete(seen, t)
		props := map[string]Schema{}
		var req []string
		addFields(t, props, &req, seen)
		return Object(props, req)
	}
	return Schema{}
}

func addFields(t reflect.Type, props map[string]Schema, req *[]string, seen map[reflect.Type]bool) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if !f.IsExported() && !(f.Anonymous && name == "") {
			continue
		}
		if name == "-" && opts == "" {
			continue
		}
		if f.Anonymous && name == "" {
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				addFields(ft, props, req, seen)
				continue
			}
			if !f.IsExported() {
				continue
			}
		}
		if name == "" {
			name = f.Name
		}
		props[name] = of(f.Type, seen)
		optional := strings.Contains(","+opts+",", ",omitempty,") || strings.Contains(","+opts+",", ",omitzero,") ||
			f.Type.Kind() == reflect.Pointer
		if !optional {
			*req = append(*req, name)
		}
	}
}
