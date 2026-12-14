package mechops

// ---------------------------------------------------------------------------
// T-48 验收：评测台 / 金标集 / 证据卡 / 阶段闸门 / 一键回退
//
// 这个文件回答七个问题（每条都对应验收原文的一条）：
//
//	A. 三份金标集的规模（500 / 200 / 300）与三态（空库绝不 pass；199 条是 fail）
//	B. 金标条目行的三态（unverified / no_samples / score NULL）与幂等（同 case_id 不写第二行）
//	C. 闸门判定表 14 行（每行一条断言：Next 与 Reason）
//	D. 无证据卡不得上线（四种 409 都能造出来；409 之后 stage 一个字都没改）
//	E. 一键回退：分母 / 分子 / read-after-write；retired 409 不计入分母
//	F. 指标可复现：同指纹 → 不写第二行 → 返回同一张卡
//	G. degraded 显式标注（两条既有报表都带出，且判据只有一个）
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// fake：AIEvalRepo 的内存替身（含 T-48 的三个新方法）
// ---------------------------------------------------------------------------

type gateFakeRepo struct {
	AIEvalRepo

	models   []mechops.AnomalyModel
	results  []mechops.AnomalyResult
	daysRows map[uint64]int // model_id → 观测行天数
	inserted int
}

func newGateFakeRepo(now time.Time) *gateFakeRepo {
	merge := mechops.MergeParams{}
	quality := mechops.QualityParams{}
	return &gateFakeRepo{
		models: []mechops.AnomalyModel{
			{
				ID: 1, ModelCode: mechops.AnomalyModelCodeMerge, Kind: mechops.AnomalyKindMerge,
				Stage: mechops.AnomalyStageShadow, StageEnteredAt: now, ModelVersion: 1,
				ParamsJSON: merge.JSON(), ParamsHash: merge.Hash(), Enabled: true,
			},
			{
				ID: 2, ModelCode: mechops.AnomalyModelCodeRootCauseQuality, Kind: mechops.AnomalyKindRootCause,
				Stage: mechops.AnomalyStageShadow, StageEnteredAt: now, ModelVersion: 1,
				ParamsJSON: quality.JSON(), ParamsHash: quality.Hash(), Enabled: true,
			},
		},
		daysRows: map[uint64]int{},
	}
}

func (f *gateFakeRepo) model(code string) *mechops.AnomalyModel {
	for i := range f.models {
		if f.models[i].ModelCode == code {
			return &f.models[i]
		}
	}
	return nil
}

func (f *gateFakeRepo) GetAnomalyModel(_ context.Context, code string) (*mechops.AnomalyModel, error) {
	m := f.model(code)
	if m == nil {
		return nil, nil
	}
	cp := *m
	return &cp, nil
}

func (f *gateFakeRepo) ListAnomalyModels(_ context.Context, kind string) ([]mechops.AnomalyModel, error) {
	out := []mechops.AnomalyModel{}
	for _, m := range f.models {
		if kind != "" && m.Kind != kind {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

func (f *gateFakeRepo) InsertAnomalyResults(_ context.Context, rows []mechops.AnomalyResult) (int, error) {
	n := 0
	for _, row := range rows {
		dup := false
		for _, ex := range f.results {
			if ex.ModelID == row.ModelID && ex.SubjectType == row.SubjectType && ex.SubjectID == row.SubjectID {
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
	f.inserted += n
	return n, nil
}

func (f *gateFakeRepo) GetAnomalyResult(_ context.Context, modelID uint64, st string, sid uint64) (*mechops.AnomalyResult, error) {
	for i := range f.results {
		r := f.results[i]
		if r.ModelID == modelID && r.SubjectType == st && r.SubjectID == sid {
			return &r, nil
		}
	}
	return nil, nil
}

func (f *gateFakeRepo) ListAnomalyResults(_ context.Context, q AnomalyResultQuery) ([]mechops.AnomalyResult, int64, error) {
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

func (f *gateFakeRepo) ListAnomalyResultsByModel(_ context.Context, modelID uint64, st string, limit int) ([]mechops.AnomalyResult, error) {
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

func (f *gateFakeRepo) CountAnomalyResultDays(_ context.Context, modelID uint64, subjectType string, _, _ time.Time) (AnomalyDaySpan, error) {
	if subjectType == "" {
		return AnomalyDaySpan{}, nil
	}
	return AnomalyDaySpan{Days: f.daysRows[modelID]}, nil
}

func (f *gateFakeRepo) CountEvalCases(_ context.Context, kind string) (int, error) {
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

func (f *gateFakeRepo) CountUnattributedEvalCases(_ context.Context, subjectType string) (int, error) {
	n := 0
	for _, r := range f.results {
		if r.ModelID == 0 && r.SubjectType == subjectType {
			n++
		}
	}
	return n, nil
}

func (f *gateFakeRepo) SetAnomalyModelStage(_ context.Context, code, stage string, enabled bool, _ string, now time.Time) (ModelStageWrite, error) {
	m := f.model(code)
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

func (f *gateFakeRepo) ScanMergeInput(_ context.Context, _ MergeScanQuery) ([]MergeRow, int64, error) {
	return []MergeRow{}, 0, nil
}

// gateFakeLabels 只实现 CountAlertLabels（其余嵌接口）。
type gateFakeLabels struct {
	LabelRepo
	count int
}

func (f *gateFakeLabels) CountAlertLabels(_ context.Context, _, _ time.Time) (int, error) {
	return f.count, nil
}

// ListLabelsForExport 是归并报表要用的一段：空集（"还没有标注"是正常状态）。
func (f *gateFakeLabels) ListLabelsForExport(_ context.Context, _ LabelExportQuery) ([]LabelExportRow, int64, error) {
	return []LabelExportRow{}, 0, nil
}

// gateFakeAlerts 让 RootCauses 在"没有告警可查"时**返回错误**而不是炸掉。
//
// 评测台的卡只依赖 AIEval + Labels；而 RootCauses 要查告警、资源、拓扑。
// 这些端口在"只装配了评测台"的场景里是 nil —— 一个会 panic 的 nil 会把它变成
// 一次崩溃，而"这条金标案例的根因算不出来"本来就该是一个**可见的读数**
// （明细标 root_cause_unavailable，不进分母、也不当成命中）。
type gateFakeAlerts struct {
	AlertRepo
}

func (f *gateFakeAlerts) GetIncident(_ context.Context, _ uint64) (*IncidentRow, error) {
	return nil, errors.New("mechops: alert not found (test stub)")
}

// ---------------------------------------------------------------------------
// A. 三份金标集的规模与三态
// ---------------------------------------------------------------------------

func TestT48GoldenScaleThreeStates(t *testing.T) {
	ctx := context.Background()
	sys := Scope{IsSuperuser: true}

	// ---- 空库：三份都 unverified / no_golden_set，一个 pass 都不许有 ----
	repo := newGateFakeRepo(time.Now())
	labels := &gateFakeLabels{count: 0}
	svc := newService(Options{AIEval: repo, Labels: labels})
	view, err := svc.GoldenCases(ctx, sys, GoldenCasesQuery{})
	if err != nil {
		t.Fatalf("GoldenCases: %v", err)
	}
	if len(view.Facets) != 3 {
		t.Fatalf("facets = %d，want 3", len(view.Facets))
	}
	for _, f := range view.Facets {
		if f.Verdict != mechops.VerdictUnverified || f.VerdictReason != mechops.VerdictReasonNoGoldenSet {
			t.Errorf("%s 空库 = (%s, %s)，want (unverified, no_golden_set)", f.Facet, f.Verdict, f.VerdictReason)
		}
		if f.Verdict == mechops.VerdictPass {
			t.Errorf("%s 空库给了 pass —— 一个都不许有", f.Facet)
		}
		if f.Present {
			t.Errorf("%s 空库 present=true", f.Facet)
		}
	}
	if view.Total != 0 {
		t.Errorf("total = %d，want 0", view.Total)
	}

	// ---- 目标规模逐值断言（500 / 200 / 300）与门槛（200 / 200 / 300）----
	want := map[string][2]int{
		mechops.GoldenFacetAlertLabels:    {mechops.GoldenMinAlertLabels, mechops.GoldenTargetAlertLabels},
		mechops.GoldenFacetRootCauseCases: {mechops.GoldenMinRootCauseCases, mechops.GoldenTargetRootCauseCases},
		mechops.GoldenFacetKnowledgeQA:    {mechops.GoldenMinKnowledgeQA, mechops.GoldenTargetKnowledgeQA},
	}
	for _, f := range view.Facets {
		w := want[f.Facet]
		if f.Min != w[0] || f.Target != w[1] {
			t.Errorf("%s 的 (min,target) = (%d,%d)，want (%d,%d)", f.Facet, f.Min, f.Target, w[0], w[1])
		}
	}
	if want[mechops.GoldenFacetAlertLabels][1] != 500 ||
		want[mechops.GoldenFacetRootCauseCases][1] != 200 ||
		want[mechops.GoldenFacetKnowledgeQA][1] != 300 {
		t.Fatal("三份目标规模不是 500/200/300")
	}

	// ---- 199 条根因案例：fail（不是 pass、也不是 unverified）----
	for i := 0; i < 199; i++ {
		repo.results = append(repo.results, mechops.AnomalyResult{
			ModelID: 2, ModelVersion: 1, SubjectType: mechops.AnomalySubjectEval,
			SubjectID: uint64(i + 1), Verdict: mechops.VerdictUnverified,
			VerdictReason: mechops.VerdictReasonNoSamples, PayloadJSON: "{}",
		})
	}
	labels.count = 512 // 告警面够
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
		t.Fatalf("rootcause actual = %d，want 199", rc.Actual)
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

	// ---- 200 条根因案例 + 300 条问答（model_id=0）：三份全 pass ----
	repo.results = append(repo.results, mechops.AnomalyResult{
		ModelID: 2, ModelVersion: 1, SubjectType: mechops.AnomalySubjectEval,
		SubjectID: 200, Verdict: mechops.VerdictUnverified,
		VerdictReason: mechops.VerdictReasonNoSamples, PayloadJSON: "{}",
	})
	for i := 0; i < 300; i++ {
		repo.results = append(repo.results, mechops.AnomalyResult{
			ModelID: 0, ModelVersion: 0, SubjectType: mechops.AnomalySubjectEval,
			SubjectID: uint64(i + 1), Verdict: mechops.VerdictUnverified,
			VerdictReason: mechops.VerdictReasonNoSamples, PayloadJSON: "{}",
		})
	}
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
		t.Errorf("total = %d，want 1012", view.Total)
	}

	// ---- facet 过滤 + 非法 facet ----
	only, err := svc.GoldenCases(ctx, sys, GoldenCasesQuery{Facet: mechops.GoldenFacetKnowledgeQA})
	if err != nil {
		t.Fatalf("GoldenCases(facet): %v", err)
	}
	if len(only.Facets) != 1 || only.Facets[0].Actual != 300 {
		t.Errorf("facet 过滤 = %+v", only.Facets)
	}
	if _, err := svc.GoldenCases(ctx, sys, GoldenCasesQuery{Facet: "nope"}); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("非法 facet 的错误 = %v，want 400", err)
	}
}

// ---------------------------------------------------------------------------
// B. 金标条目行：三态 + 幂等
// ---------------------------------------------------------------------------

func TestT48ImportGoldenCasesIdempotent(t *testing.T) {
	ctx := context.Background()
	repo := newGateFakeRepo(time.Now())
	svc := newService(Options{AIEval: repo, Labels: &gateFakeLabels{}})
	in := GoldenImportInput{
		Facet: mechops.GoldenFacetRootCauseCases,
		Items: []mechops.GoldenImportItem{
			{CaseID: 41, IncidentID: 9001, ResourceID: 7001, FaultCode: "FAULT_POWER_OFF",
				ScoringVersion: RootCauseScoringVersion},
			{CaseID: 42, IncidentID: 9002, ResourceID: 7002, FaultCode: "FAULT_POWER_OFF",
				ScoringVersion: RootCauseScoringVersion},
		},
	}
	out, err := svc.ImportGoldenCases(ctx, Scope{UserName: "admin@example.test"}, in)
	if err != nil {
		t.Fatalf("ImportGoldenCases: %v", err)
	}
	if out.Written != 2 || out.Skipped != 0 || out.NextSeq != 43 {
		t.Fatalf("首次录入 = written %d / skipped %d / next %d，want 2/0/43",
			out.Written, out.Skipped, out.NextSeq)
	}

	// 重放同一批 → 幂等：written 0、skipped 2、duplicates 2（不报错、不写第二行）
	again, err := svc.ImportGoldenCases(ctx, Scope{UserName: "admin@example.test"}, in)
	if err != nil {
		t.Fatalf("重放 ImportGoldenCases: %v", err)
	}
	if again.Written != 0 || again.Skipped != 2 || again.Duplicates != 2 {
		t.Fatalf("重放 = written %d / skipped %d / duplicates %d，want 0/2/2",
			again.Written, again.Skipped, again.Duplicates)
	}

	// 行形状：subject_type=eval、verdict=unverified、reason=no_samples、score=NULL
	rows, _ := repo.ListAnomalyResultsByModel(ctx, 2, mechops.AnomalySubjectEval, 100)
	if len(rows) != 2 {
		t.Fatalf("eval 行 = %d，want 2（重放不得写第二行）", len(rows))
	}
	for _, r := range rows {
		if r.Verdict != mechops.VerdictUnverified || r.VerdictReason != mechops.VerdictReasonNoSamples {
			t.Errorf("金标行 = (%s, %s)，want (unverified, no_samples)", r.Verdict, r.VerdictReason)
		}
		if r.Score != nil {
			t.Errorf("金标行 score = %d，want NULL（unverified ⟺ score NULL 是 panic 守卫）", *r.Score)
		}
		// payload 的前五个键是 T-47 的 goldenCasesOf 要读的
		var payload map[string]any
		if jerr := json.Unmarshal([]byte(r.PayloadJSON), &payload); jerr != nil {
			t.Fatalf("payload 不是 JSON: %v", jerr)
		}
		for _, k := range []string{"case_id", "incident_id", "resource_id", "fault_code", "scoring_version"} {
			if _, ok := payload[k]; !ok {
				t.Errorf("payload 缺 T-47 要读的键 %q", k)
			}
		}
		if payload["facet"] != mechops.GoldenFacetRootCauseCases {
			t.Errorf("payload.facet = %v", payload["facet"])
		}
		if payload["imported_by"] != "admin@example.test" {
			t.Errorf("payload.imported_by = %v，want 调用方", payload["imported_by"])
		}
	}

	// 不认识的 scoring_version → 400（不猜、不默认用最新）
	bad := GoldenImportInput{
		Facet: mechops.GoldenFacetRootCauseCases,
		Items: []mechops.GoldenImportItem{
			{IncidentID: 1, ResourceID: 2, ScoringVersion: "rc-v9"},
		},
	}
	if _, ierr := svc.ImportGoldenCases(ctx, Scope{}, bad); !errors.Is(ierr, errs.ErrInvalid) {
		t.Errorf("未知 scoring_version 的错误 = %v，want 400", ierr)
	}
	// alert_labels 面不接受录入（那 500 条的产出方式是关单三问）
	noImport := GoldenImportInput{Facet: mechops.GoldenFacetAlertLabels, Items: in.Items}
	if _, ierr := svc.ImportGoldenCases(ctx, Scope{}, noImport); !errors.Is(ierr, errs.ErrInvalid) {
		t.Errorf("alert_labels 录入的错误 = %v，want 400", ierr)
	}
	// 超批量上限 → 400
	tooMany := GoldenImportInput{Facet: mechops.GoldenFacetRootCauseCases}
	for i := 0; i < mechops.GoldenImportMaxBatch+1; i++ {
		tooMany.Items = append(tooMany.Items, in.Items[0])
	}
	if _, ierr := svc.ImportGoldenCases(ctx, Scope{}, tooMany); !errors.Is(ierr, errs.ErrInvalid) {
		t.Errorf("超批量上限的错误 = %v，want 400", ierr)
	}
}

// TestT48KnowledgeEvalCaseNeedsPublishedEntry 守「问答金标挂在已发布条目上」。
func TestT48KnowledgeEvalCaseNeedsPublishedEntry(t *testing.T) {
	ctx := context.Background()
	repo := newGateFakeRepo(time.Now())
	knowledge := newFakeKnowledgeRepo()
	draft := knowledge.put(&mechops.KnowledgeEntry{
		EntryCode: "KB-202612-0001", Title: "draft", Status: mechops.KnowledgeStatusDraft,
		FaultCode: "FAULT_POWER_OFF",
	})
	svc := newService(Options{AIEval: repo, KnowledgeRepo: knowledge})

	// 草稿 → 409（details 带 status）
	if _, err := svc.ImportKnowledgeEvalCase(ctx, Scope{UserName: "a@b"}, draft.EntryCode, "怎么修？", false); !errors.Is(err, ErrKnowledgeNotPublished) {
		t.Fatalf("草稿条目录知识问答金标 = %v，want 409 knowledge_not_published", err)
	}
	// 不存在的条目 → 404
	if _, err := svc.ImportKnowledgeEvalCase(ctx, Scope{}, "KB-NOPE", "怎么修？", false); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("不存在的条目 = %v，want 404", err)
	}

	// 已发布 → 201，且落在 model_id=0、subject_type='eval'
	pub := knowledge.put(&mechops.KnowledgeEntry{
		EntryCode: "KB-202612-0002", Title: "published", Status: mechops.KnowledgeStatusPublished,
		FaultCode: "FAULT_POWER_OFF",
	})
	out, err := svc.ImportKnowledgeEvalCase(ctx, Scope{UserName: "admin@example.test"}, pub.EntryCode, "主备电源怎么倒？", false)
	if err != nil {
		t.Fatalf("ImportKnowledgeEvalCase: %v", err)
	}
	if out.Written != 1 || out.Seq != 1 || out.Facet != mechops.GoldenFacetKnowledgeQA {
		t.Fatalf("录入结果 = %+v，want written 1 / seq 1 / knowledge_qa", out)
	}
	// 幂等：同条目同问题 → 不写第二行
	again, err := svc.ImportKnowledgeEvalCase(ctx, Scope{}, pub.EntryCode, "主备电源怎么倒？", false)
	if err != nil {
		t.Fatalf("重放: %v", err)
	}
	if !again.Idempotent || again.Written != 0 || again.Seq != 1 {
		t.Fatalf("重放 = %+v，want idempotent / written 0 / seq 1", again)
	}
	// model_id = 0 ⇒ CountEvalCases（按 kind JOIN）看不见它，CountUnattributedEvalCases 看得见
	if n, _ := repo.CountEvalCases(ctx, mechops.AnomalyKindRootCause); n != 0 {
		t.Errorf("CountEvalCases(rootcause) = %d，want 0（model_id=0 不进任何 kind 的分母）", n)
	}
	if n, _ := repo.CountUnattributedEvalCases(ctx, mechops.AnomalySubjectEval); n != 1 {
		t.Errorf("CountUnattributedEvalCases = %d，want 1", n)
	}
}

// ---------------------------------------------------------------------------
// C. 闸门判定表（14 行，逐行断言 Next 与 Reason）
// ---------------------------------------------------------------------------

// gateStat 是判定表里的一行。
type gateStat struct {
	name  string
	stage string
	// elapsed 是 now - stageEnteredAt
	elapsed    time.Duration
	stats      mechops.StageGateStats
	wantNext   string
	wantReason string
}

func TestT48GateVerdictTable(t *testing.T) {
	now := time.Now()
	pass := mechops.StageGateStats{
		EvidenceCardPresent: true, EvidenceCardFresh: true, EvidenceCardUnexpired: true,
		EvidenceCardAllPass: true, GoldenComplete: true, DaysWithData: 3,
	}
	// 14 行：设计 §4.3 的判定表逐行 → 一条断言。
	rows := []gateStat{
		{name: "retired 终态", stage: StageRetired, elapsed: 40 * 24 * time.Hour, stats: pass,
			wantNext: "", wantReason: StageReasonTerminal},
		{name: "shadow 窗口未满", stage: StageShadow, elapsed: 3 * 24 * time.Hour, stats: pass,
			wantNext: "", wantReason: StageReasonWaitShadow},
		{name: "shadow 无观测行", stage: StageShadow, elapsed: 15 * 24 * time.Hour,
			stats:    mechops.StageGateStats{EvidenceCardPresent: true, EvidenceCardFresh: true, EvidenceCardUnexpired: true, EvidenceCardAllPass: true, GoldenComplete: true},
			wantNext: "", wantReason: mechops.GateReasonNoSamples},
		{name: "shadow 无证据卡", stage: StageShadow, elapsed: 15 * 24 * time.Hour,
			stats:    mechops.StageGateStats{DaysWithData: 3},
			wantNext: "", wantReason: mechops.GateReasonNoEvidenceCard},
		{name: "shadow 卡不匹配", stage: StageShadow, elapsed: 15 * 24 * time.Hour,
			stats: mechops.StageGateStats{DaysWithData: 3, EvidenceCardPresent: true,
				EvidenceCardUnexpired: true, EvidenceCardAllPass: true, GoldenComplete: true},
			wantNext: "", wantReason: mechops.GateReasonCardStale},
		{name: "shadow 卡过期", stage: StageShadow, elapsed: 15 * 24 * time.Hour,
			stats: mechops.StageGateStats{DaysWithData: 3, EvidenceCardPresent: true,
				EvidenceCardFresh: true, EvidenceCardAllPass: true, GoldenComplete: true},
			wantNext: "", wantReason: mechops.GateReasonCardExpired},
		{name: "shadow 金标不全", stage: StageShadow, elapsed: 15 * 24 * time.Hour,
			stats: mechops.StageGateStats{DaysWithData: 3, EvidenceCardPresent: true,
				EvidenceCardFresh: true, EvidenceCardUnexpired: true, EvidenceCardAllPass: true},
			wantNext: "", wantReason: mechops.GateReasonGoldenIncomplete},
		{name: "shadow 卡判定不是 pass", stage: StageShadow, elapsed: 15 * 24 * time.Hour,
			stats: mechops.StageGateStats{DaysWithData: 3, EvidenceCardPresent: true,
				EvidenceCardFresh: true, EvidenceCardUnexpired: true, GoldenComplete: true},
			wantNext: "", wantReason: mechops.GateReasonCardUnverified},
		{name: "shadow 全过 → canary", stage: StageShadow, elapsed: 15 * 24 * time.Hour, stats: pass,
			wantNext: StageCanary, wantReason: mechops.GateReasonReadyToCanary},
		{name: "canary 窗口未满", stage: StageCanary, elapsed: 7 * 24 * time.Hour, stats: pass,
			wantNext: "", wantReason: StageReasonWaitCanary},
		{name: "canary 中心超限", stage: StageCanary, elapsed: 30 * 24 * time.Hour,
			stats: func() mechops.StageGateStats {
				s := pass
				s.CanarySites = CanaryMaxSites + 1
				return s
			}(),
			wantNext: "", wantReason: mechops.GateReasonCanarySitesExceeded},
		{name: "canary 卡过期", stage: StageCanary, elapsed: 30 * 24 * time.Hour,
			stats: mechops.StageGateStats{DaysWithData: 3, CanarySites: 2, EvidenceCardPresent: true,
				EvidenceCardFresh: true, EvidenceCardAllPass: true, GoldenComplete: true},
			wantNext: "", wantReason: mechops.GateReasonCardExpired},
		{name: "canary 全过 → active", stage: StageCanary, elapsed: 30 * 24 * time.Hour,
			stats: func() mechops.StageGateStats {
				s := pass
				s.CanarySites = 2
				return s
			}(),
			wantNext: StageActive, wantReason: mechops.GateReasonReadyToActive},
		{name: "active 留在原地", stage: StageActive, elapsed: 90 * 24 * time.Hour, stats: pass,
			wantNext: "", wantReason: StageReasonStay},
	}
	if len(rows) != 14 {
		t.Fatalf("判定表 = %d 行，want 14", len(rows))
	}
	for _, row := range rows {
		v := aiModelStageVerdict(row.stage, now.Add(-row.elapsed), row.stats, now)
		if v.Next != row.wantNext || v.Reason != row.wantReason {
			t.Errorf("%s：得到 (next=%q, reason=%q)，want (next=%q, reason=%q)",
				row.name, v.Next, v.Reason, row.wantNext, row.wantReason)
		}
		if v.Detail == "" {
			t.Errorf("%s：detail 为空（卡住必须说得出为什么）", row.name)
		}
	}
	// candidate 不会自己动（时间不会替人做决定）
	cand := aiModelStageVerdict(StageCandidate, now.Add(-90*24*time.Hour), pass, now)
	if cand.Next != "" || cand.Reason != StageReasonManualPromotion {
		t.Errorf("candidate = (%q, %q)，want (\"\", manual_promotion_required)", cand.Next, cand.Reason)
	}
}

// ---------------------------------------------------------------------------
// D. 无证据卡不得上线（四种 409 都能造出来；409 之后 stage 一个字都没改）
// ---------------------------------------------------------------------------

func TestT48PromoteBlockedWithoutEvidenceCard(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	svc, repo := newGateService(t, now)

	// 影子窗口要满（否则先撞时间闸，看不到证据卡闸）
	rc := repo.model(mechops.AnomalyModelCodeRootCauseQuality)
	rc.StageEnteredAt = now.Add(-15 * 24 * time.Hour)
	repo.daysRows[2] = 5
	rc.ParamsHash = mechops.QualityParams{}.Hash()
	rc.ModelVersion = 1

	cases := []struct {
		name       string
		inject     func()
		wantReason string
	}{
		{name: "① 无卡", inject: func() {}, wantReason: mechops.GateReasonNoEvidenceCard},
		{name: "② 参数变了（卡作废）", inject: func() {
			injectCard(t, repo, rc, now, true, now.Add(30*24*time.Hour), true)
			rc.ParamsHash = "deadbeef" // 改了参数 ⇒ 卡与当前不匹配
		}, wantReason: mechops.GateReasonCardStale},
		{name: "③ 卡过期", inject: func() {
			rc.ParamsHash = mechops.QualityParams{}.Hash()
			injectCard(t, repo, rc, now, true, now.Add(-time.Hour), true)
		}, wantReason: mechops.GateReasonCardExpired},
		{name: "④ 卡判定不是 pass", inject: func() {
			injectCard(t, repo, rc, now, true, now.Add(30*24*time.Hour), false)
		}, wantReason: mechops.GateReasonCardUnverified},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 每一轮都从干净状态起：只保留本轮的卡
			repo.results = nil
			rc.Stage = mechops.AnomalyStageShadow
			rc.Enabled = true
			tc.inject()
			before := rc.Stage

			_, err := svc.MoveModelStage(ctx, Scope{UserName: "admin@example.test"}, rc.ModelCode,
				ModelStageInput{Action: ModelStageActionPromote, Reason: "想上线"})
			if err == nil {
				t.Fatal("promote 在没有可用证据卡时成功了")
			}
			if !errors.Is(err, ErrEvidenceCardRequired) {
				t.Fatalf("错误 = %v，want mechops.evidence_card_required", err)
			}
			if !errors.Is(err, errs.ErrConflict) {
				t.Fatalf("错误 %v 没有命中 errs.ErrConflict（409）", err)
			}
			var detailed interface{ ErrorDetail() any }
			if !errors.As(err, &detailed) {
				t.Fatal("409 没有 details 载体")
			}
			detail, ok := detailed.ErrorDetail().(EvidenceCardDetail)
			if !ok {
				t.Fatalf("details 类型 = %T，want EvidenceCardDetail", detailed.ErrorDetail())
			}
			if detail.BlockReason != tc.wantReason {
				t.Errorf("block_reason = %q，want %q", detail.BlockReason, tc.wantReason)
			}
			if detail.NextStep == "" || detail.Detail == "" {
				t.Errorf("details 缺下一步/原因：%+v（只报错不给下一步不算通过）", detail)
			}
			// 门禁不是提示：stage 一个字都没改
			if repo.model(rc.ModelCode).Stage != before {
				t.Errorf("被拒后 stage 变成了 %q，want %q", repo.model(rc.ModelCode).Stage, before)
			}
			_ = i
		})
	}
}

// TestT48PromoteSucceedsWithFreshPassingCard 守"卡在且全过 → 200 + read-after-write"。
func TestT48PromoteSucceedsWithFreshPassingCard(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	svc, repo := newGateService(t, now)
	rc := repo.model(mechops.AnomalyModelCodeRootCauseQuality)
	rc.StageEnteredAt = now.Add(-15 * 24 * time.Hour)
	repo.daysRows[2] = 5
	injectCard(t, repo, rc, now, true, now.Add(30*24*time.Hour), true)

	out, err := svc.MoveModelStage(ctx, Scope{UserName: "admin@example.test"}, rc.ModelCode,
		ModelStageInput{Action: ModelStageActionPromote, Reason: "影子两周 + 证据卡全过"})
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	if out.From != StageShadow || out.To != StageCanary {
		t.Errorf("迁移 = %s → %s，want shadow → canary", out.From, out.To)
	}
	if out.Readback.Stage != StageCanary || !out.Readback.Enabled {
		t.Errorf("readback = %+v，want canary + enabled", out.Readback)
	}
	// 到了 canary 仍然是 degraded（还没全量 ⇒ AI 结论没生效）
	if !out.Degraded || out.DegradeReason != mechops.DegradeReasonStageNotActive {
		t.Errorf("canary 的 degraded = (%v, %q)，want (true, stage_not_active)", out.Degraded, out.DegradeReason)
	}
	if repo.model(rc.ModelCode).Stage != StageCanary {
		t.Errorf("库里的 stage = %q，want canary", repo.model(rc.ModelCode).Stage)
	}
}

// ---------------------------------------------------------------------------
// E. 一键回退：分母 / 分子 / read-after-write；retired 不计入分母
// ---------------------------------------------------------------------------

func TestT48RollbackSuccessRateAndReadAfterWrite(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	svc, repo := newGateService(t, now)
	rc := repo.model(mechops.AnomalyModelCodeRootCauseQuality)
	injectCard(t, repo, rc, now, true, now.Add(30*24*time.Hour), true)

	// 分母 = 合法回退请求（起点 ∈ canary / active / shadow）；分子 = 200 且回读
	// stage==shadow && enabled==false。retired 是 409 的终态 —— 单独一个"拒绝"桶。
	denominator, numerator, rejected := 0, 0, 0
	for _, start := range []string{StageCanary, StageActive, StageShadow} {
		rc.Stage = start
		rc.Enabled = true
		denominator++

		out, err := svc.MoveModelStage(ctx, Scope{UserName: "admin@example.test"}, rc.ModelCode,
			ModelStageInput{Action: ModelStageActionRollback, Reason: "质量回归"})
		if err != nil {
			t.Errorf("从 %s 回退失败：%v", start, err)
			continue
		}
		if out.Readback.Stage == StageShadow && !out.Readback.Enabled {
			numerator++
		} else {
			t.Errorf("从 %s 回退后 readback = %+v，want shadow + disabled", start, out.Readback)
		}
		if out.TookMS >= 30000 {
			t.Errorf("回退耗时 %dms ≥ 30s", out.TookMS)
		}
		if start == StageShadow && !out.AlreadyInTarget {
			t.Error("shadow 起点回退应当是幂等（already_in_target=true）")
		}
		// 「下一次请求立刻看到」的机读形式：回读（read-after-write）就是它
		live, gerr := repo.GetAnomalyModel(ctx, rc.ModelCode)
		if gerr != nil || live == nil {
			t.Fatalf("回读模型: %v", gerr)
		}
		if live.Stage != StageShadow || live.Enabled {
			t.Errorf("回退后库里 = (%s, enabled=%v)，want (shadow, false)", live.Stage, live.Enabled)
		}
		// 回退之后必须重新攒影子两周（stage_entered_at 被重置）
		if d := now.Sub(live.StageEnteredAt); d > time.Minute {
			t.Errorf("回退没有重置 stage_entered_at（差 %s）", d)
		}
	}

	// retired 起点 → 409 stage_terminal，且**不计入分母**
	rc.Stage = StageRetired
	_, err := svc.MoveModelStage(ctx, Scope{}, rc.ModelCode,
		ModelStageInput{Action: ModelStageActionRollback, Reason: "试试"})
	if err == nil || !errors.Is(err, ErrModelStageTerminal) {
		t.Fatalf("retired 起点回退 = %v，want 409 stage_terminal", err)
	}
	if errors.Is(err, ErrEvidenceCardRequired) {
		t.Error("retired 被报成了证据卡问题（两族不混）")
	}
	rejected++
	if repo.model(rc.ModelCode).Stage != StageRetired {
		t.Error("retired 被改走了 —— 终态不可动")
	}

	// 把两个数打印出来（验收要求 t.Logf）
	t.Logf("回退 %d/%d（拒绝 %d 条 retired 终态，不计入分母）", numerator, denominator, rejected)
	if numerator != denominator {
		t.Fatalf("回退成功率 %d/%d ≠ 100%%", numerator, denominator)
	}

	// 回退之后：gate.can_promote=false，且 block_reason 必须说得出为什么
	// （stage_entered_at 被重置 ⇒ 时间闸先响：shadow_window_not_elapsed）。
	rc.Stage = StageShadow
	rc.Enabled = true
	rc.StageEnteredAt = now
	list, lerr := svc.AnomalyModels(ctx, Scope{})
	if lerr != nil {
		t.Fatalf("AnomalyModels: %v", lerr)
	}
	for _, item := range list.Items {
		if item.ModelCode != rc.ModelCode {
			continue
		}
		if item.Gate.CanPromote {
			t.Error("回退之后 can_promote 还是 true —— 必须重新攒影子两周")
		}
		if item.Gate.BlockReason != StageReasonWaitShadow {
			t.Errorf("回退后 block_reason = %q，want %q", item.Gate.BlockReason, StageReasonWaitShadow)
		}
	}
}

// ---------------------------------------------------------------------------
// F. 指标可复现：同指纹 → 不写第二行 → 返回同一张卡
// ---------------------------------------------------------------------------

func TestT48EvidenceCardIdempotentUnderSameFingerprint(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	repo := newGateFakeRepo(now)
	repo.daysRows[2] = 3
	labels := &gateFakeLabels{count: 512}
	svc := newService(Options{AIEval: repo, Labels: labels, Alerts: &gateFakeAlerts{}})
	scope := Scope{UserName: "admin@example.test"}

	// 两条金标案例（RootCauses 在只有 AIEval 装配的 svc 里会失败 → 明细标
	// root_cause_unavailable、不进分母；卡仍然可出，指纹照样稳定）。
	seedGoldenCases(t, repo, 2, 2, now)

	in := EvidenceCardInput{
		Owner:          "admin@example.test",
		ReviewDueAt:    now.Add(30 * 24 * time.Hour),
		CanarySites:    []string{"G3", "G5"},
		RollbackRecipe: `POST /v1/mechops/ai-eval/models/rootcause.quality.v1/stage {"action":"rollback","reason":"..."}`,
	}
	first, err := svc.IssueEvidenceCard(ctx, scope, mechops.AnomalyModelCodeRootCauseQuality, in)
	if err != nil {
		t.Fatalf("IssueEvidenceCard: %v", err)
	}
	if first.Written != 1 || first.Idempotent {
		t.Fatalf("首次出卡 = written %d / idempotent %v，want 1 / false", first.Written, first.Idempotent)
	}

	// 同一份金标 + 同一 params_hash + 同一卡面 → 第二次
	second, err := svc.IssueEvidenceCard(ctx, scope, mechops.AnomalyModelCodeRootCauseQuality, in)
	if err != nil {
		t.Fatalf("重跑 IssueEvidenceCard: %v", err)
	}
	if second.Fingerprint != first.Fingerprint {
		t.Errorf("两次 fingerprint 不等：%s vs %s", first.Fingerprint, second.Fingerprint)
	}
	if second.GoldenDigest != first.GoldenDigest {
		t.Errorf("两次 golden_digest 不等：%s vs %s", first.GoldenDigest, second.GoldenDigest)
	}
	if !second.Idempotent || second.Written != 0 {
		t.Errorf("第二次 = idempotent %v / written %d，want true / 0", second.Idempotent, second.Written)
	}
	if second.CardID != first.CardID || second.RunNo != first.RunNo {
		t.Errorf("第二次 card_id = %d/%d，want 同一张卡 %d/%d",
			second.CardID, second.RunNo, first.CardID, first.RunNo)
	}
	if second.Readings != first.Readings {
		t.Errorf("两次 readings 不等：%+v vs %+v", second.Readings, first.Readings)
	}
	// 卡只有一张（撞指纹不写第二行）
	cards, _ := repo.ListAnomalyResultsByModel(ctx, 2, mechops.AnomalySubjectEvalCase, 100)
	if len(cards) != 1 {
		t.Fatalf("eval_case 行 = %d，want 1（同指纹不得写第二张卡）", len(cards))
	}
	// 结果表那一列是主指标；merge 的卡那一列恒 unverified/unknown_metric，
	// rootcause 的卡由 Top-5 命中率算（0/0 → unverified/no_samples）。
	if cards[0].Verdict != mechops.VerdictUnverified {
		t.Errorf("列上的 verdict = %q（0 条可算样本），want unverified", cards[0].Verdict)
	}

	// ---- 反例 ①：改一条金标案例的 resource_id → golden_digest 变 → 新卡 ----
	for i := range repo.results {
		if repo.results[i].ModelID != 2 || repo.results[i].SubjectType != mechops.AnomalySubjectEval {
			continue
		}
		var payload map[string]any
		if jerr := json.Unmarshal([]byte(repo.results[i].PayloadJSON), &payload); jerr != nil {
			t.Fatalf("payload: %v", jerr)
		}
		payload["resource_id"] = float64(999999)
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

	// ---- 反例 ②：改 params_json 一个数 → params_hash 变 → 又一张新卡 ----
	m := repo.model(mechops.AnomalyModelCodeRootCauseQuality)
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
	// 旧卡不被改写（append-only）：历史成绩留着
	if got, _ := repo.ListAnomalyResultsByModel(ctx, 2, mechops.AnomalySubjectEvalCase, 100); len(got) != 3 {
		t.Errorf("eval_case 行 = %d，want 3（旧卡留着，不改写）", len(got))
	}
}

// TestT48EvidenceCardFaceRejectsBadInput 守卡面四道校验（owner / 到期日 / 中心数 / 回退配方）。
func TestT48EvidenceCardFaceRejectsBadInput(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	repo := newGateFakeRepo(now)
	svc := newService(Options{AIEval: repo, Labels: &gateFakeLabels{}})
	code := mechops.AnomalyModelCodeRootCauseQuality
	ok := EvidenceCardInput{
		Owner: "admin@example.test", ReviewDueAt: now.Add(24 * time.Hour),
		RollbackRecipe: "POST stage {action:rollback}",
	}

	// owner 空（且调用方也没有名字）→ 400 + details.field
	noOwner := ok
	noOwner.Owner = ""
	if _, err := svc.IssueEvidenceCard(ctx, Scope{}, code, noOwner); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("owner 空 = %v，want 400", err)
	}
	// 到期复核日缺失 → 400
	noDue := ok
	noDue.ReviewDueAt = time.Time{}
	if _, err := svc.IssueEvidenceCard(ctx, Scope{}, code, noDue); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("review_due_at 缺失 = %v，want 400", err)
	}
	// 到期复核日已过 → 400
	pastDue := ok
	pastDue.ReviewDueAt = now.Add(-time.Hour)
	if _, err := svc.IssueEvidenceCard(ctx, Scope{}, code, pastDue); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("review_due_at 已过 = %v，want 400", err)
	}
	// 回退配方为空 → 400（"出了事不知道怎么退"的卡拒收）
	noRecipe := ok
	noRecipe.RollbackRecipe = "  "
	if _, err := svc.IssueEvidenceCard(ctx, Scope{}, code, noRecipe); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("rollback_recipe 空 = %v，want 400", err)
	}
	// 灰度中心超 CanaryMaxSites → 400 + details
	tooMany := ok
	tooMany.CanarySites = []string{"G1", "G2", "G3"}
	_, err := svc.IssueEvidenceCard(ctx, Scope{}, code, tooMany)
	if !errors.Is(err, ErrCanarySitesTooMany) || !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("canary_sites 超限 = %v，want 400 mechops.canary_sites_too_many", err)
	}
	var detailed interface{ ErrorDetail() any }
	if errors.As(err, &detailed) {
		if d, ok := detailed.ErrorDetail().(CanarySitesDetail); !ok || d.Field != "canary_sites" {
			t.Errorf("details = %+v，want field=canary_sites", detailed.ErrorDetail())
		}
	} else {
		t.Error("canary_sites 400 没有 details")
	}
	// 模型不存在 → 404（不是 500、也不是"未装配"）
	if _, err := svc.IssueEvidenceCard(ctx, Scope{}, "nope.v1", ok); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("不存在的模型 = %v，want 404", err)
	}
	// 端口未装配 → 501
	bare := newService(Options{})
	if _, err := bare.IssueEvidenceCard(ctx, Scope{}, code, ok); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Errorf("端口未装配 = %v，want 501", err)
	}
}

// TestT48EvidenceCardsCurrentAndExpired 守 current / expired 的读法。
func TestT48EvidenceCardsCurrentAndExpired(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	repo := newGateFakeRepo(now)
	svc := newService(Options{AIEval: repo, Labels: &gateFakeLabels{}})
	m := repo.model(mechops.AnomalyModelCodeRootCauseQuality)

	// 一张旧版本的卡（params_hash 不匹配）+ 一张过期的卡（同一版本）
	injectCardAt(t, repo, m, 1, "oldhash", false, now.Add(-48*time.Hour), true, now.Add(-24*time.Hour))
	injectCardAt(t, repo, m, 1, m.ParamsHash, false, now.Add(-48*time.Hour), true, now.Add(-time.Hour))

	view, err := svc.EvidenceCards(ctx, Scope{}, m.ModelCode, EvidenceCardQuery{})
	if err != nil {
		t.Fatalf("EvidenceCards: %v", err)
	}
	if view.Total != 2 || len(view.Items) != 2 {
		t.Fatalf("total = %d / items = %d，want 2/2", view.Total, len(view.Items))
	}
	if view.Current == nil {
		t.Fatal("current 为空：匹配当前版本的卡应当被识别")
	}
	if view.Current.SubjectID != 2 {
		t.Errorf("current = %d，want 2（与当前 params_hash 匹配的最新一张）", view.Current.SubjectID)
	}
	for _, item := range view.Items {
		if !item.Expired {
			t.Errorf("卡 %d 过期了但 expired=false（review_due_at 已过）", item.SubjectID)
		}
	}
	// current_only 只回那一张
	one, err := svc.EvidenceCards(ctx, Scope{}, m.ModelCode, EvidenceCardQuery{CurrentOnly: true})
	if err != nil {
		t.Fatalf("EvidenceCards(current_only): %v", err)
	}
	if len(one.Items) != 1 || one.Items[0].SubjectID != 2 {
		t.Errorf("current_only = %+v，want 只有第 2 张", one.Items)
	}

	// 过期卡 ⇒ 门禁报 evidence_card_expired
	m.StageEnteredAt = now.Add(-15 * 24 * time.Hour)
	svc2, _ := newGateService(t, now)
	_ = svc2
	stats := mechops.StageGateStats{
		EvidenceCardPresent: true, EvidenceCardFresh: true, EvidenceCardUnexpired: false,
		EvidenceCardAllPass: true, GoldenComplete: true, DaysWithData: 3,
	}
	v := aiModelStageVerdict(StageShadow, now.Add(-15*24*time.Hour), stats, now)
	if v.Next != "" || v.Reason != mechops.GateReasonCardExpired {
		t.Errorf("过期卡 = (%q, %q)，want (\"\", evidence_card_expired)", v.Next, v.Reason)
	}
}

// ---------------------------------------------------------------------------
// G. degraded 显式标注
// ---------------------------------------------------------------------------

func TestT48DegradedIsExplicitOnBothReports(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	repo := newGateFakeRepo(now)
	svc := newService(Options{AIEval: repo, Labels: &gateFakeLabels{}})

	// 判据只有一个：degraded = !(stage == active && enabled)
	for _, tc := range []struct {
		stage   string
		enabled bool
		want    bool
		reason  string
	}{
		{mechops.AnomalyStageShadow, true, true, mechops.DegradeReasonStageNotActive},
		{mechops.AnomalyStageCanary, true, true, mechops.DegradeReasonStageNotActive},
		{mechops.AnomalyStageActive, true, false, ""},
		{mechops.AnomalyStageActive, false, true, mechops.DegradeReasonModelDisabled},
	} {
		m := &mechops.AnomalyModel{Stage: tc.stage, Enabled: tc.enabled}
		if got := modelDegraded(m); got != tc.want {
			t.Errorf("(%s, enabled=%v) degraded = %v，want %v", tc.stage, tc.enabled, got, tc.want)
		}
		if got := modelDegradeReason(m); got != tc.reason {
			t.Errorf("(%s, enabled=%v) degrade_reason = %q，want %q", tc.stage, tc.enabled, got, tc.reason)
		}
	}

	// 两条既有报表都带出这两个字段（今天是 shadow ⇒ degraded=true）
	report, err := svc.MergeShadowReport(ctx, Scope{IsSuperuser: true}, MergeShadowQuery{
		From: now.Add(-time.Hour), To: now,
	})
	if err != nil {
		t.Fatalf("MergeShadowReport: %v", err)
	}
	if !report.Model.Degraded || report.Model.DegradeReason != mechops.DegradeReasonStageNotActive {
		t.Errorf("merge/shadow 的 model = %+v，want degraded=true / stage_not_active", report.Model)
	}
	quality, err := svc.DiagnosisRootCauseQuality(ctx, Scope{IsSuperuser: true}, RootCauseQualityQuery{
		From: now.Add(-time.Hour), To: now,
	})
	if err != nil {
		t.Fatalf("DiagnosisRootCauseQuality: %v", err)
	}
	if !quality.Model.Degraded || quality.Model.DegradeReason != mechops.DegradeReasonStageNotActive {
		t.Errorf("root-cause/quality 的 model = %+v，want degraded=true / stage_not_active", quality.Model)
	}
	// 响应里必须真的有这两个 JSON 键（只增字段的契约）
	raw, merr := json.Marshal(report.Model)
	if merr != nil {
		t.Fatalf("marshal: %v", merr)
	}
	for _, key := range []string{`"degraded"`, `"degrade_reason"`} {
		if !strings.Contains(string(raw), key) {
			t.Errorf("merge/shadow 的 model 响应里没有 %s：%s", key, raw)
		}
	}
}

// TestT48ModelsListCarriesGate 守 GET /ai-eval/models 的 gate 段读法。
func TestT48ModelsListCarriesGate(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	svc, repo := newGateService(t, now)
	rc := repo.model(mechops.AnomalyModelCodeRootCauseQuality)
	rc.StageEnteredAt = now.Add(-15 * 24 * time.Hour)
	repo.daysRows[2] = 5

	list, err := svc.AnomalyModels(ctx, Scope{})
	if err != nil {
		t.Fatalf("AnomalyModels: %v", err)
	}
	if list.Total != 2 || len(list.Items) != 2 {
		t.Fatalf("模型数 = %d/%d，want 2", list.Total, len(list.Items))
	}
	for _, item := range list.Items {
		if !item.Degraded {
			t.Errorf("%s 的 degraded=false（今天两条都还是 shadow）", item.ModelCode)
		}
		if item.Gate.CanPromote {
			t.Errorf("%s 没有证据卡却 can_promote=true（block=%s）",
				item.ModelCode, item.Gate.BlockReason)
		}
		if item.Gate.BlockReason == "" {
			t.Errorf("%s 的 block_reason 为空", item.ModelCode)
		}
		if !item.Gate.CanRollback {
			t.Errorf("%s 在 shadow 阶段应当 can_rollback=true（回退是止损按钮）", item.ModelCode)
		}
	}
	// 金标在出卡之后变过 → card_golden_stale 警告（不拦）
	injectCard(t, repo, rc, now, true, now.Add(30*24*time.Hour), true)
	list, err = svc.AnomalyModels(ctx, Scope{})
	if err != nil {
		t.Fatalf("AnomalyModels: %v", err)
	}
	for _, item := range list.Items {
		if item.ModelCode != rc.ModelCode {
			continue
		}
		if item.Gate.EvidenceCardID != 1 {
			t.Errorf("evidence_card_id = %d，want 1", item.Gate.EvidenceCardID)
		}
		if !item.Gate.CanPromote || item.Gate.NextStage != StageCanary {
			t.Errorf("卡全过 + 影子满两周 ⇒ can_promote=%v next=%q", item.Gate.CanPromote, item.Gate.NextStage)
		}
		if item.Gate.CardGoldenStale {
			t.Error("金标没变过却报了 card_golden_stale")
		}
	}
	// 再录一条金标 ⇒ 卡上的摘要与当前不同 ⇒ 警告（**不拦**）
	seedGoldenCases(t, repo, 2, 1, now)
	list, err = svc.AnomalyModels(ctx, Scope{})
	if err != nil {
		t.Fatalf("AnomalyModels: %v", err)
	}
	for _, item := range list.Items {
		if item.ModelCode != rc.ModelCode {
			continue
		}
		if !item.Gate.CardGoldenStale {
			t.Error("金标在出卡之后变了，card_golden_stale 还是 false")
		}
		if !item.Gate.CanPromote {
			t.Error("card_golden_stale 是警告，不该拦（can_promote 被它打成 false）")
		}
	}
}

// ---------------------------------------------------------------------------
// 助手
// ---------------------------------------------------------------------------

// newGateService 造一个只有 AIEval + Labels 装配的 svc（闸门与卡不需要别的端口）。
func newGateService(t *testing.T, now time.Time) (*Service, *gateFakeRepo) {
	t.Helper()
	repo := newGateFakeRepo(now)
	svc := newService(Options{AIEval: repo, Labels: &gateFakeLabels{count: 512}})
	return svc, repo
}

// seedGoldenCases 往 rootcause 模型塞 n 条金标案例（subject_id 从 start 起）。
func seedGoldenCases(t *testing.T, repo *gateFakeRepo, modelID uint64, n int, now time.Time) {
	t.Helper()
	for i := 1; i <= n; i++ {
		payload := goldenCasePayload{
			CaseID: uint64(i), IncidentID: uint64(9000 + i), ResourceID: uint64(7000 + i),
			FaultCode: "FAULT_POWER_OFF", ScoringVersion: RootCauseScoringVersion,
			Facet: mechops.GoldenFacetRootCauseCases, ImportedAt: now.UTC(),
			ImportedBy: "admin@example.test",
		}
		_, _ = repo.InsertAnomalyResults(context.Background(), []mechops.AnomalyResult{{
			ModelID: modelID, ModelVersion: 1, SubjectType: mechops.AnomalySubjectEval,
			SubjectID: uint64(i), Verdict: mechops.VerdictUnverified,
			VerdictReason: mechops.VerdictReasonNoSamples,
			PayloadJSON:   marshalJSON(payload), RanAt: now.UTC(),
		}})
	}
}

// injectCard 塞一张控制判定的卡（与出卡产物同形，判定由参数控制）。
func injectCard(t *testing.T, repo *gateFakeRepo, m *mechops.AnomalyModel, now time.Time, fresh bool, due time.Time, allPass bool) {
	t.Helper()
	paramsHash := m.ParamsHash
	if !fresh {
		paramsHash = "stale-hash"
	}
	injectCardAt(t, repo, m, m.ModelVersion, paramsHash, false, now.Add(-time.Hour), allPass, due)
}

// injectCardAt 是最底层的塞卡（subject_id 由调用方定）。
func injectCardAt(t *testing.T, repo *gateFakeRepo, m *mechops.AnomalyModel, version int, paramsHash string, _ bool, ranAt time.Time, allPass bool, due time.Time) {
	t.Helper()
	verdict := mechops.VerdictPass
	reason := mechops.VerdictReasonOK
	if !allPass {
		verdict, reason = mechops.VerdictUnverified, mechops.VerdictReasonNoSamples
	}
	golden := []mechops.GoldenScale{
		mechops.GoldenScaleOf(mechops.GoldenFacetSpecs()[0], 512),
		mechops.GoldenScaleOf(mechops.GoldenFacetSpecs()[1], 200),
		mechops.GoldenScaleOf(mechops.GoldenFacetSpecs()[2], 300),
	}
	runNo := uint64(len(repo.results) + 1)
	payload := &mechops.EvidenceCardPayload{
		Card: mechops.CardFace{
			EvalResult:     mechops.CardEvalResult{Cases: 200, Hits: 167, Verdict: verdict},
			RollbackRecipe: "POST stage {action:rollback}", Owner: "admin@example.test",
			ReviewDueAt: due.UTC(),
		},
		ModelCode: m.ModelCode, ModelVersion: version, ParamsHash: paramsHash,
		GoldenDigest: goldenDigestOfCases(nil), Fingerprint: "fp-" + paramsHash,
		RunNo: runNo, CaseReadings: []mechops.CaseReading{}, Golden: golden,
		CanarySites: []string{"G3"}, SignedBy: "admin@example.test",
		RanAt: ranAt.UTC(), CardVerdict: verdict, CardVerdictReason: reason,
	}
	row := mechops.AnomalyResult{
		ModelID: m.ID, ModelVersion: version, SubjectType: mechops.AnomalySubjectEvalCase,
		SubjectID: runNo, Verdict: verdict, VerdictReason: reason,
		PayloadJSON: marshalJSON(payload), RanAt: ranAt.UTC(),
	}
	if _, err := repo.InsertAnomalyResults(context.Background(), []mechops.AnomalyResult{row}); err != nil {
		t.Fatalf("塞卡失败: %v", err)
	}
}
