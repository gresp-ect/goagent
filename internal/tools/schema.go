package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

// ValidationError aggregates JSON-schema violations for one tool call.
type ValidationError struct {
	Tool   string
	Errors []string
}

func (e *ValidationError) Error() string {
	if len(e.Errors) == 0 {
		return "invalid arguments for " + e.Tool
	}
	return fmt.Sprintf("invalid arguments for %s: %s", e.Tool, strings.Join(e.Errors, "; "))
}

// DecodeArgs parses raw tool arguments into a generic object. It accepts an
// empty payload as {} and rejects non-object JSON with a repair hint.
func DecodeArgs(raw json.RawMessage) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("arguments are not valid JSON (%v); send a JSON object matching the schema", err)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("arguments must be a JSON object, got %s", jsonType(v))
	}
	return obj, nil
}

// ValidateArgs validates raw arguments against a JSON schema and returns the
// decoded object on success.
func ValidateArgs(tool string, raw json.RawMessage, schema map[string]any) (map[string]any, error) {
	obj, err := DecodeArgs(raw)
	if err != nil {
		return nil, &ValidationError{Tool: tool, Errors: []string{err.Error()}}
	}
	if schema == nil {
		return obj, nil
	}
	var errs []string
	validateValue(obj, schema, "$", &errs)
	if len(errs) > 0 {
		if len(errs) > 8 {
			errs = append(errs[:8], "...")
		}
		return nil, &ValidationError{Tool: tool, Errors: errs}
	}
	return obj, nil
}

func validateValue(v any, schema map[string]any, path string, errs *[]string) {
	if schema == nil {
		return
	}
	if len(*errs) > 20 {
		return
	}
	if raw, ok := schema["anyOf"].([]any); ok {
		var candidates []map[string]any
		for _, c := range raw {
			if m, ok := c.(map[string]any); ok {
				candidates = append(candidates, m)
			}
		}
		if len(candidates) > 0 {
			matched := false
			for _, c := range candidates {
				var sub []string
				validateValue(v, c, path, &sub)
				if len(sub) == 0 {
					matched = true
					break
				}
			}
			if !matched {
				*errs = append(*errs, path+": must match one of the allowed shapes")
				return
			}
		}
	}
	if raw, ok := schema["oneOf"].([]any); ok {
		var candidates []map[string]any
		for _, c := range raw {
			if m, ok := c.(map[string]any); ok {
				candidates = append(candidates, m)
			}
		}
		if len(candidates) > 0 {
			matches := 0
			for _, c := range candidates {
				var sub []string
				validateValue(v, c, path, &sub)
				if len(sub) == 0 {
					matches++
				}
			}
			if matches != 1 {
				*errs = append(*errs, fmt.Sprintf("%s: must match exactly one allowed shape (matched %d)", path, matches))
				return
			}
		}
	}
	if raw, ok := schema["allOf"].([]any); ok {
		for _, c := range raw {
			if m, ok := c.(map[string]any); ok {
				validateValue(v, m, path, errs)
			}
		}
	}
	if enumRaw, ok := schema["enum"].([]any); ok {
		matched := false
		for _, want := range enumRaw {
			if jsonEqual(v, want) {
				matched = true
				break
			}
		}
		if !matched {
			var allowed []string
			for _, want := range enumRaw {
				allowed = append(allowed, fmt.Sprint(want))
			}
			*errs = append(*errs, fmt.Sprintf("%s: must be one of [%s]", path, strings.Join(allowed, ", ")))
		}
	}
	if c, ok := schema["const"]; ok && !jsonEqual(v, c) {
		*errs = append(*errs, fmt.Sprintf("%s: must equal %v", path, c))
	}
	if typeRaw, ok := schema["type"]; ok {
		types := schemaTypes(typeRaw)
		if len(types) > 0 && !matchesAnyType(v, types) {
			*errs = append(*errs, fmt.Sprintf("%s: expected %s, got %s", path, strings.Join(types, "|"), jsonType(v)))
			return
		}
	}
	switch typed := v.(type) {
	case map[string]any:
		validateObject(typed, schema, path, errs)
	case []any:
		validateArray(typed, schema, path, errs)
	case string:
		validateString(typed, schema, path, errs)
	case json.Number:
		validateNumber(typed, schema, path, errs)
	}
}

func validateObject(v map[string]any, schema map[string]any, path string, errs *[]string) {
	if min, ok := schemaInt(schema["minProperties"]); ok && len(v) < min {
		*errs = append(*errs, fmt.Sprintf("%s: needs at least %d properties", path, min))
	}
	if max, ok := schemaInt(schema["maxProperties"]); ok && len(v) > max {
		*errs = append(*errs, fmt.Sprintf("%s: allows at most %d properties", path, max))
	}
	if req, ok := schema["required"].([]any); ok {
		for _, r := range req {
			name, _ := r.(string)
			if name == "" {
				continue
			}
			if _, exists := v[name]; !exists {
				*errs = append(*errs, fmt.Sprintf("%s: missing required property %q", path, name))
			}
		}
	}
	props, _ := schema["properties"].(map[string]any)
	additional, hasAdditional := schema["additionalProperties"]
	for key, val := range v {
		childPath := path + "." + key
		if props != nil {
			if propSchema, ok := props[key].(map[string]any); ok {
				validateValue(val, propSchema, childPath, errs)
				continue
			}
		}
		if hasAdditional {
			switch ap := additional.(type) {
			case bool:
				if !ap {
					*errs = append(*errs, fmt.Sprintf("%s: unexpected property %q", path, key))
				}
			case map[string]any:
				validateValue(val, ap, childPath, errs)
			}
		}
	}
}

func validateArray(v []any, schema map[string]any, path string, errs *[]string) {
	if min, ok := schemaInt(schema["minItems"]); ok && len(v) < min {
		*errs = append(*errs, fmt.Sprintf("%s: needs at least %d items", path, min))
	}
	if max, ok := schemaInt(schema["maxItems"]); ok && len(v) > max {
		*errs = append(*errs, fmt.Sprintf("%s: allows at most %d items", path, max))
	}
	if items, ok := schema["items"].(map[string]any); ok {
		for i, item := range v {
			validateValue(item, items, fmt.Sprintf("%s[%d]", path, i), errs)
		}
	}
	if unique, ok := schema["uniqueItems"].(bool); ok && unique {
		for i := 0; i < len(v); i++ {
			for j := i + 1; j < len(v); j++ {
				if jsonEqual(v[i], v[j]) {
					*errs = append(*errs, fmt.Sprintf("%s[%d]: duplicate item", path, j))
				}
			}
		}
	}
}

func validateString(v string, schema map[string]any, path string, errs *[]string) {
	if min, ok := schemaInt(schema["minLength"]); ok && len([]rune(v)) < min {
		*errs = append(*errs, fmt.Sprintf("%s: length must be >= %d", path, min))
	}
	if max, ok := schemaInt(schema["maxLength"]); ok && len([]rune(v)) > max {
		*errs = append(*errs, fmt.Sprintf("%s: length must be <= %d", path, max))
	}
	if pattern, ok := schema["pattern"].(string); ok && pattern != "" {
		re, err := regexp.Compile(pattern)
		if err != nil {
			*errs = append(*errs, fmt.Sprintf("%s: schema has invalid pattern %q", path, pattern))
			return
		}
		if !re.MatchString(v) {
			*errs = append(*errs, fmt.Sprintf("%s: must match pattern %q", path, pattern))
		}
	}
}

func validateNumber(v json.Number, schema map[string]any, path string, errs *[]string) {
	f, err := v.Float64()
	if err != nil {
		*errs = append(*errs, fmt.Sprintf("%s: invalid number", path))
		return
	}
	if min, ok := schemaFloat(schema["minimum"]); ok && f < min {
		*errs = append(*errs, fmt.Sprintf("%s: must be >= %v", path, min))
	}
	if max, ok := schemaFloat(schema["maximum"]); ok && f > max {
		*errs = append(*errs, fmt.Sprintf("%s: must be <= %v", path, max))
	}
	if min, ok := schemaFloat(schema["exclusiveMinimum"]); ok && f <= min {
		*errs = append(*errs, fmt.Sprintf("%s: must be > %v", path, min))
	}
	if max, ok := schemaFloat(schema["exclusiveMaximum"]); ok && f >= max {
		*errs = append(*errs, fmt.Sprintf("%s: must be < %v", path, max))
	}
	if multiple, ok := schemaFloat(schema["multipleOf"]); ok && multiple > 0 {
		q := f / multiple
		if q != float64(int64(q)) {
			*errs = append(*errs, fmt.Sprintf("%s: must be a multiple of %v", path, multiple))
		}
	}
}

func schemaTypes(raw any) []string {
	switch v := raw.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func matchesAnyType(v any, types []string) bool {
	for _, t := range types {
		if matchesType(v, t) {
			return true
		}
	}
	return false
}

func matchesType(v any, t string) bool {
	switch t {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "null":
		return v == nil
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		if strings.ContainsAny(n.String(), ".eE") {
			f, err := n.Float64()
			return err == nil && f == float64(int64(f))
		}
		_, err := strconv.ParseInt(n.String(), 10, 64)
		return err == nil
	}
	return false
}

func jsonType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case bool:
		return "boolean"
	case json.Number:
		return "number"
	}
	return reflect.TypeOf(v).String()
}

func jsonEqual(a, b any) bool {
	an, aok := a.(json.Number)
	bn, bok := b.(json.Number)
	if aok && bok {
		return an.String() == bn.String()
	}
	return reflect.DeepEqual(a, b)
}

func schemaInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	}
	return 0, false
}

func schemaFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}
