package basetool

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	jsonschema "github.com/santhosh-tekuri/jsonschema/v5"
)

// normalizeBuiltinNumbers 只对执行契约明确声明的 integer 转换数字字符串。
// 不推断联合类型或自由字典的值。原生 JSON 数字仍精确处理 1.0/1e0 等整数表示。
func normalizeBuiltinNumbers(value any, schema *jsonschema.Schema) (any, bool) {
	for schema != nil && schema.Ref != nil {
		schema = schema.Ref
	}
	changed := false
	switch v := value.(type) {
	case json.Number:
		n := integerLexeme(v)
		return n, n != v
	case string:
		if schema == nil || len(schema.Types) != 1 || schema.Types[0] != "integer" {
			return v, false
		}
		// 有符号参数与 uint64 设备 ID 都不能经过 float64。超出范围的字符串
		// 保持原样，由后续 Schema 校验在实际调用前拒绝。
		if strings.HasPrefix(v, "-") {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				return json.Number(strconv.FormatInt(n, 10)), true
			}
		} else if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			return json.Number(strconv.FormatUint(n, 10)), true
		}
	case map[string]any:
		for key, item := range v {
			var child *jsonschema.Schema
			if schema != nil {
				child = schema.Properties[key]
			}
			if normalized, ok := normalizeBuiltinNumbers(item, child); ok {
				v[key] = normalized
				changed = true
			}
		}
	case []any:
		for i, item := range v {
			if normalized, ok := normalizeBuiltinNumbers(item, arrayItemSchema(schema, i)); ok {
				v[i] = normalized
				changed = true
			}
		}
	}
	return value, changed
}

func arrayItemSchema(schema *jsonschema.Schema, index int) *jsonschema.Schema {
	if schema == nil {
		return nil
	}
	if index < len(schema.PrefixItems) {
		return schema.PrefixItems[index]
	}
	if schema.Items2020 != nil {
		return schema.Items2020
	}
	// 旧版草案的 items 可以是单个 Schema 或按位置排列的元组。
	switch items := schema.Items.(type) {
	case *jsonschema.Schema:
		return items
	case []*jsonschema.Schema:
		if index < len(items) {
			return items[index]
		}
	}
	return nil
}

func integerLexeme(number json.Number) json.Number {
	text := string(number)
	if !strings.ContainsAny(text, ".eE") {
		return number
	}
	sign := ""
	if strings.HasPrefix(text, "-") {
		sign = "-"
		text = text[1:]
	}
	exponent := 0
	if index := strings.IndexAny(text, "eE"); index >= 0 {
		parsed, err := strconv.Atoi(text[index+1:])
		if err != nil || parsed > 1000 || parsed < -1000 {
			return number
		}
		exponent = parsed
		text = text[:index]
	}
	fraction := 0
	if index := strings.IndexByte(text, '.'); index >= 0 {
		fraction = len(text) - index - 1
		text = text[:index] + text[index+1:]
	}
	text = strings.TrimLeft(text, "0")
	if text == "" {
		return json.Number("0")
	}
	scale := fraction - exponent
	if scale > 0 {
		if scale >= len(text) || strings.Trim(text[len(text)-scale:], "0") != "" {
			return number
		}
		text = text[:len(text)-scale]
	} else {
		// Go 整数最多需要 20 位；更大的数交给类型化解码器拒绝，不做无界扩容。
		if len(text)-scale > 20 {
			return number
		}
		text += strings.Repeat("0", -scale)
	}
	return json.Number(sign + text)
}

// DecodeUint64 解析路由 ID，接受 1.0/1e0 等精确整数，不改变其他业务参数。
func DecodeUint64(raw json.RawMessage) (uint64, error) {
	if !json.Valid(raw) {
		return 0, fmt.Errorf("invalid JSON integer")
	}
	// JSON 解码边界使用 any，以拒绝字符串、null 和其他非数字类型。
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return 0, fmt.Errorf("decode integer: %w", err)
	}
	number, ok := value.(json.Number)
	if !ok {
		return 0, fmt.Errorf("expected JSON integer")
	}
	id, err := strconv.ParseUint(string(integerLexeme(number)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("decode unsigned integer: %w", err)
	}
	return id, nil
}
