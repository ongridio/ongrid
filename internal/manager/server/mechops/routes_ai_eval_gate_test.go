package mechops

// ---------------------------------------------------------------------------
// T-48 验收：评测台 7 条端点的权限面 / 门禁 409 的 details / 守卫键
//
// 五条断言：
//
//	A. 权限：A 能写四条写路由；**D / S / V / F 写全部 403**（写是 A-only）
//	B. 读：A / D / S / V 都能读三条读路由；F 403（现场没有运维质量指标）
//	C. 门禁：没有证据卡 promote → **409**（不是 403）+ details{block_reason,next_step}
//	         且 403 与 409 不混（403 不带 details）
//	D. 守卫键：所有 /ai-eval/ 写路由的守卫键必须逐字是 mechops:governance:write
//	E. 404：model_code 不存在 → 404（不是 500，也不是"未装配"）
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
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
// 替身
// ---------------------------------------------------------------------------

type gateRouteRepo struct {
	biz.AIEvalRepo

	models []mechops.AnomalyModel
	rows   []mechops.AnomalyResult
	days   map[uint64]int
}

func newGateRouteRepo(now time.Time) *gateRouteRepo {
	merge := mechops.MergeParams{}
	quality := mechops.QualityParams{}
	return &gateRouteRepo{
		models: []mechops.AnomalyModel{
			{ID: 1, ModelCode: mechops.AnomalyModelCodeMerge, Kind: mechops.AnomalyKindMerge,
				Stage: mechops.AnomalyStageShadow, StageEnteredAt: now, ModelVersion: 1,
				ParamsJSON: merge.JSON(), ParamsHash: merge.Hash(), Enabled: true},
			{ID: 2, ModelCode: mechops.AnomalyModelCodeRootCauseQuality, Kind: mechops.AnomalyKindRootCause,
				Stage: mechops.AnomalyStageShadow, StageEnteredAt: now, ModelVersion: 1,
				ParamsJSON: quality.JSON(), ParamsHash: quality.Hash(), Enabled: true},
		},
		days: map[uint64]int{1: 5, 2: 5},
	}
}

func (f *gateRouteRepo) GetAnomalyModel(_ context.Context, code string) (*mechops.AnomalyModel, error) {
	for i := range f.models {
		if f.models[i].ModelCode == code {
			cp := f.models[i]
			return &cp, nil
		}
	}
	return nil, nil
}

func (f *gateRouteRepo) ListAnomalyModels(_ context.Context, _ string) ([]mechops.AnomalyModel, error) {
	return f.models, nil
}

func (f *gateRouteRepo) InsertAnomalyResults(_ context.Context, rows []mechops.AnomalyResult) (int, error) {
	n := 0
	for _, row := range rows {
		dup := false
		for _, ex := range f.rows {
			if ex.ModelID == row.ModelID && ex.SubjectType == row.SubjectType && ex.SubjectID == row.SubjectID {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		f.rows = append(f.rows, row)
		n++
	}
	return n, nil
}

func (f *gateRouteRepo) GetAnomalyResult(_ context.Context, modelID uint64, st string, sid uint64) (*mechops.AnomalyResult, error) {
	for i := range f.rows {
		r := f.rows[i]
		if r.ModelID == modelID && r.SubjectType == st && r.SubjectID == sid {
			return &r, nil
		}
	}
	return nil, nil
}

func (f *gateRouteRepo) ListAnomalyResults(_ context.Context, q biz.AnomalyResultQuery) ([]mechops.AnomalyResult, int64, error) {
	out := []mechops.AnomalyResult{}
	for _, r := range f.rows {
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

func (f *gateRouteRepo) ListAnomalyResultsByModel(_ context.Context, modelID uint64, st string, limit int) ([]mechops.AnomalyResult, error) {
	out := []mechops.AnomalyResult{}
	for _, r := range f.rows {
		if r.ModelID == modelID && r.SubjectType == st {
			out = append(out, r)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *gateRouteRepo) CountAnomalyResultDays(_ context.Context, modelID uint64, _ string, _, _ time.Time) (biz.AnomalyDaySpan, error) {
	return biz.AnomalyDaySpan{Days: f.days[modelID]}, nil
}

func (f *gateRouteRepo) CountEvalCases(_ context.Context, kind string) (int, error) {
	n := 0
	for _, r := range f.rows {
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

func (f *gateRouteRepo) CountUnattributedEvalCases(_ context.Context, st string) (int, error) {
	n := 0
	for _, r := range f.rows {
		if r.ModelID == 0 && r.SubjectType == st {
			n++
		}
	}
	return n, nil
}

func (f *gateRouteRepo) SetAnomalyModelStage(_ context.Context, code, stage string, enabled bool, _ string, now time.Time) (biz.ModelStageWrite, error) {
	for i := range f.models {
		if f.models[i].ModelCode != code {
			continue
		}
		f.models[i].Stage = stage
		f.models[i].Enabled = enabled
		f.models[i].StageEnteredAt = now.UTC()
		return biz.ModelStageWrite{
			ModelCode: code, Stage: stage, Enabled: enabled,
			StageEnteredAt: now.UTC(), RowsAffected: 1,
		}, nil
	}
	return biz.ModelStageWrite{ModelCode: code, RowsAffected: 0}, nil
}

func (f *gateRouteRepo) ScanMergeInput(_ context.Context, _ biz.MergeScanQuery) ([]biz.MergeRow, int64, error) {
	return []biz.MergeRow{}, 0, nil
}

type gateRouteLabels struct {
	biz.LabelRepo
	count int
}

func (f *gateRouteLabels) CountAlertLabels(_ context.Context, _, _ time.Time) (int, error) {
	return f.count, nil
}

func (f *gateRouteLabels) ListLabelsForExport(_ context.Context, _ biz.LabelExportQuery) ([]biz.LabelExportRow, int64, error) {
	return []biz.LabelExportRow{}, 0, nil
}

// newGateRouter 装配一个只带评测台端点的 PC 组路由。
func newGateRouter(t *testing.T, role string, repo *gateRouteRepo) chi.Router {
	t.Helper()
	domain := biz.New(biz.Options{
		AIEval: repo,
		Labels: &gateRouteLabels{count: 512},
	})
	h := New(svc.New(domain, nil))
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := tenantctx.WithSlot(req.Context())
			tenantctx.SetOnSlot(ctx, tenantctx.Tenant{
				UserID: 9001, Email: "admin@example.test", Role: role,
			})
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	h.Register(r)
	return r
}

// 七条端点（路径 + 方法）。
var (
	gateReadPaths = []string{
		"/v1/mechops/ai-eval/golden-cases",
		"/v1/mechops/ai-eval/models",
		"/v1/mechops/ai-eval/models/rootcause.quality.v1/evidence-cards",
	}
	gateWriteCalls = []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/v1/mechops/ai-eval/golden-cases",
			`{"facet":"rootcause_cases","items":[{"incident_id":1,"resource_id":2,"scoring_version":"rc-v1"}]}`},
		{http.MethodPost, "/v1/mechops/ai-eval/models/rootcause.quality.v1/evidence-cards",
			`{"owner":"a@b","review_due_at":"2099-01-01T00:00:00Z","rollback_recipe":"POST stage {action:rollback}"}`},
		{http.MethodPost, "/v1/mechops/ai-eval/models/rootcause.quality.v1/stage",
			`{"action":"evaluate","reason":"先看一眼"}`},
		{http.MethodPost, "/v1/mechops/knowledge/entries/KB-202612-0001/eval-cases",
			`{"question":"怎么修？"}`},
	}
)

// ---------------------------------------------------------------------------
// A / B. 权限矩阵
// ---------------------------------------------------------------------------

func TestT48GatePermissionMatrix(t *testing.T) {
	now := time.Now()
	// 写：只有 A 能过（D / S / V / F 全部 403 —— 写是治理动作）
	for _, role := range []string{biz.RoleOperator, biz.RoleSection, biz.RoleViewer, biz.RoleField} {
		router := newGateRouter(t, role, newGateRouteRepo(now))
		for _, call := range gateWriteCalls {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(call.method, call.path, strings.NewReader(call.body)))
			if rec.Code != http.StatusForbidden {
				t.Errorf("角色 %s 写 %s 得到 %d，want 403（body=%s）",
					role, call.path, rec.Code, rec.Body.String())
			}
		}
	}
	admin := newGateRouter(t, biz.RoleAdmin, newGateRouteRepo(now))
	for _, call := range gateWriteCalls {
		rec := httptest.NewRecorder()
		admin.ServeHTTP(rec, httptest.NewRequest(call.method, call.path, strings.NewReader(call.body)))
		// 知识条目的编码不存在 ⇒ 404 也是"过了权限"的证据；这里只断言"不是 403"。
		if rec.Code == http.StatusForbidden {
			t.Errorf("A 写 %s 被拒（403）：body=%s", call.path, rec.Body.String())
		}
	}

	// 读：A / D / S / V 都能读；F 403（现场没有运维质量指标）
	for _, role := range []string{biz.RoleAdmin, biz.RoleOperator, biz.RoleSection, biz.RoleViewer} {
		router := newGateRouter(t, role, newGateRouteRepo(now))
		for _, path := range gateReadPaths {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Errorf("角色 %s 读 %s 得到 %d，want 200（body=%s）",
					role, path, rec.Code, rec.Body.String())
			}
		}
	}
	// F 在本轮（PRD-001 §2.4 M3）拿到了 alerts:list ⇒ golden-cases / models 两条
	// 聚合读面放行；evidence-cards 挂 diagnosis:list，F 仍无该键 ⇒ 403。
	wantField := map[string]int{
		"/v1/mechops/ai-eval/golden-cases":  http.StatusOK,
		"/v1/mechops/ai-eval/models":        http.StatusOK,
		"/v1/mechops/ai-eval/models/rootcause.quality.v1/evidence-cards": http.StatusForbidden,
	}
	field := newGateRouter(t, biz.RoleField, newGateRouteRepo(now))
	for _, path := range gateReadPaths {
		rec := httptest.NewRecorder()
		field.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if want := wantField[path]; rec.Code != want {
			t.Errorf("F 读 %s 得到 %d，want %d", path, rec.Code, want)
		}
	}
}

// ---------------------------------------------------------------------------
// C. 门禁：409 + details，且与 403 不混
// ---------------------------------------------------------------------------

func TestT48PromoteWithoutCardIs409WithDetails(t *testing.T) {
	now := time.Now()
	repo := newGateRouteRepo(now)
	// 影子窗口已满（否则先撞时间闸）
	repo.models[1].StageEnteredAt = now.Add(-15 * 24 * time.Hour)
	router := newGateRouter(t, biz.RoleAdmin, repo)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
		"/v1/mechops/ai-eval/models/rootcause.quality.v1/stage",
		strings.NewReader(`{"action":"promote","reason":"想上线"}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("无证据卡 promote 得到 %d，want 409（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Code    string `json:"code"`
		Details struct {
			BlockReason string `json:"block_reason"`
			NextStep    string `json:"next_step"`
		} `json:"details"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是 JSON: %v（%s）", err, rec.Body.String())
	}
	if body.Code != "mechops.evidence_card_required" {
		t.Errorf("code = %q，want mechops.evidence_card_required", body.Code)
	}
	if body.Details.BlockReason != mechops.GateReasonNoEvidenceCard {
		t.Errorf("details.block_reason = %q，want %q", body.Details.BlockReason, mechops.GateReasonNoEvidenceCard)
	}
	if body.Details.NextStep == "" {
		t.Error("details.next_step 为空 —— 只报错不给下一步不算通过")
	}
	// 门禁不是提示：库里 stage 一个字都没改
	if repo.models[1].Stage != mechops.AnomalyStageShadow {
		t.Errorf("被拒后 stage = %q，want shadow", repo.models[1].Stage)
	}

	// 403 与 409 不混：非 A 角色拿 403 且响应里没有 details
	viewer := newGateRouter(t, biz.RoleViewer, repo)
	denied := httptest.NewRecorder()
	viewer.ServeHTTP(denied, httptest.NewRequest(http.MethodPost,
		"/v1/mechops/ai-eval/models/rootcause.quality.v1/stage",
		strings.NewReader(`{"action":"promote","reason":"想上线"}`)))
	if denied.Code != http.StatusForbidden {
		t.Fatalf("V 调 promote 得到 %d，want 403", denied.Code)
	}
	if strings.Contains(denied.Body.String(), "block_reason") {
		t.Errorf("403 的响应里出现了 block_reason —— 403 与 409 混了：%s", denied.Body.String())
	}
}

// ---------------------------------------------------------------------------
// D. 守卫键：/ai-eval/ 的写路由必须是 mechops:governance:write
// ---------------------------------------------------------------------------

// TestT48AIEvalWriteRoutesAreGovernanceOnly 是 T-48 侧的守卫键断言。
//
// 它守的是"写动作只有 A 能批"：/ai-eval/ 下每一行写方法的注册，守卫键必须**逐字**
// 等于 mechops:governance:write。用 alerts:list 之类的读键承载写，等于把"批准
// AI 模型上线"的能力交给只读角色。
func TestT48AIEvalWriteRoutesAreGovernanceOnly(t *testing.T) {
	src, err := os.ReadFile("routes.go")
	if err != nil {
		t.Fatalf("读 routes.go: %v", err)
	}
	allowed := map[string]string{
		"/ai-eval/golden-cases":                 "mechops:governance:write",
		"/ai-eval/models/{code}/evidence-cards": "mechops:governance:write",
		"/ai-eval/models/{code}/stage":          "mechops:governance:write",
		"/knowledge/entries/{code}/eval-cases":  "mechops:governance:write",
	}
	found := 0
	for _, ln := range strings.Split(string(src), "\n") {
		trimmed := strings.TrimSpace(ln)
		if strings.HasPrefix(trimmed, "//") || !strings.HasPrefix(trimmed, `h.r(r, "`) {
			continue
		}
		if !strings.Contains(trimmed, `"POST"`) && !strings.Contains(trimmed, `"PATCH"`) &&
			!strings.Contains(trimmed, `"DELETE"`) {
			continue
		}
		if !strings.Contains(trimmed, "/ai-eval/") && !strings.Contains(trimmed, "/eval-cases") {
			continue
		}
		found++
		hit := false
		for path, key := range allowed {
			if strings.Contains(trimmed, `"`+path+`"`) {
				hit = true
				if !strings.Contains(trimmed, `"`+key+`"`) {
					t.Errorf("写路由 %s 的守卫键不是 %s：%s", path, key, trimmed)
				}
			}
		}
		if !hit {
			t.Errorf("未知的评测台写路由 —— 先登记再挂（守卫键必须逐字是 governance:write）：%s", trimmed)
		}
	}
	if found != 4 {
		t.Errorf("评测台写路由 = %d 条，want 4（录金标 / 出卡 / 阶段迁移 / 知识条目录金标）", found)
	}
}

// ---------------------------------------------------------------------------
// E. 404 与 501
// ---------------------------------------------------------------------------

func TestT48GateNotFoundAndNotWired(t *testing.T) {
	now := time.Now()
	router := newGateRouter(t, biz.RoleAdmin, newGateRouteRepo(now))

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/v1/mechops/ai-eval/models/nope.v1/evidence-cards", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("不存在的模型 = %d，want 404（body=%s）", rec.Code, rec.Body.String())
	}

	// 端口未装配 → 501（不是空报表、也不是 404）
	bare := New(svc.New(biz.New(biz.Options{}), nil))
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := tenantctx.WithSlot(req.Context())
			tenantctx.SetOnSlot(ctx, tenantctx.Tenant{UserID: 1, Email: "a@b", Role: biz.RoleAdmin})
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	bare.Register(r)
	for _, call := range gateWriteCalls {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(call.method, call.path, strings.NewReader(call.body)))
		if rec.Code != http.StatusNotImplemented && rec.Code != http.StatusNotFound {
			// 知识条目录金标在知识端口未装配时走 501，AI 端口未装配时也是 501；
			// 404 只在"条目不存在"时报（这里没有知识端口，所以应当 501）。
			t.Errorf("%s 在端口未装配时返回 %d，want 501（body=%s）",
				call.path, rec.Code, rec.Body.String())
		}
	}
}
