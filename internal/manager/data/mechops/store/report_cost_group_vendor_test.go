package store

// D-02 / FR-705 的存储层回归：`/reports/cost-analysis?group_by=vendor` 在 MySQL 8
// （only_full_group_by）下 500，并把整份周期报表拖成 failed。
//
// 缺陷 SQL 的形状是"分组键 = 带外层列引用的标量子查询，并且整段进了 GROUP BY"：
//
//	SELECT COALESCE((SELECT r.vendor FROM mechops_resources r
//	                 WHERE r.id = mechops_work_orders.primary_resource_id …), '') AS level_code, …
//	FROM mechops_work_orders … GROUP BY <上面那个标量子查询>
//
// MySQL 给不出这个函数依赖 → Error 1055。SQLite 没有这个检查，所以本包单测
// （全 SQLite）在修复前**一条都不会红**。本文件因此钉两件事：
//   1. 行为：三个口径的分组结果与聚合都对，且**同一个 vendor 的多个资源合成一个桶**
//      （如果有人为了通过 MySQL 的检查把 primary_resource_id 塞进 GROUP BY，
//      这条断言会红 —— 那会把一个供应商拆成 N 行）；
//   2. 形状： vendor 口径的 GROUP BY 不再直接跟标量子查询（抓 SQL 断言）。

import (
	"context"
	"strings"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// closedCostOrder 造一张已关单、成本齐全的工单（聚合原料）。
func closedCostOrder(t *testing.T, repo *Repo, no string, res *mechops.Resource, faID *uint64, closedAt time.Time) *mechops.WorkOrder {
	t.Helper()
	laborMinutes := 60
	laborRate := int64(100) // 分/分钟 → labor = 6000 分
	parts := int64(500)
	contractor := int64(300)
	downtimeMinutes := 30
	downtimeRate := int64(10) // → 300 分
	wo := &mechops.WorkOrder{
		OrderNo: no, Title: no, PrimaryResourceID: res.ID, ResourceIDsJSON: "[]",
		FaID: faID, Dom: res.Dom, Status: "closed", LevelCode: "P3",
		ClosedAt:             &closedAt,
		LaborMinutes:         &laborMinutes,
		LaborRateCent:        &laborRate,
		PartsCostCent:        &parts,
		ContractorCostCent:   &contractor,
		DowntimeMinutes:      &downtimeMinutes,
		DowntimeLossRateCent: &downtimeRate,
	}
	if err := repo.db.Create(wo).Error; err != nil {
		t.Fatalf("seed order %s: %v", no, err)
	}
	return wo
}

// TestGroupClosedOrderCostsVendorBuckets 同时钉住三口径的语义：
// vendor 把同一个供应商的**所有**设备合成一个桶（不是每台设备一个桶），
// 未登记供应商落进 "" 兜底桶，Σ 分组 = overall（没有单子掉在桶外）。
func TestGroupClosedOrderCostsVendorBuckets(t *testing.T) {
	t.Parallel()
	db, cap := captureDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	// 两台设备同属供应商 ACME（vendor 在 mechops_resources 上）；第三台没登记 vendor。
	r1 := seedResource(t, repo, "D02-CAM-1", "dom-a", "")
	r2 := seedResource(t, repo, "D02-CAM-2", "dom-a", "")
	r3 := seedResource(t, repo, "D02-CAM-3", "dom-a", "")
	if err := db.Model(&mechops.Resource{}).Where("id IN ?", []uint64{r1.ID, r2.ID}).
		Update("vendor", "ACME").Error; err != nil {
		t.Fatalf("set vendor: %v", err)
	}

	faID := uint64(77)
	from := time.Now().Add(-24 * time.Hour)
	to := time.Now()
	closedAt := from.Add(time.Hour)
	closedCostOrder(t, repo, "D02-WO-1", r1, &faID, closedAt)
	closedCostOrder(t, repo, "D02-WO-2", r2, &faID, closedAt)
	closedCostOrder(t, repo, "D02-WO-3", r3, nil, closedAt)

	q := biz.PerfCostQuery{From: from, To: to, GroupBy: biz.CostGroupByVendor}

	cap.reset()
	rows, err := repo.GroupClosedOrderCosts(ctx, q)
	if err != nil {
		t.Fatalf("GroupClosedOrderCosts(vendor): %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("vendor 口径 = %d 个桶, want 2（ACME 一个 + 未登记兜底桶一个）：%+v", len(rows), rows)
	}
	byVendor := map[string]biz.CostSummaryAggRow{}
	totalOrders := 0
	for _, row := range rows {
		byVendor[row.LevelCode] = row
		totalOrders += row.OrdersTotal
	}
	if totalOrders != 3 {
		t.Fatalf("三个桶的 orders_total 合计 = %d, want 3（Σ 分组必须等于 overall）", totalOrders)
	}
	acme, ok := byVendor["ACME"]
	if !ok {
		t.Fatalf("没有 ACME 桶（分组键取错了吗）：%+v", byVendor)
	}
	// 这条是本缺陷最重要的语义断言：ACME 的两张单来自**两台不同设备**，
	// 它们必须在同一个桶里。若有人把 primary_resource_id 塞进 GROUP BY 去迎合
	// MySQL 的 only_full_group_by，这里会变成两个各 1 张单的桶。
	if acme.OrdersTotal != 2 {
		t.Fatalf("ACME 桶 orders_total = %d, want 2（同一供应商的两台设备必须合成一个桶）", acme.OrdersTotal)
	}
	if acme.OrdersClosed != 2 || acme.OrdersCostComplete != 2 {
		t.Fatalf("ACME 桶 closed=%d cost_complete=%d, want 2/2", acme.OrdersClosed, acme.OrdersCostComplete)
	}
	// 单均成本原料（走的是与 /orders/cost-summary 共用的那组表达式常量）：
	//   labor = intDiv60(60 分钟 × 100 分/分钟 + 30) = intDiv60(6030) = 100 分
	//   parts 500 + contractor 300 + downtime(30 分钟 × 10) 300
	//   → 每单 1200 分，两单 2400 分。
	if acme.SumCompleteCent != 2*1200 {
		t.Fatalf("ACME sum_complete_cent = %d, want %d", acme.SumCompleteCent, 2*1200)
	}
	if acme.LaborCent != 2*100 || acme.PartsCent != 2*500 || acme.ContractorCent != 2*300 || acme.DowntimeCent != 2*300 {
		t.Fatalf("ACME 成本分项不对：labor=%d parts=%d contractor=%d downtime=%d",
			acme.LaborCent, acme.PartsCent, acme.ContractorCent, acme.DowntimeCent)
	}
	blank, ok := byVendor[""]
	if !ok {
		t.Fatalf("未登记供应商的单没有进 \"\" 兜底桶（成本会从分组表里消失）：%+v", byVendor)
	}
	if blank.OrdersTotal != 1 {
		t.Fatalf("兜底桶 orders_total = %d, want 1", blank.OrdersTotal)
	}

	// 形状断言：GROUP BY 后面不许再跟标量子查询（MySQL 1055 的直接来源）。
	sql := cap.mustFind(t, "cost_group_key")
	if strings.Contains(sql, "GROUP BY (SELECT") || strings.Contains(sql, "GROUP BY COALESCE((SELECT") {
		t.Fatalf("vendor 口径仍把标量子查询写进 GROUP BY（MySQL only_full_group_by 1055）：\n%s", sql)
	}
	if !strings.Contains(sql, "GROUP BY cost_group_key") {
		t.Fatalf("分组键必须是派生表的列 cost_group_key：\n%s", sql)
	}
	// 派生表别名不能与 mechops_work_orders 自己的 level_code 撞名（MySQL 会报
	// Duplicate column name），所以内层只能叫别的名字。
	if strings.Contains(sql, "AS level_code FROM mechops_work_orders") {
		t.Fatalf("内层投影把分组键别名成 level_code 了（与工单表的 level_code 列撞名）：\n%s", sql)
	}

	// fa / dom 两个口径共用同一段 SQL（只是分组表达式不同），语义不变。
	for _, gb := range []string{biz.CostGroupByFA, biz.CostGroupByDom} {
		rows, err := repo.GroupClosedOrderCosts(ctx, biz.PerfCostQuery{From: from, To: to, GroupBy: gb})
		if err != nil {
			t.Fatalf("GroupClosedOrderCosts(%s): %v", gb, err)
		}
		sum := 0
		for _, row := range rows {
			sum += row.OrdersTotal
		}
		if sum != 3 {
			t.Fatalf("%s 口径的 orders_total 合计 = %d, want 3（行：%+v）", gb, sum, rows)
		}
	}
	// fa 口径：两张有 fa_id=77 的单合成一个桶。LevelCode 是裸分组值（前缀在 biz 加）。
	faRows, err := repo.GroupClosedOrderCosts(ctx, biz.PerfCostQuery{From: from, To: to, GroupBy: biz.CostGroupByFA})
	if err != nil {
		t.Fatalf("GroupClosedOrderCosts(fa): %v", err)
	}
	faBuckets := map[string]int{}
	for _, row := range faRows {
		faBuckets[row.LevelCode] += row.OrdersTotal
	}
	if faBuckets["77"] != 2 || faBuckets["0"] != 1 {
		t.Fatalf("fa 口径分桶 = %v, want {\"77\":2, \"0\":1}", faBuckets)
	}
}
