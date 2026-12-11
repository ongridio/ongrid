package mechops

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// fmtErrorf wraps a sentinel with a stable slug, e.g.
// fmtErrorf(errs.ErrForbidden, "mechops.forbidden").
func fmtErrorf(sentinel error, format string, args ...any) error {
	return fmt.Errorf("%w: %s", sentinel, fmt.Sprintf(format, args...))
}

// validateAgainstSchema is a deliberately small JSON-Schema subset used to
// validate props_json against a type catalog's spec_schema_json. Supported
// keywords: type, required, properties.<key>.type, enum. Everything else is
// ignored so vendor-specific schemas never cause false rejections.
func validateAgainstSchema(schemaJSON, sampleJSON string) []string {
	var schema map[string]any
	if err := json.Unmarshal([]byte(schemaJSON), &schema); err != nil {
		return nil // unparseable schema: do not block writes
	}
	var sample map[string]any
	if err := json.Unmarshal([]byte(orEmpty(sampleJSON)), &sample); err != nil {
		return []string{"props_json must be a JSON object"}
	}
	out := []string{}
	if req, ok := schema["required"].([]any); ok {
		for _, r := range req {
			key, _ := r.(string)
			if key == "" {
				continue
			}
			if _, present := sample[key]; !present {
				out = append(out, "missing required field: "+key)
			}
		}
	}
	props, _ := schema["properties"].(map[string]any)
	for key, raw := range props {
		def, _ := raw.(map[string]any)
		if def == nil {
			continue
		}
		val, present := sample[key]
		if !present {
			continue
		}
		want, _ := def["type"].(string)
		if want != "" && !jsonTypeMatches(want, val) {
			out = append(out, fmt.Sprintf("field %s must be %s", key, want))
		}
		if enum, ok := def["enum"].([]any); ok && len(enum) > 0 {
			hit := false
			for _, e := range enum {
				if fmt.Sprint(e) == fmt.Sprint(val) {
					hit = true
					break
				}
			}
			if !hit {
				out = append(out, fmt.Sprintf("field %s must be one of the enum values", key))
			}
		}
	}
	return out
}

func orEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "{}"
	}
	return s
}

// jsonUnmarshalStrings decodes a JSON string array; a malformed value is
// reported so callers can decide to ignore the constraint.
func jsonUnmarshalStrings(raw string, out *[]string) error {
	return json.Unmarshal([]byte(raw), out)
}

// actionParam reads one operator-supplied action-spec key (expectation /
// rollback) out of the params map, tolerating a missing or non-string value.
func actionParam(params map[string]any, key string) string {
	if params == nil {
		return ""
	}
	if v, ok := params[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func jsonUnmarshalMaps(raw string, out *[]map[string]any) error {
	return json.Unmarshal([]byte(raw), out)
}

// ErrStaleVersion is returned when an optimistic version check fails.
var ErrStaleVersion = errors.New("mechops: stale version")

func fmtErrNotImplemented() error {
	// Slug style is snake_case across the whole HLD 6.5 table (see
	// mapError in the server package).
	return fmtErrorf(errs.ErrNotWiredYet, "mechops.not_wired")
}

func jsonTypeMatches(want string, v any) bool {
	switch want {
	case "string":
		_, ok := v.(string)
		return ok
	case "integer":
		f, ok := v.(float64)
		return ok && f == float64(int64(f))
	case "number":
		_, ok := v.(float64)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "object":
		_, ok := v.(map[string]any)
		return ok
	}
	return true
}
