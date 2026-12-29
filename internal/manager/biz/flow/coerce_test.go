package flow

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestCoerceArgsPreservesLargeIntegers(t *testing.T) {
	schema := json.RawMessage(`{"properties":{"limit":{"type":"integer"},"ids":{"type":"array"},"target":{"type":"object"}}}`)
	raw := `{"id":9007199254740993,"limit":"20","ids":"[18446744073709551615]","target":"{\"id\":9007199254740993}"}`
	got := CoerceArgsToSchema(raw, schema)
	var args struct {
		ID     uint64
		Limit  int
		IDs    []uint64
		Target struct{ ID uint64 }
	}
	if err := json.Unmarshal([]byte(got), &args); err != nil {
		t.Fatal(err)
	}
	if args.ID != 9007199254740993 || args.Limit != 20 || len(args.IDs) != 1 || args.IDs[0] != ^uint64(0) || args.Target.ID != args.ID {
		t.Fatalf("lost integer precision: %s", got)
	}
	if got := CoerceArgsToSchema(raw+" {}", schema); got != raw+" {}" {
		t.Fatalf("trailing JSON accepted: %s", got)
	}
}

func TestCoerceArgsPreservesWorkflowCompatibility(t *testing.T) {
	schema := json.RawMessage(`{"properties":{"ids":{"type":"array"},"limit":{"type":"integer"},"enabled":{"type":"boolean"},"options":{"type":"object"}}}`)
	got := CoerceArgsToSchema(`{"ids":7,"limit":"20","enabled":" TRUE ","options":"{\"x\":1}","unknown":"unchanged"}`, schema)
	var value map[string]any
	if err := json.Unmarshal([]byte(got), &value); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"ids": []any{float64(7)}, "limit": float64(20), "enabled": true, "options": map[string]any{"x": float64(1)}, "unknown": "unchanged"}
	if !reflect.DeepEqual(value, want) {
		t.Fatalf("coercion = %#v", value)
	}
	for _, input := range []string{`invalid`, `{"limit":"not-a-number"}`, `{"ids":[1,2],"enabled":false}`} {
		if got := CoerceArgsToSchema(input, schema); got != input {
			t.Fatalf("changed %s to %s", input, got)
		}
	}
	if got := CoerceArgsToSchema(`{"ids":7}`, json.RawMessage(`invalid`)); got != `{"ids":7}` {
		t.Fatalf("invalid schema changed input: %s", got)
	}
}
