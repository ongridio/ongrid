package mechops

// ---------------------------------------------------------------------------
// T-04 验收：四个 T-21 端点的路由、权限、错误码、参数校验与 CSV 形状。
//
// 用真实 chi 路由复刻 cmd/ongrid/http.go 的装配方式（PC 组 + obj:act guard），
// 断言七件在生产上会真出错的事：
//
//	① 无 orders:write 的角色 PUT/POST 标注 → 403 mechops.forbidden
//	② **未标注关单 → 409 mechops.label_required**（不是 mechops.conflict）——
//	   这一条同时钉住 routes.go:mapError 的 switch 顺序，是本文件最重要的断言
//	③ 标注成功 → 200 且回显三问
//	④ 重复 POST → 仍 1 行、200（幂等）
//	⑤ 窗口 400 天 → 400 mechops.invalid_argument；scope_type=xx → 400
//	⑥ 导出 → text/csv + BOM + 首行 26 列
//	⑦ /permissions/me 的键清单**没有新增项**（"权限键零新增"的回归断言）
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// --- 最小 fake：server 包不能 import biz 的测试文件 -------------------------

type routeLabelRepo struct {
	biz.LabelRepo
	rows    map[uint64]*biz.AlertLabelRow
	nextID  uint64
	upserts int
	rate    []biz.LabelRateRow
	export  []biz.LabelExportRow
}

func newRouteLabelRepo() *routeLabelRepo {
	return &routeLabelRepo{rows: map[uint64]*biz.AlertLabelRow{}, nextID: 1}
}

func (f *routeLabelRepo) UpsertLabel(_ context.Context, l *biz.AlertLabelRow) error {
	f.upserts++
	if existing, ok := f.rows[l.IncidentID]; ok {
		existing.IsTrue = l.IsTrue
		existing.RootCauseConfirmed = l.RootCauseConfirmed
		existing.Rework = l.Rework
		existing.Note = l.Note
		existing.LabeledBy = l.LabeledBy
		existing.LabeledAt = l.LabeledAt
		*l = *existing
		return nil
	}
	l.ID = f.nextID
	f.nextID++
	copied := *l
	f.rows[l.IncidentID] = &copied
	return nil
}

func (f *routeLabelRepo) GetLabel(_ context.Context, incidentID uint64) (*biz.AlertLabelRow, error) {
	row, ok := f.rows[incidentID]
	if !ok {
		return nil, nil
	}
	copied := *row
	return &copied, nil
}

func (f *routeLabelRepo) ScanLabelRate(_ context.Context, _ biz.LabelRateQuery) ([]biz.LabelRateRow, error) {
	if f.rate == nil {
		return []biz.LabelRateRow{}, nil
	}
	return f.rate, nil
}

func (f *routeLabelRepo) ListLabelsForExport(_ context.Context, _ biz.LabelExportQuery) ([]biz.LabelExportRow, int64, error) {
	return f.export, int64(len(f.export)), nil
}

func (f *routeLabelRepo) RuleFalsePositive(_ context.Context, _ string, _, _ time.Time) (biz.FPCounts, error) {
	return biz.FPCounts{}, nil
}

// routeAlertRepo 只实现 GetIncident（域校验需要它）。
type routeAlertRepo struct {
	biz.AlertRepo
	byID map[uint64]*biz.IncidentRow
}

func (f *routeAlertRepo) GetIncident(_ context.Context, id uint64) (*biz.IncidentRow, error) {
	if row, ok := f.byID[id]; ok {
		return row, nil
	}
	return nil, fmt.Errorf("%w: incident", errs.ErrNotFound)
}

// routeResourceRepo 只实现 GetResource（域校验需要它）。
type routeResourceRepo struct {
	biz.ResourceRepo
	byID map[uint64]*mechops.Resource
}

func (f *routeResourceRepo) GetResource(_ context.Context, id uint64) (*mechops.Resource, error) {
	if row, ok := f.byID[id]; ok {
		return row, nil
	}
	return nil, fmt.Errorf("%w: resource", errs.ErrNotFound)
}

// routeOrderRepo 复用 routes_spare_test.go 的那一份（同一个包，自带 GetOrder /
// UpdateOrder / ListOrderEvents），这里不再重复声明。

// --- 装配 ------------------------------------------------------------------

type labelServer struct {
	router    chi.Router
	labels    *routeLabelRepo
	orders    *routeOrderRepo
	auditRows *auditRowRecorder
}

func withLabelRole(role string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenantctx.SetOnSlot(r.Context(), tenantctx.Tenant{
				UserID: 4242, Email: "op@example.test", Role: role, IsSuperuser: role == "admin",
			})
			next.ServeHTTP(w, r)
		})
	}
}

// routeIAM 是最小的 IAM 端口替身：域解析返回一个固定的 dom，策略一律"没配"
// （于是落到 roleFallback —— 正是本次要验证的那条桥）。
type routeIAM struct {
	biz.IAMDomainPort
	doms []string
}

func (f *routeIAM) DomainsOf(_ context.Context, _ uint64) ([]string, error) {
	return f.doms, nil
}

func (f *routeIAM) Allow(_ context.Context, _ uint64, _, _, _ string) (bool, error) {
	return false, nil
}

func (f *routeIAM) Domains() ([]string, error) { return f.doms, nil }

// T-51: `no mechops role anywhere` is the fail-closed shape these route tests
// exercise — the decision then falls back to the single Role value, exactly like
// a fresh install whose g rows are not backfilled yet. Returning empty (instead
// of leaving the embedded interface nil) is what keeps the fake honest: a nil
// embedded interface would panic the moment the decision path asks.
func (f *routeIAM) MechopsRolesOf(context.Context, uint64) (map[string]string, error) {
	return map[string]string{}, nil
}

func (f *routeIAM) MechopsGrantsOf(context.Context, string) (map[string]struct{}, error) {
	return map[string]struct{}{}, nil
}

// newLabelServer 装配一个真实的 chi 路由树。
//
// incident 9001 指向资源 3101（dom:1）；order 88 已在 resolved 状态，可以尝试关单。
func newLabelServer(t *testing.T, role string) *labelServer {
	t.Helper()
	labels := newRouteLabelRepo()
	alerts := &routeAlertRepo{byID: map[uint64]*biz.IncidentRow{
		9001: {ID: 9001, Rule: "mechops_server_unreachable", LabelsJSON: `{"resource_id":"3101"}`},
	}}
	resources := &routeResourceRepo{byID: map[uint64]*mechops.Resource{
		3101: {ID: 3101, ResourceCode: "CAM-1", Dom: "dom:1", SectionCode: "S01"},
	}}
	orders := &routeOrderRepo{orders: map[uint64]*mechops.WorkOrder{
		88: {ID: 88, OrderNo: "MO-88", IncidentID: u64p(9001), Status: mechops.OrderResolved,
			LevelCode: mechops.LevelP3, Dom: "dom:1", ReviewJSON: "{}",
			// T-29 起 `resolved→closed` 的第一道门禁是"处置措施未填"（零依赖）。
			// 本文件的用例量的是**标注**门禁，所以先让单满足"活干完了"。
			Resolution: "已更换摄像机电源"},
	}}
	domain := biz.New(biz.Options{Labels: labels, Alerts: alerts, Resources: resources, Orders: orders})
	// 传一个固定 dom 的 IAM：没有它，非 admin 的 scope.Domains 是空的，任何
	// 域校验都会 403，测出来的就不是权限键而是"没绑域"。
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	rows := &auditRowRecorder{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(rows, nil)))
	router.Use(withLabelRole(role))
	handler.Register(router)
	return &labelServer{router: router, labels: labels, orders: orders, auditRows: rows}
}

func u64p(v uint64) *uint64 { return &v }

func (s *labelServer) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

const labelBody = `{"is_true":"false","root_cause_confirmed":"suspected","rework":"no","note":"现场确认为摄像机未上电"}`

// ---------------------------------------------------------------------------
// ① 权限
// ---------------------------------------------------------------------------

func TestPutAlertLabelRequiresOrdersWrite(t *testing.T) {
	// viewer 有 orders:list 但没有 orders:write —— 标注是写操作，必须 403。
	s := newLabelServer(t, "viewer")
	rec := s.do(t, http.MethodPost, "/v1/mechops/alerts/9001/label", labelBody)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
	}
	var body errorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Code != "mechops.forbidden" {
		t.Fatalf("code = %q, want mechops.forbidden", body.Code)
	}
	if s.labels.upserts != 0 {
		t.Fatal("403 的请求不该写库")
	}
}

func TestGetAlertLabelRequiresOrdersList(t *testing.T) {
	// 现场技师（F）有 orders:list —— 这正是"用 orders 域键而不是 alerts 域键"的
	// 理由：关单弹窗要能回显已有标注，否则 F 只能盲填。
	s := newLabelServer(t, "mechops_field")
	rec := s.do(t, http.MethodGet, "/v1/mechops/alerts/9001/label", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（F 必须能读自己单上的标注，body=%s）",
			rec.Code, rec.Body.String())
	}
	if strings.TrimSpace(rec.Body.String()) != "null" {
		t.Fatalf("未标注应返回 null，got %s", rec.Body.String())
	}
}

func TestLabelRateRequiresAlertsList(t *testing.T) {
	// PRD-001 §2.4 M3：F 本轮拿到 alerts:list（「读本 FA」）。label rate 是
	// **中心粒度的聚合报表**（无设备标识行），与 §2.2.5 明确登记"允许留在中心
	// 粒度"的那一族同型，所以对 F 变成 200。
	//
	// 键级拒绝的验证改用"F 仍然没有的那个键"：alerts 域的**写**键（下面第二条
	// 断言读的仍是只读面，所以这里换成"F 打了 alerts:write 的端点 → 403"）。
	s := newLabelServer(t, "mechops_field")
	rec := s.do(t, http.MethodGet, "/v1/mechops/alerts/labels/rate", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（F 持 alerts:list，body=%s）", rec.Code, rec.Body.String())
	}
	// F 仍没有 alerts:write：改规则内容不是现场动作。
	if rec := s.do(t, http.MethodPost, "/v1/mechops/rule-templates", `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("F 打 POST /rule-templates = %d, want 403（alerts:write 不在 F 的矩阵列里）", rec.Code)
	}

	// viewer 有 alerts:list 但没有 alerts:write —— 报表是只读的，应该 200。
	v := newLabelServer(t, "viewer")
	rec = v.do(t, http.MethodGet, "/v1/mechops/alerts/labels/rate", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// ② 未标注关单 → 409 mechops.label_required（mapError switch 顺序的回归）
// ---------------------------------------------------------------------------

func TestCloseOrderReturnsLabelRequiredCode(t *testing.T) {
	s := newLabelServer(t, "admin")
	rec := s.do(t, http.MethodPost, "/v1/mechops/orders/88/events", `{"to_status":"closed","note":"关单"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	// 这一条就是 mapError 顺序的探针：ErrLabelRequired 同时 wrap 了
	// errs.ErrConflict，写在后面会退化成 mechops.conflict。
	if body.Code != "mechops.label_required" {
		t.Fatalf("code = %q, want mechops.label_required（写成 mechops.conflict 意味着 mapError 的分支顺序反了）", body.Code)
	}
	if !strings.Contains(body.Error, "9001") {
		t.Fatalf("error 文本应指明缺哪条 incident 的标注：%q", body.Error)
	}
	if s.orders.updates != 0 {
		t.Fatal("门禁拦下后不该写工单")
	}
}

// ③ + ④ 标注成功后关单成功；重复 POST 幂等
func TestPutAlertLabelThenCloseIsIdempotent(t *testing.T) {
	s := newLabelServer(t, "admin")

	first := s.do(t, http.MethodPost, "/v1/mechops/alerts/9001/label", labelBody)
	if first.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", first.Code, first.Body.String())
	}
	var row biz.AlertLabelRow
	if err := json.Unmarshal(first.Body.Bytes(), &row); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if row.IncidentID != 9001 || row.IsTrue != "false" || row.RootCauseConfirmed != "suspected" ||
		row.Rework != "no" {
		t.Fatalf("回显 = %+v, want 9001/false/suspected/no", row)
	}
	if row.LabeledBy != 4242 {
		t.Fatalf("labeled_by = %d, want 4242（必须来自 scope，不是请求体）", row.LabeledBy)
	}
	firstID := row.ID

	// ④ 重复 POST：覆写而不是新增
	again := s.do(t, http.MethodPost, "/v1/mechops/alerts/9001/label",
		`{"is_true":"true","root_cause_confirmed":"confirmed","rework":"yes","note":"复核改判"}`)
	if again.Code != http.StatusOK {
		t.Fatalf("第二次 POST status = %d, want 200（body=%s）", again.Code, again.Body.String())
	}
	var row2 biz.AlertLabelRow
	_ = json.Unmarshal(again.Body.Bytes(), &row2)
	if row2.ID != firstID {
		t.Fatalf("第二次 POST 换了 id：%d → %d（必须原地覆写）", firstID, row2.ID)
	}
	if len(s.labels.rows) != 1 {
		t.Fatalf("标注行数 = %d, want 1", len(s.labels.rows))
	}

	// ③ 有标注之后关单成功
	closed := s.do(t, http.MethodPost, "/v1/mechops/orders/88/events", `{"to_status":"closed"}`)
	if closed.Code != http.StatusOK {
		t.Fatalf("已标注后关单 status = %d, want 200（body=%s）", closed.Code, closed.Body.String())
	}
	if s.orders.updates != 1 {
		t.Fatalf("UpdateOrder 次数 = %d, want 1", s.orders.updates)
	}

	// 写入必须留痕（覆写也是）—— R-2 的唯一防线。
	var labelAudits int
	for _, r := range s.auditRows.rows {
		if r.Action == "mechops_alert_label" {
			labelAudits++
		}
	}
	if labelAudits != 2 {
		t.Fatalf("mechops_alert_label 审计行 = %d, want 2（首次 + 覆写各一条）", labelAudits)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 参数校验
// ---------------------------------------------------------------------------

func TestLabelRateRejectsBadParams(t *testing.T) {
	s := newLabelServer(t, "admin")
	for _, path := range []string{
		// 400 天（> 366）
		"/v1/mechops/alerts/labels/rate?from=2025-11-01T00:00:00Z&to=2026-12-12T00:00:00Z",
		// 倒置窗口
		"/v1/mechops/alerts/labels/rate?from=2026-12-12T10:00:00Z&to=2026-12-12T09:00:00Z",
		// scope_type 非闭集
		"/v1/mechops/alerts/labels/rate?scope_type=xx",
		// 时间格式非法
		"/v1/mechops/alerts/labels/rate?from=not-a-time",
	} {
		rec := s.do(t, http.MethodGet, path, "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s → %d, want 400（body=%s）", path, rec.Code, rec.Body.String())
		}
		var body errorBody
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if body.Code != "mechops.invalid_argument" {
			t.Fatalf("%s code = %q, want mechops.invalid_argument", path, body.Code)
		}
	}
}

func TestPutAlertLabelRejectsBadAnswers(t *testing.T) {
	s := newLabelServer(t, "admin")
	for _, body := range []string{
		`{"is_true":"1","root_cause_confirmed":"confirmed","rework":"no"}`, // is_true 不是枚举
		`{"is_true":"true","root_cause_confirmed":"maybe","rework":"no"}`,  // root_cause 非闭集
		`{"is_true":"true","root_cause_confirmed":"unknown"}`,              // 缺 rework
		`{}`, // 三问全缺
		`{"is_true":"true","root_cause_confirmed":"unknown","rework":"yes","note":"` +
			strings.Repeat("测", biz.LabelNoteMaxRunes+1) + `"}`, // note 超长
	} {
		rec := s.do(t, http.MethodPost, "/v1/mechops/alerts/9001/label", body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s → %d, want 400（body=%s）", body, rec.Code, rec.Body.String())
		}
	}
	if s.labels.upserts != 0 {
		t.Fatalf("被拒的请求写了 %d 次库", s.labels.upserts)
	}
}

// ---------------------------------------------------------------------------
// ⑥ 导出
// ---------------------------------------------------------------------------

func TestExportLabelsCSVShape(t *testing.T) {
	// 角色从 viewer 改成 operator（D）：T-51 之前这两条告警导出借的是
	// mechops:alerts:list，而 V 持 alerts:list —— 于是这个用例一直用 V 断言
	// 200，把"V 能导出 CSV"这个偏差钉成了绿灯。P0-3.1 要求导出用自有键
	// mechops:alerts:export（A/D/S 持，V/F 不持），所以这里必须换成真正持有
	// 该键的角色；V 被拒的那一半由 TestQAViewerExportsAllForbidden 守。
	s := newLabelServer(t, "operator")
	resolved := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	s.labels.export = []biz.LabelExportRow{{
		LabelID: 31, IncidentID: 9001, IsTrue: "false", RootCauseConfirmed: "suspected",
		Rework: "no", Note: "含,逗号的备注", LabeledBy: 4242, LabeledAt: resolved,
		ScopeType: "resource", RuleKey: "mechops_server_unreachable", RuleName: "服务器不可达",
		Severity: "critical", LevelCode: "P2", FaID: 0, FaCode: "", FaultFamily: "unreachable",
		SectionCode: "S01", Dom: "dom:1", PrimaryResourceID: 3101, ResourceCode: "CAM-1",
		FirstFiredAt: resolved, ResolvedAt: &resolved, EventCount: 3,
		Title: "摄像机离线", LabelsJSON: `{"resource_id":"3101"}`,
	}}
	rec := s.do(t, http.MethodGet,
		"/v1/mechops/alerts/labels/export?from=2026-12-01T00:00:00Z&to=2026-12-12T00:00:00Z", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("Content-Type = %q, want text/csv", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "mechops-alert-labels-") ||
		!strings.Contains(cd, ".csv") {
		t.Fatalf("Content-Disposition = %q, want mechops-alert-labels-YYYYMMDD-YYYYMMDD.csv", cd)
	}
	body := rec.Body.String()
	if !strings.HasPrefix(body, "\ufeff") {
		t.Fatal("CSV 缺 UTF-8 BOM：Windows 上的 Excel 会把中文列读成乱码")
	}
	if !strings.Contains(body, "\r\n") {
		t.Fatal("CSV 缺 CRLF")
	}
	lines := strings.Split(strings.TrimPrefix(body, "\ufeff"), "\r\n")
	header := strings.Split(lines[0], ",")
	if len(header) != 26 {
		t.Fatalf("表头 %d 列, want 26（%v）", len(header), header)
	}
	if len(header) != len(svc.LabelExportHeader) {
		t.Fatalf("表头列数与 svc.LabelExportHeader 不一致：%d vs %d", len(header), len(svc.LabelExportHeader))
	}
	if header[0] != "dataset_version" || header[25] != "labels_json" {
		t.Fatalf("列序不对：首列 %q 末列 %q（dataset_version 固定第一列）", header[0], header[25])
	}
	// 备注含逗号必须被 CSV 转义成带引号的一个字段 —— 否则整行列序错位。
	if !strings.Contains(lines[1], `"含,逗号的备注"`) {
		t.Fatalf("含逗号的 note 没被转义：%s", lines[1])
	}
	// fa_id 为空 → 空单元格（不是 0，也不是 "NULL"）。
	if strings.Contains(body, "NULL") {
		t.Fatal("导出里出现 NULL 字面量：pandas 会读成字符串、isna() 失效")
	}

	// 逐行宽度必须与表头一致：csv.Writer 不校验列的个数，多一列/少一列照样
	// 写出一个"看起来正常"的文件，而 T-46 读进去会整体错位。用真正的 CSV
	// 解析器读，不按逗号切（note 里就有逗号）。
	reader := csv.NewReader(strings.NewReader(strings.TrimPrefix(body, "\ufeff")))
	reader.FieldsPerRecord = len(header)
	records, err := reader.ReadAll()
	if err != nil {
		t.Fatalf("CSV 解析失败（列数不一致？want %d）：%v", len(header), err)
	}
	if len(records) != 2 {
		t.Fatalf("记录数 = %d, want 2（表头 + 1 行数据）", len(records))
	}
	row := records[1]
	if row[0] != svc.LabelDatasetVersion {
		t.Fatalf("dataset_version = %q, want %q", row[0], svc.LabelDatasetVersion)
	}
	if row[3] != "false" || row[4] != "suspected" || row[5] != "no" {
		t.Fatalf("三个金标列错位：is_true=%q root_cause=%q rework=%q",
			row[3], row[4], row[5])
	}
	// fa_id 那格必须是空串（空单元格），不是 "0"。
	if row[14] != "" {
		t.Fatalf("fa_id 单元格 = %q, want 空（空 fa_id 的样本保留但不派生兜底）", row[14])
	}
	if row[24] != "摄像机离线" {
		t.Fatalf("title = %q, want 摄像机离线", row[24])
	}
}

// ---------------------------------------------------------------------------
// ⑦ 权限键零新增
// ---------------------------------------------------------------------------

func TestLabelRoutesAddNoPermissionKeys(t *testing.T) {
	// allObjActs 是封闭集合，四个 T-21 端点全部复用既有键。新增一个键会在
	// /permissions/me 里多出一个没有页面能加载的可见项（permissions_uc.go 的
	// 注释点明要避免）。
	for _, extra := range []string{
		"mechops:labels:list", "mechops:labels:write", "mechops:labels:export",
		"mechops:alerts:label", "mechops:alert_labels:list",
	} {
		if containsValue(biz.AllObjActs(), extra) {
			t.Fatalf("权限键清单里出现了 %q：T-21 的四个端点必须复用 orders:*/alerts:list", extra)
		}
	}
	// 四个端点用到的键必须已经在封闭集合里（否则 Allowed() 第一行就判 unknown）。
	for _, required := range []string{
		"mechops:orders:write", "mechops:orders:list", "mechops:alerts:list",
	} {
		if !containsValue(biz.AllObjActs(), required) {
			t.Fatalf("端点用了 %q 但它不在 allObjActs 里：所有请求都会被判 403", required)
		}
	}
	// 现场技师必须同时拿到"标注"与"关单"两个写权 —— 否则门禁造出死锁。
	// 用真实的 Allowed 求值（casbin 无策略 → 落到 roleFallback 那条桥）。
	fieldScope := biz.Scope{UserID: 1, Role: biz.RoleField, Domains: []string{"dom:1"}}
	scopeSvc := biz.New(biz.Options{})
	if !scopeSvc.Allowed(context.Background(), fieldScope, "mechops:orders:write") {
		t.Fatal("F 没有 orders:write：关单门禁与它的补偿动作必须在同一个权限域内")
	}
	// PRD-001 §2.4 M3：F 本轮拿到 alerts:list（「读本 FA」）。
	// T-21 当年的理由是"用 alerts 键会让 F 陷入死锁"—— 那个理由针对的是**标注
	// 写面**用 alerts:write，本轮的 alerts:list 只用于三个**读**面，且三个读面
	// 各补了行级谓词（§2.2.5），所以它既不造成死锁也不放开全域（读面已收窄）。
	if !scopeSvc.Allowed(context.Background(), fieldScope, "mechops:alerts:list") {
		t.Fatal("F 没有 alerts:list（§2.4 M3「读本 FA」）")
	}
	// 真正的死锁防线不变：标注写面仍然挂 orders 域键，F 有它们。
	if !scopeSvc.Allowed(context.Background(), fieldScope, "mechops:orders:write") ||
		!scopeSvc.Allowed(context.Background(), fieldScope, "mechops:orders:list") {
		t.Fatal("F 没有 orders 域键：标注写面与关单门禁会死锁")
	}
}

// ---------------------------------------------------------------------------
// 路由挂载位置
// ---------------------------------------------------------------------------

func TestLabelRoutesAreStaticBeforeWildcard(t *testing.T) {
	domain := biz.New(biz.Options{Labels: newRouteLabelRepo()})
	h := New(svc.New(domain, nil))
	r := chi.NewRouter()
	h.Register(r)

	paths := map[string]string{
		http.MethodGet:  "/v1/mechops/alerts/labels/rate",
		http.MethodPost: "/v1/mechops/alerts/{id}/label",
	}
	found := map[string]bool{}
	_ = chi.Walk(r, func(m, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if want, ok := paths[m]; ok && route == want {
			found[m] = true
		}
		return nil
	})
	for method := range paths {
		if !found[method] {
			t.Fatalf("%s %s 没有挂到 Register（PC 组）", method, paths[method])
		}
	}
	// /alerts/labels/export 与 /alerts/{id}/label 不冲突：段数与静态段位置都不同。
	if !strings.Contains(strings.Join(walkAll(r), "\n"), "GET /v1/mechops/alerts/labels/export") {
		t.Fatal("GET /alerts/labels/export 没挂上")
	}
}

func walkAll(r chi.Router) []string {
	var out []string
	_ = chi.Walk(r, func(m, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		out = append(out, m+" "+route)
		return nil
	})
	return out
}
