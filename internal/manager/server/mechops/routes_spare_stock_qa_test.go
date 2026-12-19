package mechops

// ---------------------------------------------------------------------------
// T-37 独立复验补测（QA 第二轮）：HTTP 边界上的四条
//
//	① 失败审计里必须**留着短缺明细**（五维之四的"含明细"，R-37-5 + R-C-2）；
//	② 成功审计恰好一条，且逐行带 qty_after（"谁领了什么、扣完还剩几个"）；
//	③ R-36-4「未换回不允许关单」在 HTTP 上是一个**带动作的 409**
//	   （`mechops.emergency_unreplaced` 必须排在 errs.ErrConflict 之前，
//	   否则前端只看到通用码、拿不到换回入口 —— 而它是唯一出口）；
//	④ 两个没被验过的 mapError 分支：`mechops.replenishment_closed` 与
//	   `mechops.location_site_conflict`（分支顺序写错就退化成通用码）。
//
// 另加两条新路由的冒烟：GET /replenishments/{id}（设计没列、实现者加了）与
// GET /stock-movements?unreplaced=true 的**现场技师可读性**（那是他的待办）。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// ① / ② 审计的两半
// ---------------------------------------------------------------------------

// TestIssueFailureAuditKeepsShortageDetail：失败审计不能只有一句"库存不足"。
//
// R-37-5 的五维里，审计是唯一"必须留下记录"的一维，用途是事后判断"是填错了
// 数量还是真的缺货"。所以 error_message 里要有**逐行**的"第几行、要几个、
// 剩几个、差几个"，payload 里要有用户**提交了什么**（否则连"他想领哪一件"
// 都要去翻请求日志）。
func TestIssueFailureAuditKeepsShortageDetail(t *testing.T) {
	s := newStockServerSuper(t, "mechops_field")
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "WO-1", Status: mechops.OrderProcessing,
		SectionCode: "S01", Dom: "dom:1", AssigneeID: uint64PtrForTest(4242),
	})
	s.stock.addLevel(7, 3, 1)

	rec := s.post(t, "/v1/mechops/orders/1/part-issues",
		`{"items":[{"spare_part_id":7,"location_id":3,"qty":5}],"note":"换整套电源"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 1 {
		t.Fatalf("审计行 = %d, want 1", len(s.audit.rows))
	}
	row := s.audit.rows[0]
	for _, want := range []string{"第 1 行", "要 5 个", "只剩 1 个", "差 4 个"} {
		if !strings.Contains(row.ErrorMessage, want) {
			t.Fatalf("审计 error_message 缺 %q：%s\n（这一列是事后区分「填错」与「真缺」"+
				"的唯一依据，只写「库存不足」等于没写）", want, row.ErrorMessage)
		}
	}
	var payload struct {
		OrderID uint64 `json:"order_id"`
		OK      bool   `json:"ok"`
		Note    string `json:"note"`
		Lines   []struct {
			SparePartID uint64 `json:"spare_part_id"`
			LocationID  uint64 `json:"location_id"`
			Qty         int    `json:"qty"`
		} `json:"lines"`
	}
	if err := json.Unmarshal([]byte(row.PayloadJSON), &payload); err != nil {
		t.Fatalf("审计 payload 解不出来：%v（payload=%s）", err, row.PayloadJSON)
	}
	if payload.OrderID != 1 || payload.OK || payload.Note != "换整套电源" {
		t.Fatalf("审计 payload = %+v, want 工单 1 / ok=false / 带整单备注", payload)
	}
	if len(payload.Lines) != 1 || payload.Lines[0].SparePartID != 7 ||
		payload.Lines[0].LocationID != 3 || payload.Lines[0].Qty != 5 {
		t.Fatalf("审计 payload.lines = %+v, want 用户提交的那一行（7 在 3 / 要 5）", payload.Lines)
	}
}

// TestIssueSuccessAuditRecordsQtyAfterPerLine：成功路径恰好一条审计，且
// payload.lines 是**实际扣减的每一行**（带 qty_after），不是请求体复印。
//
// 为什么不用请求体：旧单行形态把三个字段放在外面，复印请求体会让审计里
// `lines` 为空 —— 而"这张单领了什么、扣完还剩几个"正是审计要回答的。
func TestIssueSuccessAuditRecordsQtyAfterPerLine(t *testing.T) {
	s := newStockServerSuper(t, "mechops_field")
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "WO-1", Status: mechops.OrderProcessing,
		SectionCode: "S01", Dom: "dom:1", AssigneeID: uint64PtrForTest(4242),
	})
	s.stock.addLevel(7, 3, 5)

	rec := s.post(t, "/v1/mechops/orders/1/part-issues",
		`{"items":[{"spare_part_id":7,"location_id":3,"qty":2},{"spare_part_id":7,"location_id":3,"qty":1}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 1 {
		t.Fatalf("审计行 = %d, want 1（一次领用一条，不多不少）", len(s.audit.rows))
	}
	row := s.audit.rows[0]
	if row.Action != auditmodel.ActionMechopsPartIssue || row.Status != auditmodel.StatusSuccess {
		t.Fatalf("审计行 = %q/%q, want %s/success", row.Action, row.Status, auditmodel.ActionMechopsPartIssue)
	}
	if row.ResourceID != "1" {
		t.Fatalf("resource_id = %q, want 工单 id \"1\"", row.ResourceID)
	}
	var payload struct {
		Events int `json:"events"`
		Lines  []struct {
			LineNo   int `json:"line_no"`
			Qty      int `json:"qty"`
			QtyAfter int `json:"qty_after"`
		} `json:"lines"`
	}
	if err := json.Unmarshal([]byte(row.PayloadJSON), &payload); err != nil {
		t.Fatalf("审计 payload 解不出来：%v", err)
	}
	if payload.Events != 2 || len(payload.Lines) != 2 {
		t.Fatalf("审计 payload events=%d lines=%d, want 2/2", payload.Events, len(payload.Lines))
	}
	if payload.Lines[0].QtyAfter != 3 || payload.Lines[1].QtyAfter != 2 {
		t.Fatalf("审计里的 qty_after = %d/%d, want 3/2（顺序即请求序）",
			payload.Lines[0].QtyAfter, payload.Lines[1].QtyAfter)
	}
}

// ---------------------------------------------------------------------------
// ③ R-36-4：未换回 → 关单 409 且带换回入口
// ---------------------------------------------------------------------------

// TestCloseOrderBlockedByUnreplacedEmergencyIs409WithAction：R-36-4 的
// "未换回不允许关单"在 HTTP 上必须是**可行动的** 409：
//
//	code = mechops.emergency_unreplaced（不是通用 mechops.conflict）
//	details.lines 说明欠哪个件、几个、何时该还
//	details.actions 直接给出 replace-back 的路径（否则用户被永久锁死）
//
// 换回之后同一个请求不再报这一条（会落到其余三道关单门禁上）—— 这半边证明
// 门禁读的是**实时**的待换回集合，不是一次性快照。
func TestCloseOrderBlockedByUnreplacedEmergencyIs409WithAction(t *testing.T) {
	s := newStockServerSuper(t, "mechops_section")
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "WO-1", Status: mechops.OrderResolved,
		SectionCode: "S01", Dom: "dom:1", Resolution: "已更换电源",
	})
	s.stock.addLevel(7, 3, 5)
	due := time.Now().AddDate(0, 0, 3)
	if _, err := s.stock.IssueParts(context.Background(), biz.IssueWrite{
		OrderID: 1, OrderNo: "WO-1", OrderStatus: mechops.OrderResolved,
		Lines: []biz.IssueLine{{
			LineNo: 1, PartID: 7, LocationID: 3, Qty: 2,
			SubstituteForPartID: 9, ReplaceBackDueAt: &due,
		}},
	}); err != nil {
		t.Fatalf("seed emergency issue: %v", err)
	}

	rec := s.post(t, "/v1/mechops/orders/1/events", `{"to_status":"closed"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	code, details := decodeErr(t, rec)
	if code != "mechops.emergency_unreplaced" {
		t.Fatalf("code = %q, want mechops.emergency_unreplaced"+
			"（mapError 这条分支必须排在 errs.ErrConflict 之前，否则前端只能弹通用冲突）", code)
	}
	var body struct {
		Lines []struct {
			Qty   int    `json:"qty"`
			DueAt string `json:"replace_back_due_at"`
		} `json:"lines"`
		Actions []struct {
			Action string `json:"action"`
			Method string `json:"method"`
			Path   string `json:"path"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(details, &body); err != nil {
		t.Fatalf("details 解不出来：%v（details=%s）", err, string(details))
	}
	if len(body.Lines) != 1 || body.Lines[0].Qty != 2 || body.Lines[0].DueAt == "" {
		t.Fatalf("details.lines = %+v, want 1 条 / 2 个 / 带换回日期", body.Lines)
	}
	if len(body.Actions) != 1 || !strings.Contains(body.Actions[0].Path, "/replace-back") {
		t.Fatalf("details.actions = %+v, want 一条指向 /stock-movements/{id}/replace-back 的 POST"+
			"（这是唯一出口，不给路径等于把单永久锁死）", body.Actions)
	}

	// 登记换回 → 同一条请求不再报 emergency_unreplaced；其余三道门禁都满足时
	// 关单**真的成了**（200 + status=closed）—— 这半边证明门禁读的是实时状态，
	// 而不是"一旦拦过就永久拦"。
	mvID := s.stock.moves[0].ID
	if rec := s.post(t, fmt.Sprintf("/v1/mechops/stock-movements/%d/replace-back", mvID),
		`{"note":"已换回原型号"}`); rec.Code != http.StatusOK {
		t.Fatalf("replace-back → %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	again := s.post(t, "/v1/mechops/orders/1/events", `{"to_status":"closed"}`)
	if codeAfter, _ := decodeErr(t, again); codeAfter == "mechops.emergency_unreplaced" {
		t.Fatalf("换回之后仍在报 emergency_unreplaced（门禁读的不是实时状态）：body=%s", again.Body.String())
	}
	if again.Code != http.StatusOK {
		t.Fatalf("换回之后关单 → %d, want 200（其余门禁在夹具里都满足；body=%s）",
			again.Code, again.Body.String())
	}
	var closed struct {
		Order struct {
			Status string `json:"status"`
		} `json:"order"`
	}
	if err := json.Unmarshal(again.Body.Bytes(), &closed); err != nil {
		t.Fatalf("decode closed: %v", err)
	}
	if closed.Order.Status != mechops.OrderClosed {
		t.Fatalf("status = %q, want closed", closed.Order.Status)
	}
}

// ---------------------------------------------------------------------------
// ④ 两个没被验过的 mapError 分支
// ---------------------------------------------------------------------------

// TestReplenishmentClosedIs409WithCode：已关闭的补货单再接货 → 409
// `mechops.replenishment_closed`（不是通用 mechops.conflict）。
func TestReplenishmentClosedIs409WithCode(t *testing.T) {
	s := newStockServer(t, "mechops_section")
	level := s.stock.addLevel(7, 4, 0)
	level.MaxQty = 2
	s.stock.addLevel(7, 2, 10) // 中心库有货

	scan := s.post(t, fmt.Sprintf("/v1/mechops/stock-levels/%d/empty-scans", level.ID), ``)
	if scan.Code != http.StatusOK {
		t.Fatalf("scan → %d, want 200（body=%s）", scan.Code, scan.Body.String())
	}
	var first struct {
		ID uint64 `json:"id"`
	}
	if err := json.Unmarshal(scan.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode scan: %v", err)
	}
	if rec := s.post(t, fmt.Sprintf("/v1/mechops/replenishments/%d/receipts", first.ID),
		`{"qty":2}`); rec.Code != http.StatusOK {
		t.Fatalf("达标到货 → %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	rec := s.post(t, fmt.Sprintf("/v1/mechops/replenishments/%d/receipts", first.ID), `{"qty":1}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("已关闭的单再接货 → %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	if code, _ := decodeErr(t, rec); code != "mechops.replenishment_closed" {
		t.Fatalf("code = %q, want mechops.replenishment_closed", code)
	}
}

// TestLocationSiteConflictIs409WithCode：同一点位建第二个在用站级柜 → 409
// `mechops.location_site_conflict`（R-37-1）。
func TestLocationSiteConflictIs409WithCode(t *testing.T) {
	s := newStockServer(t, "mechops_section")
	body := `{"location_code":"LOC-S01-08","location_type":"station","section_code":"S01",` +
		`"name":"S01-08 站级柜","site_id":9}`
	if rec := s.post(t, "/v1/mechops/stock-locations", body); rec.Code != http.StatusCreated {
		t.Fatalf("第一个柜子 → %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
	rec := s.post(t, "/v1/mechops/stock-locations",
		`{"location_code":"LOC-S01-09","location_type":"station","section_code":"S01",`+
			`"name":"S01-09 站级柜","site_id":9}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("同点位第二个柜子 → %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	code, details := decodeErr(t, rec)
	if code != "mechops.location_site_conflict" {
		t.Fatalf("code = %q, want mechops.location_site_conflict", code)
	}
	if len(details) == 0 || !strings.Contains(string(details), "actions") {
		t.Fatalf("details = %s, want 带「改用既有柜子」的动作（R-C-3）", string(details))
	}
}

// ---------------------------------------------------------------------------
// 新增路由的冒烟：点查补货单 / 现场技师读自己的待换回清单
// ---------------------------------------------------------------------------

// TestGetReplenishmentByID：GET /replenishments/{id} 存在且 404 语义正确。
//
// 设计 §四 没列这条路由（实现者加的）：它是 POST receipts 之后刷新单条状态的
// 唯一读法 —— 列表接口要带 state 过滤才拿得到，而到货页只关心"这一条"。
func TestGetReplenishmentByID(t *testing.T) {
	s := newStockServer(t, "mechops_section")
	level := s.stock.addLevel(7, 4, 0)
	level.MaxQty = 3

	scan := s.post(t, fmt.Sprintf("/v1/mechops/stock-levels/%d/empty-scans", level.ID), ``)
	if scan.Code != http.StatusOK {
		t.Fatalf("scan → %d（body=%s）", scan.Code, scan.Body.String())
	}
	var created struct {
		ID       uint64 `json:"id"`
		ReplCode string `json:"repl_code"`
	}
	if err := json.Unmarshal(scan.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}

	rec := s.do(t, http.MethodGet, fmt.Sprintf("/v1/mechops/replenishments/%d", created.ID), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET 补货单 → %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var one struct {
		ID           uint64 `json:"id"`
		ReplCode     string `json:"repl_code"`
		RequestedQty int    `json:"requested_qty"`
		State        string `json:"state"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &one); err != nil {
		t.Fatalf("decode one: %v", err)
	}
	if one.ID != created.ID || one.ReplCode != created.ReplCode || one.RequestedQty != 3 ||
		one.State != mechops.ReplenishmentStateOpen {
		t.Fatalf("点查结果 = %+v, want id %d / 3 个 / open", one, created.ID)
	}
	if miss := s.do(t, http.MethodGet, "/v1/mechops/replenishments/999999", ""); miss.Code != http.StatusNotFound {
		t.Fatalf("不存在的补货单 → %d, want 404（body=%s）", miss.Code, miss.Body.String())
	}
}

// TestUnreplacedListIsReadableByField：现场技师（F）必须能读自己的"待换回"
// 清单 —— 那是 R-36-4 产生的待办，也是关单门禁告诉他"去登记换回"之后
// 他去找那一条流水的入口。F 只有 resources:list，没有 stock:write。
func TestUnreplacedListIsReadableByField(t *testing.T) {
	s := newStockServerSuper(t, "mechops_field")
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "WO-1", Status: mechops.OrderProcessing,
		SectionCode: "S01", Dom: "dom:1", AssigneeID: uint64PtrForTest(4242),
	})
	s.stock.addLevel(7, 3, 5)
	// 应急替代件（9）也要有货：夹具走真实形状，替代的是 9 而不是 7。
	s.stock.addLevel(9, 3, 5)
	due := time.Now().AddDate(0, 0, 3)
	if _, err := s.stock.IssueParts(context.Background(), biz.IssueWrite{
		OrderID: 1, OrderNo: "WO-1", OrderStatus: mechops.OrderProcessing,
		Lines: []biz.IssueLine{{
			// 真实形状：应急替代领用（有 substitute_for_part_id）才带换回日期。
			// "普通领用顺手塞一个日期"现在应当被 biz 拒掉，不该拿它当夹具。
			LineNo: 1, PartID: 9, LocationID: 3, Qty: 1,
			SubstituteForPartID: 7, ReplaceBackDueAt: &due,
		}},
	}); err != nil {
		t.Fatalf("seed issue: %v", err)
	}

	rec := s.do(t, http.MethodGet, "/v1/mechops/stock-movements?unreplaced=true", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("F 读待换回清单 → %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Total int `json:"total"`
		Items []struct {
			ID               uint64  `json:"id"`
			ReplaceBackDueAt *string `json:"replace_back_due_at"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Total != 1 || len(body.Items) != 1 || body.Items[0].ReplaceBackDueAt == nil {
		t.Fatalf("待换回清单 = total %d / %+v, want 1 条且带 replace_back_due_at", body.Total, body.Items)
	}
}

// TestEveryStockWriteLeavesOneAuditRow 是 R-C-2 的覆盖面验收：12 个库存写端点
// 折叠成 4 个动作（库位 / 水位 / 补货 / 重算），**每一个写端点都必须留一条**，
// 而且只能留一条。
//
// 既有用例只断言了"库位创建"与"重算"，水位与补货两族一个都没验 —— 而它们正是
// 会改数量的那一族（补货的出入库）。少写一条审计，事后就答不出"谁把这 5 个
// 调到站级柜去了"。
func TestEveryStockWriteLeavesOneAuditRow(t *testing.T) {
	cases := []struct {
		name   string
		act    string
		do     func(t *testing.T, s *stockServer)
		expect int
	}{
		{
			name: "POST /stock-locations", act: auditmodel.ActionMechopsStockLocationWrite,
			expect: http.StatusCreated,
			do: func(t *testing.T, s *stockServer) {
				rec := s.post(t, "/v1/mechops/stock-locations",
					`{"location_code":"LOC-S01-07","location_type":"station","section_code":"S01","name":"新柜"}`)
				if rec.Code != http.StatusCreated {
					t.Fatalf("status = %d（body=%s）", rec.Code, rec.Body.String())
				}
			},
		},
		{
			name: "PATCH /stock-locations/{id}", act: auditmodel.ActionMechopsStockLocationWrite,
			do: func(t *testing.T, s *stockServer) {
				rec := s.do(t, http.MethodPatch, "/v1/mechops/stock-locations/4", `{"name":"改名"}`)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d（body=%s）", rec.Code, rec.Body.String())
				}
			},
		},
		{
			name: "POST /stock-levels", act: auditmodel.ActionMechopsStockLevelWrite,
			expect: http.StatusCreated,
			do: func(t *testing.T, s *stockServer) {
				rec := s.post(t, "/v1/mechops/stock-levels",
					`{"part_id":7,"location_id":4,"min_qty":1,"max_qty":5}`)
				if rec.Code != http.StatusCreated {
					t.Fatalf("status = %d（body=%s）", rec.Code, rec.Body.String())
				}
			},
		},
		{
			name: "POST /stock-levels/{id}/empty-scans", act: auditmodel.ActionMechopsStockLevelWrite,
			do: func(t *testing.T, s *stockServer) {
				level := s.stock.addLevel(7, 4, 0)
				level.MaxQty = 2
				rec := s.post(t, fmt.Sprintf("/v1/mechops/stock-levels/%d/empty-scans", level.ID), ``)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d（body=%s）", rec.Code, rec.Body.String())
				}
			},
		},
		{
			name: "POST /replenishments（人工调拨）", act: auditmodel.ActionMechopsStockReplenish,
			do: func(t *testing.T, s *stockServer) {
				s.stock.addLevel(7, 2, 10)
				rec := s.post(t, "/v1/mechops/replenishments",
					`{"part_id":7,"to_location_id":4,"from_location_id":2,"qty":2}`)
				if rec.Code != http.StatusCreated {
					t.Fatalf("status = %d（body=%s）", rec.Code, rec.Body.String())
				}
			},
		},
		{
			name: "POST /replenishments/{id}/receipts", act: auditmodel.ActionMechopsStockReplenish,
			do: func(t *testing.T, s *stockServer) {
				// 直接造一条 open 单（不走扫码），这样审计行里只有"到货"这一条。
				s.stock.addLevel(7, 2, 10)
				s.stock.addLevel(7, 4, 0)
				openKey := mechops.ReplenishmentOpenKey
				s.stock.repls = append(s.stock.repls, &mechops.Replenishment{
					ID: 901, ReplCode: "RP-QA-1", PartID: 7, FromLocationID: 2, ToLocationID: 4,
					RequestedQty: 3, State: mechops.ReplenishmentStateOpen, OpenKey: &openKey,
					Source: mechops.ReplenishmentSourceKanbanScan, CreatedAt: time.Now(),
				})
				rec := s.post(t, "/v1/mechops/replenishments/901/receipts", `{"qty":1}`)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d（body=%s）", rec.Code, rec.Body.String())
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newStockServer(t, "mechops_section")
			c.do(t, s)
			if len(s.audit.rows) != 1 {
				t.Fatalf("审计行 = %d, want 1（R-C-2：每次写入留一条，不重不漏）", len(s.audit.rows))
			}
			if got := s.audit.rows[0].Action; got != c.act {
				t.Fatalf("action = %q, want %q", got, c.act)
			}
			if got := s.audit.rows[0].Status; got != auditmodel.StatusSuccess {
				t.Fatalf("status = %q, want success", got)
			}
			if s.audit.rows[0].ResourceID == "" {
				t.Fatal("resource_id 为空：审计无法定位到具体那一行")
			}
		})
	}
}

// TestReplaceBackAuditAnchorsOnOrderID：同一个动作 `mechops_part_issue` 的两条
// 审计必须落在**同一个锚点**上 —— 领用审计的 resource_id 是工单 id，那么换回
// 审计也必须是工单 id（流水 id 放 payload.movement_id）。否则"按工单查这张单
// 的备件动作"会漏掉换回那一半，而 R-C-2 要回答的正是"这张单都发生了什么"。
func TestReplaceBackAuditAnchorsOnOrderID(t *testing.T) {
	s := newStockServerSuper(t, "mechops_field")
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "WO-1", Status: mechops.OrderProcessing,
		SectionCode: "S01", Dom: "dom:1", AssigneeID: uint64PtrForTest(4242),
	})
	s.stock.addLevel(7, 3, 5)
	// 应急替代件（9）也要有货：夹具走真实形状，替代的是 9 而不是 7。
	s.stock.addLevel(9, 3, 5)
	due := time.Now().AddDate(0, 0, 3)
	// 走**真**领用路径，让流水带上 source_type=work_order / source_id=工单 1。
	if _, err := s.stock.IssueParts(context.Background(), biz.IssueWrite{
		OrderID: 1, OrderNo: "WO-1", OrderStatus: mechops.OrderProcessing,
		Lines: []biz.IssueLine{{
			// 真实形状：应急替代领用（有 substitute_for_part_id）才带换回日期。
			// "普通领用顺手塞一个日期"现在应当被 biz 拒掉，不该拿它当夹具。
			LineNo: 1, PartID: 9, LocationID: 3, Qty: 1,
			SubstituteForPartID: 7, ReplaceBackDueAt: &due,
		}},
	}); err != nil {
		t.Fatalf("seed issue: %v", err)
	}
	mvID := s.stock.moves[0].ID
	// 清掉领用审计，只看换回这一条。
	s.audit.rows = nil

	if rec := s.post(t, fmt.Sprintf("/v1/mechops/stock-movements/%d/replace-back", mvID),
		`{"note":"已换回原型号"}`); rec.Code != http.StatusOK {
		t.Fatalf("replace-back → %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 1 {
		t.Fatalf("审计行 = %d, want 1", len(s.audit.rows))
	}
	row := s.audit.rows[0]
	if row.ResourceID != "1" {
		t.Fatalf("resource_id = %q, want 工单 id \"1\"（与领用审计同锚点；"+
			"用流水 id 会让「按工单查备件动作」漏掉换回这一半）", row.ResourceID)
	}
	// 动作键是独立的 `mechops_part_replace_back`（语义更准，且不让 part_issue
	// 这一个键承载两种 resource_id 语义）；锚点仍是工单 id。
	if row.Action != auditmodel.ActionMechopsPartReplaceBack {
		t.Fatalf("action = %q, want %s",
			row.Action, auditmodel.ActionMechopsPartReplaceBack)
	}
	var payload struct {
		Verb       string `json:"verb"`
		MovementID uint64 `json:"movement_id"`
		SourceNo   string `json:"source_no"`
	}
	if err := json.Unmarshal([]byte(row.PayloadJSON), &payload); err != nil {
		t.Fatalf("payload 解不出来：%v（payload=%s）", err, row.PayloadJSON)
	}
	if payload.Verb != "replace_back" || payload.MovementID != mvID || payload.SourceNo != "WO-1" {
		t.Fatalf("payload = %+v, want verb=replace_back / movement_id=%d / source_no=WO-1",
			payload, mvID)
	}
}
