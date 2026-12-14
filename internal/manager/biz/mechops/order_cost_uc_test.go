package mechops

// ---------------------------------------------------------------------------
// T-30 成本派生与补录的单元验证（FR-406）
//
// 这一层钉的是**四个金额怎么算、NULL 与 0 怎么区分、费率缺失怎么拒绝**：
//
//	① 派生矩阵：全空 / 全有 / 缺一列 / 0 与 NULL 的区别 / 有工时没费率
//	② 四舍五入：`(minutes×rate + 30) / 60` 是全整数链路，逐例手算
//	③ blocker 的说法：有 part_issued 事件 → parts_cost_pending（不是 missing）
//	④ 补录门禁：缺费率 409（文案带确切 category/key/端点）、settings 读失败 500
//	⑤ 快照只冻结一次：第二次补录不再读 settings
//	⑥ 单均成本的两个口径与"分母为 0 → null"
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/setting"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

func i64(v int64) *int64 { return &v }

func i32(v int) *int { return &v }

// newCostService 是所有成本用例的基座：工单仓储 + 费率端口 + 级别目录。
func newCostService(t *testing.T) (*Service, *fakeOrderRepo, *fakeSettings, *fakeTypeRepo) {
	t.Helper()
	base := newS0Service(t)
	orders := newFakeOrderRepo()
	settings := newFakeSettings()
	base.svc.dep.Orders = orders
	base.svc.dep.Settings = settings
	return base.svc, orders, settings, base.types
}

// alertOrder 造一张"来源可考"的告警单（props 里有 fault_started_source）。
func alertOrder(id uint64, level string) *mechops.WorkOrder {
	return &mechops.WorkOrder{
		ID:          id,
		OrderNo:     "MO-" + level,
		Title:       "隧道照明离线",
		LevelCode:   level,
		Status:      mechops.OrderPending,
		Dom:         "dom-a",
		SectionCode: "SEC-1",
		PropsJSON:   `{"source":"alert","fault_started_source":"incident"}`,
		ReviewJSON:  "{}",
	}
}

// ---------------------------------------------------------------------------
// ① 派生矩阵
// ---------------------------------------------------------------------------

func TestDeriveOrderCostMatrix(t *testing.T) {
	cases := []struct {
		name            string
		order           *mechops.WorkOrder
		partIssued      bool
		wantKnown       int64
		wantTotal       *int64
		wantDone        bool
		wantBlock       []string
		wantRateMissing bool
	}{
		{
			name:      "四列全空 → 四个 blocker、已知 0、总成本 null",
			order:     &mechops.WorkOrder{},
			wantKnown: 0,
			wantTotal: nil,
			wantDone:  false,
			wantBlock: []string{
				CostBlockerLaborMinutes, CostBlockerPartsCost,
				CostBlockerContractorCost, CostBlockerDowntimeMinutes,
			},
		},
		{
			name: "四列全有 → 总成本 = 四列之和",
			order: &mechops.WorkOrder{
				LaborMinutes: i32(90), LaborRateCent: i64(12000),
				PartsCostCent: i64(5000), ContractorCostCent: i64(0),
				DowntimeMinutes: i32(120), DowntimeLossRateCent: i64(500),
			},
			// 人工 = (90*12000+30)/60 = 18000；备件 5000；外委 0；停机 120*500 = 60000
			wantKnown: 83000,
			wantTotal: i64(83000),
			wantDone:  true,
			wantBlock: []string{},
		},
		{
			name: "有工时没费率 → labor_rate_missing，人工金额为 null（不是 0）",
			order: &mechops.WorkOrder{
				LaborMinutes:  i32(60),
				PartsCostCent: i64(0), ContractorCostCent: i64(0),
				DowntimeMinutes: i32(0), DowntimeLossRateCent: i64(500),
			},
			wantKnown:       0,
			wantTotal:       nil,
			wantDone:        false,
			wantBlock:       []string{CostBlockerLaborRate},
			wantRateMissing: true,
		},
		{
			name: "显式 0 的备件/外委与 NULL 不同：0 参与 complete 判定",
			order: &mechops.WorkOrder{
				LaborMinutes: i32(0), LaborRateCent: i64(12000),
				PartsCostCent: i64(0), ContractorCostCent: i64(0),
				DowntimeMinutes: i32(0), DowntimeLossRateCent: i64(500),
			},
			wantKnown: 0,
			wantTotal: i64(0),
			wantDone:  true,
			wantBlock: []string{},
		},
		{
			name: "备件 NULL 且有领用事件 → parts_cost_pending",
			order: &mechops.WorkOrder{
				LaborMinutes: i32(0), LaborRateCent: i64(12000),
				ContractorCostCent: i64(0),
				DowntimeMinutes:    i32(0), DowntimeLossRateCent: i64(500),
			},
			partIssued: true,
			wantKnown:  0,
			wantTotal:  nil,
			wantDone:   false,
			wantBlock:  []string{CostBlockerPartsCostPending},
		},
		{
			name: "备件 NULL 且无领用事件 → parts_cost_missing",
			order: &mechops.WorkOrder{
				LaborMinutes: i32(0), LaborRateCent: i64(12000),
				ContractorCostCent: i64(0),
				DowntimeMinutes:    i32(0), DowntimeLossRateCent: i64(500),
			},
			wantKnown: 0,
			wantTotal: nil,
			wantDone:  false,
			wantBlock: []string{CostBlockerPartsCost},
		},
		{
			name: "停机有分钟没费率 → downtime_rate_missing",
			order: &mechops.WorkOrder{
				LaborMinutes: i32(0), LaborRateCent: i64(12000),
				PartsCostCent: i64(0), ContractorCostCent: i64(0),
				DowntimeMinutes: i32(30),
			},
			wantKnown:       0,
			wantTotal:       nil,
			wantDone:        false,
			wantBlock:       []string{CostBlockerDowntimeRate},
			wantRateMissing: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DeriveOrderCost(tc.order, tc.partIssued)
			if got.CostKnownCent != tc.wantKnown {
				t.Fatalf("cost_known_cent = %d, want %d", got.CostKnownCent, tc.wantKnown)
			}
			if (got.CostTotalCent == nil) != (tc.wantTotal == nil) {
				t.Fatalf("cost_total_cent = %v, want %v", got.CostTotalCent, tc.wantTotal)
			}
			if tc.wantTotal != nil && *got.CostTotalCent != *tc.wantTotal {
				t.Fatalf("cost_total_cent = %d, want %d", *got.CostTotalCent, *tc.wantTotal)
			}
			if got.CostComplete != tc.wantDone {
				t.Fatalf("cost_complete = %v, want %v (blockers %v)", got.CostComplete, tc.wantDone, got.Blockers)
			}
			if got.RateMissing != tc.wantRateMissing {
				t.Fatalf("rate_missing = %v, want %v", got.RateMissing, tc.wantRateMissing)
			}
			if len(got.Blockers) != len(tc.wantBlock) {
				t.Fatalf("blockers = %v, want %v", got.Blockers, tc.wantBlock)
			}
			for i, want := range tc.wantBlock {
				if got.Blockers[i] != want {
					t.Fatalf("blockers = %v, want %v", got.Blockers, tc.wantBlock)
				}
			}
			// blockers 永不为 nil：响应里必须是 `[]` 而不是缺键。
			if got.Blockers == nil {
				t.Fatal("blockers is nil; it must serialize as []")
			}
		})
	}
}

// TestLaborCostRoundsHalfUp 逐例手算 `(minutes×rate + 30) / 60`。
//
// 这个公式的价值是"全整数、可手算"：0.1 元与 0.9 元都必须得到同一个整数分
// 链路的结果，不能因为 float64 的累加顺序不同而变化。
func TestLaborCostRoundsHalfUp(t *testing.T) {
	cases := []struct {
		minutes int
		rate    int64
		want    int64
		note    string
	}{
		{90, 12000, 18000, "1.5 小时 × 120 元/时 = 180 元"},
		{1, 6000, 100, "1 分钟 × 100 元/时 = 1.667 元 → 1.67 元"},
		{5, 10, 1, "50/60 = 0.83 分 → 进位到 1 分（+30 的作用）"},
		{6, 10, 1, "60/60 = 1 分"},
		{0, 99999, 0, "0 分钟确实是 0 分"},
		{20160, 0, 0, "费率为 0 时是 0（配置了 0 就是 0，不是未配置）"},
	}
	for _, tc := range cases {
		if got := laborCostCent(tc.minutes, tc.rate); got != tc.want {
			t.Fatalf("laborCostCent(%d, %d) = %d, want %d（%s）", tc.minutes, tc.rate, got, tc.want, tc.note)
		}
	}
}

// ---------------------------------------------------------------------------
// ② 入参校验
// ---------------------------------------------------------------------------

func TestCostPatchValidation(t *testing.T) {
	if err := (CostPatch{}).Empty(); !err {
		t.Fatal("empty patch must report Empty")
	}
	if got := (CostPatch{PartsCostCent: i64(0)}).ChangedColumns(); len(got) != 1 || got[0] != "parts_cost_cent" {
		t.Fatalf("ChangedColumns = %v", got)
	}
	for _, tc := range []struct {
		name  string
		patch CostPatch
	}{
		{"negative minutes", CostPatch{LaborMinutes: i32(-1)}},
		{"minutes over max", CostPatch{LaborMinutes: i32(OrderLaborMinutesMax + 1)}},
		{"negative parts", CostPatch{PartsCostCent: i64(-1)}},
		{"parts over max", CostPatch{PartsCostCent: i64(OrderCostMaxCent + 1)}},
		{"contractor over max", CostPatch{ContractorCostCent: i64(OrderCostMaxCent + 1)}},
	} {
		if err := tc.patch.validate(); !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("%s: err = %v, want ErrInvalid", tc.name, err)
		}
	}
	if err := (CostPatch{LaborMinutes: i32(OrderLaborMinutesMax)}).validate(); err != nil {
		t.Fatalf("upper bound must be inclusive: %v", err)
	}
}

// ---------------------------------------------------------------------------
// ③ 补录门禁：409 / 500 / 快照只冻结一次
// ---------------------------------------------------------------------------

func TestUpdateOrderCostRejectsWhenRateMissing(t *testing.T) {
	svc, orders, settings, _ := newCostService(t)
	o := alertOrder(1, mechops.LevelP2)
	orders.orders[o.ID] = o
	// settings 里一个费率都没有 → found=false
	_ = settings

	_, err := svc.UpdateOrderCost(context.Background(), superScope(), o.ID, CostPatch{LaborMinutes: i32(90)})
	if err == nil {
		t.Fatal("writing cost without a configured rate must be rejected")
	}
	if !errors.Is(err, ErrCostRateMissing) {
		t.Fatalf("err = %v, want ErrCostRateMissing", err)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want it to also map onto errs.ErrConflict (409)", err)
	}
	var detailed interface{ ErrorDetail() any }
	if !errors.As(err, &detailed) {
		t.Fatalf("err = %v, want an ErrorDetail() carrier so the 409 body has details", err)
	}
	detail, ok := detailed.ErrorDetail().(CostRateDetail)
	if !ok {
		t.Fatalf("ErrorDetail() = %T, want CostRateDetail", detailed.ErrorDetail())
	}
	if detail.Category != setting.CategoryMechopsCost || detail.Key != setting.KeyMechopsLaborRateCentPerHour {
		t.Fatalf("detail = %+v, want mechops_cost/%s", detail, setting.KeyMechopsLaborRateCentPerHour)
	}
	// 文案必须能照着做：确切的 category/key、设置端点，以及**单位**。
	// 少写单位的后果很实在：运维会填成"元/小时"，差 100 倍且当场看不出来。
	for _, want := range []string{
		"mechops_cost/labor_rate_cent_per_hour",
		"PUT /v1/system-settings/mechops_cost/labor_rate_cent_per_hour",
		"分/小时",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error text %q is missing %q", err.Error(), want)
		}
	}
	if len(orders.costWrites) != 0 {
		t.Fatal("a rejected patch must not write any column")
	}
}

// TestCostRateErrorListsOnlyMissingKeys 钉住设计 §8.2 硬要求 4：
// **只输出实际缺失的那几行**（缺一个就一行，两个都缺就两行），不列已配好的键。
func TestCostRateErrorListsOnlyMissingKeys(t *testing.T) {
	ctx := context.Background()

	// ① 两个都缺 → 两行都在，各带单位。
	svc, orders, _, _ := newCostService(t)
	o := alertOrder(1, mechops.LevelP1)
	o.DowntimeMinutes = i32(60) // 有停机分钟 → 停机费率也要冻结
	orders.orders[o.ID] = o
	_, err := svc.UpdateOrderCost(ctx, superScope(), o.ID, CostPatch{LaborMinutes: i32(90)})
	if err == nil {
		t.Fatal("both rates missing must be rejected")
	}
	text := err.Error()
	for _, want := range []string{
		"mechops.cost_rate_missing: 成本费率未配置，无法计算成本。",
		"请先在系统设置中配置以下项后重试：",
		"PUT /v1/system-settings/mechops_cost/labor_rate_cent_per_hour",
		"（人工费率，单位：分/小时）",
		"PUT /v1/system-settings/mechops_cost/downtime_loss_cent_per_minute",
		"（停机损失费率，单位：分/分钟）",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("error text is missing %q:\n%s", want, text)
		}
	}

	// ② 只缺停机费率 → **人工那一行不许出现**（否则运维会以为要重填）。
	svc2, orders2, settings2, _ := newCostService(t)
	orders2.orders[o.ID] = alertOrder(2, mechops.LevelP1)
	orders2.orders[o.ID].DowntimeMinutes = i32(60)
	settings2.values["mechops_cost|labor_rate_cent_per_hour"] = "12000"
	_, err = svc2.UpdateOrderCost(ctx, superScope(), o.ID, CostPatch{LaborMinutes: i32(90)})
	if err == nil {
		t.Fatal("the missing downtime rate must be rejected")
	}
	text = err.Error()
	if strings.Contains(text, "labor_rate_cent_per_hour") {
		t.Fatalf("the already-configured labor key must NOT be listed:\n%s", text)
	}
	if !strings.Contains(text, "downtime_loss_cent_per_minute") ||
		!strings.Contains(text, "分/分钟") {
		t.Fatalf("the missing downtime key (with its unit) must be listed:\n%s", text)
	}
}

// TestUpdateOrderCostSettingsErrorIs500 钉住"查不了 ≠ 没配置"。
func TestUpdateOrderCostSettingsErrorIs500(t *testing.T) {
	svc, orders, settings, _ := newCostService(t)
	o := alertOrder(1, mechops.LevelP2)
	orders.orders[o.ID] = o
	settings.err = errors.New("db is down")

	_, err := svc.UpdateOrderCost(context.Background(), superScope(), o.ID, CostPatch{LaborMinutes: i32(90)})
	if err == nil {
		t.Fatal("a settings read failure must surface, not be swallowed")
	}
	if errors.Is(err, ErrCostRateMissing) {
		t.Fatalf("err = %v: a DB failure must NOT be reported as 'rate not configured'", err)
	}
	if !strings.Contains(err.Error(), "db is down") {
		t.Fatalf("err = %v, want the underlying failure preserved", err)
	}
}

// TestUpdateOrderCostFreezesRateOnce 是"快照 write-once"的 biz 侧断言。
//
// 第一次补录：读一次 settings、两列快照进写入意图。
// 第二次补录（费率已被运维改掉）：**两个快照字段必须是 nil**，也就是根本没
// 重新读配置 —— 老单的成本因此不会跟着新费率变。
func TestUpdateOrderCostFreezesRateOnce(t *testing.T) {
	svc, orders, settings, _ := newCostService(t)
	o := alertOrder(1, mechops.LevelP1)
	o.DowntimeMinutes = i32(120)
	orders.orders[o.ID] = o
	settings.setCostRates(12000, 500)

	if _, err := svc.UpdateOrderCost(context.Background(), superScope(), o.ID, CostPatch{LaborMinutes: i32(90)}); err != nil {
		t.Fatalf("first patch: %v", err)
	}
	if o.LaborRateCent == nil || *o.LaborRateCent != 12000 {
		t.Fatalf("labor_rate_cent = %v, want 12000 frozen", o.LaborRateCent)
	}
	if o.DowntimeLossRateCent == nil || *o.DowntimeLossRateCent != 500 {
		t.Fatalf("downtime_loss_rate_cent = %v, want 500 frozen", o.DowntimeLossRateCent)
	}

	// 运维把两个费率都翻倍。
	settings.setCostRates(24000, 1000)
	callsBefore := settings.calls
	if _, err := svc.UpdateOrderCost(context.Background(), superScope(), o.ID, CostPatch{PartsCostCent: i64(7000)}); err != nil {
		t.Fatalf("second patch: %v", err)
	}
	// 外委显式 0：四列全已知，才有"总成本"可断言。
	if _, err := svc.UpdateOrderCost(context.Background(), superScope(), o.ID, CostPatch{ContractorCostCent: i64(0)}); err != nil {
		t.Fatalf("third patch: %v", err)
	}
	if settings.calls != callsBefore {
		t.Fatalf("second patch re-read settings (%d → %d); the snapshot must be reused",
			callsBefore, settings.calls)
	}
	for i, w := range orders.costWrites[1:] {
		if w.LaborRateCent != nil || w.DowntimeLossRateCent != nil {
			t.Fatalf("write #%d carried rate snapshots (%+v); write-once is broken", i+2, w)
		}
	}

	detail, err := svc.GetOrder(context.Background(), superScope(), o.ID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	// 人工 = (90*12000+30)/60 = 18000；停机 = 120*500 = 60000；备件 7000。
	if detail.Cost == nil || detail.Cost.LaborCostCent == nil || *detail.Cost.LaborCostCent != 18000 {
		t.Fatalf("labor cost = %+v, want 18000 (old rate)", detail.Cost)
	}
	if detail.Cost.DowntimeLossCent == nil || *detail.Cost.DowntimeLossCent != 60000 {
		t.Fatalf("downtime loss = %+v, want 60000 (old rate)", detail.Cost)
	}
	if !detail.Cost.CostComplete || *detail.Cost.CostTotalCent != 85000 {
		t.Fatalf("total = %v (complete %v), want 85000", detail.Cost.CostTotalCent, detail.Cost.CostComplete)
	}
}

// TestUpdateOrderCostRejectsEmptyPatch 与越界值 → 400。
func TestUpdateOrderCostRejectsEmptyPatch(t *testing.T) {
	svc, orders, _, _ := newCostService(t)
	o := alertOrder(1, mechops.LevelP3)
	orders.orders[o.ID] = o
	if _, err := svc.UpdateOrderCost(context.Background(), superScope(), o.ID, CostPatch{}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("empty patch err = %v, want ErrInvalid", err)
	}
	if _, err := svc.UpdateOrderCost(context.Background(), superScope(), o.ID,
		CostPatch{LaborMinutes: i32(-5)}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("negative minutes err = %v, want ErrInvalid", err)
	}
}

// TestUpdateOrderCostRecordsNoteEvent 钉住留痕：每次补录一条 note 事件，
// payload.cost_patch 只记改动的列名。
func TestUpdateOrderCostRecordsNoteEvent(t *testing.T) {
	svc, orders, settings, _ := newCostService(t)
	o := alertOrder(1, mechops.LevelP3)
	orders.orders[o.ID] = o
	settings.setCostRates(12000, 500)

	if _, err := svc.UpdateOrderCost(context.Background(), superScope(), o.ID, CostPatch{LaborMinutes: i32(30)}); err != nil {
		t.Fatalf("patch: %v", err)
	}
	if len(orders.events) != 1 {
		t.Fatalf("events = %d, want 1", len(orders.events))
	}
	ev := orders.events[0]
	if ev.EventType != mechops.WOEventNote {
		t.Fatalf("event type = %q, want note", ev.EventType)
	}
	if !strings.Contains(ev.PayloadJSON, "labor_minutes") {
		t.Fatalf("payload = %s, want it to name the changed column", ev.PayloadJSON)
	}
	if ev.ActorID == nil || *ev.ActorID != superScope().UserID {
		t.Fatalf("actor = %v, want the caller", ev.ActorID)
	}
}

// TestUpdateOrderCostRowGateForField 是 T51-20 的另一半：成本补录是**写面**，
// 与 GET /cost（T51-09 的读面）同一条行级判据。
//
// T-51 之前 F 能给同中心任何人的单改工时 / 备件金额 / 外委金额 —— orders:write
// 他有、requireDomain 也过，缺的只是"这张单是不是我的"。
//
// 两个方向都要断言：只写"越界 403"很容易把"我名下的单也 403"一起实现出来，
// 那会让现场补录（自领 → 填工时）整条链死掉。
func TestUpdateOrderCostRowGateForField(t *testing.T) {
	svc, orders, settings, _ := newCostService(t)
	settings.setCostRates(12000, 500)

	mineAssignee := uint64(9001)
	mine := alertOrder(1, mechops.LevelP2)
	mine.AssigneeID = &mineAssignee
	orders.orders[mine.ID] = mine

	otherAssignee := uint64(9002)
	other := alertOrder(2, mechops.LevelP2)
	other.AssigneeID = &otherAssignee
	orders.orders[other.ID] = other

	// ① 别人名下的单 → 403 out_of_assignee，且一个列都没写。
	_, err := svc.UpdateOrderCost(context.Background(), fieldAs(mineAssignee), other.ID,
		CostPatch{LaborMinutes: i32(90)})
	if !errsIsForbidden(err) {
		t.Fatalf("F 改别人单的成本 err = %v, want 403", err)
	}
	var deny *DenyError
	if !errors.As(err, &deny) {
		t.Fatalf("err = %T，want *DenyError（行级越界必须带 deny_code 进审计）", err)
	}
	if deny.Code != DenyOutOfAssignee {
		t.Fatalf("deny_code = %q, want %q", deny.Code, DenyOutOfAssignee)
	}
	if deny.Business != ActionOrderCostWrite {
		t.Fatalf("business = %q, want %q（写面与 GET /cost 的读面各有一个动作名）", deny.Business, ActionOrderCostWrite)
	}
	if len(orders.costWrites) != 0 {
		t.Fatalf("越界请求写了 %d 次成本，want 0", len(orders.costWrites))
	}

	// ② 我名下的单 → 放行（现场自领后补录工时这条路不许被一起锁死）。
	if _, err := svc.UpdateOrderCost(context.Background(), fieldAs(mineAssignee), mine.ID,
		CostPatch{LaborMinutes: i32(90)}); err != nil {
		t.Fatalf("F 补录自己名下工单的成本 err = %v, want nil", err)
	}
	if len(orders.costWrites) != 1 {
		t.Fatalf("放行的请求写了 %d 次成本，want 1", len(orders.costWrites))
	}

	// ③ **off 档（回滚档）照样拦**：行级隔离没有档位开关。
	//
	// `ONGRID_MECHOPS_RBAC_V2` 切的是**键级**裁决（通配收口那件事）的路径；
	// T51-09..11 / T51-20 的行级守卫是所有档位共用的。这不是疏漏，是刻意的：
	// 越界写成本是一条真实的越权，而"回滚"的意思是"回到旧的键级判定"，不是
	// "把已知越权重新打开"。所以回滚手册里必须写清这一条（off ≠ 与今天逐字节
	// 一致的唯一一处）。
	mechopsperm.SetMode(mechopsperm.ModeOff)
	if _, err := svc.UpdateOrderCost(context.Background(), fieldAs(mineAssignee), other.ID,
		CostPatch{LaborMinutes: i32(90)}); !errsIsForbidden(err) {
		t.Fatalf("off 档下 F 改别人单的成本 err = %v, want 403（行级守卫不随档位关闭）", err)
	}
	mechopsperm.ResetModeCache()
}

// ---------------------------------------------------------------------------
// ④ 单均成本：两个口径 + 分母为 0 → null
// ---------------------------------------------------------------------------

func TestCostSummaryTwoAverages(t *testing.T) {
	svc, orders, settings, _ := newCostService(t)
	settings.setCostRates(6000, 100)
	closed := func(id uint64, level string, minute int, complete bool) *mechops.WorkOrder {
		o := alertOrder(id, level)
		o.Status = mechops.OrderClosed
		at := time.Now().Add(-time.Hour)
		o.ClosedAt = &at
		o.DowntimeMinutes = i32(minute)
		o.LaborMinutes = i32(60)
		o.LaborRateCent = i64(6000)
		o.DowntimeLossRateCent = i64(100)
		o.ContractorCostCent = i64(0)
		if complete {
			o.PartsCostCent = i64(0)
		}
		return o
	}
	// 两张可算（各 6000 + minute*100），一张待补录（备件未知），一张 cancelled。
	orders.orders[1] = closed(1, mechops.LevelP1, 60, true)  // 6000 + 6000 = 12000
	orders.orders[2] = closed(2, mechops.LevelP1, 120, true) // 6000 + 12000 = 18000
	orders.orders[3] = closed(3, mechops.LevelP2, 60, false) // 已知 12000，但不完整
	cancel := closed(4, mechops.LevelP3, 999, true)
	cancel.Status = mechops.OrderCancelled
	orders.orders[4] = cancel

	out, err := svc.CostSummary(context.Background(), superScope(), CostSummaryInput{})
	if err != nil {
		t.Fatalf("CostSummary: %v", err)
	}
	if !out.RateConfigured {
		t.Fatal("rate_configured = false, want true (both keys are set)")
	}
	ov := out.Overall
	if ov.OrdersTotal != 3 || ov.OrdersClosed != 3 {
		t.Fatalf("overall counts = %+v, want 3 non-cancelled closed orders", ov)
	}
	if ov.OrdersCostComplete != 2 || ov.OrdersCostPending != 1 {
		t.Fatalf("complete/pending = %d/%d, want 2/1", ov.OrdersCostComplete, ov.OrdersCostPending)
	}
	// 主口径：(12000+18000)/2 = 15000
	if ov.AvgCostCent == nil || *ov.AvgCostCent != 15000 {
		t.Fatalf("avg_cost_cent = %v, want 15000", ov.AvgCostCent)
	}
	// 下界：(12000+18000+12000)/3 = 14000
	if ov.AvgCostLowerBoundCent == nil || *ov.AvgCostLowerBoundCent != 14000 {
		t.Fatalf("avg_cost_lower_bound_cent = %v, want 14000", ov.AvgCostLowerBoundCent)
	}
	// cancelled 的 999 分钟一分钟都不该进来。
	if ov.DowntimeCent != 24000 {
		t.Fatalf("downtime_cent = %d, want 24000 (60+120+60 minutes × 100)", ov.DowntimeCent)
	}
	// by_level 恒为 P1..P4（缺席的级别给一行全零 + null 平均值）。
	if len(out.ByLevel) != 4 {
		t.Fatalf("by_level = %d rows, want 4 (P1..P4)", len(out.ByLevel))
	}
	if out.ByLevel[0].Scope != mechops.LevelP1 || out.ByLevel[3].Scope != mechops.LevelP4 {
		t.Fatalf("by_level scopes = %v", out.ByLevel)
	}
	if out.ByLevel[3].AvgCostCent != nil {
		t.Fatal("P4 has no orders: avg must be null, not 0")
	}
}

// TestCostSummaryEmptyWindowReturnsNullAverages 钉住"分母为 0 → null 而不是 0"。
func TestCostSummaryEmptyWindowReturnsNullAverages(t *testing.T) {
	svc, _, settings, _ := newCostService(t)
	settings.setCostRates(6000, 100)
	out, err := svc.CostSummary(context.Background(), superScope(), CostSummaryInput{})
	if err != nil {
		t.Fatalf("CostSummary: %v", err)
	}
	if out.Overall.AvgCostCent != nil || out.Overall.AvgCostLowerBoundCent != nil {
		t.Fatalf("empty window averages = %v / %v, want both null",
			out.Overall.AvgCostCent, out.Overall.AvgCostLowerBoundCent)
	}
	if out.Overall.OrdersTotal != 0 {
		t.Fatalf("orders_total = %d, want 0", out.Overall.OrdersTotal)
	}
}

// TestCostSummaryRejectsBadWindow 两端的边界。
func TestCostSummaryRejectsBadWindow(t *testing.T) {
	svc, _, settings, _ := newCostService(t)
	settings.setCostRates(6000, 100)
	now := time.Now()
	if _, err := svc.CostSummary(context.Background(), superScope(),
		CostSummaryInput{From: &now, To: &now}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("from == to err = %v, want ErrInvalid", err)
	}
	old := now.AddDate(0, 0, -400)
	if _, err := svc.CostSummary(context.Background(), superScope(),
		CostSummaryInput{From: &old, To: &now}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("400-day window err = %v, want ErrInvalid", err)
	}
}
