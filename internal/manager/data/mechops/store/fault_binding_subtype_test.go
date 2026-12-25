package store

// DT-C-05 的回归：`GET /fault-bindings?resource_type=camera&fault_code=camera_offline`
// （省略 subtype）在 47 上恒空，而同一份数据加 `&subtype=dome` 就有 1 条。
//
// 根因：ListBindingsByFault 把 subtype 写成了等值谓词（`b.subtype = ?`），空串
// 于是按"只匹配 subtype='' 的通用绑定"精确匹配 —— 而接口文档与 400 文案都只说
// resource_type 与 fault_code 必填。现场读到的结论是"这台设备没有可换件"。
//
// 本用例同时钉住三件事：省略 = 不过滤（`dome` 与通用行都回来）、给了就精确
// 匹配、fault_code 仍然必须精确（不过滤的只是 subtype）。

import (
	"context"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// seedSparePart 建一件可用备件（绑定要指向它）。
func seedSparePart(t *testing.T, repo *Repo, code string) *mechops.SparePart {
	t.Helper()
	part := &mechops.SparePart{
		PartCode: code, Name: code, Unit: "个", Enabled: true, Stock: 0,
	}
	if err := repo.CreatePart(context.Background(), part); err != nil {
		t.Fatalf("seed spare part %s: %v", code, err)
	}
	return part
}

func TestListBindingsByFaultTreatsEmptySubtypeAsNoFilter(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	part := seedSparePart(t, repo, "DTC05-PART-1")
	// 两条绑定：一条球机专用（subtype=dome），一条该类型通用（subtype=""）。
	if err := repo.CreateBinding(ctx, &mechops.SpareFaultBinding{
		SparePartID: part.ID, ResourceType: "camera", Subtype: "dome",
		FaultCode: "camera_offline", QtyPerRepair: 1,
	}); err != nil {
		t.Fatalf("create binding(dome): %v", err)
	}
	if err := repo.CreateBinding(ctx, &mechops.SpareFaultBinding{
		SparePartID: part.ID, ResourceType: "camera", Subtype: "",
		FaultCode: "camera_offline", QtyPerRepair: 1,
	}); err != nil {
		t.Fatalf("create binding(generic): %v", err)
	}

	// ① 省略 subtype（store 层的表达就是空串）→ 两条都要回来（DT-C-05 的正题）。
	all, err := repo.ListBindingsByFault(ctx, biz.FaultQuery{
		ResourceType: "camera", FaultCode: "camera_offline",
	})
	if err != nil {
		t.Fatalf("ListBindingsByFault(省略 subtype): %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("省略 subtype = %d 行, want 2（dome + 通用都要回来）：%+v", len(all), all)
	}
	subtypes := map[string]bool{}
	for _, row := range all {
		subtypes[row.Subtype] = true
	}
	if !subtypes["dome"] || !subtypes[""] {
		t.Fatalf("返回的 subtype 集合 = %v, want {dome, \"\"}", subtypes)
	}

	// ② 给了 subtype → 恢复精确匹配（否则"球机件被推给枪机工单"）。
	dome, err := repo.ListBindingsByFault(ctx, biz.FaultQuery{
		ResourceType: "camera", Subtype: "dome", FaultCode: "camera_offline",
	})
	if err != nil {
		t.Fatalf("ListBindingsByFault(dome): %v", err)
	}
	if len(dome) != 1 || dome[0].Subtype != "dome" {
		t.Fatalf("带 subtype=dome = %+v, want 只有 dome 那一条", dome)
	}

	// ③ fault_code 仍然精确：不过滤的只是 subtype。
	other, err := repo.ListBindingsByFault(ctx, biz.FaultQuery{
		ResourceType: "camera", FaultCode: "camera_tamper",
	})
	if err != nil {
		t.Fatalf("ListBindingsByFault(camera_tamper): %v", err)
	}
	if len(other) != 0 {
		t.Fatalf("fault_code 必须精确匹配，got %d 行", len(other))
	}
}
