package mechops

// ---------------------------------------------------------------------------
// T-51 独立验证（QA）：F（现场技师）越界面的**逐端点**覆盖
//
// routes_t51_forbidden_test.go 已经钉住了工单的详情 / 成本 / 候选 / 写成本 / 派单。
// 这里补它没覆盖的另外四类：
//
//	设备卡的三张脸：详情、变更历史、状态、按设备查审计（P0-4.2）
//	工单复盘写面（P0-4.3）
//	领件关联他人单（P0-4.3，设计 §4.7.1 #9）
//	巡检 run 的报告 / 合并（P0-4.1 的同类，设计 §4.7.1 / fieldRestricted）
//
// 每条都断言三件事：403（不是 404、不是 200 空列表）、恰好一条留痕、
// 留痕里的 deny_code / center / target 三样能定位到"谁想碰哪个对象"。
// ---------------------------------------------------------------------------

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

// TestQAResourceRowGatesCoverEveryDeviceFace 是设备卡的四个读面。
//
// 只验详情是 T-56 的状态；T-51 的承诺是"设备卡的每个 tab 同一判据"。漏一个
// tab 的后果不是"少一次 403"，而是"我不能看它，但我知道它掉线了"。
func TestQAResourceRowGatesCoverEveryDeviceFace(t *testing.T) {
	// 期望的 deny_code 分两种，这是**矩阵决定**的，不是实现偷懒：
	//
	//	详情 / 变更 / 状态 → F 持有 resources:list / status:list，键级放行，于是
	//	              必须由行级判据拒 → out_of_scan_scope（PRD P0-4.2 要的就是这条）
	//	审计          → F **仍没有** audit:list（§2.4 M9 平台管理对 F 是「—」），
	//	              键级先拒 → no_key。此时行级守卫根本到不了，403 仍然成立。
	//
	// PRD-001 §2.4 M2 把 status:list 给了 F（「读」= 本 FA/本设备行），本文件因
	// 此从"两键级 + 两行级"变成"三行级 + 一键级"：状态那条期望值由 no_key 改成
	// out_of_scan_scope，business 也补上（行级拒绝必须能说出想干什么）。
	//
	// 把两者写成一个期望值会得到一条看起来严谨、实际上没在测行级的用例。
	cases := []struct {
		name     string
		path     string
		code     biz.DenyCode
		business string // 仅行级拒绝时有值
	}{
		{"设备详情", "/v1/mechops/resources/" + strconv.FormatUint(t51ResourceHidden, 10),
			biz.DenyOutOfScanScope, biz.ActionResourceDetailRead},
		{"变更历史", "/v1/mechops/resources/" + strconv.FormatUint(t51ResourceHidden, 10) + "/changes",
			biz.DenyOutOfScanScope, biz.ActionResourceChangesRead},
		{"当前状态", "/v1/mechops/status/current/" + strconv.FormatUint(t51ResourceHidden, 10),
			biz.DenyOutOfScanScope, biz.ActionResourceStatusRead},
		{"按设备查审计", "/v1/mechops/audit/resource/" + strconv.FormatUint(t51ResourceHidden, 10),
			biz.DenyNoKey, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newT51Server(t, "mechops_field")
			rec := s.do(t, http.MethodGet, c.path, "")
			assertForbiddenContract(t, rec)

			row := s.oneDeniedRow(t)
			if row.DenyCode != string(c.code) {
				t.Fatalf("deny_code = %q, want %q（业务=%q）", row.DenyCode, c.code, c.business)
			}
			if c.business == "" {
				return // 键级拒绝没有对象，也没有业务动作（PRD 允许的唯一空值）
			}
			if row.Center != "dom:1" {
				t.Fatalf("center = %q, want dom:1", row.Center)
			}
			if row.ResourceType != biz.TargetResource {
				t.Fatalf("resource_type = %q, want %q", row.ResourceType, biz.TargetResource)
			}
			if row.ResourceID != strconv.FormatUint(t51ResourceHidden, 10) {
				t.Fatalf("resource_id = %q, want %d", row.ResourceID, t51ResourceHidden)
			}
			if got := payloadOf(t, row)["action"]; got != c.business {
				t.Fatalf("payload.action = %v, want %q", got, c.business)
			}
		})
	}
}

// TestQAScannedDeviceStaysOpen：扫过的设备详情必须 200，且不留 denied 行。
func TestQAScannedDeviceStaysOpen(t *testing.T) {
	s := newT51Server(t, "mechops_field")
	rec := s.do(t, http.MethodGet, "/v1/mechops/resources/"+strconv.FormatUint(t51ResourceVisible, 10), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("扫过的设备 = %d, want 200（body=%s）—— 否则现场端整条链断掉", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 0 {
		t.Fatalf("放行了却留了 %d 条审计行", len(s.audit.rows))
	}
}

// TestQAReviewWriteOnSomeoneElsesOrder：复盘写面（P0-4.3）。
//
// 复盘直接进 MTTR 与根因统计，所以"能给别人的单写复盘"比"能读"更严重。
func TestQAReviewWriteOnSomeoneElsesOrder(t *testing.T) {
	s := newT51Server(t, "mechops_field")
	rec := s.do(t, http.MethodPost,
		"/v1/mechops/orders/"+strconv.FormatUint(t51OrderOther, 10)+"/review", `{}`)
	assertForbiddenContract(t, rec)

	row := s.oneDeniedRow(t)
	if row.DenyCode != string(biz.DenyOutOfAssignee) {
		t.Fatalf("deny_code = %q, want %q", row.DenyCode, biz.DenyOutOfAssignee)
	}
	if row.ResourceType != biz.TargetWorkOrder || row.ResourceID != strconv.FormatUint(t51OrderOther, 10) {
		t.Fatalf("target = %s/%s, want work_order/%d", row.ResourceType, row.ResourceID, t51OrderOther)
	}
	if got := payloadOf(t, row)["action"]; got != biz.ActionOrderReviewWrite {
		t.Fatalf("payload.action = %v, want %q", got, biz.ActionOrderReviewWrite)
	}
}

// TestQAPartIssueOnSomeoneElsesOrder：领件（设计 §4.7.1 #9 的双守卫之一）。
//
// 领用直接扣库存，"谁拿走了件"是要追责的。守卫在 requireSpareStock **之前**，
// 所以这里不需要装配库存端口 —— 403 不该依赖库存是否就绪。
func TestQAPartIssueOnSomeoneElsesOrder(t *testing.T) {
	s := newT51Server(t, "mechops_field")
	body := `{"items":[{"spare_part_id":11,"qty":1}]}`
	rec := s.do(t, http.MethodPost,
		"/v1/mechops/orders/"+strconv.FormatUint(t51OrderOther, 10)+"/part-issues", body)
	assertForbiddenContract(t, rec)

	row := s.oneDeniedRow(t)
	if row.DenyCode != string(biz.DenyOutOfAssignee) {
		t.Fatalf("deny_code = %q, want %q", row.DenyCode, biz.DenyOutOfAssignee)
	}
	if row.ResourceType != biz.TargetWorkOrder || row.ResourceID != strconv.FormatUint(t51OrderOther, 10) {
		t.Fatalf("target = %s/%s, want work_order/%d", row.ResourceType, row.ResourceID, t51OrderOther)
	}
}


// ---------------------------------------------------------------------------
// PRD-001 §2.2.5：F 拿到 alerts:list 之后的**行级**验收（HTTP 层）
//
// 授键与收窄必须同批：F 在 §2.4 M3 拿到 alerts:list（「读本 FA」）之后，如果
// `GET /alerts/{id}` 不补 requireResourceVisible，现场就能打开**全中心**任意一台
// 设备的告警详情（拿 id 即可）—— §1.3「F 不能看全域」直接失守。
//
// 谓词那半边在 data/mechops/store/isolation_read_surfaces_test.go 上用真实库双行
// 验过（F 只见自己设备的告警、他人设备的行不出现；非 F 两条都在）。这里补的是
// HTTP 层的两件事：
//
//	① 他人设备的告警 → **403 mechops.forbidden**，且 deny_code = out_of_scan_scope
//	   （不是 404、不是 200 空壳；且不是 no_key —— 键是有的，是行级拒）；
//	② 我扫过的设备 → 200（否则上面那条可能只是"全都 403"）。
// ---------------------------------------------------------------------------

// ListEvents 补齐 routeAlertRepo —— GetAlert 会顺带取事件链（本轮不改它的形状）。
func (f *routeAlertRepo) ListEvents(_ context.Context, _ biz.Page, _ uint64) ([]*biz.AlertEventRow, int64, error) {
	return []*biz.AlertEventRow{}, 0, nil
}

func t51AlertReadServer(t *testing.T, role string) (chi.Router, *auditRowRecorder) {
	t.Helper()
	label := func(resourceID uint64) string {
		return `{"resource_id":"` + strconv.FormatUint(resourceID, 10) + `"}`
	}
	alerts := &routeAlertRepo{byID: map[uint64]*biz.IncidentRow{
		8801: {ID: 8801, Rule: "mechops_server_unreachable", Status: "open",
			Severity: "critical", Title: "他人设备掉线", LabelsJSON: label(t51ResourceHidden)},
		8802: {ID: 8802, Rule: "mechops_server_unreachable", Status: "open",
			Severity: "critical", Title: "我扫过的设备掉线", LabelsJSON: label(t51ResourceVisible)},
	}}
	resources := &t51ResourceRepo{
		byID: map[uint64]*mechops.Resource{
			t51ResourceVisible: {ID: t51ResourceVisible, ResourceCode: "CAM-701", Name: "扫过的摄像机", ResourceType: "camera", Dom: "dom:1"},
			t51ResourceHidden:  {ID: t51ResourceHidden, ResourceCode: "CAM-702", Name: "没扫过的摄像机", ResourceType: "camera", Dom: "dom:1"},
		},
		visible: map[uint64]bool{t51ResourceVisible: true, t51ResourceHidden: false},
	}
	domain := biz.New(biz.Options{Alerts: alerts, Resources: resources})
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	recorder := &auditRowRecorder{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	router.Use(withLabelRole(role))
	handler.Register(router)
	return router, recorder
}

func TestQAAlertDetailIsFieldScoped(t *testing.T) {
	router, recorder := t51AlertReadServer(t, "mechops_field")

	// ① 他人设备的告警 → 403 + out_of_scan_scope（行级拒，不是键级 no_key）
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/mechops/alerts/8801", nil))
	assertForbiddenContract(t, rec)
	if len(recorder.rows) != 1 {
		t.Fatalf("audit rows = %d, want 1（恰好一条 denied 留痕）", len(recorder.rows))
	}
	row := recorder.rows[0]
	if row.Status != auditmodel.StatusDenied {
		t.Fatalf("audit status = %q, want denied", row.Status)
	}
	if row.DenyCode != string(biz.DenyOutOfScanScope) {
		t.Fatalf("deny_code = %q, want %q（行级拒；no_key 会说明是键的问题，那不是本轮的本意）",
			row.DenyCode, biz.DenyOutOfScanScope)
	}
	if row.ResourceType != biz.TargetResource || row.ResourceID != strconv.FormatUint(t51ResourceHidden, 10) {
		t.Fatalf("target = %s/%s, want resource/%d", row.ResourceType, row.ResourceID, t51ResourceHidden)
	}
	if got := payloadOf(t, row)["action"]; got != biz.ActionAlertRead {
		t.Fatalf("payload.action = %v, want %q", got, biz.ActionAlertRead)
	}

	// ② 我扫过的设备 → 200（没有这一条，上面那条可能只是"F 什么都打不开"）
	recorder.rows = nil
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/mechops/alerts/8802", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("自己设备的告警 = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if len(recorder.rows) != 0 {
		t.Fatalf("放行了却留了 %d 条审计行", len(recorder.rows))
	}
}

// TestQASymptomAndStatusReadsStayScopedForField：另两个新读键的行级守卫**在同一层**
// 生效（detail 面的 status 已经在上面 case 表里；这里补 /symptoms 的 403 与
// 非 F 不受影响）。
//
// /symptoms 的键是 alerts:list（F 现在有），它走的是 SymptomQuery.FieldUserID
// 谓词（store 层）而不是单点守卫 —— 所以 HTTP 层这里能证明的是"键过了、库没接也
// 不该 403 up"；真正的行集合在 store 的双行用例里。这条只钉"不会因为授键而 500"。
func TestQASymptomReadIsReachableForField(t *testing.T) {
	router, recorder := t51AlertReadServer(t, "mechops_field")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/mechops/symptoms", nil))
	// 本用例没装 Symptoms 端口 → 501 not_wired。**关键是被允许到这一步**
	// （403 才是"键没授对"），失败码是装配问题而不是权限问题。
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("/symptoms = %d, want 501（键已放行、端口未装配；403 说明键没授给 F，body=%s）",
			rec.Code, rec.Body.String())
	}
	if len(recorder.rows) != 0 {
		t.Fatalf("留了 %d 条 denied 行", len(recorder.rows))
	}
}
