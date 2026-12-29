package toolresult_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ongridio/ongrid/internal/manager/biz/aiops/tools/basetool"
	biz "github.com/ongridio/ongrid/internal/manager/biz/toolresult"
	session "github.com/ongridio/ongrid/internal/manager/model/aiops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/resultanalysis"
	"github.com/ongridio/ongrid/internal/pkg/runner"
	"github.com/ongridio/ongrid/internal/pkg/toolcapture"
)

type analysisFunc func(context.Context, resultanalysis.Request) (runner.Result, error)

func (f analysisFunc) Analyze(ctx context.Context, req resultanalysis.Request) (runner.Result, error) {
	return f(ctx, req)
}

func analysisTool(t *testing.T, u *biz.Usecase, scope biz.Scope) basetool.BaseTool {
	t.Helper()
	for _, tool := range u.BindTools(t.Context(), scope, nil) {
		info, err := tool.Info(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if info.Name == "analyze_tool_results" {
			return tool
		}
	}
	t.Fatal("analysis tool missing")
	return nil
}

func TestAnalysisAuthorizesAllInputsAndSavesProvenance(t *testing.T) {
	u, repo, sessions, scope := fixture(t)
	first := capture(t, u, scope, `{"items":[{"id":9007199254740993}]}`)
	second := capture(t, u, scope, strings.Repeat("large data\n", 120000))
	calls := 0
	u.SetAnalyzer(analysisFunc(func(_ context.Context, req resultanalysis.Request) (runner.Result, error) {
		calls++
		if len(req.Inputs) != 2 {
			t.Fatal("wrong input count")
		}
		firstBody, firstErr := io.ReadAll(req.Inputs[0].Content)
		secondBody, secondErr := io.ReadAll(req.Inputs[1].Content)
		if firstErr != nil || secondErr != nil || string(firstBody) != `{"items":[{"id":9007199254740993}]}` || len(secondBody) != 1320000 {
			t.Fatal("streamed inputs changed")
		}
		return runner.Result{Stdout: `{"rows_checked":1,"id":9007199254740993}`}, nil
	}))
	tool := analysisTool(t, u, scope)
	args, _ := json.Marshal(map[string]any{"inputs": []resultanalysis.Source{{ID: first, Format: "json", Pointer: "/items"}, {ID: second, Format: "lines"}}, "expression": "{answer:1}"})
	ctx := toolcapture.WithState(context.Background())
	if _, err := tool.InvokableRun(ctx, string(args)); err != nil {
		t.Fatal(err)
	}
	_, id, _ := toolcapture.Get(ctx)
	row, err := repo.Get(ctx, id)
	if err != nil || row.ToolName != "analyze_tool_results" || row.ExecutionStatus != "success" {
		t.Fatalf("analysis not persisted: %+v %v", row, err)
	}
	_, reader, err := u.Open(ctx, scope, id)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(reader)
	if err = errors.Join(readErr, reader.Close()); err != nil {
		t.Fatal(err)
	}
	var report struct {
		Expression string                              `json:"expression"`
		Sources    []struct{ ResultID, SHA256 string } `json:"sources"`
	}
	if json.Unmarshal(body, &report) != nil || report.Expression != "{answer:1}" || len(report.Sources) != 2 || !strings.Contains(string(body), first) || !strings.Contains(string(body), "9007199254740993") {
		t.Fatalf("missing audit evidence: %s", body)
	}
	other := uuid.NewString()
	sessions[other] = &session.Session{ID: other, UserID: scope.UserID}
	foreign := capture(t, u, biz.Scope{SessionID: other, UserID: scope.UserID}, "private")
	args, _ = json.Marshal(map[string]any{"inputs": []resultanalysis.Source{{ID: first, Format: "json", Pointer: "/items"}, {ID: foreign, Format: "lines"}}, "expression": "1"})
	if _, err = tool.InvokableRun(toolcapture.WithState(ctx), string(args)); !errors.Is(err, errs.ErrNotFound) || calls != 1 {
		t.Fatalf("foreign input reached executor: calls=%d err=%v", calls, err)
	}
}

func TestAnalysisRejectsPartialAndPreservesFailure(t *testing.T) {
	u, repo, _, scope := fixture(t)
	ctx := toolcapture.WithState(context.Background())
	toolcapture.Raw(ctx, []byte("partial"), true)
	u.Capture(ctx, scope, uuid.NewString(), "source", "partial", nil, nil)
	_, partialID, _ := toolcapture.Get(ctx)
	calls := 0
	u.SetAnalyzer(analysisFunc(func(context.Context, resultanalysis.Request) (runner.Result, error) {
		calls++
		return runner.Result{ExitCode: 1, Stdout: "partial work", Stderr: "ValueError: wrong field"}, nil
	}))
	tool := analysisTool(t, u, scope)
	args, _ := json.Marshal(map[string]any{"inputs": []resultanalysis.Source{{ID: partialID, Format: "lines"}}, "expression": "."})
	if _, err := tool.InvokableRun(ctx, string(args)); err == nil || calls != 0 {
		t.Fatal("partial capture analyzed as full input")
	}
	id := capture(t, u, scope, "[]")
	args, _ = json.Marshal(map[string]any{"inputs": []resultanalysis.Source{{ID: id, Format: "json"}}, "expression": "error(\"wrong field\")"})
	ctx = toolcapture.WithState(context.Background())
	if _, err := tool.InvokableRun(ctx, string(args)); err != nil {
		t.Fatal(err)
	}
	_, resultID, _ := toolcapture.Get(ctx)
	row, err := repo.Get(ctx, resultID)
	if err != nil || row.ExecutionStatus != "error" || row.CaptureStatus != "complete" {
		t.Fatalf("failed execution lost: %+v %v", row, err)
	}
}

func TestAnalysisPreservesTimeoutAndOutputLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		result  runner.Result
		err     error
		capture string
	}{
		{"timeout", runner.Result{}, context.DeadlineExceeded, "complete"},
		{"output", runner.Result{Truncated: true}, nil, "partial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, repo, _, scope := fixture(t)
			id := capture(t, u, scope, "[]")
			u.SetAnalyzer(analysisFunc(func(context.Context, resultanalysis.Request) (runner.Result, error) { return tc.result, tc.err }))
			args, _ := json.Marshal(map[string]any{"inputs": []resultanalysis.Source{{ID: id, Format: "json"}}, "expression": "[inputs]"})
			ctx := toolcapture.WithState(context.Background())
			if _, err := analysisTool(t, u, scope).InvokableRun(ctx, string(args)); err != nil {
				t.Fatal(err)
			}
			_, resultID, _ := toolcapture.Get(ctx)
			row, err := repo.Get(ctx, resultID)
			if err != nil || row.ExecutionStatus != "error" || row.CaptureStatus != tc.capture {
				t.Fatalf("failure not persisted: %+v %v", row, err)
			}
		})
	}
}

func TestAnalysisCallBudget(t *testing.T) {
	u, _, _, scope := fixture(t)
	id := capture(t, u, scope, "[]")
	calls := 0
	u.SetAnalyzer(analysisFunc(func(context.Context, resultanalysis.Request) (runner.Result, error) {
		calls++
		return runner.Result{Stdout: "{}"}, nil
	}))
	args, _ := json.Marshal(map[string]any{"inputs": []resultanalysis.Source{{ID: id, Format: "json"}}, "expression": "[inputs]"})
	tool := analysisTool(t, u, scope)
	for i := 0; i < 6; i++ {
		if _, err := tool.InvokableRun(toolcapture.WithState(context.Background()), string(args)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tool.InvokableRun(toolcapture.WithState(context.Background()), string(args)); err == nil || calls != 6 {
		t.Fatal("analysis budget not enforced")
	}
}

func TestAnalysisConcurrentExecutionLimit(t *testing.T) {
	u, _, _, scope := fixture(t)
	id := capture(t, u, scope, "[]")
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	done := make(chan error, 2)
	var once sync.Once
	var wg sync.WaitGroup
	defer func() { once.Do(func() { close(release) }); wg.Wait() }()
	u.SetAnalyzer(analysisFunc(func(context.Context, resultanalysis.Request) (runner.Result, error) {
		started <- struct{}{}
		<-release
		return runner.Result{Stdout: "{}"}, nil
	}))
	args, _ := json.Marshal(map[string]any{"inputs": []resultanalysis.Source{{ID: id, Format: "json"}}, "expression": "[inputs]"})
	for i := 0; i < 2; i++ {
		tool := analysisTool(t, u, scope)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := tool.InvokableRun(toolcapture.WithState(context.Background()), string(args))
			done <- err
		}()
	}
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("executor did not start")
		}
	}
	if _, err := analysisTool(t, u, scope).InvokableRun(toolcapture.WithState(context.Background()), string(args)); err == nil || !strings.Contains(err.Error(), "capacity") {
		t.Fatalf("third execution accepted: %v", err)
	}
	once.Do(func() { close(release) })
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestAnalysisReportsMCPBlockSelection(t *testing.T) {
	u, _, _, scope := fixture(t)
	ctx := toolcapture.WithState(context.Background())
	toolcapture.Raw(ctx, []byte(`{"content":[{"type":"text","text":"summary"}],"structuredContent":{"data":[1,2]}}`), false)
	u.Capture(ctx, scope, "call", "mcp__demo__list", "summary", nil, nil)
	_, id, _ := toolcapture.Get(ctx)
	u.SetAnalyzer(analysisFunc(func(_ context.Context, r resultanalysis.Request) (runner.Result, error) {
		if r.Inputs[0].Pointer != "/content" {
			t.Fatal("explicit selection changed")
		}
		return runner.Result{Stdout: `{"values":[1],"coverage":[]}`}, nil
	}))
	args := `{"inputs":[{"result_id":"` + id + `","format":"json","pointer":"/content"}],"expression":"reduce inputs as $r (0;.+1)"}`
	report, err := analysisTool(t, u, scope).InvokableRun(toolcapture.WithState(ctx), args)
	if err != nil || !strings.Contains(report, "MCP display blocks") {
		t.Fatalf("report: %s %v", report, err)
	}
}

func TestAnalysisAcceptsSavedRowCoordinates(t *testing.T) {
	u, _, _, scope := fixture(t)
	ctx := context.Background()
	id := capture(t, u, scope, `{"content":[{"type":"text","text":"{}"}]}`)
	calls := 0
	u.SetAnalyzer(analysisFunc(func(_ context.Context, r resultanalysis.Request) (runner.Result, error) {
		calls++
		if r.Inputs[0].Pointer != "/content/0/text" || r.Inputs[0].CollectionPointer != "/rows" {
			t.Fatal(r.Inputs[0].Source)
		}
		return runner.Result{Stdout: "1"}, nil
	}))
	tool := analysisTool(t, u, scope)
	base := `{"inputs":[{"result_id":"` + id + `","format":"json_text","text_pointer":"/content/0/text","rows_pointer":"/rows"`
	for _, extra := range []string{`,"pointer":""`, `,"collection_pointer":"/other"`, ""} {
		_, err := tool.InvokableRun(toolcapture.WithState(ctx), base+extra+`}],"expression":"1"}`)
		if (err != nil) != (extra != "") {
			t.Fatal(extra, err)
		}
	}
	if calls != 1 {
		t.Fatal(calls)
	}
}

func TestReadSavedAnalysisRows(t *testing.T) {
	u, _, _, scope := fixture(t)
	ctx := toolcapture.WithState(context.Background())
	var records []map[string]any
	for i := 0; i < 91; i++ {
		records = append(records, map[string]any{"id": int64(9007199254740993) + int64(i), "bucket": fmt.Sprint(i % 2), "note": strings.Repeat("x", 70)})
	}
	raw, _ := json.Marshal(records)
	source := capture(t, u, scope, string(raw))
	// [inputs | .value] emits one array, whereas inputs | .value emits 91 objects.
	if runtime.GOOS == "linux" {
		client, err := resultanalysis.NewClient()
		if err != nil {
			t.Fatal(err)
		}
		u.SetAnalyzer(client)
	} else {
		u.SetAnalyzer(analysisFunc(func(_ context.Context, _ resultanalysis.Request) (runner.Result, error) {
			return runner.Result{Stdout: `{"values":[` + string(raw) + `],"coverage":[{"result_id":"` + source + `","records_read":91,"complete":true}]}`}, nil
		}))
	}
	report, err := analysisTool(t, u, scope).InvokableRun(ctx, `{"inputs":[{"result_id":"`+source+`","format":"json"}],"expression":"[inputs | .value]"}`)
	if err != nil {
		t.Fatal(err)
	}
	derived := toolcapture.ResultID(ctx)
	var receipt biz.View
	if err := json.Unmarshal([]byte(report), &receipt); err != nil || !slices.Equal(receipt.SourceResultIDs, []string{source}) || receipt.ResultID != derived {
		t.Fatalf("analysis receipt: %s %v", report, err)
	}
	bag := u.BindTools(t.Context(), scope, nil)
	for i, reader := range bag[:2] {
		next := 0
		for {
			start := ""
			if next > 0 {
				start = fmt.Sprintf(`,"start":%d`, next)
			}
			body, err := reader.InvokableRun(ctx, fmt.Sprintf(`{"result_id":%q,"mode":"rows","fields":["id"],"limit":91%s}`, derived, start))
			var page struct {
				Matched  int                `json:"matched_rows"`
				Samples  []map[string]int64 `json:"sample_rows"`
				Next     *int               `json:"next_start"`
				Analysis struct {
					Sources  []string                  `json:"source_result_ids"`
					Coverage []resultanalysis.Coverage `json:"coverage"`
				} `json:"analysis"`
			}
			if err != nil || len(body) > biz.ViewLimit || json.Unmarshal([]byte(body), &page) != nil || page.Matched != 91 || len(page.Samples) == 0 ||
				!slices.Equal(page.Analysis.Sources, []string{source}) || !slices.Equal(page.Analysis.Coverage, []resultanalysis.Coverage{{ResultID: source, RecordsRead: 91, Complete: true}}) {
				t.Fatalf("reader %d at %d: %s %v", i, next, body, err)
			}
			for _, item := range page.Samples {
				if item["/id"] != int64(9007199254740993)+int64(next) {
					t.Fatalf("row %d: %v", next, item)
				}
				next++
			}
			if page.Next == nil {
				break
			}
			if *page.Next != next || next >= 91 {
				t.Fatalf("invalid continuation after %d rows: %d", next, *page.Next)
			}
		}
		if next != 91 {
			t.Fatalf("read %d rows", next)
		}
	}
	filtered, err := bag[1].InvokableRun(ctx, fmt.Sprintf(`{"result_id":%q,"mode":"rows","fields":["id"],"filters":[{"pointer":"/bucket","op":"equals","value":"0"}],"start":45,"limit":2}`, derived))
	if err != nil || !strings.Contains(filtered, `"matched_rows":46`) || !strings.Contains(filtered, `"sample_rows":[{"/id":9007199254741083}]`) || strings.Contains(filtered, `"next_start"`) {
		t.Fatalf("last filtered page: %s %v", filtered, err)
	}
	// Older managers can discover the original input from the stored report.
	sources, err := bag[0].InvokableRun(ctx, fmt.Sprintf(`{"result_id":%q,"mode":"json","collection_pointer":"/sources","fields":["/result_id"]}`, derived))
	if err != nil || !strings.Contains(sources, source) {
		t.Fatalf("original source discovery: %s %v", sources, err)
	}
	sample, err := bag[1].InvokableRun(ctx, fmt.Sprintf(`{"result_id":%q,"mode":"rows","fields":["id"],"limit":91}`, source))
	var original struct {
		Rows []map[string]int64 `json:"sample_rows"`
	}
	if err != nil || json.Unmarshal([]byte(sample), &original) != nil || len(original.Rows) != 5 || original.Rows[4]["/id"] != records[90]["id"] {
		t.Fatalf("original spread sample: %s %v", sample, err)
	}
	const layout = `<ul><li data-ongrid-row><b data-ongrid-field="/id"></b></li></ul>`
	html, counts, err := u.RenderTablePage(ctx, scope, layout, biz.TableSpec{ResultID: source, Filters: []biz.TableFilter{{Pointer: "/bucket", Op: "equals", Value: "0"}}})
	if err != nil || counts.Source != 91 || counts.Exported != 46 {
		t.Fatalf("original HTML export: %+v %v", counts, err)
	}
	for i, record := range records {
		if strings.Contains(html, fmt.Sprintf(">%v</b>", record["id"])) != (i%2 == 0) {
			t.Fatalf("unexpected HTML membership for original row %d", i)
		}
	}
	_, _, err = u.RenderTablePage(ctx, scope, layout, biz.TableSpec{ResultID: derived})
	if err == nil || !strings.Contains(err.Error(), "original") {
		t.Fatalf("analysis used as original HTML evidence: %v", err)
	}
}

func TestAnalysisRowSelectionAndRecovery(t *testing.T) {
	u, _, sessions, scope := fixture(t)
	ctx := context.Background()
	source := capture(t, u, scope, `[{"id":1},{"id":2},{"id":3}]`)
	for _, tc := range []struct {
		name, values, args string
		want               int
		wantErr            bool
	}{
		{"stream of records", `[{"id":1},{"id":2}]`, "", 2, false},
		{"explicit values from a single emitted array", `[[{"id":1},{"id":2}]]`, `,"text_pointer":"/stdout","collection_pointer":"/values"`, 2, false},
		{"empty list", `[[]]`, "", 0, false},
		{"no emitted values", `[]`, "", 0, false},
		{"scalar summary", `[3]`, "", 0, true},
		{"summary object missing requested fields", `[{"count":3}]`, `,"fields":["id"]`, 1, false},
		{"explicit nested selection", `[{"count":3,"matches":[{"id":3}]}]`, `,"text_pointer":"/stdout","rows_pointer":"/values/0/matches"`, 1, false},
		{"coverage is metadata", `[{"id":1}]`, `,"rows_pointer":"/coverage"`, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout := `{"values":` + tc.values + `,"coverage":[{"result_id":"` + source + `","records_read":1,"complete":false}]}`
			report, _ := json.Marshal(map[string]any{"kind": "tool_result_analysis", "status": "success", "sources": []map[string]string{{"result_id": source}}, "stdout": stdout})
			state := toolcapture.WithState(ctx)
			u.Capture(state, scope, uuid.NewString(), "analyze_tool_results", string(report), nil, nil)
			derived := toolcapture.ResultID(state)
			bag := u.BindTools(t.Context(), scope, nil)
			args := `{"result_id":"` + derived + `","mode":"rows"` + tc.args + `}`
			body, err := bag[0].InvokableRun(ctx, args)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), source) {
					t.Fatalf("missing recovery: %s %v", body, err)
				}
				original, readErr := bag[0].InvokableRun(ctx, `{"mode":"rows","result_id":"`+source+`"}`)
				if readErr != nil || !strings.Contains(original, `"matched_rows":3`) {
					t.Fatal(original, readErr)
				}
				return
			}
			if err != nil || !strings.Contains(body, fmt.Sprintf(`"matched_rows":%d`, tc.want)) || !strings.Contains(body, `"complete":false`) {
				t.Fatal(body, err)
			}
			if tc.name == "summary object missing requested fields" && !strings.Contains(body, "missing from the sampled analysis output") {
				t.Fatalf("missing source recovery hint: %s", body)
			}
			foreign := uuid.NewString()
			sessions[foreign] = &session.Session{ID: foreign, UserID: scope.UserID}
			if _, err := u.BindTools(t.Context(), biz.Scope{SessionID: foreign, UserID: scope.UserID}, nil)[0].InvokableRun(ctx, args); !errors.Is(err, errs.ErrNotFound) {
				t.Fatalf("out of scope: %v", err)
			}
		})
	}
}
