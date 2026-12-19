package mechops

// ---------------------------------------------------------------------------
// QA（Edward）独立验证 T-29 的 **HTTP 层**：真 SQLite + 真 store + 真 biz + 真 chi
// 路由（含 obj:act guard 与审计中间件）。
//
// 与工程师自带用例的差别：routes_order_dedupe_test.go / routes_symptom_order_test.go
// 用的是内存 fake 仓储，量的是 handler/DTO 的形状；本文件把整条装配链换成真实
// 实现，量的是"路由 → service → biz → SQL"串起来之后的载荷与落库结果。
//
// 覆盖：
//  ① `resolution` 的补写入路径：不带 → 409 resolution_required 且不落库；带 → 200
//     且 raw SQL 里的值就是传的那个；带 `force` 也不放宽；
//  ② 409 的 `assignee` **恰好两键 {id, team}**、无 `name`、未指派为 `null`（反向断言）；
//  ③ 其他端点的 errorBody **恰好只有** error + code；
//  ④ 症状转单：incident_id = 症状行 id、字段继承、判重生效、标注门禁不豁免、resolved 拒绝。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertstore "github.com/ongridio/ongrid/internal/manager/data/alert/store"
	store "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

const (
	qaHTTPFaID         = uint64(12)
	qaHTTPResID        = uint64(3101)
	qaHTTPIncID        = uint64(9001)
	qaHTTPSymID        = uint64(7001)
	qaHTTPSymResolved  = uint64(7002)
	qaHTTPResOtherID   = uint64(3102)
	qaHTTPResThirdID   = uint64(3103)
	qaHTTPFaultFamily  = "unreachable"
	qaHTTPCreateBody   = `{"incident_id":9001,"title":"QA 隧道 K12 照明回路失联","level_code":"P3"}`
	qaHTTPCreateBodyP1 = `{"incident_id":9001,"title":"QA 隧道 K12 照明回路失联","level_code":"P1"}`
)

// qaHTTPStack 是一套真库 HTTP 栈。
type qaHTTPStack struct {
	router        chi.Router
	db            *gorm.DB
	symFirstFired time.Time
}

func qaNewStack(t *testing.T) *qaHTTPStack {
	t.Helper()
	name := strings.NewReplacer("/", "_", " ", "_", "-", "_").Replace(t.Name())
	dsn := fmt.Sprintf("file:qahttp_%s?mode=memory&cache=shared", name)
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if err := store.Migrate(db, false); err != nil {
		t.Fatalf("mechops Migrate: %v", err)
	}
	if err := alertstore.Migrate(db); err != nil {
		t.Fatalf("alert Migrate: %v", err)
	}

	s := &qaHTTPStack{db: db, symFirstFired: time.Now().Add(-36 * time.Hour).Truncate(time.Second)}
	s.seed(t)

	repo := store.New(db)
	domain := biz.New(biz.Options{
		Resources: repo, Alerts: repo, Orders: repo, Labels: repo, Symptoms: repo,
	})
	h := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(&auditRowRecorder{}, nil)))
	router.Use(withLabelRole("admin"))
	h.Register(router)
	s.router = router
	return s
}

// seed 造：3 台设备 / 1 条告警（fa 12 + unreachable）/ 2 条症状（open + resolved）。
func (s *qaHTTPStack) seed(t *testing.T) {
	t.Helper()
	for _, r := range []struct {
		id   uint64
		code string
	}{{qaHTTPResID, "QA-CAM-1"}, {qaHTTPResOtherID, "QA-CAM-2"}, {qaHTTPResThirdID, "QA-CAM-3"}} {
		res := &mechops.Resource{
			ResourceCode: r.code, Name: r.code, ResourceType: "camera",
			SiteID: 1, SectionCode: "S01", SiteCode: "SITE-1", Dom: "dom:1", Enabled: true,
		}
		res.ID = r.id
		if err := s.db.Create(res).Error; err != nil {
			t.Fatalf("seed resource %d: %v", r.id, err)
		}
	}

	faID := qaHTTPFaID
	inc := &alertmodel.Incident{
		ID: qaHTTPIncID, Rule: "mechops_server_unreachable", RuleName: "server_unreachable",
		Scope: "mechops", ScopeType: "resource", Severity: "critical",
		Status: alertmodel.StatusOpen, Title: "QA 隧道 K12 照明回路失联",
		DedupeKey:  biz.DedupeKey("mechops_server_unreachable", qaHTTPIncID),
		LabelsJSON: fmt.Sprintf(`{"resource_id":"%d","mechops_level":"P2"}`, qaHTTPResID),
		EventCount: 3, FirstFiredAt: s.symFirstFired, LastFiredAt: s.symFirstFired,
		FaID: &faID, FaultFamily: qaHTTPFaultFamily,
	}
	if err := s.db.Create(inc).Error; err != nil {
		t.Fatalf("seed incident: %v", err)
	}
	s.seedScope(t, inc.ID, qaHTTPResID)

	s.seedSymptom(t, qaHTTPSymID, biz.SymptomStatusOpen)
	s.seedSymptom(t, qaHTTPSymResolved, biz.SymptomStatusResolved)
}

func (s *qaHTTPStack) seedScope(t *testing.T, incidentID, resourceID uint64) {
	t.Helper()
	row := &mechops.AlertScope{
		IncidentID: incidentID, Dom: "dom:1", SectionCode: "S01", SiteCode: "SITE-1",
		PrimaryResourceID: resourceID, ResourceType: "network_device",
		LevelCode: mechops.LevelP2, Priority: mechops.PriorityForLevel(mechops.LevelP2), Status: "open",
	}
	if err := s.db.Create(row).Error; err != nil {
		t.Fatalf("seed scope %d: %v", incidentID, err)
	}
}

func (s *qaHTTPStack) seedSymptom(t *testing.T, id uint64, status string) {
	t.Helper()
	faID := qaHTTPFaID
	row := &alertmodel.Incident{
		ID: id, Rule: "mechops_fa_symptom", RuleName: "fa_symptom",
		Scope: "mechops", ScopeType: biz.SymptomScopeTypeFA, Severity: "critical",
		Status: status, Title: "FA-12 · 通信中断（3 台设备）",
		DedupeKey:  biz.DedupeKey("mechops_fa_symptom", id),
		LabelsJSON: fmt.Sprintf(`{"resource_id":"%d","mechops_level":"P2"}`, qaHTTPResID),
		EventCount: 3, FirstFiredAt: s.symFirstFired, LastFiredAt: s.symFirstFired,
		FaID: &faID, FaultFamily: qaHTTPFaultFamily,
	}
	if err := s.db.Create(row).Error; err != nil {
		t.Fatalf("seed symptom %d: %v", id, err)
	}
	s.seedScope(t, id, qaHTTPResID)
	for i, resID := range []uint64{qaHTTPResID, qaHTTPResOtherID, qaHTTPResThirdID} {
		evID := id*1000 + uint64(i) + 1
		ev := &alertmodel.Incident{
			ID: evID, Rule: "mechops_server_unreachable", RuleName: "server_unreachable",
			Scope: "mechops", ScopeType: "resource", Severity: "critical",
			Status: alertmodel.StatusOpen, Title: "证据",
			DedupeKey:  biz.DedupeKey("mechops_server_unreachable", evID),
			LabelsJSON: fmt.Sprintf(`{"resource_id":"%d"}`, resID),
			EventCount: 1, FirstFiredAt: s.symFirstFired, LastFiredAt: s.symFirstFired,
			ParentID: &id,
		}
		if err := s.db.Create(ev).Error; err != nil {
			t.Fatalf("seed evidence %d: %v", evID, err)
		}
		s.seedScope(t, evID, resID)
	}
}

func (s *qaHTTPStack) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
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

// qaBody 是 errorBody 的测试侧视图（details / assignee 保留 raw，便于断言**键集合**）。
type qaErrorBody struct {
	Error   string                     `json:"error"`
	Code    string                     `json:"code"`
	Details map[string]json.RawMessage `json:"details"`
}

func qaDecodeErr(t *testing.T, rec *httptest.ResponseRecorder) qaErrorBody {
	t.Helper()
	var body qaErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v（body=%s）", err, rec.Body.String())
	}
	return body
}

func qaDecodeMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return out
}

// qaRawField 取一层的**原始字节**（未解码），用来区分 "null"、"缺键"、"{}" 三种
// 前端行为完全不同的载荷。缺键时直接失败。
func qaRawField(t *testing.T, raw []byte, key string) json.RawMessage {
	t.Helper()
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("decode object %s: %v", raw, err)
	}
	v, ok := fields[key]
	if !ok {
		t.Fatalf("载荷里没有 %q 键（原始对象=%s）", key, raw)
	}
	return v
}

// qaOrderRow 直接读库：断言列里真实的值。
type qaOrderRow struct {
	ID              uint64     `gorm:"column:id"`
	Status          string     `gorm:"column:status"`
	Resolution      string     `gorm:"column:resolution"`
	FaID            *uint64    `gorm:"column:fa_id"`
	FaultFamily     string     `gorm:"column:fault_family"`
	IncidentID      *uint64    `gorm:"column:incident_id"`
	FaultStartedAt  *time.Time `gorm:"column:fault_started_at"`
	PropsJSON       string     `gorm:"column:props_json"`
	PrimaryResID    uint64     `gorm:"column:primary_resource_id"`
	ResourceIDsJSON string     `gorm:"column:resource_ids_json"`
}

func (s *qaHTTPStack) rawOrder(t *testing.T, id uint64) qaOrderRow {
	t.Helper()
	var row qaOrderRow
	res := s.db.Raw(`SELECT id, status, resolution, fa_id, fault_family, incident_id,
		fault_started_at, props_json, primary_resource_id, resource_ids_json
		FROM mechops_work_orders WHERE id = ?`, id).Scan(&row)
	if res.Error != nil {
		t.Fatalf("raw order %d: %v", id, res.Error)
	}
	if res.RowsAffected == 0 {
		t.Fatalf("工单 %d 不在库里", id)
	}
	return row
}

func qaOrderID(t *testing.T, rec *httptest.ResponseRecorder) uint64 {
	t.Helper()
	var o mechops.WorkOrder
	if err := json.Unmarshal(rec.Body.Bytes(), &o); err != nil {
		t.Fatalf("decode order: %v（body=%s）", err, rec.Body.String())
	}
	if o.ID == 0 {
		t.Fatalf("建单响应没有 id：%s", rec.Body.String())
	}
	return o.ID
}

// advance 把工单推到 resolved（P3 单不触发复盘门禁）。
func (s *qaHTTPStack) advance(t *testing.T, id uint64) {
	t.Helper()
	for _, to := range []string{mechops.OrderAssigned, mechops.OrderProcessing, mechops.OrderResolved} {
		rec := s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/orders/%d/events", id),
			fmt.Sprintf(`{"to_status":%q}`, to))
		if rec.Code != http.StatusOK {
			t.Fatalf("推 %s status = %d（body=%s）", to, rec.Code, rec.Body.String())
		}
	}
}

func (s *qaHTTPStack) closeOrder(t *testing.T, id uint64, body string) *httptest.ResponseRecorder {
	t.Helper()
	return s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/orders/%d/events", id), body)
}

// ---------------------------------------------------------------------------
// ① `resolution` 的补写入路径
// ---------------------------------------------------------------------------

func TestQAHTTPResolutionGateAndPersist(t *testing.T) {
	s := qaNewStack(t)
	created := s.do(t, http.MethodPost, "/v1/mechops/orders", qaHTTPCreateBody)
	if created.Code != http.StatusOK {
		t.Fatalf("建单 status = %d（body=%s）", created.Code, created.Body.String())
	}
	id := qaOrderID(t, created)
	s.advance(t, id)

	// 不带 resolution → 409 resolution_required，details 给 blockers 全集。
	rec := s.closeOrder(t, id, `{"to_status":"closed","note":"关单"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("不带 resolution 关单 status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	body := qaDecodeErr(t, rec)
	if body.Code != "mechops.resolution_required" {
		t.Fatalf("code = %q, want mechops.resolution_required（拿到 mechops.conflict 说明 mapError 分支顺序反了）",
			body.Code)
	}
	var gate struct {
		Blockers []string `json:"blockers"`
		Primary  string   `json:"primary"`
	}
	if err := json.Unmarshal(body.Details["blockers"], &gate.Blockers); err != nil {
		t.Fatalf("decode blockers: %v", err)
	}
	if err := json.Unmarshal(body.Details["primary"], &gate.Primary); err != nil {
		t.Fatalf("decode primary: %v", err)
	}
	if gate.Primary != biz.CloseBlockerResolution {
		t.Fatalf("primary = %q, want %q", gate.Primary, biz.CloseBlockerResolution)
	}
	if len(gate.Blockers) != 2 || gate.Blockers[0] != biz.CloseBlockerResolution ||
		gate.Blockers[1] != biz.CloseBlockerLabel {
		t.Fatalf("blockers = %v, want [resolution_missing label_missing]", gate.Blockers)
	}
	// 被拒绝时**不落库**。
	if row := s.rawOrder(t, id); row.Status != mechops.OrderResolved || row.Resolution != "" {
		t.Fatalf("门禁拒绝后 status/resolution = %q/%q, want resolved/\"\"",
			row.Status, row.Resolution)
	}

	// 带 force 也不放宽关单门禁（force 只放宽判重）。
	rec = s.closeOrder(t, id, `{"to_status":"closed","force":true,"dedupe_bypass_reason":"换班交接留痕"}`)
	if rec.Code != http.StatusConflict || qaDecodeErr(t, rec).Code != "mechops.resolution_required" {
		t.Fatalf("带 force 的关单 status/code = %d/%q, want 409/mechops.resolution_required（body=%s）",
			rec.Code, qaDecodeErr(t, rec).Code, rec.Body.String())
	}
	if row := s.rawOrder(t, id); row.Status != mechops.OrderResolved {
		t.Fatalf("带 force 的关单竟然改了状态：%q", row.Status)
	}

	// 打三问 → 带 resolution 关单成功，且落库的值就是传的那个。
	if rec := s.do(t, http.MethodPost, "/v1/mechops/alerts/9001/label",
		`{"is_true":"true","root_cause_confirmed":"confirmed","rework":"no"}`); rec.Code != http.StatusOK {
		t.Fatalf("标注 status = %d（body=%s）", rec.Code, rec.Body.String())
	}
	const text = "已更换电源模块 A-12，三相电压恢复正常"
	rec = s.closeOrder(t, id, fmt.Sprintf(`{"to_status":"closed","resolution":%q,"note":"关单"}`, text))
	if rec.Code != http.StatusOK {
		t.Fatalf("带 resolution 关单 status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	row := s.rawOrder(t, id)
	if row.Resolution != text {
		t.Fatalf("raw resolution = %q, want %q", row.Resolution, text)
	}
	if row.Status != mechops.OrderClosed {
		t.Fatalf("raw status = %q, want closed", row.Status)
	}
}

// ---------------------------------------------------------------------------
// ② 409 里 assignee 恰好两键（反向断言）
// ---------------------------------------------------------------------------

func TestQAHTTPDuplicateAssigneeExactlyTwoKeys(t *testing.T) {
	s := qaNewStack(t)
	first := s.do(t, http.MethodPost, "/v1/mechops/orders", qaHTTPCreateBody)
	if first.Code != http.StatusOK {
		t.Fatalf("建单 status = %d（body=%s）", first.Code, first.Body.String())
	}
	id := qaOrderID(t, first)

	// 未指派 → assignee 必须是 **null**（键存在，值为 null）。
	rec := s.do(t, http.MethodPost, "/v1/mechops/orders", qaHTTPCreateBody)
	if rec.Code != http.StatusConflict {
		t.Fatalf("重复建单 status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	body := qaDecodeErr(t, rec)
	if body.Code != "mechops.order_duplicate" {
		t.Fatalf("code = %q, want mechops.order_duplicate", body.Code)
	}
	// details 的键集合：**恰好四个** —— 三个旧键 + r44 的 existing_orders。
	//
	// r44 / P2-11：`existing_orders` 是 `details` 的**唯一**新增键（前端要拿它
	// 渲染"共 N 张在途单，最新 10 张是这些"）。这条断言原来是"恰好 3 个"，现在
	// 改成 4：**反向断言的意义不变**（多出第五个键就会红），只是把已拍板的新键
	// 记进契约。
	detailKeys := make([]string, 0, len(body.Details))
	for k := range body.Details {
		detailKeys = append(detailKeys, k)
	}
	if len(detailKeys) != 4 {
		t.Fatalf("details 键 = %v, want 恰好 4 个（existing_order / related_count / "+
			"accept_force / existing_orders）", detailKeys)
	}
	for _, want := range []string{"existing_order", "related_count", "accept_force", "existing_orders"} {
		if _, ok := body.Details[want]; !ok {
			t.Fatalf("details 缺 %q（拿到 %v）", want, detailKeys)
		}
	}
	existing := qaDecodeMap(t, body.Details["existing_order"])
	// 本用例走的是既有 (fa_id, fault_family) 门禁：它不填 RelatedOrders，于是
	// existing_orders 退化成"就这一张"（是数组，不是 null、也不是空数组）。
	var related []map[string]any
	if err := json.Unmarshal(body.Details["existing_orders"], &related); err != nil {
		t.Fatalf("existing_orders 不是数组：%v（raw=%s）", err, body.Details["existing_orders"])
	}
	if len(related) != 1 {
		t.Fatalf("existing_orders 长度 = %d, want 1", len(related))
	}
	if related[0]["order_no"] != existing["order_no"] {
		t.Fatalf("existing_orders[0].order_no = %v, want %v（与 existing_order 同一张单）",
			related[0]["order_no"], existing["order_no"])
	}
	if len(existing) != 7 {
		t.Fatalf("existing_order 键 = %v, want 恰好 7 个（id/order_no/status/level_code/title/created_at/assignee）",
			existing)
	}
	for _, want := range []string{"id", "order_no", "status", "level_code", "title", "created_at", "assignee"} {
		if _, ok := existing[want]; !ok {
			t.Fatalf("existing_order 缺 %q（拿到 %v）", want, existing)
		}
	}
	if existing["assignee"] != nil {
		t.Fatalf("未指派时 assignee = %v, want null（不是缺键，也不是 {id:0,team:\"\"}）", existing["assignee"])
	}
	// 更强的断言：用**原始字节**分清 "null" / "缺键" / "{}" —— 前端把缺键读成
	// "后端这个版本没有这个字段"，把 null 读成"还没派人"，两者是两种行为。
	if raw := qaRawField(t, body.Details["existing_order"], "assignee"); string(raw) != "null" {
		t.Fatalf("未指派时原始 assignee = %s, want 字面量 null（缺键说明 omitempty 又回来了）", raw)
	}

	// 已指派 → assignee **恰好只有** {id, team}，不存在 name。
	if err := s.db.Model(&mechops.WorkOrder{}).Where("id = ?", id).
		UpdateColumns(map[string]any{"assignee_id": 7, "assignee_team": "机电一队",
			"status": mechops.OrderProcessing}).Error; err != nil {
		t.Fatalf("指派既有单: %v", err)
	}
	rec = s.do(t, http.MethodPost, "/v1/mechops/orders", qaHTTPCreateBody)
	if rec.Code != http.StatusConflict {
		t.Fatalf("重复建单 status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	body = qaDecodeErr(t, rec)
	existing = qaDecodeMap(t, body.Details["existing_order"])
	assignee, ok := existing["assignee"].(map[string]any)
	if !ok {
		t.Fatalf("assignee = %v, want 对象", existing["assignee"])
	}
	if len(assignee) != 2 {
		t.Fatalf("assignee 键 = %v, want 恰好 {id, team}", assignee)
	}
	if _, exists := assignee["name"]; exists {
		t.Fatalf("assignee 里出现了 name：%v（Q-5：本期不做姓名，T-32 代派后这个推断会显示派单人）", assignee)
	}
	if assignee["id"] != float64(7) || assignee["team"] != "机电一队" {
		t.Fatalf("assignee = %v, want {id:7, team:机电一队}", assignee)
	}
	if existing["status"] != mechops.OrderProcessing {
		t.Fatalf("existing_order.status = %v, want processing", existing["status"])
	}
}

// ---------------------------------------------------------------------------
// ③ 其他端点的 errorBody 恰好只有 error + code
// ---------------------------------------------------------------------------

func TestQAHTTPErrorBodyStaysTwoKeys(t *testing.T) {
	s := qaNewStack(t)
	cases := []struct {
		method, path string
		wantStatus   int
	}{
		{http.MethodGet, "/v1/mechops/orders/999999", http.StatusNotFound},
		{http.MethodGet, "/v1/mechops/orders?fa_id=abc", http.StatusBadRequest},
		{http.MethodGet, "/v1/mechops/orders?status=bogus", http.StatusBadRequest},
		{http.MethodPost, "/v1/mechops/orders", http.StatusBadRequest}, // 缺 incident_id
	}
	for _, c := range cases {
		rec := s.do(t, c.method, c.path, "")
		if rec.Code != c.wantStatus {
			t.Fatalf("%s %s → %d, want %d（body=%s）", c.method, c.path, rec.Code, c.wantStatus, rec.Body.String())
		}
		var raw map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decode %s: %v", c.path, err)
		}
		// PRD-001 §6.6 契约：错误体固定含 code / message / data（data 无补充时为 null）；
		// error 保留为 message 的兼容别名；details 只允许出现在有结构化补充的错误里。
		if len(raw) != 4 {
			t.Fatalf("%s 的 body 键 = %v, want {code,message,data,error}", c.path, raw)
		}
		if _, exists := raw["details"]; exists {
			t.Fatalf("%s 的 body 里出现了 details", c.path)
		}
		if v, exists := raw["data"]; !exists || v != nil {
			t.Fatalf("%s 的 data = %v (exists=%v), want null", c.path, v, exists)
		}
		if raw["message"] != raw["error"] {
			t.Fatalf("%s 的 message=%v 与 error=%v 不一致", c.path, raw["message"], raw["error"])
		}
	}
}

// ---------------------------------------------------------------------------
// ④ 症状转单
// ---------------------------------------------------------------------------

func TestQAHTTPSymptomOrderEndToEnd(t *testing.T) {
	s := qaNewStack(t)

	rec := s.do(t, http.MethodPost, "/v1/mechops/symptoms/7001/orders", `{"level_code":"P3"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("症状转单 status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	orderID := qaOrderID(t, rec)
	row := s.rawOrder(t, orderID)

	if row.IncidentID == nil || *row.IncidentID != qaHTTPSymID {
		t.Fatalf("incident_id = %v, want 7001（= 症状行 id）", row.IncidentID)
	}
	if row.FaID == nil || *row.FaID != qaHTTPFaID || row.FaultFamily != qaHTTPFaultFamily {
		t.Fatalf("判重键 = (%v, %q), want (%d, %q)", row.FaID, row.FaultFamily, qaHTTPFaID, qaHTTPFaultFamily)
	}
	if row.FaultStartedAt == nil || row.FaultStartedAt.Unix() != s.symFirstFired.Unix() {
		t.Fatalf("fault_started_at = %v, want %v（症状 first_fired_at）", row.FaultStartedAt, s.symFirstFired)
	}
	props := qaDecodeMap(t, []byte(row.PropsJSON))
	if props["fault_started_source"] != "symptom" {
		t.Fatalf("props.fault_started_source = %v, want symptom", props["fault_started_source"])
	}
	if props["source"] != biz.OrderSourceSymptom {
		t.Fatalf("props.source = %v, want %q", props["source"], biz.OrderSourceSymptom)
	}
	if row.PrimaryResID != qaHTTPResID {
		t.Fatalf("primary_resource_id = %d, want %d", row.PrimaryResID, qaHTTPResID)
	}

	// 这条单受 24h 判重约束：再转一次 → 409 order_duplicate。
	rec = s.do(t, http.MethodPost, "/v1/mechops/symptoms/7001/orders", `{"level_code":"P3"}`)
	if rec.Code != http.StatusConflict || qaDecodeErr(t, rec).Code != "mechops.order_duplicate" {
		t.Fatalf("同症状第二次转单 status/code = %d/%q, want 409/mechops.order_duplicate（body=%s）",
			rec.Code, qaDecodeErr(t, rec).Code, rec.Body.String())
	}

	// **不豁免标注门禁**：resolved→closed 带 resolution 但不给症状打三问 → label_required。
	s.advance(t, orderID)
	rec = s.closeOrder(t, orderID, `{"to_status":"closed","resolution":"已更换电源模块"}`)
	if rec.Code != http.StatusConflict || qaDecodeErr(t, rec).Code != "mechops.label_required" {
		t.Fatalf("症状单关单 status/code = %d/%q, want 409/mechops.label_required（body=%s）",
			rec.Code, qaDecodeErr(t, rec).Code, rec.Body.String())
	}
	// 打三问到**症状**上（incident_id = 症状 id），再关 → 200。
	if rec := s.do(t, http.MethodPost, "/v1/mechops/alerts/7001/label",
		`{"is_true":"true","root_cause_confirmed":"confirmed","rework":"no"}`); rec.Code != http.StatusOK {
		t.Fatalf("症状标注 status = %d（body=%s）", rec.Code, rec.Body.String())
	}
	rec = s.closeOrder(t, orderID, `{"to_status":"closed","resolution":"已更换电源模块"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("给症状打三问后关单 status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}

	// resolved 症状 → 409 conflict（Q-4）。
	rec = s.do(t, http.MethodPost, "/v1/mechops/symptoms/7002/orders", "")
	if rec.Code != http.StatusConflict || qaDecodeErr(t, rec).Code != "mechops.conflict" {
		t.Fatalf("resolved 症状转单 status/code = %d/%q, want 409/mechops.conflict（body=%s）",
			rec.Code, qaDecodeErr(t, rec).Code, rec.Body.String())
	}
	// 不是症状行（普通告警）→ 404。
	rec = s.do(t, http.MethodPost, "/v1/mechops/symptoms/9001/orders", "")
	if rec.Code != http.StatusNotFound || qaDecodeErr(t, rec).Code != "mechops.not_found" {
		t.Fatalf("普通告警当症状转单 status/code = %d/%q, want 404/mechops.not_found（body=%s）",
			rec.Code, qaDecodeErr(t, rec).Code, rec.Body.String())
	}
}

// TestQAHHTTPGateOrderOverHTTP 两种 blocker 的 HTTP 码：P1 单逐关推进，
// 第三关（复盘）不存在 —— 两道补齐即 200（FR-405：复盘是关闭后 24h 内的事）。
func TestQAHTTPGateOrderOverHTTP(t *testing.T) {
	s := qaNewStack(t)
	created := s.do(t, http.MethodPost, "/v1/mechops/orders", qaHTTPCreateBodyP1)
	if created.Code != http.StatusOK {
		t.Fatalf("建单 status = %d（body=%s）", created.Code, created.Body.String())
	}
	id := qaOrderID(t, created)
	s.advance(t, id)

	steps := []struct {
		body      string
		wantCode  string
		wantBlock []string
	}{
		{`{"to_status":"closed"}`, "mechops.resolution_required",
			[]string{biz.CloseBlockerResolution, biz.CloseBlockerLabel}},
		{`{"to_status":"closed","resolution":"已处置"}`, "mechops.label_required",
			[]string{biz.CloseBlockerLabel}},
	}
	for i, step := range steps {
		rec := s.closeOrder(t, id, step.body)
		body := qaDecodeErr(t, rec)
		if rec.Code != http.StatusConflict || body.Code != step.wantCode {
			t.Fatalf("step %d: status/code = %d/%q, want 409/%q（body=%s）",
				i, rec.Code, body.Code, step.wantCode, rec.Body.String())
		}
		var gate struct {
			Blockers []string `json:"blockers"`
			Primary  string   `json:"primary"`
		}
		if err := json.Unmarshal(body.Details["blockers"], &gate.Blockers); err != nil {
			t.Fatalf("decode blockers: %v", err)
		}
		if err := json.Unmarshal(body.Details["primary"], &gate.Primary); err != nil {
			t.Fatalf("decode primary: %v", err)
		}
		if strings.Join(gate.Blockers, ",") != strings.Join(step.wantBlock, ",") {
			t.Fatalf("step %d: blockers = %v, want %v（必须是全集）", i, gate.Blockers, step.wantBlock)
		}
		if gate.Primary != gate.Blockers[0] {
			t.Fatalf("step %d: primary = %q, want blockers[0] = %q", i, gate.Primary, gate.Blockers[0])
		}
	}

	// 打三问 → **200**：P1 未复盘可关单（复盘不再是第三道门禁）。
	// 这条是正向用例：把 review_missing 加回 checkCloseGates，它会立刻变成 409 红。
	if rec := s.do(t, http.MethodPost, "/v1/mechops/alerts/9001/label",
		`{"is_true":"true","root_cause_confirmed":"confirmed","rework":"no"}`); rec.Code != http.StatusOK {
		t.Fatalf("标注 status = %d（body=%s）", rec.Code, rec.Body.String())
	}
	rec := s.closeOrder(t, id, `{"to_status":"closed","resolution":"已处置"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("两道门禁都满足后关单 status = %d, want 200（body=%s）。"+
			"说明书 FR-405 是「关闭后 24h 内复盘」，关单前拦复盘会让这句验收不可实现",
			rec.Code, rec.Body.String())
	}
}

// 确保 context 包被使用（qaNewStack 里没有直接用 context 时会被 goimports 删掉）。
var _ = context.Background
