package store

// D-07 / DT-C-04 的存储层回归：mechops 审计读面（/audit、/audit/export、
// /audit/resource/{id}）在 47 上"静默恒空"。
//
// 两条根因，各有一条用例：
//   1. `JOIN mechops_resources res ON a.resource_id = CAST(res.id AS CHAR)` ——
//      audit_logs.resource_id 是库默认 utf8mb4_unicode_ci，CAST 出来的是连接
//      collation（utf8mb4_0900_ai_ci）→ Error 1267，**并且**被 Count 的兜底分支
//      写成 `return [],0,nil`（200 + 空集）。SQLite 只有一个 collation 且不拒
//      零日期，这条 SQL 在单测里一直是对的 —— 所以下面用**形状断言**钉住
//      "不再用 CAST 比较"，并用 drop 表把"吞错"钉成"必须上抛"。
//   2. resource_id 跨命名空间混用：备件/FA/库位/工单的 id 也写在同一列，
//      resource_type 全是 'mechops'。所以 /audit/resource/{id} 必须按 action
//      白名单收窄（否则 8 号库位的审计会挂在 8 号设备名下）。

import (
	"context"
	"strings"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
)

// auditRow 造一条 mechops 域的审计行（字段与写入侧 auditSuccess 落库的形状一致）。
func auditRow(action, resourceID, status string, at time.Time) *auditmodel.Log {
	return &auditmodel.Log{
		OccurredAt: at, UserEmail: "ops@example.test", Role: "admin",
		Action: action, ResourceType: auditctx.ResourceMechops, ResourceID: resourceID,
		Status: status, RequestID: "req-" + resourceID, PayloadJSON: "{}",
	}
}

// TestAuditReadSurfacesUseCollationSafeQueries 覆盖两条读面的读得出 / 域隔离 /
// 命名空间收窄 / SQL 形状。
//
// 夹具里的 6 行是这份缺陷的**最小完整复现**：
//
//	设备 8（dom-a）: resource_update(8) / status_manual(8) / resource_lifecycle(编码)
//	设备 9（dom-b）: resource_update(9)
//	串号行 1        : spare_part_create(8)    ← 备件 8，不是设备 8
//	串号行 2        : stock_location_write(9)  ← 库位 9，不是设备 9
func TestAuditReadSurfacesUseCollationSafeQueries(t *testing.T) {
	t.Parallel()
	db, cap := captureDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := db.AutoMigrate(&auditmodel.Log{}); err != nil {
		t.Fatalf("automigrate audit_logs: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	resA := seedResource(t, repo, "D07-CAM-8", "dom-a", "")
	resB := seedResource(t, repo, "D07-CAM-9", "dom-b", "")

	now := time.Now().Truncate(time.Second)
	seed := []*auditmodel.Log{
		auditRow(auditctx.ActionMechopsResourceUpdate, uitoa(resA.ID), auditctx.StatusSuccess, now.Add(-3*time.Minute)),
		auditRow(auditctx.ActionMechopsStatusManual, uitoa(resA.ID), auditctx.StatusSuccess, now.Add(-2*time.Minute)),
		// lifecycle 写的是 resource_code 而不是数字 id（handler_contract.go:148）：
		// 只按数字匹配会漏掉它。
		auditRow(auditctx.ActionMechopsResourceLifecycle, resA.ResourceCode, auditctx.StatusSuccess, now.Add(-time.Minute)),
		auditRow(auditctx.ActionMechopsResourceUpdate, uitoa(resB.ID), auditctx.StatusSuccess, now),
		// 跨命名空间串号行：resource_id 撞上了设备 id，但对象是备件/库位。
		auditRow(auditctx.ActionMechopsSparePartCreate, uitoa(resA.ID), auditctx.StatusSuccess, now),
		auditRow(auditctx.ActionMechopsStockLocationWrite, uitoa(resB.ID), auditctx.StatusSuccess, now),
	}
	for _, row := range seed {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed audit row: %v", err)
		}
	}

	// ---- ListInDomain（/audit 与 /audit/export 共用）：按可见资源过滤 ----
	cap.reset()
	rows, total, err := repo.ListInDomain(ctx, biz.AuditQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Domains: []string{"dom-a"},
	})
	if err != nil {
		t.Fatalf("ListInDomain: %v", err)
	}
	// 4 行 = 设备 8 的 3 行 + 备件 8 的 1 行（detail 口径按"资源维度"聚合，
	// /audit 是全域流水视图，不按 action 收窄；域隔离靠可见资源 id）。
	if total != 4 || len(rows) != 4 {
		t.Fatalf("ListInDomain(dom-a) = %d 行 / total %d, want 4（设备 8 的 3 行 + 备件 8 的 1 行）", len(rows), total)
	}
	for _, row := range rows {
		if row.Dom != "dom-a" {
			t.Fatalf("投影里的 dom = %q, want dom-a（dom 现在由资源表按 id 回填）", row.Dom)
		}
		if row.ResourceID != uitoa(resA.ID) && row.ResourceID != resA.ResourceCode {
			t.Fatalf("返回了域外/域内其它对象的行：resource_id=%q", row.ResourceID)
		}
	}
	// 域隔离：dom-b 的设备 9 一行都不该出现（旧实现里它靠 JOIN 的 dom 谓词，
	// 现在靠可见 id 列表 —— 两者必须等价）。
	for _, row := range rows {
		if row.Action == auditctx.ActionMechopsResourceUpdate && row.ResourceID == uitoa(resB.ID) {
			t.Fatal("域隔离破了：dom-b 的设备 9 出现在 dom-a 的读面里")
		}
	}

	// obj 过滤是 action 前缀（既有语义，未改）："mechops_resource" 前缀命中
	// resource_update / resource_lifecycle。
	cap.reset()
	rows, total, err = repo.ListInDomain(ctx, biz.AuditQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Domains: []string{"dom-a"}, Obj: "mechops_resource",
	})
	if err != nil {
		t.Fatalf("ListInDomain(obj): %v", err)
	}
	if total != 2 || len(rows) != 2 {
		t.Fatalf("ListInDomain(obj=mechops_resource) = %d 行 / total %d, want 2", len(rows), total)
	}

	// 形状断言：读面不许再有 `CAST(... AS CHAR)` 这种依赖连接 collation 的比较。
	cap.reset()
	if _, _, err := repo.ListInDomain(ctx, biz.AuditQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Domains: []string{"dom-a"},
	}); err != nil {
		t.Fatalf("ListInDomain(shape): %v", err)
	}
	sql := cap.mustFind(t, "audit_logs")
	if strings.Contains(strings.ToUpper(sql), "CAST(") {
		t.Fatalf("ListInDomain 仍在用 CAST 比较（MySQL 8 collation 1267 的来源）：\n%s", sql)
	}
	if strings.Contains(sql, "JOIN mechops_resources") {
		t.Fatalf("ListInDomain 仍在 JOIN mechops_resources（跨 collation 比较的入口）：\n%s", sql)
	}

	// ---- ListByResource（/audit/resource/{id}）：按 action 白名单收窄命名空间 ----
	cap.reset()
	rows, total, err = repo.ListByResource(ctx, resA.ID, nil, nil, nil)
	if err != nil {
		t.Fatalf("ListByResource: %v", err)
	}
	if total != 3 || len(rows) != 3 {
		t.Fatalf("ListByResource(设备 %d) = %d 行 / total %d, want 3（update + status_manual + lifecycle）",
			resA.ID, len(rows), total)
	}
	for _, row := range rows {
		if row.Action == auditctx.ActionMechopsSparePartCreate {
			t.Fatal("串号：备件 8 的审计混进了设备 8 的审计（resource_id 是多命名空间共用列）")
		}
		if row.Dom != "dom-a" {
			t.Fatalf("dom = %q, want dom-a", row.Dom)
		}
	}
	// 编码命中的那一行（lifecycle）必须带出来：只按数字 id 匹配会漏掉设备生命周期。
	foundLifecycle := false
	for _, row := range rows {
		if row.Action == auditctx.ActionMechopsResourceLifecycle && row.ResourceID == resA.ResourceCode {
			foundLifecycle = true
		}
	}
	if !foundLifecycle {
		t.Fatalf("设备生命周期审计（resource_id=%s）没有被带出来：%+v", resA.ResourceCode, rows)
	}

	// 域过滤：给 dom-b 去查设备 8 → 空集（不是 403，旧 JOIN 也是空集）。
	rows, total, err = repo.ListByResource(ctx, resA.ID, []string{"dom-b"}, nil, nil)
	if err != nil {
		t.Fatalf("ListByResource(域外): %v", err)
	}
	if total != 0 || len(rows) != 0 {
		t.Fatalf("域外查询应当为空，got %d 行 / total %d", len(rows), total)
	}

	// 不存在的资源 → 空集 + 无错误（旧 JOIN 语义：查不到资源就没有行）。
	rows, total, err = repo.ListByResource(ctx, 999999, nil, nil, nil)
	if err != nil {
		t.Fatalf("ListByResource(不存在的资源): %v", err)
	}
	if total != 0 || len(rows) != 0 {
		t.Fatalf("不存在的资源应当为空，got %d 行 / total %d", len(rows), total)
	}

	// SQL 形状：ListByResource 也必须带 action 白名单 + resource_id 参数列表。
	cap.reset()
	if _, _, err := repo.ListByResource(ctx, resA.ID, nil, nil, nil); err != nil {
		t.Fatalf("ListByResource(shape): %v", err)
	}
	sql = cap.mustFind(t, "audit_logs", "action IN")
	if strings.Contains(sql, "CAST(res.id AS CHAR)") {
		t.Fatalf("ListByResource 仍在用 CAST(res.id AS CHAR)：\n%s", sql)
	}
}

// TestAuditReadSurfacePropagatesQueryErrors 是"不许再把错误吞成空集"的那条腿。
//
// 旧实现：Count 出错 → `return []*biz.AuditRow{}, 0, nil` → HTTP 200 + 空集，
// 47 上读面坏了两个验收轮次都没人发现（前端分不出"没有审计"和"查询坏了"）。
// 现在必须上抛，让 handler 回 500 mechops.internal。
func TestAuditReadSurfacePropagatesQueryErrors(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := db.AutoMigrate(&auditmodel.Log{}); err != nil {
		t.Fatalf("automigrate audit_logs: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	res := seedResource(t, repo, "D07-CAM-ERR", "dom-a", "")

	// 读面坏掉（表没了）—— 模拟 47 上那条被吞掉的 1267。
	if err := db.Migrator().DropTable(&auditmodel.Log{}); err != nil {
		t.Fatalf("drop audit_logs: %v", err)
	}

	if _, _, err := repo.ListInDomain(ctx, biz.AuditQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Domains: []string{"dom-a"},
	}); err == nil {
		t.Fatal("ListInDomain 必须把 DB 错误上抛（旧实现返回 []*AuditRow{}, 0, nil → 200 + 空集）")
	}
	if _, _, err := repo.ListByResource(ctx, res.ID, nil, nil, nil); err == nil {
		t.Fatal("ListByResource 必须把 DB 错误上抛（旧实现静默吞成空集）")
	}
}
