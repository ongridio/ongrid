package mechops

// ---------------------------------------------------------------------------
// QA 独立验证：T-48 评测台的 **HTTP 契约**（权限面 / 409 与 403 不混 / 404）
//
// 与 routes_ai_eval_gate_test.go（工程师自证）不共享替身与断言：本文件的替身
// （qaT48HTTPRepo / qaT48HTTPLabels）与路由装配由 QA 自己写。
//
// 四件事：
//
//	A. 写面 A-only：4 条写路由（录金标 / 出卡 / 阶段迁移 / 知识条目录金标），
//	   D / S / V / F 全部 403；A 不被 403 挡住。
//	B. 读面：3 条读路由 A/D/S/V 都是 200，F 403（现场没有运维质量指标）。
//	C. 409 与 403 不混：
//	       A 持权限但没证据卡 → 409 `mechops.evidence_card_required`
//	                             + details{block_reason, next_step}
//	       V 不持权限       → 403，且响应里**没有** block_reason
//	   （403 会把运维引去求权限、找管理员，而真正的问题是状态不满足）
//	D. 模型编码不存在 → 404（不是 500、也不是"服务没装配"的 501）
//
// 另外一条：写路由的 method 面 —— /ai-eval/ 下的写方法只注册了 POST（没有
// PUT/PATCH/DELETE 的影子入口）。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// ---------------------------------------------------------------------------
// QA 自己的替身
// ---------------------------------------------------------------------------

type qaT48HTTPRepo struct {
	biz.AIEvalRepo

	models  []mechops.AnomalyModel
	results []mechops.AnomalyResult
	days    map[uint64]int
}

func newQAT48HTTPRepo(now time.Time) *qaT48HTTPRepo {
	merge := mechops.MergeParams{}
	quality := mechops.QualityParams{}
	return &qaT48HTTPRepo{
		models: []mechops.AnomalyModel{
			{ID: 1, ModelCode: mechops.AnomalyModelCodeMerge, Kind: mechops.AnomalyKindMerge,
				Stage: mechops.AnomalyStageShadow, StageEnteredAt: now.Add(-15 * 24 * time.Hour),
				ModelVersion: 1, ParamsJSON: merge.JSON(), ParamsHash: merge.Hash(), Enabled: true},
			{ID: 2, ModelCode: mechops.AnomalyModelCodeRootCauseQuality, Kind: mechops.AnomalyKindRootCause,
				Stage: mechops.AnomalyStageShadow, StageEnteredAt: now.Add(-15 * 24 * time.Hour),
				ModelVersion: 1, ParamsJSON: quality.JSON(), ParamsHash: quality.Hash(), Enabled: true},
		},
		days: map[uint64]int{1: 5, 2: 5},
	}
}

func (f *qaT48HTTPRepo) GetAnomalyModel(_ context.Context, code string) (*mechops.AnomalyModel, error) {
	for i := range f.models {
		if f.models[i].ModelCode == code {
			cp := f.models[i]
			return &cp, nil
		}
	}
	return nil, nil
}

func (f *qaT48HTTPRepo) ListAnomalyModels(_ context.Context, _ string) ([]mechops.AnomalyModel, error) {
	return f.models, nil
}

func (f *qaT48HTTPRepo) InsertAnomalyResults(_ context.Context, rows []mechops.AnomalyResult) (int, error) {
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
	return n, nil
}

func (f *qaT48HTTPRepo) GetAnomalyResult(_ context.Context, modelID uint64, st string, sid uint64) (*mechops.AnomalyResult, error) {
	for i := range f.results {
		if f.results[i].ModelID == modelID && f.results[i].SubjectType == st &&
			f.results[i].SubjectID == sid {
			cp := f.results[i]
			return &cp, nil
		}
	}
	return nil, nil
}

func (f *qaT48HTTPRepo) ListAnomalyResults(_ context.Context, q biz.AnomalyResultQuery) ([]mechops.AnomalyResult, int64, error) {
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

func (f *qaT48HTTPRepo) ListAnomalyResultsByModel(_ context.Context, modelID uint64, st string, limit int) ([]mechops.AnomalyResult, error) {
	out := []mechops.AnomalyResult{}
	for _, r := range f.results {
		if r.ModelID == modelID && r.SubjectType == st {
			out = append(out, r)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *qaT48HTTPRepo) CountAnomalyResultDays(_ context.Context, modelID uint64, st string, _, _ time.Time) (biz.AnomalyDaySpan, error) {
	if st == "" {
		return biz.AnomalyDaySpan{}, nil
	}
	return biz.AnomalyDaySpan{Days: f.days[modelID]}, nil
}

func (f *qaT48HTTPRepo) CountEvalCases(_ context.Context, kind string) (int, error) {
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

func (f *qaT48HTTPRepo) CountUnattributedEvalCases(_ context.Context, st string) (int, error) {
	n := 0
	for _, r := range f.results {
		if r.ModelID == 0 && r.SubjectType == st {
			n++
		}
	}
	return n, nil
}

func (f *qaT48HTTPRepo) SetAnomalyModelStage(_ context.Context, code, stage string, enabled bool, _ string, now time.Time) (biz.ModelStageWrite, error) {
	for i := range f.models {
		if f.models[i].ModelCode != code {
			continue
		}
		f.models[i].Stage = stage
		f.models[i].Enabled = enabled
		f.models[i].StageEnteredAt = now.UTC()
		return biz.ModelStageWrite{ModelCode: code, Stage: stage, Enabled: enabled,
			StageEnteredAt: now.UTC(), RowsAffected: 1}, nil
	}
	return biz.ModelStageWrite{ModelCode: code, RowsAffected: 0}, nil
}

func (f *qaT48HTTPRepo) ScanMergeInput(_ context.Context, _ biz.MergeScanQuery) ([]biz.MergeRow, int64, error) {
	return []biz.MergeRow{}, 0, nil
}

// qaT48HTTPLabels 只实现计数与导出。
type qaT48HTTPLabels struct {
	biz.LabelRepo
	count int
}

func (f *qaT48HTTPLabels) CountAlertLabels(_ context.Context, _, _ time.Time) (int, error) {
	return f.count, nil
}

func (f *qaT48HTTPLabels) ListLabelsForExport(_ context.Context, _ biz.LabelExportQuery) ([]biz.LabelExportRow, int64, error) {
	return []biz.LabelExportRow{}, 0, nil
}

// qaT48HTTPRouter 装配一个只注角色、只挂 mechops 路由的 chi 路由器。
func qaT48HTTPRouter(t *testing.T, role string, repo *qaT48HTTPRepo) chi.Router {
	t.Helper()
	domain := biz.New(biz.Options{AIEval: repo, Labels: &qaT48HTTPLabels{count: 512}})
	h := New(svc.New(domain, nil))
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := tenantctx.WithSlot(req.Context())
			tenantctx.SetOnSlot(ctx, tenantctx.Tenant{
				UserID: 9001, Email: "qa@example.test", Role: role,
			})
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	h.Register(r)
	return r
}

// qaT48Writes / qaT48Reads 是评测台的 4 条写 + 3 条读。
var (
	qaT48Writes = []struct {
		path string
		body string
	}{
		{"/v1/mechops/ai-eval/golden-cases",
			`{"facet":"rootcause_cases","items":[{"incident_id":1,"resource_id":2,"scoring_version":"rc-v1"}]}`},
		{"/v1/mechops/ai-eval/models/rootcause.quality.v1/evidence-cards",
			`{"owner":"qa@example.test","review_due_at":"2099-01-01T00:00:00Z","rollback_recipe":"POST stage {action:rollback}"}`},
		{"/v1/mechops/ai-eval/models/rootcause.quality.v1/stage",
			`{"action":"evaluate","reason":"看一眼"}`},
		{"/v1/mechops/knowledge/entries/KB-202612-0001/eval-cases", `{"question":"怎么修？"}`},
	}
	qaT48Reads = []string{
		"/v1/mechops/ai-eval/golden-cases",
		"/v1/mechops/ai-eval/models",
		"/v1/mechops/ai-eval/models/rootcause.quality.v1/evidence-cards",
	}
)

// ---------------------------------------------------------------------------
// A. 写面 A-only
// ---------------------------------------------------------------------------

// TestQAT48WriteSurfaceIsAdminOnly 守「4 条写路由只有 A 能写」。
func TestQAT48WriteSurfaceIsAdminOnly(t *testing.T) {
	now := time.Now()
	for _, role := range []string{biz.RoleOperator, biz.RoleSection, biz.RoleViewer, biz.RoleField} {
		router := qaT48HTTPRouter(t, role, newQAT48HTTPRepo(now))
		for _, call := range qaT48Writes {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, call.path, strings.NewReader(call.body)))
			if rec.Code != http.StatusForbidden {
				t.Errorf("角色 %s POST %s = %d，want 403（body=%s）",
					role, call.path, rec.Code, rec.Body.String())
			}
		}
	}
	// A：不被 403 挡住（知识条目的编码在本替身里不存在 ⇒ 404 也算过了权限）。
	admin := qaT48HTTPRouter(t, biz.RoleAdmin, newQAT48HTTPRepo(now))
	for _, call := range qaT48Writes {
		rec := httptest.NewRecorder()
		admin.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, call.path, strings.NewReader(call.body)))
		if rec.Code == http.StatusForbidden {
			t.Errorf("A POST %s 被 403 挡住（body=%s）", call.path, rec.Body.String())
		}
	}
}

// TestQAT48ReadSurfaceMatrix 守「读面 A/D/S/V 都能读，F 不行」。
func TestQAT48ReadSurfaceMatrix(t *testing.T) {
	now := time.Now()
	for _, role := range []string{biz.RoleAdmin, biz.RoleOperator, biz.RoleSection, biz.RoleViewer} {
		router := qaT48HTTPRouter(t, role, newQAT48HTTPRepo(now))
		for _, path := range qaT48Reads {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Errorf("角色 %s GET %s = %d，want 200（body=%s）",
					role, path, rec.Code, rec.Body.String())
			}
		}
	}
	// F 的两条 keys 在本轮变了（PRD-001 §2.4）：F 拿到 alerts:list（M3 读），
	// 所以 golden-cases / models 两个**聚合读面**变成 200（同 §2.2.5
	// 登记的中心粒度报表族）；evidence-cards 挂 diagnosis:list，F 仍无该键 → 403。
	wantField := map[string]int{
		"/v1/mechops/ai-eval/golden-cases":                                        http.StatusOK,
		"/v1/mechops/ai-eval/models":                                              http.StatusOK,
		"/v1/mechops/ai-eval/models/rootcause.quality.v1/evidence-cards":           http.StatusForbidden,
	}
	field := qaT48HTTPRouter(t, biz.RoleField, newQAT48HTTPRepo(now))
	for _, path := range qaT48Reads {
		rec := httptest.NewRecorder()
		field.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if want := wantField[path]; rec.Code != want {
			t.Errorf("F GET %s = %d，want %d", path, rec.Code, want)
		}
	}
}

// ---------------------------------------------------------------------------
// C. 409 与 403 不混
// ---------------------------------------------------------------------------

// TestQAT48ConflictIsNotForbidden 把「状态不满足 ≠ 权限不足」钉在 HTTP 层。
//
//	① A 持权限、没有证据卡 → **409** mechops.evidence_card_required
//	                          + details{block_reason, next_step}
//	② 同一个请求换 V 发 → **403**，且响应体里没有 block_reason
//	③ 被拒之后模型仍是 shadow（HTTP 层看响应，库内状态由 biz/store 用例证）
func TestQAT48ConflictIsNotForbidden(t *testing.T) {
	now := time.Now()
	repo := newQAT48HTTPRepo(now) // 影子窗口已满（-15d），无证据卡
	admin := qaT48HTTPRouter(t, biz.RoleAdmin, repo)

	rec := httptest.NewRecorder()
	admin.ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
		"/v1/mechops/ai-eval/models/rootcause.quality.v1/stage",
		strings.NewReader(`{"action":"promote","reason":"想上线"}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("无证据卡的 promote = %d，want 409（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Code    string `json:"code"`
		Details struct {
			BlockReason string `json:"block_reason"`
			NextStep    string `json:"next_step"`
			ModelCode   string `json:"model_code"`
		} `json:"details"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是 JSON: %v（%s）", err, rec.Body.String())
	}
	if body.Code != "mechops.evidence_card_required" {
		t.Errorf("code = %q，want mechops.evidence_card_required", body.Code)
	}
	if body.Details.BlockReason != mechops.GateReasonNoEvidenceCard {
		t.Errorf("details.block_reason = %q，want %q",
			body.Details.BlockReason, mechops.GateReasonNoEvidenceCard)
	}
	if body.Details.NextStep == "" {
		t.Error("details.next_step 为空 —— 只报错不给下一步不算通过")
	}
	if body.Details.ModelCode != mechops.AnomalyModelCodeRootCauseQuality {
		t.Errorf("details.model_code = %q", body.Details.ModelCode)
	}
	if repo.models[1].Stage != mechops.AnomalyStageShadow {
		t.Errorf("被拒后 stage = %q，want shadow", repo.models[1].Stage)
	}

	// ② 同一个请求换 V 发 → 403，且不带 block_reason
	viewer := qaT48HTTPRouter(t, biz.RoleViewer, newQAT48HTTPRepo(now))
	denied := httptest.NewRecorder()
	viewer.ServeHTTP(denied, httptest.NewRequest(http.MethodPost,
		"/v1/mechops/ai-eval/models/rootcause.quality.v1/stage",
		strings.NewReader(`{"action":"promote","reason":"想上线"}`)))
	if denied.Code != http.StatusForbidden {
		t.Fatalf("V 调 promote = %d，want 403", denied.Code)
	}
	if strings.Contains(denied.Body.String(), "block_reason") {
		t.Errorf("403 的响应里出现了 block_reason（403 与 409 混了）：%s", denied.Body.String())
	}
	if strings.Contains(denied.Body.String(), "evidence_card_required") {
		t.Errorf("403 的响应里出现了 evidence_card_required：%s", denied.Body.String())
	}
}

// ---------------------------------------------------------------------------
// D. 404 与 method 面
// ---------------------------------------------------------------------------

// TestQAT48UnknownModelIs404 守「拼错模型名 → 404」（不是 500、不是 501）。
func TestQAT48UnknownModelIs404(t *testing.T) {
	router := qaT48HTTPRouter(t, biz.RoleAdmin, newQAT48HTTPRepo(time.Now()))
	for _, path := range []string{
		"/v1/mechops/ai-eval/models/nope.v1/evidence-cards",
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d，want 404（body=%s）", path, rec.Code, rec.Body.String())
		}
	}
	// 写端点同理：出卡给一个不存在的模型 → 404。
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
		"/v1/mechops/ai-eval/models/nope.v1/stage",
		strings.NewReader(`{"action":"evaluate","reason":"看一眼"}`)))
	if rec.Code != http.StatusNotFound {
		t.Errorf("不存在的模型 POST stage = %d，want 404（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestQAT48NoShadowWriteMethodsUnderAIEval 守「/ai-eval/ 下没有 PUT/PATCH/DELETE 的影子入口」。
//
// 写面只认 POST：多一个 PUT 入口等于多一条没人审过的写路径（权限键可能挂错、
// 也可能压根没挂）。用 chi 的 405 行为判断：路径已注册但不是这个方法。
func TestQAT48NoShadowWriteMethodsUnderAIEval(t *testing.T) {
	router := qaT48HTTPRouter(t, biz.RoleAdmin, newQAT48HTTPRepo(time.Now()))
	paths := []string{
		"/v1/mechops/ai-eval/golden-cases",
		"/v1/mechops/ai-eval/models/rootcause.quality.v1/evidence-cards",
		"/v1/mechops/ai-eval/models/rootcause.quality.v1/stage",
	}
	for _, path := range paths {
		for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete} {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader("{}")))
			if rec.Code == http.StatusOK || rec.Code == http.StatusCreated ||
				rec.Code == http.StatusAccepted {
				t.Errorf("%s %s 返回 %d —— /ai-eval/ 的写面只认 POST", method, path, rec.Code)
			}
		}
	}
}
