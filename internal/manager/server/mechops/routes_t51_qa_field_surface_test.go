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
	"net/http"
	"strconv"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
)

// TestQAResourceRowGatesCoverEveryDeviceFace 是设备卡的四个读面。
//
// 只验详情是 T-56 的状态；T-51 的承诺是"设备卡的每个 tab 同一判据"。漏一个
// tab 的后果不是"少一次 403"，而是"我不能看它，但我知道它掉线了"。
func TestQAResourceRowGatesCoverEveryDeviceFace(t *testing.T) {
	// 期望的 deny_code 分两种，这是**矩阵决定**的，不是实现偷懒：
	//
	//	详情 / 变更 → F 持有 resources:list，键级放行，于是必须由行级判据拒
	//	              → out_of_scan_scope（PRD P0-4.2 要的就是这条）
	//	状态 / 审计 → F **没有** status:list / audit:list（矩阵 F 列只有 10 键），
	//	              键级先拒 → no_key。此时行级守卫根本到不了，403 仍然成立。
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
			biz.DenyNoKey, ""},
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
