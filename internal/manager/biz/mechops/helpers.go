package mechops

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"time"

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

// NewOrderNo 生成工单号，**所有建单路径共用**（告警 / 症状转单 / 现场报修 /
// 台账整改）。
//
// 为什么不是 `MO+秒级时间戳`：多人同时建单的场景（现场报修、症状批量转单）
// 同一秒两条就会撞 uk_order_no，第二条直接 500。加三位随机后，同一秒内碰撞
// 概率从"必然"降到 1/1000，而工单号本身不承担排序职责（按 id 排）。
//
// T-29 把它从 report_uc.go 的 fieldOrderNo 抽出来：症状转单是**第二条**会
// 在同一秒内批量建单的路径，把它留在现场报修那边等于给转单留下同一个坑。
func NewOrderNo() string {
	return fmt.Sprintf("MO%s%03d", time.Now().Format("20060102150405"), rand.Intn(1000))
}

// withPropsDefaults 把一批"服务端已知事实"补进 props_json（缺键才补），
// **不覆盖调用方已经给的值**：来源是写入方的事实，不是服务端可以改写的东西。
//
// 坏 JSON 原样保留：不因为补两个标记就把调用方的数据洗成 `{}`。
func withPropsDefaults(raw string, defaults map[string]any) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return marshalJSON(defaults)
	}
	var props map[string]any
	if err := json.Unmarshal([]byte(trimmed), &props); err != nil || props == nil {
		return raw
	}
	for k, v := range defaults {
		if _, ok := props[k]; !ok {
			props[k] = v
		}
	}
	return marshalJSON(props)
}

// cloneUint64 复制一个可空 id。
//
// 建单时从 incident / 症状**继承** fa_id，继承的是值而不是同一个指针：
// 两份实体共用指针会让"后来有人对工单的 FaID 赋值"悄悄改掉告警行的归属，
// 而那正是 T-29 拒绝的"第二个真相源"。
func cloneUint64(v *uint64) *uint64 {
	if v == nil {
		return nil
	}
	out := *v
	return &out
}

// derefUint64 把可空 id 摊平成"0 = 没有"的形式（判重键的入参形状）。
func derefUint64(v *uint64) uint64 {
	if v == nil {
		return 0
	}
	return *v
}

// timePtrNonZero 返回一个指向 t 的指针；零值时间返回 nil。
//
// 用途：症状转单的 fault_started_at。零值时间写进库会变成 0001-01-01，
// 那比 NULL 更糟 —— MTTR 会被算成上千万分钟，而且没有任何一处报警。
func timePtrNonZero(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// orderBypassPayload 把 force 的留痕字段拼进事件 payload（没有 force 时返回
// 空 map，调用方直接合并）。
//
// duplicateOf 为 0 表示"这次 force 其实没命中任何单"——仍然记 force 与理由：
// 用户按了绕过键，半年后要能看到他按过。
func orderBypassPayload(bypass DedupeBypass, duplicateOf uint64) map[string]any {
	out := map[string]any{}
	if !bypass.Force {
		return out
	}
	out["force"] = true
	out["bypass_reason"] = strings.TrimSpace(bypass.Reason)
	if duplicateOf > 0 {
		out["duplicate_of"] = duplicateOf
	}
	return out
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
