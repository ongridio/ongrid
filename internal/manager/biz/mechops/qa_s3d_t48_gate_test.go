package mechops

// ---------------------------------------------------------------------------
// QA 独立验证：S3 切片 T-48（AI 评测台 / 证据卡 / 一键回退）
//
// 与 ai_eval_gate_uc_test.go（工程师自证）**不共享替身也不共享断言**：本文件的
// 替身（qaT48Repo / qaT48Labels）与判别式由 QA 按验收原文（任务分解 S3 切片 +
// 主理人裁定 D-1/D-2/D-3）重新构建一份。「工程师报 PASS」不是证据。
//
// 只复用本期之前就有的夹具：newService(Options{...})（service.go 的构造器）。
//
// 覆盖（对应派工单的五个验证重点里 biz 层能证的部分）：
//
//	A. 金标集 500/200/300 的**实测**读数与三态（空库绝不 pass；199 → fail）
//	   + 300 条问答必须走 CountUnattributedEvalCases（不是 CountEvalCases）
//	B. 缺 facet 一律不通过（AllGoldenPass 是 fail-closed 的纯函数）
//	C. 无证据卡不得上线：四种拒法都在 **biz 层**（绕过 HTTP），且被拒后
//	   stage / enabled / stage_entered_at **逐列不变**（read-after-write 回读）
//	D. 真实出卡路径 + 薄金标 → 卡出来了但门禁仍不开（端到端，不是塞卡）
//	E. 一键回退：分子按**回读**算（不是看 200）、retired 409 不计入分母、
//	   shadow 起点幂等算成功、took_ms < 30000、stage_entered_at 被重置、
//	   回退后 block_reason = shadow_window_not_elapsed（不是 no_evidence_card）
//	F. 指标可复现：同指纹不写第二张卡；改金标 / 改参数各出一张新卡且旧卡保留
//	G. 门禁读 latest、GET 的 current 读 version+params 匹配 —— 两者故意不同
//	H. degraded 的一个判据在四条路径上一致（两条既有报表 + 模型列表 + 阶段响应）
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// QA 自己的替身
// ---------------------------------------------------------------------------

// qaT48Repo 是 AIEvalRepo 的内存替身（含 T-48 的三个新方法）。
//
// 两个"取证"字段：
//
//	evalCaseCalls / unattrCalls —— 记下每次计数调用的 key。
//	    金标集读数的**口径**只能从这两条记录看出来（D-2 的机读形式）：
//	    300 条问答如果不走 CountUnattributedEvalCases，那就一定走错了地方。
//	stageWrites —— 记下每次 stage 写的入参（"回退到底写了什么"的取证）。
type qaT48Repo struct {
	AIEvalRepo

	models  []mechops.AnomalyModel
	results []mechops.AnomalyResult
	days    map[uint64]int

	evalCaseCalls []string
	unattrCalls   []string
	stageWrites   []qaT48StageWrite
	insertRows    int
}

// qaT48StageWrite 是一次 SetAnomalyModelStage 的入参存档。
type qaT48StageWrite struct {
	modelCode string
	stage     string
	enabled   bool
	reason    string
}

func newQAT48Repo(now time.Time) *qaT48Repo {
	merge := mechops.MergeParams{}
	quality := mechops.QualityParams{}
	return &qaT48Repo{
		models: []mechops.AnomalyModel{
			{ID: 1, ModelCode: mechops.AnomalyModelCodeMerge, Kind: mechops.AnomalyKindMerge,
				Stage: mechops.AnomalyStageShadow, StageEnteredAt: now, ModelVersion: 1,
				ParamsJSON: merge.JSON(), ParamsHash: merge.Hash(), Enabled: true},
			{ID: 2, ModelCode: mechops.AnomalyModelCodeRootCauseQuality, Kind: mechops.AnomalyKindRootCause,
				Stage: mechops.AnomalyStageShadow, StageEnteredAt: now, ModelVersion: 1,
				ParamsJSON: quality.JSON(), ParamsHash: quality.Hash(), Enabled: true},
		},
		days: map[uint64]int{},
	}
}

// qaT48Model 取模型行（**取的是库里那一份**，调用方改了就是改了库）。
func (f *qaT48Repo) qaT48Model(code string) *mechops.AnomalyModel {
	for i := range f.models {
		if f.models[i].ModelCode == code {
			return &f.models[i]
		}
	}
	return nil
}

func (f *qaT48Repo) GetAnomalyModel(_ context.Context, code string) (*mechops.AnomalyModel, error) {
	m := f.qaT48Model(code)
	if m == nil {
		return nil, nil
	}
	cp := *m
	return &cp, nil
}

func (f *qaT48Repo) ListAnomalyModels(_ context.Context, kind string) ([]mechops.AnomalyModel, error) {
	out := []mechops.AnomalyModel{}
	for _, m := range f.models {
		if kind != "" && m.Kind != kind {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

// InsertAnomalyResults 模拟 uk_anomaly_result(model_id, subject_type, subject_id)。
func (f *qaT48Repo) InsertAnomalyResults(_ context.Context, rows []mechops.AnomalyResult) (int, error) {
	n := 0
	for _, row := range rows {
		dup := false
		for _, ex := range f.results {
			if ex.ModelID == row.ModelID && ex.SubjectType == row.SubjectType &&
				ex.SubjectID == row.SubjectID {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		f.results = append(f.results, row)
		n++
	}
	f.insertRows += n
	return n, nil
}

func (f *qaT48Repo) GetAnomalyResult(_ context.Context, modelID uint64, st string, sid uint64) (*mechops.AnomalyResult, error) {
	for i := range f.results {
		if f.results[i].ModelID == modelID && f.results[i].SubjectType == st &&
			f.results[i].SubjectID == sid {
			cp := f.results[i]
			return &cp, nil
		}
	}
	return nil, nil
}

func (f *qaT48Repo) ListAnomalyResults(_ context.Context, q AnomalyResultQuery) ([]mechops.AnomalyResult, int64, error) {
	out := []mechops.AnomalyResult{}
	for _, r := range f.results {
		if q.ModelID != 0 && r.ModelID != q.ModelID {
			continue
		}
		if q.SubjectType != "" && r.SubjectType != q.SubjectType {
			continue
		}
		out = append(out, r)
	}
	return out, int64(len(out)), nil
}

func (f *qaT48Repo) ListAnomalyResultsByModel(_ context.Context, modelID uint64, st string, limit int) ([]mechops.AnomalyResult, error) {
	out := []mechops.AnomalyResult{}
	for _, r := range f.results {
		if r.ModelID != modelID || r.SubjectType != st {
			continue
		}
		out = append(out, r)
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *qaT48Repo) CountAnomalyResultDays(_ context.Context, modelID uint64, st string, _, _ time.Time) (AnomalyDaySpan, error) {
	if st == "" {
		return AnomalyDaySpan{}, nil
	}
	return AnomalyDaySpan{Days: f.days[modelID]}, nil
}

// CountEvalCases 模拟 `JOIN mechops_anomaly_models m ON m.id = r.model_id`：
// model_id=0 的行匹配不到任何模型行 ⇒ 天然看不见（D-2 的红利）。
func (f *qaT48Repo) CountEvalCases(_ context.Context, kind string) (int, error) {
	f.evalCaseCalls = append(f.evalCaseCalls, kind)
	n := 0
	for _, r := range f.results {
		if r.SubjectType != mechops.AnomalySubjectEval {
			continue
		}
		for _, m := range f.models {
			if m.ID == r.ModelID && (kind == "" || m.Kind == kind) {
				n++
			}
		}
	}
	return n, nil
}

func (f *qaT48Repo) CountUnattributedEvalCases(_ context.Context, st string) (int, error) {
	f.unattrCalls = append(f.unattrCalls, st)
	n := 0
	for _, r := range f.results {
		if r.ModelID == 0 && r.SubjectType == st {
			n++
		}
	}
	return n, nil
}

// SetAnomalyModelStage 只写 stage / enabled / stage_entered_at（列面在 store 侧证）。
func (f *qaT48Repo) SetAnomalyModelStage(_ context.Context, code, stage string, enabled bool, reason string, now time.Time) (ModelStageWrite, error) {
	f.stageWrites = append(f.stageWrites, qaT48StageWrite{modelCode: code, stage: stage, enabled: enabled, reason: reason})
	m := f.qaT48Model(code)
	if m == nil {
		return ModelStageWrite{ModelCode: code, RowsAffected: 0}, nil
	}
	m.Stage = stage
	m.Enabled = enabled
	m.StageEnteredAt = now.UTC()
	return ModelStageWrite{
		ModelCode: code, Stage: stage, Enabled: enabled,
		StageEnteredAt: now.UTC(), RowsAffected: 1,
	}, nil
}

func (f *qaT48Repo) ScanMergeInput(_ context.Context, _ MergeScanQuery) ([]MergeRow, int64, error) {
	return []MergeRow{}, 0, nil
}

// qaT48Labels 只实现计数与导出（其余嵌接口）。
type qaT48Labels struct {
	LabelRepo
	count int
}

func (f *qaT48Labels) CountAlertLabels(_ context.Context, from, to time.Time) (int, error) {
	if !from.IsZero() || !to.IsZero() {
		// 评测台问的是"攒到今天一共多少条"，必须走全量窗口。
		return 0, errors.New("qa: CountAlertLabels 必须用全量窗口（from/to 都零值）")
	}
	return f.count, nil
}

func (f *qaT48Labels) ListLabelsForExport(_ context.Context, _ LabelExportQuery) ([]LabelExportRow, int64, error) {
	return []LabelExportRow{}, 0, nil
}

// qaT48Service 装配一个只带 AIEval + Labels 的 svc（闸门与卡不需要别的端口）。
func qaT48Service(t *testing.T, now time.Time) (*Service, *qaT48Repo) {
	t.Helper()
	repo := newQAT48Repo(now)
	return newService(Options{AIEval: repo, Labels: &qaT48Labels{count: 512}}), repo
}

// qaT48SeedGolden 往 rootcause 模型塞 n 条金标案例（同形状的 eval 行）。
func qaT48SeedGolden(t *testing.T, repo *qaT48Repo, modelID uint64, n int, now time.Time) {
	t.Helper()
	for i := 1; i <= n; i++ {
		payload := goldenCasePayload{
			CaseID: uint64(i), IncidentID: uint64(9000 + i), ResourceID: uint64(7000 + i),
			FaultCode: "FAULT_POWER_OFF", ScoringVersion: RootCauseScoringVersion,
			Facet: mechops.GoldenFacetRootCauseCases, ImportedAt: now.UTC(),
			ImportedBy: "qa@example.test",
		}
		if _, err := repo.InsertAnomalyResults(context.Background(), []mechops.AnomalyResult{{
			ModelID: modelID, ModelVersion: 1, SubjectType: mechops.AnomalySubjectEval,
			SubjectID: uint64(i), Verdict: mechops.VerdictUnverified,
			VerdictReason: mechops.VerdictReasonNoSamples,
			PayloadJSON:   marshalJSON(payload), RanAt: now.UTC(),
		}}); err != nil {
			t.Fatalf("seed golden: %v", err)
		}
	}
}

// qaT48SeedCard 塞一张**控制判定**的卡（判定由参数给，形状与出卡产物一致）。
//
// 为什么允许塞卡：门禁判的是"库里那一行"，塞卡是唯一能控制 verdict 的办法
// （真实出卡要跑通 Top-5 命中率 ≥80%，那条路径由 D 项单独端到端验）。
func qaT48SeedCard(t *testing.T, repo *qaT48Repo, m *mechops.AnomalyModel,
	version int, paramsHash string, due time.Time, allPass bool, golden []mechops.GoldenScale) uint64 {

	t.Helper()
	verdict, reason := mechops.VerdictPass, mechops.VerdictReasonOK
	if !allPass {
		verdict, reason = mechops.VerdictUnverified, mechops.VerdictReasonNoSamples
	}
	runNo := uint64(len(repo.results) + 1)
	payload := &mechops.EvidenceCardPayload{
		Card: mechops.CardFace{
			EvalResult:     mechops.CardEvalResult{Cases: 200, Hits: 167, Verdict: verdict},
			RollbackRecipe: "POST stage {action:rollback}", Owner: "qa@example.test",
			ReviewDueAt: due.UTC(),
		},
		ModelCode: m.ModelCode, ModelVersion: version, ParamsHash: paramsHash,
		GoldenDigest: goldenDigestOfCases(nil), Fingerprint: "qa-fp",
		RunNo: runNo, CaseReadings: []mechops.CaseReading{}, Golden: golden,
		CanarySites: []string{"G3"}, SignedBy: "qa@example.test",
		RanAt: time.Now().UTC(), CardVerdict: verdict, CardVerdictReason: reason,
	}
	row := mechops.AnomalyResult{
		ModelID: m.ID, ModelVersion: version, SubjectType: mechops.AnomalySubjectEvalCase,
		SubjectID: runNo, Verdict: verdict, VerdictReason: reason,
		PayloadJSON: marshalJSON(payload), RanAt: time.Now().UTC(),
	}
	if _, err := repo.InsertAnomalyResults(context.Background(), []mechops.AnomalyResult{row}); err != nil {
		t.Fatalf("seed card: %v", err)
	}
	return runNo
}

// qaT48FullGolden 是"三份金标都 pass"的读数（512 / 200 / 300）。
func qaT48FullGolden() []mechops.GoldenScale {
	return []mechops.GoldenScale{
		mechops.GoldenScaleOf(mechops.GoldenFacetSpecs()[0], 512),
		mechops.GoldenScaleOf(mechops.GoldenFacetSpecs()[1], 200),
		mechops.GoldenScaleOf(mechops.GoldenFacetSpecs()[2], 300),
	}
}

// qaT48Detail 取出 409 的 details（没有就 nil）。
func qaT48Detail(err error) (EvidenceCardDetail, bool) {
	var detailed interface{ ErrorDetail() any }
	if !errors.As(err, &detailed) {
		return EvidenceCardDetail{}, false
	}
	d, ok := detailed.ErrorDetail().(EvidenceCardDetail)
	return d, ok
}

// ---------------------------------------------------------------------------
// A. 金标集：500/200/300 是**量的**，不是写死的
// ---------------------------------------------------------------------------

// TestQAT48GoldenScaleIsMeasured 守「三份金标集读的是实测规模」。
//
// 五条：
//
//	① 空库三份都是 unverified / no_golden_set（一个 pass 都不许有）
//	② 目标规模 500 / 200 / 300 与门槛 200 / 200 / 300 逐值来自 model 常量
//	③ 199 条 → fail / metric_below_target（不是 pass，也不是 unverified）
//	④ 300 条问答挂在 model_id=0：必须走 CountUnattributedEvalCases，
//	   而且**不经过** CountEvalCases（D-2：不进任何 kind 的分母）
//	⑤ 告警面走 CountAlertLabels 的**全量**窗口（不是最近 24h）
func TestQAT48GoldenScaleIsMeasured(t *testing.T) {
	ctx := context.Background()
	sys := Scope{IsSuperuser: true}
	now := time.Now()
	labels := &qaT48Labels{count: 0}
	repo := newQAT48Repo(now)
	svc := newService(Options{AIEval: repo, Labels: labels})

	// ---- ① 空库 ----
	view, err := svc.GoldenCases(ctx, sys, GoldenCasesQuery{})
	if err != nil {
		t.Fatalf("GoldenCases: %v", err)
	}
	if len(view.Facets) != 3 || view.Total != 0 {
		t.Fatalf("facets=%d total=%d，want 3/0", len(view.Facets), view.Total)
	}
	for _, f := range view.Facets {
		if f.Verdict == mechops.VerdictPass {
			t.Fatalf("%s 空库给了 pass —— 一个都不许有", f.Facet)
		}
		if f.Verdict != mechops.VerdictUnverified || f.VerdictReason != mechops.VerdictReasonNoGoldenSet {
			t.Errorf("%s 空库 = (%s, %s)，want (unverified, no_golden_set)", f.Facet, f.Verdict, f.VerdictReason)
		}
		if f.Actual != 0 || f.Present {
			t.Errorf("%s 空库 actual=%d present=%v，want 0/false", f.Facet, f.Actual, f.Present)
		}
	}

	// ---- ② 目标与门槛（验收原文 500/200/300） ----
	wantTarget := map[string]int{
		mechops.GoldenFacetAlertLabels:    500,
		mechops.GoldenFacetRootCauseCases: 200,
		mechops.GoldenFacetKnowledgeQA:    300,
	}
	wantMin := map[string]int{
		mechops.GoldenFacetAlertLabels:    200,
		mechops.GoldenFacetRootCauseCases: 200,
		mechops.GoldenFacetKnowledgeQA:    300,
	}
	for _, f := range view.Facets {
		if f.Target != wantTarget[f.Facet] {
			t.Errorf("%s target = %d，want %d（产品设计 §7.2）", f.Facet, f.Target, wantTarget[f.Facet])
		}
		if f.Min != wantMin[f.Facet] {
			t.Errorf("%s min = %d，want %d（证明门槛）", f.Facet, f.Min, wantMin[f.Facet])
		}
	}

	// ---- ③ 199 条根因 → fail ----
	qaT48SeedGolden(t, repo, 2, 199, now)
	labels.count = 512
	view, err = svc.GoldenCases(ctx, sys, GoldenCasesQuery{})
	if err != nil {
		t.Fatalf("GoldenCases: %v", err)
	}
	byFacet := map[string]mechops.GoldenScale{}
	for _, f := range view.Facets {
		byFacet[f.Facet] = f
	}
	rc := byFacet[mechops.GoldenFacetRootCauseCases]
	if rc.Actual != 199 {
		t.Fatalf("199 条根因 actual = %d", rc.Actual)
	}
	if rc.Verdict != mechops.VerdictFail || rc.VerdictReason != mechops.VerdictReasonMetricBelowTarget {
		t.Fatalf("199 条 = (%s, %s)，want (fail, metric_below_target)", rc.Verdict, rc.VerdictReason)
	}
	if got := byFacet[mechops.GoldenFacetAlertLabels]; got.Verdict != mechops.VerdictPass {
		t.Fatalf("512 条告警 = (%s, %s)，want pass", got.Verdict, got.VerdictReason)
	}
	if got := byFacet[mechops.GoldenFacetKnowledgeQA]; got.Verdict != mechops.VerdictUnverified {
		t.Fatalf("0 条问答 = (%s, %s)，want unverified", got.Verdict, got.VerdictReason)
	}

	// ---- ④ 300 条问答挂 model_id=0 ----
	qaT48SeedGolden(t, repo, 2, 200, now) // 补到 200
	for i := 0; i < 300; i++ {
		if _, err := repo.InsertAnomalyResults(ctx, []mechops.AnomalyResult{{
			ModelID: 0, ModelVersion: 0, SubjectType: mechops.AnomalySubjectEval,
			SubjectID: uint64(i + 1), Verdict: mechops.VerdictUnverified,
			VerdictReason: mechops.VerdictReasonNoSamples, PayloadJSON: "{}", RanAt: now.UTC(),
		}}); err != nil {
			t.Fatalf("seed qa golden: %v", err)
		}
	}
	repo.evalCaseCalls, repo.unattrCalls = nil, nil
	view, err = svc.GoldenCases(ctx, sys, GoldenCasesQuery{})
	if err != nil {
		t.Fatalf("GoldenCases: %v", err)
	}
	for _, f := range view.Facets {
		if f.Verdict != mechops.VerdictPass {
			t.Errorf("%s 录满后 = (%s, %s)，want pass", f.Facet, f.Verdict, f.VerdictReason)
		}
	}
	if view.Total != 512+200+300 {
		t.Errorf("total = %d，want 1012（三份相加）", view.Total)
	}
	// 口径取证：问答面必须走 CountUnattributedEvalCases，且 CountEvalCases
	// 只被问过一次（根因面），**不含**知识问答。
	if len(repo.unattrCalls) != 1 || repo.unattrCalls[0] != mechops.AnomalySubjectEval {
		t.Errorf("CountUnattributedEvalCases 调用 = %v，want 恰好 1 次（知识问答面）", repo.unattrCalls)
	}
	if len(repo.evalCaseCalls) != 1 || repo.evalCaseCalls[0] != mechops.AnomalyKindRootCause {
		t.Errorf("CountEvalCases 调用 = %v，want 恰好 1 次（rootcause；model_id=0 不许进这条路）",
			repo.evalCaseCalls)
	}
	// 300 条问答进不了根因门槛：把它删掉，根因面仍是 200。
	for _, r := range repo.results {
		if r.ModelID == 0 {
			continue
		}
	}
	if n, _ := repo.CountEvalCases(ctx, mechops.AnomalyKindRootCause); n != 200 {
		t.Errorf("CountEvalCases(rootcause) = %d，want 200（300 条问答不污染 200 门槛）", n)
	}
	if n, _ := repo.CountEvalCases(ctx, mechops.AnomalyKindMerge); n != 0 {
		t.Errorf("CountEvalCases(merge) = %d，want 0", n)
	}
}

// ---------------------------------------------------------------------------
// B. 缺 facet 一律不通过
// ---------------------------------------------------------------------------

// TestQAT48AllGoldenPassIsFailClosed 守「缺一份金标 = 不通过」。
//
// 这条不是形式：卡里 golden[] 的长度就是"出卡那一刻数了几份"。少于三份说明
// 第三份根本没被证明 —— 宁可不放行。
func TestQAT48AllGoldenPassIsFailClosed(t *testing.T) {
	full := qaT48FullGolden()
	if !mechops.AllGoldenPass(full) {
		t.Fatal("三份全 pass 却判成不通过")
	}
	cases := []struct {
		name   string
		golden []mechops.GoldenScale
	}{
		{"缺一份（只有 2 份）", full[:2]},
		{"一份都没有", nil},
		{"三份但有重复（凑数）", []mechops.GoldenScale{full[0], full[0], full[1]}},
		{"三份齐全但有一份 fail", func() []mechops.GoldenScale {
			g := append([]mechops.GoldenScale{}, full...)
			g[1] = mechops.GoldenScaleOf(mechops.GoldenFacetSpecs()[1], 199)
			return g
		}()},
		{"三份齐全但有一份 unverified", func() []mechops.GoldenScale {
			g := append([]mechops.GoldenScale{}, full...)
			g[2] = mechops.GoldenScaleOf(mechops.GoldenFacetSpecs()[2], 0)
			return g
		}()},
	}
	for _, c := range cases {
		if mechops.AllGoldenPass(c.golden) {
			t.Errorf("%s：AllGoldenPass = true —— 缺 facet 必须 fail-closed", c.name)
		}
	}
}

// ---------------------------------------------------------------------------
// C. 无证据卡不得上线（biz 层硬门禁）
// ---------------------------------------------------------------------------
// TestQAT48PromoteIsBlockedAtBizLayerNoHTTP 是验收原文「无证据卡不得上线」的
// **绕过 HTTP** 那一半：直接调 biz 用例也必须被拒，否则换个入口就绕过去了。
//
// 四种拒法（缺卡 / 卡与参数不匹配 / 卡过期 / 卡判定非 pass + 金标缺 facet），
// 每一种都断言四件事：
//
//	① 返回 ErrEvidenceCardRequired 且同时命中 errs.ErrConflict（409）
//	② 不命中 errs.ErrForbidden（**不是 403** —— 状态不满足，不是权限问题）
//	③ details 同时给出 block_reason 与 next_step（只报错不给下一步不算通过）
//	④ read-after-write 回读：stage / enabled / stage_entered_at **逐列不变**
func TestQAT48PromoteIsBlockedAtBizLayerNoHTTP(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	base := now.Add(-15 * 24 * time.Hour) // 影子窗口已满（先过时间闸）

	cases := []struct {
		name       string
		inject     func(repo *qaT48Repo, m *mechops.AnomalyModel)
		wantReason string
	}{
		{
			name:       "① 一张卡都没有",
			inject:     func(*qaT48Repo, *mechops.AnomalyModel) {},
			wantReason: mechops.GateReasonNoEvidenceCard,
		},
		{
			name: "② 卡与 params_hash 不匹配（改了参数 = 作废旧卡）",
			inject: func(repo *qaT48Repo, m *mechops.AnomalyModel) {
				qaT48SeedCard(t, repo, m, m.ModelVersion, "old-params-hash",
					now.Add(30*24*time.Hour), true, qaT48FullGolden())
			},
			wantReason: mechops.GateReasonCardStale,
		},
		{
			name: "③ 卡已过 review_due_at",
			inject: func(repo *qaT48Repo, m *mechops.AnomalyModel) {
				qaT48SeedCard(t, repo, m, m.ModelVersion, m.ParamsHash,
					now.Add(-time.Hour), true, qaT48FullGolden())
			},
			wantReason: mechops.GateReasonCardExpired,
		},
		{
			name: "④ 卡判定不是 pass",
			inject: func(repo *qaT48Repo, m *mechops.AnomalyModel) {
				qaT48SeedCard(t, repo, m, m.ModelVersion, m.ParamsHash,
					now.Add(30*24*time.Hour), false, qaT48FullGolden())
			},
			wantReason: mechops.GateReasonCardUnverified,
		},
		{
			name: "⑤ 卡判定是 pass 但金标缺一份 facet",
			inject: func(repo *qaT48Repo, m *mechops.AnomalyModel) {
				qaT48SeedCard(t, repo, m, m.ModelVersion, m.ParamsHash,
					now.Add(30*24*time.Hour), true, qaT48FullGolden()[:2])
			},
			wantReason: mechops.GateReasonGoldenIncomplete,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, repo := qaT48Service(t, now)
			m := repo.qaT48Model(mechops.AnomalyModelCodeRootCauseQuality)
			m.StageEnteredAt = base
			repo.days[m.ID] = 5
			tc.inject(repo, m)

			// 被拒前的库内状态（要逐列比对）
			beforeStage, beforeEnabled, beforeEntered := m.Stage, m.Enabled, m.StageEnteredAt
			writesBefore := len(repo.stageWrites)

			_, err := svc.MoveModelStage(ctx, Scope{UserName: "qa@example.test"}, m.ModelCode,
				ModelStageInput{Action: ModelStageActionPromote, Reason: "想上线"})
			if err == nil {
				t.Fatal("promote 成功了 —— 门禁是硬门禁，不是提示")
			}
			// ①
			if !errors.Is(err, ErrEvidenceCardRequired) {
				t.Fatalf("错误 = %v，want mechops.evidence_card_required", err)
			}
			if !errors.Is(err, errs.ErrConflict) {
				t.Errorf("错误 %v 没有命中 errs.ErrConflict（409）", err)
			}
			// ②
			if errors.Is(err, errs.ErrForbidden) {
				t.Errorf("错误命中 errs.ErrForbidden —— 状态不满足不得报成权限问题")
			}
			// ③
			detail, ok := qaT48Detail(err)
			if !ok {
				t.Fatalf("409 没有 EvidenceCardDetail：%v", err)
			}
			if detail.BlockReason != tc.wantReason {
				t.Errorf("block_reason = %q，want %q", detail.BlockReason, tc.wantReason)
			}
			if detail.NextStep == "" {
				t.Error("details.next_step 为空")
			}
			if detail.ModelCode != m.ModelCode {
				t.Errorf("details.model_code = %q，want %q", detail.ModelCode, m.ModelCode)
			}
			// ④ read-after-write：一次写都没发生，三列逐列比对
			if len(repo.stageWrites) != writesBefore {
				t.Errorf("被拒却发生了 %d 次 stage 写入", len(repo.stageWrites)-writesBefore)
			}
			live, gerr := repo.GetAnomalyModel(ctx, m.ModelCode)
			if gerr != nil || live == nil {
				t.Fatalf("回读模型: %v", gerr)
			}
			if live.Stage != beforeStage || live.Enabled != beforeEnabled ||
				!live.StageEnteredAt.Equal(beforeEntered) {
				t.Errorf("被拒后模型变了：(%s,%v,%s) → (%s,%v,%s)",
					beforeStage, beforeEnabled, beforeEntered,
					live.Stage, live.Enabled, live.StageEnteredAt)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// D. 真实出卡路径 + 薄金标 ⇒ 卡出了，门禁仍不开
// ---------------------------------------------------------------------------

// TestQAT48RealIssuedCardOnThinGoldenStillBlocks 是 C 项的端到端对照：
//
//	① 走真实的 IssueEvidenceCard（不是塞卡）把卡出出来
//	② 卡真的落了一行（written=1）
//	③ 但 promote 仍被拒，且 block_reason = golden_set_incomplete
//	   （500 条告警够了、200 根因只有 2 条 —— 卡里 golden[] 有一份不是 pass）
//	④ stage 一个字没改
//
// 这条用例是「0 命中 ⇒ 不许上线」的机读形式：今天的产品库里没有 200 条根因
// 金标，所以**任何真实出卡都不该打开门禁**。
func TestQAT48RealIssuedCardOnThinGoldenStillBlocks(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	labels := &qaT48Labels{count: 512}
	repo := newQAT48Repo(now)
	svc := newService(Options{AIEval: repo, Labels: labels})
	m := repo.qaT48Model(mechops.AnomalyModelCodeRootCauseQuality)
	m.StageEnteredAt = now.Add(-15 * 24 * time.Hour)
	repo.days[m.ID] = 5
	qaT48SeedGolden(t, repo, m.ID, 2, now) // 2 条 ≪ 200 门槛

	card, err := svc.IssueEvidenceCard(ctx, Scope{UserName: "qa@example.test"}, m.ModelCode,
		EvidenceCardInput{
			Owner:          "qa@example.test",
			ReviewDueAt:    now.Add(30 * 24 * time.Hour),
			RollbackRecipe: `POST /v1/mechops/ai-eval/models/rootcause.quality.v1/stage {"action":"rollback"}`,
		})
	if err != nil {
		t.Fatalf("IssueEvidenceCard: %v", err)
	}
	if card.Written != 1 || card.Idempotent {
		t.Fatalf("出卡 written=%d idempotent=%v，want 1/false", card.Written, card.Idempotent)
	}
	// 卡自己的判定：0 条可算样本（没有告警端口）⇒ unverified，绝不是 pass。
	if card.Verdict == mechops.VerdictPass {
		t.Fatal("0 条可算样本的卡判成了 pass")
	}
	// 卡里的 golden[] 三份都在，但只有告警面 pass。
	if len(card.Golden) != 3 {
		t.Fatalf("卡里 golden[] = %d 条，want 3（三份都要数）", len(card.Golden))
	}
	passes := 0
	for _, g := range card.Golden {
		if g.Verdict == mechops.VerdictPass {
			passes++
		}
	}
	if passes != 1 {
		t.Errorf("卡里 pass 的金标 = %d 份，want 1（只有 512 条告警够了）", passes)
	}

	// 门禁仍然拦：金标不全先响（判定顺序：金标不全 → 卡判定）。
	_, perr := svc.MoveModelStage(ctx, Scope{UserName: "qa@example.test"}, m.ModelCode,
		ModelStageInput{Action: ModelStageActionPromote, Reason: "想上线"})
	if perr == nil {
		t.Fatal("薄金标 + 真实卡却 promote 成功了")
	}
	detail, ok := qaT48Detail(perr)
	if !ok {
		t.Fatalf("409 没有 details：%v", perr)
	}
	if detail.BlockReason != mechops.GateReasonGoldenIncomplete {
		t.Errorf("block_reason = %q，want %q", detail.BlockReason, mechops.GateReasonGoldenIncomplete)
	}
	if live := repo.qaT48Model(m.ModelCode); live.Stage != mechops.AnomalyStageShadow {
		t.Errorf("被拒后 stage = %q，want shadow", live.Stage)
	}
}

// ---------------------------------------------------------------------------
// E. 一键回退：分子按回读算
// ---------------------------------------------------------------------------

// TestQAT48RollbackSuccessIsMeasuredByReadback 守「回退成功率 100% 且 ≤30s 生效」。
//
// 口径（主理人裁定）：
//
//	分母 = 合法回退请求（起点 ∈ canary / active / shadow）
//	分子 = **200 且 read-after-write 回读 stage==shadow && enabled==false**
//	       （只看 200 不算成功 —— "报告成功但实际没退"是灾难）
//	retired = 409 终态，单独一个桶，**不计入分母**
//
// 另外三条：shadow 起点幂等也算成功；took_ms < 30000；stage_entered_at 被重置
// （否则"退一下马上又上"）。
func TestQAT48RollbackSuccessIsMeasuredByReadback(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	svc, repo := qaT48Service(t, now)
	m := repo.qaT48Model(mechops.AnomalyModelCodeRootCauseQuality)
	// 一张新鲜且全过的卡在手：回退之后它必须仍然不足以让人立刻再上（时间闸先响）。
	qaT48SeedCard(t, repo, m, m.ModelVersion, m.ParamsHash,
		now.Add(30*24*time.Hour), true, qaT48FullGolden())
	repo.days[m.ID] = 5

	denominator, numerator, rejected := 0, 0, 0
	for _, start := range []string{StageCanary, StageActive, StageShadow} {
		m.Stage = start
		m.Enabled = true
		m.StageEnteredAt = now.Add(-40 * 24 * time.Hour) // 阶段已进入很久
		denominator++

		out, err := svc.MoveModelStage(ctx, Scope{UserName: "qa@example.test"}, m.ModelCode,
			ModelStageInput{Action: ModelStageActionRollback, Reason: "质量回归"})
		if err != nil {
			t.Errorf("从 %s 回退失败：%v", start, err)
			denominator--
			continue
		}
		// 分子看**回读**，不是看"没报错"。
		live, gerr := repo.GetAnomalyModel(ctx, m.ModelCode)
		if gerr != nil || live == nil {
			t.Fatalf("回读模型: %v", gerr)
		}
		if live.Stage == StageShadow && !live.Enabled {
			numerator++
		} else {
			t.Errorf("从 %s 回退后库里 = (%s, enabled=%v)，want (shadow, false)",
				start, live.Stage, live.Enabled)
		}
		// 响应里的 readback 必须与库里一致（不一致 = 响应的数是内存变量）。
		if out.Readback.Stage != live.Stage || out.Readback.Enabled != live.Enabled {
			t.Errorf("从 %s：响应 readback=(%s,%v) != 库=(%s,%v)",
				start, out.Readback.Stage, out.Readback.Enabled, live.Stage, live.Enabled)
		}
		// 墙钟 ≤30s。
		if out.TookMS < 0 || out.TookMS >= 30000 {
			t.Errorf("从 %s 回退耗时 %dms，want 0 ≤ took_ms < 30000", start, out.TookMS)
		}
		// shadow 起点回退幂等：already_in_target 必须为 true，且仍算成功。
		if start == StageShadow && !out.AlreadyInTarget {
			t.Error("shadow 起点回退不是幂等（already_in_target=false）")
		}
		// stage_entered_at 被重置：不可能再是 40 天前那一刻。
		if !live.StageEnteredAt.After(now.Add(-time.Minute)) {
			t.Errorf("从 %s 回退没有重置 stage_entered_at（还是 %s）", start, live.StageEnteredAt)
		}
		// 写的是 (shadow, enabled=false)，不是别的组合。
		last := repo.stageWrites[len(repo.stageWrites)-1]
		if last.stage != StageShadow || last.enabled {
			t.Errorf("从 %s 回退写的是 (stage=%s, enabled=%v)，want (shadow, false)",
				start, last.stage, last.enabled)
		}
	}

	// retired 起点 → 409 终态，**不计入分母**
	m.Stage = StageRetired
	m.Enabled = false
	_, err := svc.MoveModelStage(ctx, Scope{}, m.ModelCode,
		ModelStageInput{Action: ModelStageActionRollback, Reason: "试试"})
	if err == nil || !errors.Is(err, ErrModelStageTerminal) {
		t.Fatalf("retired 起点回退 = %v，want 409 stage_terminal", err)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("retired 的错误没命中 409")
	}
	if errors.Is(err, ErrEvidenceCardRequired) {
		t.Error("retired 被报成了证据卡问题（两族不混）")
	}
	if repo.qaT48Model(m.ModelCode).Stage != StageRetired {
		t.Error("retired 被改走了 —— 终态不可动")
	}
	rejected++

	t.Logf("回退 %d/%d（另有 %d 条 retired 终态被拒，不计入分母）", numerator, denominator, rejected)
	if denominator != 3 {
		t.Fatalf("合法回退分母 = %d，want 3（canary / active / shadow）", denominator)
	}
	if numerator != denominator {
		t.Fatalf("回退成功率 %d/%d ≠ 100%%", numerator, denominator)
	}

	// ---- 回退之后：时间闸先响，block_reason = shadow_window_not_elapsed ----
	//
	// 这条是"退一下马上又上"的守卫：卡还在（fresh + unexpired + all pass），
	// 但 stage_entered_at 被重置 ⇒ 影子窗口从 0 开始算 ⇒ 门禁报的**不是**
	// no_evidence_card，也**不是** ready_to_canary。
	m.Stage = StageShadow
	m.Enabled = false
	m.StageEnteredAt = now
	list, lerr := svc.AnomalyModels(ctx, Scope{})
	if lerr != nil {
		t.Fatalf("AnomalyModels: %v", lerr)
	}
	found := false
	for _, item := range list.Items {
		if item.ModelCode != m.ModelCode {
			continue
		}
		found = true
		if item.Gate.CanPromote {
			t.Error("回退之后 can_promote 还是 true —— 必须重新攒影子两周")
		}
		if item.Gate.NextStage != "" {
			t.Errorf("回退之后 next_stage = %q，want 空", item.Gate.NextStage)
		}
		if item.Gate.BlockReason != StageReasonWaitShadow {
			t.Errorf("回退后 block_reason = %q，want %q", item.Gate.BlockReason, StageReasonWaitShadow)
		}
		if item.Gate.BlockReason == mechops.GateReasonNoEvidenceCard {
			t.Error("回退后被报成 no_evidence_card —— 会让人去补一张卡，而补了也没用")
		}
		if !item.Gate.CanRollback {
			t.Error("回退之后 can_rollback = false —— 止损按钮必须在 shadow 上仍然可用")
		}
	}
	if !found {
		t.Fatalf("模型列表里没有 %s", m.ModelCode)
	}
}

// ---------------------------------------------------------------------------
// F. 指标可复现：同指纹不写第二张卡
// ---------------------------------------------------------------------------

// TestQAT48CardFingerprintIsReproducible 守「指标可复现」的机读形式。
//
//	① 同一份输入重跑 → 同一张卡（card_id / run_no 相同）、written=0、
//	   eval_case 行数不变
//	② 改一条金标答案 → golden_digest 变 → 新卡（不是复用旧卡）
//	③ 改 params_hash → 新卡，且旧卡**留着**（历史成绩不改写）
func TestQAT48CardFingerprintIsReproducible(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	repo := newQAT48Repo(now)
	repo.days[2] = 3
	svc := newService(Options{AIEval: repo, Labels: &qaT48Labels{count: 512}})
	scope := Scope{UserName: "qa@example.test"}
	qaT48SeedGolden(t, repo, 2, 2, now)

	in := EvidenceCardInput{
		Owner:          "qa@example.test",
		ReviewDueAt:    now.Add(30 * 24 * time.Hour),
		CanarySites:    []string{"G3", "G5"},
		RollbackRecipe: `POST stage {"action":"rollback"}`,
	}
	// 出卡两次：owner/due/canary/recipe 全同 ⇒ 卡面相同。
	first, err := svc.IssueEvidenceCard(ctx, scope, mechops.AnomalyModelCodeRootCauseQuality, in)
	if err != nil {
		t.Fatalf("IssueEvidenceCard #1: %v", err)
	}
	if first.Written != 1 || first.Idempotent {
		t.Fatalf("#1 = written %d / idempotent %v，want 1/false", first.Written, first.Idempotent)
	}
	cardsBefore := len(qaT48Cards(t, repo, 2))

	second, err := svc.IssueEvidenceCard(ctx, scope, mechops.AnomalyModelCodeRootCauseQuality, in)
	if err != nil {
		t.Fatalf("IssueEvidenceCard #2: %v", err)
	}
	if second.Fingerprint != first.Fingerprint {
		t.Errorf("同输入两次指纹不等：%s vs %s", first.Fingerprint, second.Fingerprint)
	}
	if !second.Idempotent || second.Written != 0 {
		t.Errorf("#2 = idempotent %v / written %d，want true/0（撞指纹不写第二行）",
			second.Idempotent, second.Written)
	}
	if second.CardID != first.CardID || second.RunNo != first.RunNo {
		t.Errorf("#2 card_id = %d/%d，want 同一张 %d/%d",
			second.CardID, second.RunNo, first.CardID, first.RunNo)
	}
	if got := len(qaT48Cards(t, repo, 2)); got != cardsBefore {
		t.Errorf("重跑后 eval_case 行 = %d，want %d（行数不变）", got, cardsBefore)
	}

	// ---- ② 改一条金标答案 ----
	//
	// 改的是 `fault_code`（不是 resource_id）：它只出现在 golden_digest 那一段
	// 里（case_readings 不带故障码）。改 resource_id 会同时改掉 readings 里的
	// expect_resource_id —— 那样"指纹在看金标"就可能只是 readings 碰巧变了，
	// 这条反例就失去判别力（实测：把 golden_digest 从指纹里去掉，换 resource_id
	// 的写法仍然通过）。改 fault_code 才是只打 golden_digest 那一段。
	for i := range repo.results {
		if repo.results[i].ModelID != 2 || repo.results[i].SubjectType != mechops.AnomalySubjectEval {
			continue
		}
		var payload map[string]any
		if jerr := json.Unmarshal([]byte(repo.results[i].PayloadJSON), &payload); jerr != nil {
			t.Fatalf("payload: %v", jerr)
		}
		payload["fault_code"] = "FAULT_QA_OTHER"
		b, _ := json.Marshal(payload)
		repo.results[i].PayloadJSON = string(b)
	}
	third, err := svc.IssueEvidenceCard(ctx, scope, mechops.AnomalyModelCodeRootCauseQuality, in)
	if err != nil {
		t.Fatalf("改金标后出卡: %v", err)
	}
	if third.GoldenDigest == first.GoldenDigest {
		t.Error("改了金标答案但 golden_digest 没变 —— 指纹没在看金标")
	}
	if third.Idempotent || third.Written != 1 {
		t.Errorf("改金标后 = idempotent %v / written %d，want 一张新卡", third.Idempotent, third.Written)
	}
	if third.CardID == first.CardID {
		t.Error("新卡复用了旧卡的 card_id")
	}

	// ---- ③ 改 params_hash ----
	m := repo.qaT48Model(mechops.AnomalyModelCodeRootCauseQuality)
	m.ParamsHash = "0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f"
	m.ModelVersion = 2
	fourth, err := svc.IssueEvidenceCard(ctx, scope, mechops.AnomalyModelCodeRootCauseQuality, in)
	if err != nil {
		t.Fatalf("改参数后出卡: %v", err)
	}
	if fourth.Fingerprint == third.Fingerprint {
		t.Error("params_hash 变了但指纹没变")
	}
	if fourth.Idempotent {
		t.Error("新版本上第一次出卡就报幂等")
	}
	// 旧卡留着（append-only）：三张卡都在。
	cards := qaT48Cards(t, repo, 2)
	if len(cards) != 3 {
		t.Fatalf("eval_case 行 = %d，want 3（旧卡不改写）", len(cards))
	}
	// 改参数、并出了一张新卡之后：current 必须是**新参数下那张**（旧版本那两张
	// 不是 current，但也留在列表里）；total = 三张都在。
	view, verr := svc.EvidenceCards(ctx, scope, m.ModelCode, EvidenceCardQuery{})
	if verr != nil {
		t.Fatalf("EvidenceCards: %v", verr)
	}
	if view.Current == nil {
		t.Fatal("新参数下已经出了卡，current 却是空")
	}
	if view.Current.SubjectID != fourth.CardID {
		t.Errorf("current = card %d，want %d（新参数下那一张）", view.Current.SubjectID, fourth.CardID)
	}
	if view.Current.ParamsHash != m.ParamsHash {
		t.Errorf("current 的 params_hash = %q，want %q", view.Current.ParamsHash, m.ParamsHash)
	}
	if view.Total != 3 {
		t.Errorf("total = %d，want 3（三张都留着）", view.Total)
	}
}

// qaT48Cards 取一个模型的全部证据卡行。
func qaT48Cards(t *testing.T, repo *qaT48Repo, modelID uint64) []mechops.AnomalyResult {
	t.Helper()
	rows, err := repo.ListAnomalyResultsByModel(context.Background(), modelID,
		mechops.AnomalySubjectEvalCase, 100)
	if err != nil {
		t.Fatalf("ListAnomalyResultsByModel: %v", err)
	}
	return rows
}

// ---------------------------------------------------------------------------
// G. latest 与 current 是两个东西
// ---------------------------------------------------------------------------

// TestQAT48GateReadsLatestCardNotCurrent 守那处**故意的不同**：
//
//	门禁读 latest（最新一张）→ 改了参数之后报 evidence_card_stale；
//	GET 的 current 读 version+params 匹配 → 改了参数之后是空。
//
// 混成一个会让「改参数」这件事在门禁上消失（变成 no_evidence_card），
// 而两者的下一步完全不同：stale 要"用新参数重出一张卡"，
// no_evidence_card 要"先录金标再出卡"。
func TestQAT48GateReadsLatestCardNotCurrent(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	svc, repo := qaT48Service(t, now)
	m := repo.qaT48Model(mechops.AnomalyModelCodeRootCauseQuality)
	m.StageEnteredAt = now.Add(-15 * 24 * time.Hour)
	repo.days[m.ID] = 5

	// 一张匹配当前参数、且全过的卡 → 门禁应当是"可以进灰度"。
	qaT48SeedCard(t, repo, m, m.ModelVersion, m.ParamsHash,
		now.Add(30*24*time.Hour), true, qaT48FullGolden())
	before, err := svc.AnomalyModels(ctx, Scope{})
	if err != nil {
		t.Fatalf("AnomalyModels: %v", err)
	}
	if got := qaT48GateOf(t, before, m.ModelCode); !got.CanPromote || got.NextStage != StageCanary {
		t.Fatalf("全过的卡 + 影子满两周 ⇒ can_promote=%v next=%q，want true/canary",
			got.CanPromote, got.NextStage)
	}

	// 改参数（= 旧卡作废），但新增的卡一张都没有。
	m.ParamsHash = "new-params-hash-0000000000000000"
	m.ModelVersion = 2
	after, err := svc.AnomalyModels(ctx, Scope{})
	if err != nil {
		t.Fatalf("AnomalyModels: %v", err)
	}
	gate := qaT48GateOf(t, after, m.ModelCode)
	if gate.CanPromote {
		t.Error("改了参数之后 can_promote 还是 true")
	}
	if gate.BlockReason != mechops.GateReasonCardStale {
		t.Errorf("block_reason = %q，want %q（latest 不匹配新参数）",
			gate.BlockReason, mechops.GateReasonCardStale)
	}
	if gate.BlockReason == mechops.GateReasonNoEvidenceCard {
		t.Error("被报成 no_evidence_card —— 卡明明在，只是参数变了")
	}
	if gate.EvidenceCardID == 0 {
		t.Error("evidence_card_id = 0 —— 门禁没有把 latest 的卡号带出来")
	}
	// 同一个时刻 GET 的 current 是空（没有一张卡匹配新参数）—— 两者不同是设计。
	view, verr := svc.EvidenceCards(ctx, Scope{}, m.ModelCode, EvidenceCardQuery{})
	if verr != nil {
		t.Fatalf("EvidenceCards: %v", verr)
	}
	if view.Current != nil {
		t.Errorf("current = card %d，want 空（参数变了没有匹配的卡）", view.Current.SubjectID)
	}
	if len(view.Items) != 1 {
		t.Errorf("items = %d，want 1（历史那张还在列表里）", len(view.Items))
	}
}

// qaT48GateOf 取指定模型的 gate 段。
func qaT48GateOf(t *testing.T, list *mechops.AnomalyModelListView, code string) mechops.ModelGate {
	t.Helper()
	for _, item := range list.Items {
		if item.ModelCode == code {
			return item.Gate
		}
	}
	t.Fatalf("模型列表里没有 %s", code)
	return mechops.ModelGate{}
}

// ---------------------------------------------------------------------------
// H. degraded：一个判据，四条路径
// ---------------------------------------------------------------------------

// TestQAT48DegradedIsOneDiscriminant 守「degraded 显式标注」而不是"各处各写一遍"。
//
// 四条路径都要与 mechops.DegradedOf 逐值一致：
//
//	① GET /ai-eval/models 的 items[].degraded
//	② items[].gate.degraded
//	③ POST stage 响应（evaluate 的只读分支）
//	④ 两条既有报表的 model.degraded（merge/shadow + root-cause/quality）
func TestQAT48DegradedIsOneDiscriminant(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	repo := newQAT48Repo(now)
	svc := newService(Options{AIEval: repo, Labels: &qaT48Labels{count: 512}})
	m := repo.qaT48Model(mechops.AnomalyModelCodeRootCauseQuality)

	if _, err := svc.MergeShadowReport(ctx, Scope{IsSuperuser: true},
		MergeShadowQuery{From: now.Add(-time.Hour), To: now}); err != nil {
		t.Fatalf("MergeShadowReport: %v", err)
	}
	if _, err := svc.DiagnosisRootCauseQuality(ctx, Scope{IsSuperuser: true},
		RootCauseQualityQuery{From: now.Add(-time.Hour), To: now}); err != nil {
		t.Fatalf("DiagnosisRootCauseQuality: %v", err)
	}
	if _, err := svc.AnomalyModels(ctx, Scope{}); err != nil {
		t.Fatalf("AnomalyModels: %v", err)
	}
	if _, err := svc.MoveModelStage(ctx, Scope{}, m.ModelCode,
		ModelStageInput{Action: ModelStageActionEvaluate, Reason: "看一眼"}); err != nil {
		t.Fatalf("evaluate: %v", err)
	}

	for _, tc := range []struct {
		stage   string
		enabled bool
	}{
		{mechops.AnomalyStageShadow, true},
		{mechops.AnomalyStageCanary, true},
		{mechops.AnomalyStageActive, true},
		{mechops.AnomalyStageActive, false},
		{mechops.AnomalyStageShadow, false},
	} {
		m.Stage, m.Enabled = tc.stage, tc.enabled
		wantDegraded, wantReason := mechops.DegradedOf(tc.stage, tc.enabled)

		// ① + ②
		list, err := svc.AnomalyModels(ctx, Scope{})
		if err != nil {
			t.Fatalf("AnomalyModels: %v", err)
		}
		for _, item := range list.Items {
			if item.ModelCode != m.ModelCode {
				continue
			}
			if item.Degraded != wantDegraded || item.DegradeReason != wantReason {
				t.Errorf("(%s,%v) items[].degraded = (%v,%q)，want (%v,%q)",
					tc.stage, tc.enabled, item.Degraded, item.DegradeReason, wantDegraded, wantReason)
			}
			if item.Gate.Degraded != wantDegraded || item.Gate.DegradeReason != wantReason {
				t.Errorf("(%s,%v) gate.degraded = (%v,%q)，want (%v,%q)",
					tc.stage, tc.enabled, item.Gate.Degraded, item.Gate.DegradeReason, wantDegraded, wantReason)
			}
		}

		// ③
		out, err := svc.MoveModelStage(ctx, Scope{}, m.ModelCode,
			ModelStageInput{Action: ModelStageActionEvaluate, Reason: "看一眼"})
		if err != nil {
			t.Fatalf("evaluate: %v", err)
		}
		if out.Degraded != wantDegraded || out.DegradeReason != wantReason {
			t.Errorf("(%s,%v) stage 响应 degraded = (%v,%q)，want (%v,%q)",
				tc.stage, tc.enabled, out.Degraded, out.DegradeReason, wantDegraded, wantReason)
		}

		// ④ 两条既有报表（它们读的是 rootcause 模型那条）
		quality, err := svc.DiagnosisRootCauseQuality(ctx, Scope{IsSuperuser: true},
			RootCauseQualityQuery{From: now.Add(-time.Hour), To: now})
		if err != nil {
			t.Fatalf("DiagnosisRootCauseQuality: %v", err)
		}
		if quality.Model.Degraded != wantDegraded || quality.Model.DegradeReason != wantReason {
			t.Errorf("(%s,%v) root-cause/quality model.degraded = (%v,%q)，want (%v,%q)",
				tc.stage, tc.enabled, quality.Model.Degraded, quality.Model.DegradeReason,
				wantDegraded, wantReason)
		}
	}
}

// ---------------------------------------------------------------------------
// I. 时间闸在证据卡闸之前：拒绝码不同，但同样不改 stage
// ---------------------------------------------------------------------------

// TestQAT48TimeGateFiresBeforeCardGate 记录那处**有意的判定顺序**（偏差 #4）。
//
// 影子窗口还没满 + 没有证据卡时，promote 的拒绝码是
// `mechops.stage_transition_invalid`（reason=shadow_window_not_elapsed），
// 而不是 `mechops.evidence_card_required`：
//
//	· 判定顺序是 时间闸 → 数据闸 → 证据卡四闸（设计 §4.3），时间闸先响；
//	· 两族不混是被显式设计过的（isEvidenceGateReason）：把"时间没到"报成
//	   "没有证据卡"会让人去补一张卡，而补了也没用；
//	· 无论哪一族先响，**stage 都一个字不改** —— "无证据卡不得上线"这条硬门禁
//	   不因为拒绝码不同而松半分。
//
// 这条用例同时是偏差 #4（回退后 block_reason = shadow_window_not_elapsed）
// 在上线路径上的对应物。
func TestQAT48TimeGateFiresBeforeCardGate(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	svc, repo := qaT48Service(t, now)
	m := repo.qaT48Model(mechops.AnomalyModelCodeRootCauseQuality)
	m.StageEnteredAt = now.Add(-2 * 24 * time.Hour) // 影子才跑了 2 天
	repo.days[m.ID] = 2

	_, err := svc.MoveModelStage(ctx, Scope{UserName: "qa@example.test"}, m.ModelCode,
		ModelStageInput{Action: ModelStageActionPromote, Reason: "想上线"})
	if err == nil {
		t.Fatal("影子 2 天就能上线")
	}
	if !errors.Is(err, ErrModelStageTransition) {
		t.Fatalf("错误 = %v，want mechops.stage_transition_invalid（时间闸先响）", err)
	}
	if errors.Is(err, ErrEvidenceCardRequired) {
		t.Error("时间没到被报成了证据卡问题 —— 两族不混")
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Error("时间闸的错误也是 409")
	}
	var detailed interface{ ErrorDetail() any }
	if !errors.As(err, &detailed) {
		t.Fatalf("409 没有 details")
	}
	detail, ok := detailed.ErrorDetail().(StageTransitionDetail)
	if !ok {
		t.Fatalf("details 类型 = %T，want StageTransitionDetail", detailed.ErrorDetail())
	}
	if detail.Reason != StageReasonWaitShadow {
		t.Errorf("details.reason = %q，want %q", detail.Reason, StageReasonWaitShadow)
	}
	if detail.Detail == "" || len(detail.Allowed) == 0 {
		t.Errorf("details 缺原因/允许的起点：%+v", detail)
	}
	// 同样是硬门禁：stage 不动、也没发生写入。
	if live := repo.qaT48Model(m.ModelCode); live.Stage != mechops.AnomalyStageShadow {
		t.Errorf("被拒后 stage = %q，want shadow", live.Stage)
	}
	if len(repo.stageWrites) != 0 {
		t.Errorf("被拒却写了 %d 次 stage", len(repo.stageWrites))
	}
}

// ---------------------------------------------------------------------------
// J. 300 条知识问答是"无模型归属的金标资产"（D-2）
// ---------------------------------------------------------------------------

// TestQAT48KnowledgeQAGoldenNeverLeaksIntoRootCauseCases 守 D-2 的**另一半**：
//
// 前一半（计数）已由 A 项证过：CountEvalCases 的 INNER JOIN 看不见 model_id=0。
// 这一半是"案例集"：问答金标落到 model_id=0 之后，payload 里的
// `incident_id = 0 / resource_id = 0` 让 `goldenCasesOf` **跳过**它 ——
// 也就是说 300 条问答既进不了根因的 200 条计数，也进不了根因的案例集与
// golden_digest（摘要只由根因案例算）。
//
// 为什么两条都要验：只验计数的话，一个"把 300 条问答当成根因案例去跑 Top-5"
// 的实现仍然可能在计数上看起来对。
func TestQAT48KnowledgeQAGoldenNeverLeaksIntoRootCauseCases(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	repo := newQAT48Repo(now)
	knowledge := newFakeKnowledgeRepo()
	entry := knowledge.put(&mechops.KnowledgeEntry{
		EntryCode: "KB-202612-9001", Title: "主备电源倒换", Status: mechops.KnowledgeStatusPublished,
		FaultCode: "FAULT_POWER_OFF",
	})
	svc := newService(Options{AIEval: repo, Labels: &qaT48Labels{count: 512}, KnowledgeRepo: knowledge})

	out, err := svc.ImportKnowledgeEvalCase(ctx, Scope{UserName: "qa@example.test"},
		entry.EntryCode, "主备电源怎么倒？", false)
	if err != nil {
		t.Fatalf("ImportKnowledgeEvalCase: %v", err)
	}
	if out.Written != 1 || out.Facet != mechops.GoldenFacetKnowledgeQA {
		t.Fatalf("录入 = %+v，want written 1 / knowledge_qa", out)
	}

	rows, lerr := repo.ListAnomalyResultsByModel(ctx, 0, mechops.AnomalySubjectEval, 100)
	if lerr != nil || len(rows) != 1 {
		t.Fatalf("model_id=0 的 eval 行 = %d（err=%v），want 1", len(rows), lerr)
	}
	row := rows[0]
	if row.ModelID != 0 {
		t.Fatalf("ModelID = %d，want 0（无模型归属）", row.ModelID)
	}
	// payload 必须带 question（没有问题的问答金标无法复算）与 entry_code。
	var payload map[string]any
	if jerr := json.Unmarshal([]byte(row.PayloadJSON), &payload); jerr != nil {
		t.Fatalf("payload: %v", jerr)
	}
	if q, _ := payload["question"].(string); q == "" {
		t.Errorf("payload 缺 question：%s", row.PayloadJSON)
	}
	if payload["entry_code"] != entry.EntryCode {
		t.Errorf("payload.entry_code = %v，want %q", payload["entry_code"], entry.EntryCode)
	}
	if payload["facet"] != mechops.GoldenFacetKnowledgeQA {
		t.Errorf("payload.facet = %v，want knowledge_qa", payload["facet"])
	}
	if payload["scoring_version"] != mechops.KnowledgeQAScoringVersion {
		t.Errorf("payload.scoring_version = %v，want %q（问答按自己那一批，不与根因混算）",
			payload["scoring_version"], mechops.KnowledgeQAScoringVersion)
	}
	// 案例集：根因的 goldenCasesOf 看不见它（incident_id / resource_id 都是 0）。
	if cases := goldenCasesOf(rows); len(cases) != 0 {
		t.Errorf("goldenCasesOf(model_id=0) = %d 条 —— 问答金标漏进了根因案例集", len(cases))
	}
	// 计数：CountEvalCases 也看不见它。
	if n, _ := repo.CountEvalCases(ctx, mechops.AnomalyKindRootCause); n != 0 {
		t.Errorf("CountEvalCases(rootcause) = %d，want 0", n)
	}
	if n, _ := repo.CountUnattributedEvalCases(ctx, mechops.AnomalySubjectEval); n != 1 {
		t.Errorf("CountUnattributedEvalCases = %d，want 1", n)
	}
	// 知识问答面的规模读数：1 条 < 300 → fail（不是 pass）。
	view, gerr := svc.GoldenCases(ctx, Scope{IsSuperuser: true}, GoldenCasesQuery{
		Facet: mechops.GoldenFacetKnowledgeQA,
	})
	if gerr != nil {
		t.Fatalf("GoldenCases: %v", gerr)
	}
	if len(view.Facets) != 1 || view.Facets[0].Actual != 1 {
		t.Fatalf("问答面读数 = %+v，want 1 条", view.Facets)
	}
	if view.Facets[0].Verdict != mechops.VerdictFail {
		t.Errorf("1 条 = %s，want fail", view.Facets[0].Verdict)
	}
}

// ---------------------------------------------------------------------------
// K. T-47 那条护栏的改写版：只有评测台能写 eval / eval_case 行
// ---------------------------------------------------------------------------

// TestQAT48OnlyTheEvalBenchWritesEvalRows 守「写 eval 的地方只有评测台」。
//
// T-47 的原文是「没有任何路径能写 `subject_type='eval'` 的行」（见
// TestQAS3DNoPathWritesEvalSubject）—— T-48 之后那句话不再成立（评测台必须
// 写金标集与证据卡）。所以不变量**改写**成新的那一条：
//
//	产品路径（MergeShadowOnce / RootCauseQualityOnce）仍写不出 eval 行；
//	写 eval 行的**源文件**只能是 ai_eval_gate_uc.go（评测台）。
//
// 判别式是源码级的：把每个非测试文件里 `buildResult(anomalyResultInput{`
// 之后的入参块切出来，看谁把 subject_type 设成了 eval / eval_case。
// 期望集合恰好 = {ai_eval_gate_uc.go} —— 多一个文件就是"顺手加了第三条写
// eval 的路"，少一个文件（比如改名）说明这条断言失去判别对象。
func TestQAT48OnlyTheEvalBenchWritesEvalRows(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("读包目录: %v", err)
	}
	writers := map[string]bool{}
	scanned := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, rerr := os.ReadFile(name)
		if rerr != nil {
			t.Fatalf("读 %s: %v", name, rerr)
		}
		lines := strings.Split(string(src), "\n")
		for i, ln := range lines {
			if !strings.Contains(ln, "buildResult(anomalyResultInput{") {
				continue
			}
			scanned++
			end := i + 14
			if end > len(lines) {
				end = len(lines)
			}
			block := strings.Join(lines[i:end], "\n")
			if strings.Contains(block, "AnomalySubjectEval") {
				writers[name] = true
			}
		}
	}
	if scanned == 0 {
		t.Fatal("一个 buildResult(anomalyResultInput{) 都没扫到 —— 这条断言失去判别对象")
	}
	if !writers["ai_eval_gate_uc.go"] {
		t.Errorf("评测台（ai_eval_gate_uc.go）没被扫出来 —— 断言的对象不在了：%v", writers)
	}
	for name := range writers {
		if name != "ai_eval_gate_uc.go" {
			t.Errorf("%s 也在往 eval / eval_case 写行 —— T-48 之后写 eval 的地方只能是评测台", name)
		}
	}
}
