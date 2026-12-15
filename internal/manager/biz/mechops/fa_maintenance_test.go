package mechops

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// FR-105「检修不背锅」：maintenance override 的推断（验收缺陷 D-03）
//
// 改之前 evaluateOneFA 构造 FAStateEvalInput 时从来不传 Maintenance，于是生产上
// 功能体的状态永远不会是 maintenance —— 可用率的 maintenance 剔除分支永不触发。
// 这组用例把"有计划工单覆盖全部必需件 → maintenance"这句话逐条钉住：
//
//	① 覆盖全部必需件 + 进行中 + 检修类  → maintenance
//	② 只覆盖一半必需件                  → 不算（功能体还在做服务）
//	③ 工单已关（closed）/ 只是 pending   → 不算（检修窗口没开始或已结束）
//	④ 普通抢修单（没有 work_type 标记）  → 不算
//	⑤ 没有装配工单端口                  → 不算（不推断 ≠ 故障）
// ---------------------------------------------------------------------------

// fakeMaintenanceOrders 只实现 ListOrders（其余方法走 embedded nil → 漏实现会 panic）。
type fakeMaintenanceOrders struct {
	OrderRepo
	orders []*mechops.WorkOrder
	calls  int
	// lastQuery 留存最后一次下推的查询，用于断言"按必需件下推"。
	lastQuery ListOrdersQuery
}

func (f *fakeMaintenanceOrders) ListOrders(_ context.Context, q ListOrdersQuery) ([]*mechops.WorkOrder, int64, error) {
	f.calls++
	f.lastQuery = q
	out := make([]*mechops.WorkOrder, 0, len(f.orders))
	for _, o := range f.orders {
		if o == nil {
			continue
		}
		if len(q.PrimaryResourceIDs) > 0 {
			hit := false
			for _, id := range q.PrimaryResourceIDs {
				if o.PrimaryResourceID == id {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		out = append(out, o)
	}
	return out, int64(len(out)), nil
}

func newMaintenanceService(feed *fakeFeed, hist *fakeHistory, orders OrderRepo) *Service {
	fa := &fakeFA{hist: hist}
	return New(Options{
		FA:             fa,
		FAState:        feed,
		FAStateHistory: hist,
		Orders:         orders,
		Log:            slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
	})
}

// maintenanceLive 造一个"两个必需件都离线"的功能体快照（正常会被判 down）。
func maintenanceLive(now time.Time) *FALiveState {
	return &FALiveState{Members: []FAMemberSnapshot{
		member(11, mechops.FaMemberRequired, mechops.StatusOffline, now),
		member(12, mechops.FaMemberRequired, mechops.StatusOffline, now),
	}}
}

func maintenanceOrder(status, resourcesJSON, props string) *mechops.WorkOrder {
	return &mechops.WorkOrder{
		ID: 1, OrderNo: "MO-1", Title: "计划检修", Status: status,
		PrimaryResourceID: 11, ResourceIDsJSON: resourcesJSON, PropsJSON: props,
	}
}

// TestMaintenanceOverrideWhenPlannedOrderCoversAllRequiredMembers 是 ①。
func TestMaintenanceOverrideWhenPlannedOrderCoversAllRequiredMembers(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := faOf(1, mechops.FaPatternSegment, 2, "{}")
	feed := &fakeFeed{fas: []*mechops.FunctionalAsset{fa}, live: map[uint64]*FALiveState{1: maintenanceLive(now)}}
	hist := &fakeHistory{}
	orders := &fakeMaintenanceOrders{orders: []*mechops.WorkOrder{
		maintenanceOrder(mechops.OrderProcessing, "[11,12]", `{"work_type":"maintenance"}`),
	}}
	svc := newMaintenanceService(feed, hist, orders)

	if err := svc.RunFAStateTick(context.Background(), cfgFast, map[uint64]FAStatePending{}, now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(hist.rows) != 1 {
		t.Fatalf("流水行 = %d，want 1", len(hist.rows))
	}
	if hist.rows[0].ToState != mechops.FaStateMaintenance {
		t.Fatalf("状态 = %q，want maintenance（有计划工单覆盖全部必需件 → 检修不背锅）",
			hist.rows[0].ToState)
	}
	if hist.rows[0].Reason != FaReasonMaintenanceOverride {
		t.Fatalf("reason = %q，want %q", hist.rows[0].Reason, FaReasonMaintenanceOverride)
	}
	// 下推的查询必须带"必需件集合"——否则一台功能体的检修单会查不到。
	if orders.calls != 1 {
		t.Fatalf("工单查询次数 = %d，want 1", orders.calls)
	}
	if len(orders.lastQuery.PrimaryResourceIDs) != 2 {
		t.Fatalf("下推的必需件 = %v，want 两台（11, 12）", orders.lastQuery.PrimaryResourceIDs)
	}
}

// TestMaintenanceOverrideIsSkippedWhenCoverageIsPartial 是 ②：只覆盖一半 → 不算检修。
func TestMaintenanceOverrideIsSkippedWhenCoverageIsPartial(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := faOf(1, mechops.FaPatternSegment, 2, "{}")
	feed := &fakeFeed{fas: []*mechops.FunctionalAsset{fa}, live: map[uint64]*FALiveState{1: maintenanceLive(now)}}
	hist := &fakeHistory{}
	// 只覆盖 11：12 没被覆盖，功能体另一半还在跑 → 不能整条剔出分母。
	orders := &fakeMaintenanceOrders{orders: []*mechops.WorkOrder{
		maintenanceOrder(mechops.OrderProcessing, "[11]", `{"work_type":"maintenance"}`),
	}}
	svc := newMaintenanceService(feed, hist, orders)

	if err := svc.RunFAStateTick(context.Background(), cfgFast, map[uint64]FAStatePending{}, now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(hist.rows) != 1 {
		t.Fatalf("流水行 = %d，want 1", len(hist.rows))
	}
	if hist.rows[0].ToState == mechops.FaStateMaintenance {
		t.Fatal("只覆盖一半必需件却判成 maintenance：整条车道的可用率会被洗白")
	}
	if hist.rows[0].ToState != mechops.FaStateDown {
		t.Fatalf("状态 = %q，want down（两台必需件都离线）", hist.rows[0].ToState)
	}
}

// TestMaintenanceOverrideNeedsInProgressAndMaintenanceMarker 是 ③④：
// 每一道闸单独失效都不能判成 maintenance。
func TestMaintenanceOverrideNeedsInProgressAndMaintenanceMarker(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		order *mechops.WorkOrder
	}{
		{"closed order", maintenanceOrder(mechops.OrderClosed, "[11,12]", `{"work_type":"maintenance"}`)},
		{"pending order", maintenanceOrder(mechops.OrderPending, "[11,12]", `{"work_type":"maintenance"}`)},
		{"resolved order", maintenanceOrder(mechops.OrderResolved, "[11,12]", `{"work_type":"maintenance"}`)},
		{"cancelled order", maintenanceOrder(mechops.OrderCancelled, "[11,12]", `{"work_type":"maintenance"}`)},
		{"no maintenance marker", maintenanceOrder(mechops.OrderProcessing, "[11,12]", `{"source":"alert"}`)},
		{"other work type", maintenanceOrder(mechops.OrderProcessing, "[11,12]", `{"work_type":"repair"}`)},
		{"broken resource ids", maintenanceOrder(mechops.OrderProcessing, `[11,`, `{"work_type":"maintenance"}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fa := faOf(1, mechops.FaPatternSegment, 2, "{}")
			feed := &fakeFeed{fas: []*mechops.FunctionalAsset{fa}, live: map[uint64]*FALiveState{1: maintenanceLive(now)}}
			hist := &fakeHistory{}
			svc := newMaintenanceService(feed, hist, &fakeMaintenanceOrders{orders: []*mechops.WorkOrder{tc.order}})

			if err := svc.RunFAStateTick(context.Background(), cfgFast, map[uint64]FAStatePending{}, now); err != nil {
				t.Fatalf("tick: %v", err)
			}
			if len(hist.rows) != 1 {
				t.Fatalf("流水行 = %d，want 1", len(hist.rows))
			}
			if hist.rows[0].ToState == mechops.FaStateMaintenance {
				t.Fatalf("这一条不该判成 maintenance：%+v", tc.order)
			}
		})
	}
}

// TestMaintenanceOverrideWithoutOrdersPortIsSkipped 是 ⑤：
// 端口没装配（单测/裁剪部署）时不推断，且不 panic。
func TestMaintenanceOverrideWithoutOrdersPortIsSkipped(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := faOf(1, mechops.FaPatternSegment, 2, "{}")
	feed := &fakeFeed{fas: []*mechops.FunctionalAsset{fa}, live: map[uint64]*FALiveState{1: maintenanceLive(now)}}
	hist := &fakeHistory{}
	svc := newMaintenanceService(feed, hist, nil)

	if err := svc.RunFAStateTick(context.Background(), cfgFast, map[uint64]FAStatePending{}, now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(hist.rows) != 1 {
		t.Fatalf("流水行 = %d，want 1", len(hist.rows))
	}
	if hist.rows[0].ToState != mechops.FaStateDown {
		t.Fatalf("状态 = %q，want down（没装配工单端口就不推断检修）", hist.rows[0].ToState)
	}
}

// TestIsMaintenanceOrderMarker 钉住"检修类工单"的判定（没有 kind 列，只能靠
// props_json 标记），三种写法都要认：work_type=maintenance /
// work_type=planned_maintenance / maintenance=true。
func TestIsMaintenanceOrderMarker(t *testing.T) {
	yes := []string{
		`{"work_type":"maintenance"}`,
		`{"work_type":"planned_maintenance"}`,
		`{"work_type":"MAINTENANCE"}`,
		`{"maintenance":true}`,
		`{"source":"ui","work_type":"maintenance","note":"季度检修"}`,
	}
	for _, props := range yes {
		if !IsMaintenanceOrder(&mechops.WorkOrder{PropsJSON: props}) {
			t.Errorf("props %s 应判为检修类工单", props)
		}
	}
	no := []string{
		`{}`, ``, `{"work_type":"repair"}`, `{"maintenance":false}`,
		`{"work_type":123}`, `not json`,
	}
	for _, props := range no {
		if IsMaintenanceOrder(&mechops.WorkOrder{PropsJSON: props}) {
			t.Errorf("props %s 不该判为检修类工单", props)
		}
	}
	if IsMaintenanceOrder(nil) {
		t.Error("nil 工单不该判为检修类")
	}
}

// TestRequiredMemberIDsOnlyTakesRequired：redundant / optional 都不是"必需件"。
func TestRequiredMemberIDsOnlyTakesRequired(t *testing.T) {
	live := &FALiveState{Members: []FAMemberSnapshot{
		{ResourceID: 11, Role: mechops.FaMemberRequired},
		{ResourceID: 12, Role: mechops.FaMemberRedundant},
		{ResourceID: 13, Role: mechops.FaMemberOptional},
		{ResourceID: 11, Role: mechops.FaMemberRequired}, // 重复
	}}
	got := requiredMemberIDs(live)
	if len(got) != 1 || got[0] != 11 {
		t.Fatalf("requiredMemberIDs = %v，want [11]", got)
	}
}
