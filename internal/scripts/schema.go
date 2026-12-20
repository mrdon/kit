package scripts

// A small, strict JSON Schema: the subset a script may declare for its
// arguments and its result. A schema using anything outside the subset
// is refused when the script is saved, so "validated against the schema"
// never quietly means "validated against the part we understood".

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

// maxSchemaDepth bounds nesting, of a schema and of a value checked
// against one.
const maxSchemaDepth = 12

var schemaKeywords = map[string]bool{
	"type": true, "description": true, "title": true, "properties": true, "required": true,
	"additionalProperties": true, "items": true, "enum": true,
	"minimum": true, "maximum": true, "minLength": true, "maxLength": true,
	"minItems": true, "maxItems": true,
}

var schemaTypes = []string{"string", "number", "integer", "boolean", "object", "array", "null"}

// ParseSchema checks a schema and returns it in canonical form. An empty
// schema means "an object with no properties": no arguments at all.
func ParseSchema(raw json.RawMessage, what string) (json.RawMessage, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return json.RawMessage(`{"properties":{},"type":"object"}`), nil
	}
	if len(raw) > MaxSchemaBytes {
		return nil, fmt.Errorf("%s is %d bytes; the most is %d", what, len(raw), MaxSchemaBytes)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%s must be a JSON Schema object: %w", what, err)
	}
	if t, _ := m["type"].(string); t != "object" {
		return nil, fmt.Errorf(`%s must have "type": "object" at the top`, what)
	}
	if err := checkSchema(m, what, 0); err != nil {
		return nil, err
	}
	// Marshalling a map sorts its keys: one spelling per schema.
	out, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("encoding %s: %w", what, err)
	}
	return out, nil
}

func checkSchema(m map[string]any, at string, depth int) error {
	if depth > maxSchemaDepth {
		return fmt.Errorf("%s is nested too deeply", at)
	}
	for k := range m {
		if !schemaKeywords[k] {
			return fmt.Errorf("%s uses %q, which is not supported (supported: type, description, properties, required, "+
				"additionalProperties, items, enum, minimum, maximum, minLength, maxLength, minItems, maxItems)", at, k)
		}
	}
	t, ok := m["type"].(string)
	if !ok || !slices.Contains(schemaTypes, t) {
		return fmt.Errorf(`%s needs a "type" that is one of %s`, at, strings.Join(schemaTypes, ", "))
	}
	if v, has := m["additionalProperties"]; has {
		if _, isBool := v.(bool); !isBool {
			return fmt.Errorf("%s: additionalProperties must be true or false", at)
		}
	}
	if v, has := m["required"]; has {
		list, ok := v.([]any)
		if !ok {
			return fmt.Errorf("%s: required must be a list of names", at)
		}
		props, _ := m["properties"].(map[string]any)
		open, _ := m["additionalProperties"].(bool)
		for _, r := range list {
			name, ok := r.(string)
			if !ok {
				return fmt.Errorf("%s: required must be a list of names", at)
			}
			if _, declared := props[name]; !declared && !open {
				return fmt.Errorf("%s: required names %q, which properties does not declare", at, name)
			}
		}
	}
	if v, has := m["enum"]; has {
		if _, ok := v.([]any); !ok {
			return fmt.Errorf("%s: enum must be a list", at)
		}
	}
	for _, k := range []string{"minimum", "maximum", "minLength", "maxLength", "minItems", "maxItems"} {
		if v, has := m[k]; has {
			if _, ok := v.(float64); !ok {
				return fmt.Errorf("%s: %s must be a number", at, k)
			}
		}
	}
	return checkSubSchemas(m, at, depth)
}

func checkSubSchemas(m map[string]any, at string, depth int) error {
	if v, has := m["properties"]; has {
		props, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: properties must be an object", at)
		}
		for name, p := range props {
			sub, ok := p.(map[string]any)
			if !ok {
				return fmt.Errorf("%s.%s must be a schema object", at, name)
			}
			if err := checkSchema(sub, at+"."+name, depth+1); err != nil {
				return err
			}
		}
	}
	if v, has := m["items"]; has {
		sub, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: items must be a schema object", at)
		}
		return checkSchema(sub, at+"[]", depth+1)
	}
	return nil
}

// Validate checks a JSON value against a schema ParseSchema accepted.
// Properties the schema does not name are refused unless it says
// additionalProperties: true.
func Validate(schema json.RawMessage, value json.RawMessage) error {
	return ValidateAs(schema, value, "args")
}

// ValidateAs is Validate with the name errors call the value by.
func ValidateAs(schema json.RawMessage, value json.RawMessage, what string) error {
	var s map[string]any
	if err := json.Unmarshal(schema, &s); err != nil {
		return fmt.Errorf("reading schema: %w", err)
	}
	var v any
	if len(value) == 0 {
		value = json.RawMessage(`{}`)
	}
	if err := json.Unmarshal(value, &v); err != nil {
		return fmt.Errorf("not valid JSON: %w", err)
	}
	return validate(s, v, what, 0)
}

func validate(s map[string]any, v any, at string, depth int) error {
	if depth > maxSchemaDepth {
		return fmt.Errorf("%s is nested too deeply", at)
	}
	t, _ := s["type"].(string)
	if err := checkType(t, v, at); err != nil {
		return err
	}
	if enum, ok := s["enum"].([]any); ok && !inEnum(enum, v) {
		return fmt.Errorf("%s is not one of the allowed values", at)
	}
	switch val := v.(type) {
	case string:
		return checkLen(s, "minLength", "maxLength", utf8.RuneCountInString(val), at, "characters")
	case float64:
		if lo, ok := s["minimum"].(float64); ok && val < lo {
			return fmt.Errorf("%s must be at least %v", at, lo)
		}
		if hi, ok := s["maximum"].(float64); ok && val > hi {
			return fmt.Errorf("%s must be at most %v", at, hi)
		}
	case []any:
		if err := checkLen(s, "minItems", "maxItems", len(val), at, "items"); err != nil {
			return err
		}
		if items, ok := s["items"].(map[string]any); ok {
			for i, item := range val {
				if err := validate(items, item, fmt.Sprintf("%s[%d]", at, i), depth+1); err != nil {
					return err
				}
			}
		}
	case map[string]any:
		return validateObject(s, val, at, depth)
	}
	return nil
}

func validateObject(s map[string]any, val map[string]any, at string, depth int) error {
	props, _ := s["properties"].(map[string]any)
	if req, ok := s["required"].([]any); ok {
		for _, r := range req {
			name, _ := r.(string)
			if _, present := val[name]; !present {
				return fmt.Errorf("%s.%s is required", at, name)
			}
		}
	}
	extra, _ := s["additionalProperties"].(bool)
	names := make([]string, 0, len(val))
	for name := range val {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		sub, known := props[name].(map[string]any)
		if !known {
			if extra {
				continue
			}
			return fmt.Errorf("%s.%s is not an argument this script takes", at, name)
		}
		if err := validate(sub, val[name], at+"."+name, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func checkType(t string, v any, at string) error {
	ok := false
	switch t {
	case "string":
		_, ok = v.(string)
	case "number":
		_, ok = v.(float64)
	case "integer":
		f, isNum := v.(float64)
		ok = isNum && f == math.Trunc(f) && !math.IsInf(f, 0)
	case "boolean":
		_, ok = v.(bool)
	case "object":
		_, ok = v.(map[string]any)
	case "array":
		_, ok = v.([]any)
	case "null":
		ok = v == nil
	default:
		return errors.New("schema has no usable type at " + at)
	}
	if !ok {
		return fmt.Errorf("%s must be %s", at, article(t))
	}
	return nil
}

func article(t string) string {
	if t == "object" || t == "array" || t == "integer" {
		return "an " + t
	}
	return "a " + t
}

func checkLen(s map[string]any, minKey, maxKey string, n int, at, unit string) error {
	if lo, ok := s[minKey].(float64); ok && float64(n) < lo {
		return fmt.Errorf("%s needs at least %v %s", at, lo, unit)
	}
	if hi, ok := s[maxKey].(float64); ok && float64(n) > hi {
		return fmt.Errorf("%s may have at most %v %s", at, hi, unit)
	}
	return nil
}

func inEnum(enum []any, v any) bool {
	got, err := json.Marshal(v)
	if err != nil {
		return false
	}
	for _, e := range enum {
		want, err := json.Marshal(e)
		if err == nil && string(want) == string(got) {
			return true
		}
	}
	return false
}
