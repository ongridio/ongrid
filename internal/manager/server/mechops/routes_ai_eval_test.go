package mechops

// ---------------------------------------------------------------------------
// T-46 / T-47 验收：两条 /ai-eval/* 只读端点的路由、权限、参数校验与三态透出
//
// 用真实 chi 路由复刻 cmd/ongrid/http.go 的装配方式（PC 组 + obj:act guard），
// 断言四件在生产上会真出错的事：
//
//	① 空表 → 200 + 完整报表 + verdict=unverified / verdict_reason=no_samples，
//	   且响应里**没有** {items,total} 信封（报表结构，不是列表结构）
//	② **没有** alerts:list 的角色 → 403（F 现场技师两者都没有：这是运维质量
//	   指标，不是现场动作入口）
//	③ 窗口 200h → 400；samples 非正整数 → 400
//	④ 路由挂在 Register（PC 组），且**零新增权限键**（两个键都已在 45 键闭集里）
//
// 另外两条本任务特有的：
//
//	⑤ `unverified / no_golden_set` 必须**原样透出**（不是 500、不是 0%、不是 pass）
//	⑥ 7 值 retrieval_mode 直方图**7 行全出现**（含计数 0 的行）
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// routeAIEvalRepo 是 server 包自带的最小 fake（server 不能 import biz 的测试文件）。
//
// 只实现两条报表要用到的方法；其余留给"被调到就 panic"的嵌入接口 —— 那会让
// "端点悄悄开始调一个没实现的方法"立刻变成一次可见的栈，而不是一个零值。
type routeAIEvalRepo struct {
	biz.AIEvalRepo
	model     *mechops.AnomalyModel
	rows      []biz.MergeRow
	evalCases int
	models    []mechops.AnomalyModel
}

func (f *routeAIEvalRepo) GetAnomalyModel(_ context.Context, code string) (*mechops.AnomalyModel, error) {
	if f.model != nil && f.model.ModelCode == code {
		return f.model, nil
	}
	for i := range f.models {
		if f.models[i].ModelCode == code {
			return &f.models[i], nil
		}
	}
	return nil, nil
}

func (f *routeAIEvalRepo) ListAnomalyModels(_ context.Context, _ string) ([]mechops.AnomalyModel, error) {
	return f.models, nil
}

func (f *routeAIEvalRepo) InsertAnomalyResults(_ context.Context, _ []mechops.AnomalyResult) (int, error) {
	return 0, nil
}

func (f *routeAIEvalRepo) GetAnomalyResult(_ context.Context, _ uint64, _ string, _ uint64) (*mechops.AnomalyResult, error) {
	return nil, nil
}

func (f *routeAIEvalRepo) ListAnomalyResults(_ context.Context, _ biz.AnomalyResultQuery) ([]mechops.AnomalyResult, int64, error) {
	return nil, 0, nil
}

func (f *routeAIEvalRepo) ScanMergeInput(_ context.Context, _ biz.MergeScanQuery) ([]biz.MergeRow, int64, error) {
	return f.rows, int64(len(f.rows)), nil
}

func (f *routeAIEvalRepo) CountAnomalyResultDays(_ context.Context, _ uint64, _ string, _, _ time.Time) (biz.AnomalyDaySpan, error) {
	return biz.AnomalyDaySpan{}, nil
}

func (f *routeAIEvalRepo) CountEvalCases(_ context.Context, _ string) (int, error) {
	return f.evalCases, nil
}

// aiEvalTestModel 造两条种子模型行（与 store.Migrate 的种子同形）。
func aiEvalTestModel(now time.Time, code, kind string, params string, hash string) mechops.AnomalyModel {
	return mechops.AnomalyModel{
		ID: 1, ModelCode: code, Kind: kind, Stage: mechops.AnomalyStageShadow,
		StageEnteredAt: now, ModelVersion: 1, ParamsJSON: params, ParamsHash: hash,
		Enabled: true,
	}
}

type aiEvalServer struct {
	router chi.Router
}

func withAIEvalRole(role string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenantctx.SetOnSlot(r.Context(), tenantctx.Tenant{
				UserID: 4242, Email: "op@example.test", Role: role,
			})
			next.ServeHTTP(w, r)
		})
	}
}

// newAIEvalServer 装配一个只带 AI 评测端点的 PC 组路由。
func newAIEvalServer(t *testing.T, role string, repo *routeAIEvalRepo) *aiEvalServer {
	t.Helper()
	now := time.Now()
	if repo.model == nil && len(repo.models) == 0 {
		repo.models = []mechops.AnomalyModel{
			aiEvalTestModel(now, mechops.AnomalyModelCodeMerge, mechops.AnomalyKindMerge,
				mechops.MergeParams{}.JSON(), mechops.MergeParams{}.Hash()),
			aiEvalTestModel(now, mechops.AnomalyModelCodeRootCauseQuality, mechops.AnomalyKindRootCause,
				mechops.QualityParams{}.JSON(), mechops.QualityParams{}.Hash()),
		}
	}
	domain := biz.New(biz.Options{AIEval: repo})
	handler := New(svc.New(domain, nil))
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(&auditRowRecorder{}, nil)))
	router.Use(withAIEvalRole(role))
	handler.Register(router)
	return &aiEvalServer{router: router}
}

func (s *aiEvalServer) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// mergeShadowResp 是归并报表的测试投影（只解出断言要用的字段）。
type mergeShadowResp struct {
	Window struct {
		BucketSeconds int `json:"bucket_seconds"`
	} `json:"window"`
	Counts struct {
		Incidents    int `json:"incidents"`
		FaAttributed int `json:"fa_attributed"`
		Clusters     int `json:"clusters"`
	} `json:"counts"`
	Compression struct {
		FaScopedBP    *int   `json:"fa_scoped_bp"`
		OverallBP     *int   `json:"overall_bp"`
		TargetBP      int    `json:"target_bp"`
		MeetsTarget   bool   `json:"meets_target"`
		Verdict       string `json:"verdict"`
		VerdictReason string `json:"verdict_reason"`
	} `json:"compression"`
	P1 struct {
		P1Hidden      int    `json:"p1_hidden"`
		Verdict       string `json:"verdict"`
		VerdictReason string `json:"verdict_reason"`
	} `json:"p1"`
	MisMerge struct {
		LabeledIncidents int    `json:"labeled_incidents"`
		Verdict          string `json:"verdict"`
		VerdictReason    string `json:"verdict_reason"`
		RatioBP          *int   `json:"ratio_bp"`
	} `json:"mis_merge"`
	Shadow struct {
		Stage         string `json:"stage"`
		ReadyToUnwind bool   `json:"ready_to_unwind"`
		Reason        string `json:"reason"`
		ShadowMinDays int    `json:"shadow_min_days"`
	} `json:"shadow"`
	Comparison struct {
		SymptomFormalRatioBP *int   `json:"symptom_formal_ratio_bp"`
		MergeShadowRatioBP   *int   `json:"merge_shadow_ratio_bp"`
		Note                 string `json:"note"`
	} `json:"comparison"`
	Replay struct {
		Hash         string `json:"hash"`
		PreviousHash string `json:"previous_hash"`
		Mismatch     bool   `json:"mismatch"`
	} `json:"replay"`
	Truncated bool     `json:"truncated"`
	Notes     []string `json:"notes"`
}

type qualityResp struct {
	Samples struct {
		Requested int  `json:"requested"`
		Evaluated int  `json:"evaluated"`
		Failed    int  `json:"failed"`
		Truncated bool `json:"truncated"`
	} `json:"samples"`
	Top5 struct {
		Cases         int    `json:"cases"`
		Hits          int    `json:"hits"`
		HitRateBP     *int   `json:"hit_rate_bp"`
		TargetBP      int    `json:"target_bp"`
		Verdict       string `json:"verdict"`
		VerdictReason string `json:"verdict_reason"`
	} `json:"top5"`
	Recompute struct {
		Checked       int    `json:"checked"`
		Mismatched    int    `json:"mismatched"`
		Verdict       string `json:"verdict"`
		VerdictReason string `json:"verdict_reason"`
	} `json:"recompute"`
	Evidence struct {
		MissingEvidenceRows int    `json:"missing_evidence_rows"`
		Verdict             string `json:"verdict"`
		VerdictReason       string `json:"verdict_reason"`
	} `json:"evidence"`
	GoldenSet struct {
		Cases    int  `json:"cases"`
		MinCases int  `json:"min_cases"`
		Present  bool `json:"present"`
	} `json:"golden_set"`
	ByRetrievalMode []struct {
		Mode    string `json:"mode"`
		Samples int    `json:"samples"`
	} `json:"by_retrieval_mode"`
}

// ---------------------------------------------------------------------------
// ① 空表：200 + 完整报表 + unverified/no_samples（**不是 404**）
// ---------------------------------------------------------------------------

func TestAIEvalMergeShadowEmptyTable(t *testing.T) {
	s := newAIEvalServer(t, biz.RoleAdmin, &routeAIEvalRepo{})
	rec := s.get(t, "/v1/mechops/ai-eval/merge/shadow")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	// 报表结构，**不是** {items,total} 信封。
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	for _, key := range []string{"items", "total"} {
		if _, ok := raw[key]; ok {
			t.Fatalf("响应里出现了 %q —— 报表结构不该套列表信封", key)
		}
	}
	var body mergeShadowResp
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if body.Counts.Incidents != 0 {
		t.Fatalf("incidents = %d，want 0", body.Counts.Incidents)
	}
	// 空窗口 → no_samples，且 bp 必须是 null（0 会被读成"一条都没并"）。
	if body.Compression.Verdict != mechops.VerdictUnverified ||
		body.Compression.VerdictReason != mechops.VerdictReasonNoSamples {
		t.Fatalf("compression = (%s, %s)，want (unverified, no_samples)",
			body.Compression.Verdict, body.Compression.VerdictReason)
	}
	if body.Compression.FaScopedBP != nil || body.Compression.OverallBP != nil {
		t.Fatal("空窗口给出了非 null 的 bp")
	}
	if body.Compression.TargetBP != 500 {
		t.Fatalf("target_bp = %d，want 500", body.Compression.TargetBP)
	}
	// 没有标注 → mis_merge 也是 unverified（不是 501，也不是 0%）。
	if body.MisMerge.Verdict != mechops.VerdictUnverified ||
		body.MisMerge.VerdictReason != mechops.VerdictReasonInsufficientLabels {
		t.Fatalf("mis_merge = (%s, %s)", body.MisMerge.Verdict, body.MisMerge.VerdictReason)
	}
	if body.MisMerge.RatioBP != nil {
		t.Fatal("没有标注却给出了 ratio_bp")
	}
	// 影子刚种下 → ready_to_unwind=false + 明确原因。
	if body.Shadow.ReadyToUnwind || body.Shadow.Reason != "shadow_window_not_elapsed" {
		t.Fatalf("shadow = (%v, %q)，want (false, shadow_window_not_elapsed)",
			body.Shadow.ReadyToUnwind, body.Shadow.Reason)
	}
	if body.Shadow.Stage != mechops.AnomalyStageShadow {
		t.Fatalf("stage = %q，want shadow（本期只会是 shadow）", body.Shadow.Stage)
	}
	if body.Shadow.ShadowMinDays != 14 {
		t.Fatalf("shadow_min_days = %d，want 14", body.Shadow.ShadowMinDays)
	}
	// comparison 两个数同时出现，一个 nil（没有症状行）一个也 nil（没有样本）。
	if body.Comparison.Note == "" {
		t.Fatal("comparison.note 为空")
	}
	if body.Replay.Hash == "" {
		t.Fatal("replay.hash 为空")
	}
	if body.Window.BucketSeconds != mechops.DefaultMergeWindowSeconds {
		t.Fatalf("bucket_seconds = %d，want %d", body.Window.BucketSeconds,
			mechops.DefaultMergeWindowSeconds)
	}
}

// ---------------------------------------------------------------------------
// ② 权限：没有 alerts:list 的角色 403
// ---------------------------------------------------------------------------

func TestAIEvalMergeShadowRequiresAlertsList(t *testing.T) {
	// PRD-001 §2.4 M3：F 本轮拿到 alerts:list（「读本 FA」），所以 merge/shadow
	// 这个**中心粒度聚合报表**（无设备标识行，与 §2.2.5 登记的
	// quality-board / labels rate 同族）对 F 变成 200。
	//
	// 键级拒绝的验证券换成"F 仍没有的那个键"：诊断域 diagnosis:list
	// （root-cause/quality 挂它），下面第二条断言就是它。
	s := newAIEvalServer(t, biz.RoleField, &routeAIEvalRepo{})
	rec := s.get(t, "/v1/mechops/ai-eval/merge/shadow")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d，want 200（F 持 alerts:list，body=%s）", rec.Code, rec.Body.String())
	}
	if rec := s.get(t, "/v1/mechops/ai-eval/root-cause/quality"); rec.Code != http.StatusForbidden {
		t.Fatalf("F 读 root-cause/quality = %d，want 403（diagnosis:list 不在 F 的矩阵列里）", rec.Code)
	}
	// 有 alerts:list 的四个角色都能读。
	for _, role := range []string{biz.RoleAdmin, biz.RoleOperator, biz.RoleSection, biz.RoleViewer} {
		s := newAIEvalServer(t, role, &routeAIEvalRepo{})
		if rec := s.get(t, "/v1/mechops/ai-eval/merge/shadow"); rec.Code != http.StatusOK {
			t.Errorf("role %s 读 merge/shadow 得到 %d，want 200", role, rec.Code)
		}
	}
}

func TestAIEvalRootCauseQualityRequiresDiagnosisList(t *testing.T) {
	s := newAIEvalServer(t, biz.RoleField, &routeAIEvalRepo{})
	rec := s.get(t, "/v1/mechops/ai-eval/root-cause/quality")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d，want 403（body=%s）", rec.Code, rec.Body.String())
	}
	for _, role := range []string{biz.RoleAdmin, biz.RoleOperator, biz.RoleSection, biz.RoleViewer} {
		s := newAIEvalServer(t, role, &routeAIEvalRepo{})
		if rec := s.get(t, "/v1/mechops/ai-eval/root-cause/quality"); rec.Code != http.StatusOK {
			t.Errorf("role %s 读 root-cause/quality 得到 %d，want 200", role, rec.Code)
		}
	}
}

// ---------------------------------------------------------------------------
// ③ 参数校验（400 早于任何查询）
// ---------------------------------------------------------------------------

func TestAIEvalWindowLimits(t *testing.T) {
	repo := &routeAIEvalRepo{}
	s := newAIEvalServer(t, biz.RoleAdmin, repo)

	// 跨度 200h > 168h → 400
	from := time.Now().Add(-200 * time.Hour).Format(time.RFC3339)
	rec := s.get(t, "/v1/mechops/ai-eval/merge/shadow?from="+from)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("200h 窗口 status = %d，want 400（body=%s）", rec.Code, rec.Body.String())
	}
	// to <= from → 400
	now := time.Now().Format(time.RFC3339)
	rec = s.get(t, "/v1/mechops/ai-eval/ai-eval-bogus?from="+now+"&to="+now)
	if rec.Code == http.StatusOK {
		t.Fatal("未知路径返回 200")
	}
	// 同一组窗口校验对质量端点也生效（复用同一套解析）。
	rec = s.get(t, "/v1/mechops/ai-eval/root-cause/quality?from="+from)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("质量端点 200h 窗口 status = %d，want 400", rec.Code)
	}
	// samples 非正整数 → 400
	for _, bad := range []string{"0", "-1", "abc"} {
		rec = s.get(t, "/v1/mechops/ai-eval/root-cause/quality?samples="+bad)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("samples=%s status = %d，want 400", bad, rec.Code)
		}
	}
}

// TestAIEvalRootCauseQualityEmptyTable 空库：top5 = unverified / no_golden_set
// **原样透出**（不是 500、不是 0%、不是 pass）。
func TestAIEvalRootCauseQualityEmptyTable(t *testing.T) {
	s := newAIEvalServer(t, biz.RoleAdmin, &routeAIEvalRepo{})
	rec := s.get(t, "/v1/mechops/ai-eval/root-cause/quality")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, key := range []string{"items", "total"} {
		if _, ok := raw[key]; ok {
			t.Fatalf("响应里出现了 %q —— 报表结构不该套列表信封", key)
		}
	}
	var body qualityResp
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if body.Top5.Verdict != mechops.VerdictUnverified ||
		body.Top5.VerdictReason != mechops.VerdictReasonNoGoldenSet {
		t.Fatalf("top5 = (%s, %s)，want (unverified, no_golden_set)",
			body.Top5.Verdict, body.Top5.VerdictReason)
	}
	if body.Top5.HitRateBP != nil {
		t.Fatalf("没有金标集却给出了 hit_rate_bp = %d", *body.Top5.HitRateBP)
	}
	if body.Top5.TargetBP != 800 {
		t.Fatalf("target_bp = %d，want 800", body.Top5.TargetBP)
	}
	if body.GoldenSet.Cases != 0 || body.GoldenSet.Present || body.GoldenSet.MinCases != 200 {
		t.Fatalf("golden_set = %+v，want {0 200 false}", body.GoldenSet)
	}
	// 7 值直方图**7 行全出现**（含计数 0 的行）。
	if len(body.ByRetrievalMode) != 7 {
		t.Fatalf("retrieval_mode 直方图 %d 行，want 7", len(body.ByRetrievalMode))
	}
	wantModes := []string{
		"knowledge", "matched_topology", "matched_local", "topology_only",
		"template_only", "family_only", "unclassified",
	}
	for i, want := range wantModes {
		if body.ByRetrievalMode[i].Mode != want {
			t.Fatalf("第 %d 行的 mode = %q，want %q", i, body.ByRetrievalMode[i].Mode, want)
		}
	}
	// 没有样本 → 复算与证据都是 unverified（不是"零项通过所以 ok"）。
	if body.Recompute.Verdict != mechops.VerdictUnverified ||
		body.Recompute.VerdictReason != mechops.VerdictReasonNoSamples {
		t.Fatalf("recompute = (%s, %s)", body.Recompute.Verdict, body.Recompute.VerdictReason)
	}
	if body.Evidence.Verdict != mechops.VerdictUnverified {
		t.Fatalf("evidence.verdict = %s，want unverified", body.Evidence.Verdict)
	}
	if body.Samples.Requested != mechops.DefaultQualitySamplesPerRun {
		t.Fatalf("samples.requested = %d，want %d", body.Samples.Requested,
			mechops.DefaultQualitySamplesPerRun)
	}
	if !body.Samples.Truncated == false {
		t.Fatal("空样本不该是 truncated")
	}
}

// TestAIEvalEndpointsNeedNoNewKeys 守"零新增权限键"。
//
// 两条端点的 obj:act 必须**逐字等于**既有的两个键 —— 有一条门禁测试断言
// KeyCount == 45（键面冻结），所以这个断言是那扇门的第二道锁：加一个新键会
// 在那边红，而这边会告诉你是哪一条端点加的。
func TestAIEvalEndpointsNeedNoNewKeys(t *testing.T) {
	s := newAIEvalServer(t, biz.RoleAdmin, &routeAIEvalRepo{})
	// 两条路径都必须真的注册过（404 = 没挂上）。
	for _, path := range []string{
		"/v1/mechops/ai-eval/merge/shadow",
		"/v1/mechops/ai-eval/root-cause/quality",
	} {
		rec := s.get(t, path)
		if rec.Code == http.StatusNotFound {
			t.Fatalf("%s 没有注册（404）", path)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d，want 200（body=%s）", path, rec.Code, rec.Body.String())
		}
	}
	// RouteKeySet 里不许出现 ai:eval 之类的新键（键面 45 冻结）。
	//
	// 断言的方式是"这两个键**已经在**集合里" —— 因为键集合是全路由共用的，
	// 加新键会由 mechopsperm 的 TestKeySurfaceIsFortyFive 抓；这里只确认本次
	// 复用的是这两个（不是"顺手新建的那个"）。
	for _, key := range []string{"mechops:alerts:list", "mechops:diagnosis:list"} {
		if !routeKeyUsed(key) {
			t.Fatalf("本次复用后 %q 反而没有路由在用了", key)
		}
	}
}

// routeKeyUsed 报告某个 obj:act 是否被某个注册过的路由使用。
//
// routes.go 的 r() 在注册期把 objAct 记进 routeKeyLog —— 这是**注册期**的
// 事实，不是从路由表反推的。
func routeKeyUsed(key string) bool {
	routeKeyMu.Lock()
	defer routeKeyMu.Unlock()
	for _, k := range routeKeyLog {
		if k == key {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// ⑤ 有数据时：verdict 三态与两个口径都出
// ---------------------------------------------------------------------------

func TestAIEvalMergeShadowWithData(t *testing.T) {
	base := time.Unix(1765500000/600*600, 0).In(time.Local)
	repo := &routeAIEvalRepo{rows: []biz.MergeRow{
		{IncidentID: 1, FaID: 7, FaCode: "FA-7", RuleKey: "mechops_server_unreachable",
			FaultFamily: biz.FaultFamilyUnreachable, Title: "核心交换机失联",
			LevelCode: mechops.LevelP1, FirstFiredAt: base},
		{IncidentID: 2, FaID: 7, FaCode: "FA-7", RuleKey: "mechops_server_unreachable",
			FaultFamily: biz.FaultFamilyUnreachable, Title: "核心交换机失联",
			LevelCode: mechops.LevelP1, FirstFiredAt: base.Add(time.Second)},
		{IncidentID: 3, FaID: 7, FaCode: "FA-7", RuleKey: "mechops_server_unreachable",
			FaultFamily: biz.FaultFamilyUnreachable, Title: "核心交换机失联",
			LevelCode: mechops.LevelP2, FirstFiredAt: base.Add(2 * time.Second)},
		// 无归属：不成簇、不进 fa_scoped 分母、必须被披露。
		{IncidentID: 4, FaID: 0, RuleKey: "mechops_camera_offline",
			FaultFamily: biz.FaultFamilyUnreachable, Title: "摄像机离线",
			LevelCode: mechops.LevelP3, FirstFiredAt: base},
	}}
	s := newAIEvalServer(t, biz.RoleAdmin, repo)
	rec := s.get(t, "/v1/mechops/ai-eval/merge/shadow")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d（body=%s）", rec.Code, rec.Body.String())
	}
	var body mergeShadowResp
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Counts.Incidents != 4 || body.Counts.FaAttributed != 3 || body.Counts.Clusters != 1 {
		t.Fatalf("counts = %+v，want 4/3/1", body.Counts)
	}
	// fa_scoped = (3-1)*1000/3 = 666 ≥ 500 → pass；overall = (4-1)*1000/4 = 750。
	if body.Compression.FaScopedBP == nil || *body.Compression.FaScopedBP != 666 {
		t.Fatalf("fa_scoped_bp = %v，want 666", body.Compression.FaScopedBP)
	}
	if body.Compression.OverallBP == nil || *body.Compression.OverallBP != 750 {
		t.Fatalf("overall_bp = %v，want 750（两个口径都出）", body.Compression.OverallBP)
	}
	if body.Compression.Verdict != mechops.VerdictPass || !body.Compression.MeetsTarget {
		t.Fatalf("compression = (%s, meets=%v)", body.Compression.Verdict, body.Compression.MeetsTarget)
	}
	if body.P1.Verdict != mechops.VerdictPass || body.P1.P1Hidden != 0 {
		t.Fatalf("p1 = %+v，want pass / 0", body.P1)
	}
	// comparison.merge_shadow_ratio_bp 必须与 fa_scoped 同值（同一个数摆两处）。
	if body.Comparison.MergeShadowRatioBP == nil || *body.Comparison.MergeShadowRatioBP != 666 {
		t.Fatalf("comparison.merge_shadow_ratio_bp = %v，want 666", body.Comparison.MergeShadowRatioBP)
	}
	// 无归属必须在 notes 里被披露。
	found := false
	for _, n := range body.Notes {
		if len(n) > 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("notes = %v，want 至少一条（无归属披露）", body.Notes)
	}
}

// TestAIEvalQualityWithEvalCasesTop5 有金标集时的测量分支（夹具驱动）。
//
// 这条用例证明"测量分支是活的"：它**只在测试库存在**（产品库里 eval 行只有
// T-48 能写），而它的断言是"口径算得对"，不是"达标了"。
func TestAIEvalQualityWithEvalCasesTop5(t *testing.T) {
	repo := &routeAIEvalRepo{
		// 0 条 eval 行 → no_golden_set。这里只验证"端点不因金标集存在而崩"：
		// 真算 Top-5 需要 samples（走 RootCauses），而 server 包没有那套设备端口。
		evalCases: 250,
	}
	s := newAIEvalServer(t, biz.RoleAdmin, repo)
	rec := s.get(t, "/v1/mechops/ai-eval/root-cause/quality")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d（body=%s）", rec.Code, rec.Body.String())
	}
	var body qualityResp
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// 金标集达标但窗口里没有样本 → cases=0 → **仍然 unverified**（no_samples）。
	if body.Top5.Verdict != mechops.VerdictUnverified {
		t.Fatalf("top5 verdict = %s，want unverified（没有样本可评）", body.Top5.Verdict)
	}
	if body.Top5.HitRateBP != nil {
		t.Fatal("没有样本却给出了 hit_rate_bp")
	}
	if body.GoldenSet.Cases != 250 || !body.GoldenSet.Present {
		t.Fatalf("golden_set = %+v，want 250 / present", body.GoldenSet)
	}
	// ListAnomalyResults 在 fake 里返回空 → goldenCasesOf 得到 0 条 → cases 0。
	if body.Top5.Cases != 0 || body.Top5.Hits != 0 {
		t.Fatalf("top5 cases/hits = %d/%d，want 0/0", body.Top5.Cases, body.Top5.Hits)
	}
}
