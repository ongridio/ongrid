package basetool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type validationProbe struct {
	info  ToolInfo
	calls int
}

func (p *validationProbe) Info(context.Context) (*ToolInfo, error) { return &p.info, nil }
func (p *validationProbe) InvokableRun(_ context.Context, args string, _ ...InvokeOption) (string, error) {
	p.calls++
	return args, nil
}

func TestBuiltinIntegerStringsFollowExecutionSchema(t *testing.T) {
	p := &validationProbe{info: ToolInfo{
		Name:       "deferred",
		Parameters: json.RawMessage(`{"type":"object"}`),
		ExecutionParameters: json.RawMessage(`{
			"type":"object",
			"$defs":{"target":{"type":"object","properties":{
				"id":{"type":"integer","minimum":1},"name":{"type":"string"}
			}}},
			"properties":{
				"targets":{"type":"array","items":{"$ref":"#/$defs/target"}},
				"offset":{"type":"integer"},
				"labels":{"type":"object"},
				"opaque":{"type":["integer","string"]},
				"choice":{"oneOf":[{"type":"integer"},{"type":"string"}]}
			}
		}`),
	}}
	raw := `{"targets":[{"id":"9007199254740993","name":"007"}],"offset":"-42","labels":{"id":"7"},"opaque":"8","choice":"9"}`
	out, err := WithValidation(p).InvokableRun(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Targets []struct {
			ID   uint64
			Name string
		}
		Offset         int64
		Labels         map[string]string
		Opaque, Choice string
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Targets) != 1 || got.Targets[0].ID != 9007199254740993 || got.Targets[0].Name != "007" ||
		got.Offset != -42 || got.Labels["id"] != "7" || got.Opaque != "8" || got.Choice != "9" {
		t.Fatalf("unexpected normalized arguments: %s", out)
	}
}

func TestIntegerStringsRespectTuplePositions(t *testing.T) {
	for _, schema := range []string{
		`{"type":"array","prefixItems":[{"type":"string"}],"items":{"type":"integer"}}`,
		`{"$schema":"http://json-schema.org/draft-07/schema#","type":"array","items":[{"type":"string"},{"type":"integer"}]}`,
	} {
		p := &validationProbe{info: ToolInfo{Name: "tuple", Parameters: json.RawMessage(schema)}}
		out, err := WithValidation(p).InvokableRun(t.Context(), `["007","42"]`)
		if err != nil || out != `["007",42]` {
			t.Fatalf("schema=%s result=%s error=%v", schema, out, err)
		}
	}
}

func TestBuiltinIntegerStringsStillRequireValidArguments(t *testing.T) {
	p := &validationProbe{info: ToolInfo{Name: "test", Parameters: json.RawMessage(`{
		"type":"object","properties":{"id":{"type":"integer","minimum":1},
		"limit":{"type":"integer","maximum":10},"count":{"type":"integer"},
		"ratio":{"type":"number"},"flag":{"type":"boolean"}},"required":["id"]
	}`)}}
	tool := WithValidation(p)
	for _, args := range []string{
		`{"id":""}`, `{"id":"0"}`, `{"id":"-1"}`, `{"id":"2.0"}`, `{"id":"1.5"}`, `{"id":"2e1"}`,
		`{"id":"0x10"}`, `{"id":"2x"}`, `{"id":"18446744073709551616"}`,
		`{"id":"2","count":"-9223372036854775809"}`, `{"id":"2","limit":"11"}`,
		`{"id":"2","extra":1}`, `{"id":"2","flag":"true"}`, `{"id":"2","ratio":"1"}`,
		`{"id":"2"} {}`, `{"id":null}`,
	} {
		if _, err := tool.InvokableRun(t.Context(), args); err == nil || p.calls != 0 {
			t.Fatalf("args=%s error=%v calls=%d", args, err, p.calls)
		}
	}
}

func TestDynamicToolsKeepStrictIntegerTypes(t *testing.T) {
	for _, origin := range []string{OriginMCP, OriginSkill} {
		p := &integerDecodingTool{origin: origin}
		if _, err := WithValidation(p).InvokableRun(t.Context(), `{"ids":["2"]}`); err == nil || p.received != "" {
			t.Fatalf("origin=%s error=%v received=%s", origin, err, p.received)
		}
	}
}

func TestValidationPreventsInvalidExecution(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"device_ids":{"type":"array","minItems":1,"items":{"type":"integer","minimum":1}},"mode":{"enum":["cpu","mem"]}},"required":["device_ids"]}`)
	for _, args := range []string{`{}`, `{"device_id":1}`, `{"device_ids":[]}`, `{"device_ids":[0]}`, `{"device_ids":[1],"mode":"disk"}`, `{"device_ids":[1],"typo":true}`, `null`, `{"device_ids":[1]} {}`} {
		t.Run(args, func(t *testing.T) {
			p := &validationProbe{info: ToolInfo{Name: "probe", Parameters: raw}}
			_, err := WithValidation(p).InvokableRun(context.Background(), args)
			if err == nil || p.calls != 0 {
				t.Fatalf("err=%v calls=%d", err, p.calls)
			}
		})
	}
	p := &validationProbe{info: ToolInfo{Name: "probe", Parameters: raw}}
	if _, err := WithValidation(p).InvokableRun(context.Background(), `{"device_ids":[1],"mode":"cpu"}`); err != nil || p.calls != 1 {
		t.Fatalf("err=%v calls=%d", err, p.calls)
	}
}
func TestValidationPreservesMCPAndRefreshesSchema(t *testing.T) {
	p := &validationProbe{info: ToolInfo{Name: "mcp_probe", Origin: OriginMCP, Parameters: json.RawMessage(`{"type":"object","properties":{"x":{"type":"integer"}}}`)}}
	tool := WithValidation(p)
	if _, err := tool.InvokableRun(context.Background(), `{"extra":true}`); err != nil {
		t.Fatal(err)
	}
	p.info.Parameters = json.RawMessage(`{"type":"object","properties":{"x":{"type":"integer"}},"required":["x"],"additionalProperties":false}`)
	if _, err := tool.InvokableRun(context.Background(), `{"extra":true}`); err == nil {
		t.Fatal("stale schema accepted")
	}
	if p.calls != 1 {
		t.Fatalf("calls=%d", p.calls)
	}
}
func TestValidationSupportsLocalReferencesAndRejectsExternalReferences(t *testing.T) {
	p := &validationProbe{info: ToolInfo{Name: "probe", Parameters: json.RawMessage(`{"type":"object","properties":{"n":{"$ref":"#/$defs/id"}},"$defs":{"id":{"type":"integer","minimum":1}},"required":["n"]}`)}}
	if _, err := WithValidation(p).InvokableRun(context.Background(), `{"n":2}`); err != nil {
		t.Fatal(err)
	}
	p.info.Parameters = json.RawMessage(`{"$ref":"file:///etc/passwd"}`)
	if _, err := WithValidation(p).Info(context.Background()); err == nil || !strings.Contains(err.Error(), "external schema") {
		t.Fatalf("err=%v", err)
	}
}

func TestValidationPreservesOpenNestedMaps(t *testing.T) {
	p := &validationProbe{info: ToolInfo{Name: "probe", Parameters: json.RawMessage(`{"type":"object","properties":{"labels":{"type":"object","additionalProperties":{"type":"string"}}}}`)}}
	if _, err := WithValidation(p).InvokableRun(context.Background(), `{"labels":{"arbitrary.customer.key":"value"}}`); err != nil {
		t.Fatal(err)
	}
}
func TestValidationConcurrentCalls(t *testing.T) {
	// schemaContract 的执行器不保存共享调用状态；并发覆盖首次编译与缓存命中。
	tool := WithValidation(readOnlyValidationProbe{})
	for range 20 {
		t.Run("parallel", func(t *testing.T) {
			t.Parallel()
			if _, err := tool.InvokableRun(context.Background(), `{"n":1}`); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type readOnlyValidationProbe struct{}

func (readOnlyValidationProbe) Info(context.Context) (*ToolInfo, error) {
	return &ToolInfo{Name: "probe", Parameters: json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"}}}`)}, nil
}
func (readOnlyValidationProbe) InvokableRun(context.Context, string, ...InvokeOption) (string, error) {
	return "ok", nil
}
