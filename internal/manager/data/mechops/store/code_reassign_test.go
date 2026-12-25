package store

// ---------------------------------------------------------------------------
// T-66b 的**存储层**验证（真 SQLite；本机可跑）
//
// 这一组测的是"只有真库能回答"的东西（docs/15 §6.5）：
//
//	① apply 之后 resource_code 变，legacy_code / name / status / updated_at /
//	   labels_json **一个字节都不动**
//	② CAS：先把该行 code 改成别的 → RowsAffected==0，不覆盖
//	③ 幂等：连跑两次 → 第二次 applied=0（第二次的行已被改过，CAS 直接落空）
//	④ 软删行不被 ListResourcesForRecode 选中、但出现在 ListReservedCodes
//	⑤ dom 过滤只影响该中心
//	⑥ 撞既有活码（uk_res_code）→ 返回 errs.ErrConflict，不静默
//
// 用词与 biz 的 code_reassign_test.go 分开：那边测映射表与摘要，这边测落库。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// recodeTestRepo 建一套迁移好的库 + Repo。
func recodeTestRepo(t *testing.T) (*Repo, context.Context) {
	t.Helper()
	db := codeRequestTestDB(t)
	return New(db), context.Background()
}

// recodeSeed 插一行（返回 id）。updatedAt 显式钉成一个过去的时间，好让"有没有
// 被刷新"这件事可判。
func recodeSeed(t *testing.T, r *Repo, row *mechops.Resource) uint64 {
	t.Helper()
	ctx := context.Background()
	if row.Name == "" {
		row.Name = "射流风机"
	}
	if row.ResourceType == "" {
		row.ResourceType = "tunnel_device"
	}
	if row.SiteCode == "" {
		row.SiteCode = "ST-T01"
	}
	if row.SectionCode == "" {
		row.SectionCode = "SEC-1"
	}
	if row.Dom == "" {
		row.Dom = "dom:1"
	}
	if row.Status == "" {
		row.Status = mechops.StatusOnline
	}
	if row.LifecycleState == "" {
		row.LifecycleState = mechops.LifecycleInService
	}
	if row.CodeState == "" {
		row.CodeState = "approved"
	}
	if err := r.ctx(ctx).Create(row).Error; err != nil {
		t.Fatalf("seed resource: %v", err)
	}
	return row.ID
}

// TestListResourcesForRecodeSkipsSoftDeleted：软删行不被选中，但它的码仍被占。
func TestListResourcesForRecodeSkipsSoftDeleted(t *testing.T) {
	r, ctx := recodeTestRepo(t)
	liveID := recodeSeed(t, r, &mechops.Resource{ResourceCode: "OLD-1", Dom: "dom:1"})
	deleted := &mechops.Resource{ResourceCode: "XT5-SB010-ST-T01-0007", Dom: "dom:1"}
	deletedID := recodeSeed(t, r, deleted)
	if err := r.ctx(ctx).Where("id = ?", deletedID).Delete(&mechops.Resource{}).Error; err != nil {
		t.Fatalf("soft delete: %v", err)
	}

	rows, err := r.ListResourcesForRecode(ctx, "", 0)
	if err != nil {
		t.Fatalf("ListResourcesForRecode: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != liveID {
		t.Fatalf("选中的行 = %d 条（id=%v）, want 只有 live 的那一行 %d", len(rows), recodeIDs(rows), liveID)
	}
	// 软删行的号必须还在 reserved 里：那是"不许被回收"的唯一来源。
	reserved, err := r.ListReservedCodes(ctx)
	if err != nil {
		t.Fatalf("ListReservedCodes: %v", err)
	}
	if _, ok := reserved["XT5-SB010-ST-T01-0007"]; !ok {
		t.Errorf("软删行的主码不在 reserved 里：%v（= 它的号会被回收，现场旧标签会指错设备）", reserved)
	}
	if _, ok := reserved["OLD-1"]; !ok {
		t.Errorf("活行的主码不在 reserved 里：%v", reserved)
	}
}

// TestListResourcesForRecodeDomFilter：dom 过滤只影响该中心。
func TestListResourcesForRecodeDomFilter(t *testing.T) {
	r, ctx := recodeTestRepo(t)
	a := recodeSeed(t, r, &mechops.Resource{ResourceCode: "A-1", Dom: "dom:1"})
	b := recodeSeed(t, r, &mechops.Resource{ResourceCode: "B-1", Dom: "dom:2"})

	rows, err := r.ListResourcesForRecode(ctx, "dom:2", 0)
	if err != nil {
		t.Fatalf("ListResourcesForRecode(dom:2): %v", err)
	}
	if len(rows) != 1 || rows[0].ID != b {
		t.Fatalf("dom:2 选中 %v, want [%d]", recodeIDs(rows), b)
	}
	// 空 dom = 不限（但按 id 升序）。
	all, err := r.ListResourcesForRecode(ctx, "", 0)
	if err != nil {
		t.Fatalf("ListResourcesForRecode(all): %v", err)
	}
	if len(all) != 2 || all[0].ID != a || all[1].ID != b {
		t.Fatalf("全量 ⇒ %v, want [%d %d]（按 id 升序）", recodeIDs(all), a, b)
	}
	// limit 生效（`--limit` 是试跑用的）。
	one, err := r.ListResourcesForRecode(ctx, "", 1)
	if err != nil {
		t.Fatalf("ListResourcesForRecode(limit=1): %v", err)
	}
	if len(one) != 1 || one[0].ID != a {
		t.Fatalf("limit=1 ⇒ %v, want [%d]", recodeIDs(one), a)
	}
}

// TestApplyResourceRecodeTouchesOnlyResourceCode（①）：只改 resource_code。
func TestApplyResourceRecodeTouchesOnlyResourceCode(t *testing.T) {
	r, ctx := recodeTestRepo(t)
	id := recodeSeed(t, r, &mechops.Resource{
		ResourceCode: "XT5-SB010-ST-T01-0001", LegacyCode: "FAN-001",
		Name: "射流风机 1#", ResourceType: "tunnel_device",
		LabelsJSON: `["通风"]`, EquipNameCode: "SB010", EquipPositionCode: "ST-T01",
		Status: mechops.StatusOnline, LifecycleState: mechops.LifecycleInService,
	})
	// 把 updated_at 钉成一个过去的时间：GORM 的 Update/Updates 会刷它，
	// UpdateColumn 不会 —— 这条断言就是那个区别的证据。
	past := time.Now().Add(-72 * time.Hour).Truncate(time.Second)
	if err := r.ctx(ctx).Model(&mechops.Resource{}).Where("id = ?", id).
		UpdateColumn("updated_at", past).Error; err != nil {
		t.Fatalf("pin updated_at: %v", err)
	}
	before := recodeLoad(t, r, id)

	ok, err := r.ApplyResourceRecode(ctx, id, "XT5-SB010-ST-T01-0001", "XT5-SB010-ST-T01-0002")
	if err != nil {
		t.Fatalf("ApplyResourceRecode: %v", err)
	}
	if !ok {
		t.Fatal("ApplyResourceRecode applied=false, want true")
	}
	after := recodeLoad(t, r, id)
	if after.ResourceCode != "XT5-SB010-ST-T01-0002" {
		t.Errorf("resource_code = %q, want 新码", after.ResourceCode)
	}
	for _, f := range []struct {
		name     string
		got, old string
	}{
		{"legacy_code", after.LegacyCode, before.LegacyCode},
		{"name", after.Name, before.Name},
		{"resource_type", after.ResourceType, before.ResourceType},
		{"labels_json", after.LabelsJSON, before.LabelsJSON},
		{"equip_name_code", after.EquipNameCode, before.EquipNameCode},
		{"equip_position_code", after.EquipPositionCode, before.EquipPositionCode},
		{"status", after.Status, before.Status},
		{"lifecycle_state", after.LifecycleState, before.LifecycleState},
		{"code_state", after.CodeState, before.CodeState},
	} {
		if f.got != f.old {
			t.Errorf("%s 被改动了：%q → %q（只该改 resource_code）", f.name, f.old, f.got)
		}
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("updated_at 被刷新了：%v → %v（重赋不是业务编辑，不该刷 modified 时间）",
			before.UpdatedAt, after.UpdatedAt)
	}
}

// TestApplyResourceRecodeCASMiss（②）：别人先改了码 → RowsAffected==0，不覆盖。
func TestApplyResourceRecodeCASMiss(t *testing.T) {
	r, ctx := recodeTestRepo(t)
	id := recodeSeed(t, r, &mechops.Resource{ResourceCode: "XT5-SB010-ST-T01-0001"})
	// 先把该行改成别的（模拟"别人在这期间动过"）。
	if ok, err := r.ApplyResourceRecode(ctx, id, "XT5-SB010-ST-T01-0001", "XT5-SB010-ST-T01-0005"); err != nil || !ok {
		t.Fatalf("准备步骤失败：ok=%v err=%v", ok, err)
	}
	// 现在用**过期的** oldCode 再改：CAS 必须落空，且绝不覆盖成 0002。
	ok, err := r.ApplyResourceRecode(ctx, id, "XT5-SB010-ST-T01-0001", "XT5-SB010-ST-T01-0002")
	if err != nil {
		t.Fatalf("ApplyResourceRecode(CAS miss): %v", err)
	}
	if ok {
		t.Fatal("用过期 oldCode 居然改成功了（CAS 没生效 → 会覆盖别人的改动）")
	}
	if got := recodeLoad(t, r, id).ResourceCode; got != "XT5-SB010-ST-T01-0005" {
		t.Errorf("resource_code = %q, want 保持 0005（不被过期请求覆盖）", got)
	}
}

// TestApplyResourceRecodeIdempotent（③）：连跑两次 → 第二次落空。
func TestApplyResourceRecodeIdempotent(t *testing.T) {
	r, ctx := recodeTestRepo(t)
	id := recodeSeed(t, r, &mechops.Resource{ResourceCode: "OLD-CODE"})
	first, err := r.ApplyResourceRecode(ctx, id, "OLD-CODE", "XT5-SB010-ST-T01-0001")
	if err != nil || !first {
		t.Fatalf("第一次 apply：ok=%v err=%v", first, err)
	}
	// 重跑同一份计划：old_code 还是 "OLD-CODE"，但库里已经是新码了 → 落空。
	second, err := r.ApplyResourceRecode(ctx, id, "OLD-CODE", "XT5-SB010-ST-T01-0001")
	if err != nil {
		t.Fatalf("第二次 apply: %v", err)
	}
	if second {
		t.Fatal("第二次 apply 也 applied=true（重跑会重复计数）")
	}
	if got := recodeLoad(t, r, id).ResourceCode; got != "XT5-SB010-ST-T01-0001" {
		t.Errorf("resource_code = %q, want 0001", got)
	}
}

// TestApplyResourceRecodeDuplicateCode（⑥）：撞既有活码 → errs.ErrConflict，不静默。
func TestApplyResourceRecodeDuplicateCode(t *testing.T) {
	r, ctx := recodeTestRepo(t)
	taken := recodeSeed(t, r, &mechops.Resource{ResourceCode: "XT5-SB010-ST-T01-0002"})
	moving := recodeSeed(t, r, &mechops.Resource{ResourceCode: "OLD-CODE"})

	ok, err := r.ApplyResourceRecode(ctx, moving, "OLD-CODE", "XT5-SB010-ST-T01-0002")
	if err == nil {
		t.Fatalf("撞既有活码却 err=nil（ok=%v）：静默覆盖会让两台设备同一个码", ok)
	}
	if ok {
		t.Error("撞键时 applied 必须是 false")
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want 命中 errs.ErrConflict（调用方据此记 duplicate）", err)
	}
	if got := recodeLoad(t, r, moving).ResourceCode; got != "OLD-CODE" {
		t.Errorf("撞键后 source 行的码 = %q, want 保持 OLD-CODE", got)
	}
	if got := recodeLoad(t, r, taken).ResourceCode; got != "XT5-SB010-ST-T01-0002" {
		t.Errorf("撞键后既有行的码 = %q, want 保持 0002", got)
	}
}

// TestRollbackResourceRecode：反向 CAS 只在"现在挂的是新码"时命中。
func TestRollbackResourceRecode(t *testing.T) {
	r, ctx := recodeTestRepo(t)
	id := recodeSeed(t, r, &mechops.Resource{ResourceCode: "OLD-CODE"})
	if ok, err := r.ApplyResourceRecode(ctx, id, "OLD-CODE", "XT5-SB010-ST-T01-0001"); err != nil || !ok {
		t.Fatalf("apply: ok=%v err=%v", ok, err)
	}
	// 回滚：谓词是"现在挂的是 0001" → 写回 OLD-CODE。
	ok, err := r.RollbackResourceRecode(ctx, id, "XT5-SB010-ST-T01-0001", "OLD-CODE")
	if err != nil || !ok {
		t.Fatalf("RollbackResourceRecode: ok=%v err=%v", ok, err)
	}
	if got := recodeLoad(t, r, id).ResourceCode; got != "OLD-CODE" {
		t.Errorf("回滚后 resource_code = %q, want OLD-CODE", got)
	}
	// 再回滚一次：已经回过了 → cas_miss（幂等）。
	ok, err = r.RollbackResourceRecode(ctx, id, "XT5-SB010-ST-T01-0001", "OLD-CODE")
	if err != nil {
		t.Fatalf("第二次回滚: %v", err)
	}
	if ok {
		t.Error("第二次回滚也 applied=true（应 cas_miss）")
	}
	// 空 id 是参数错误（不静默返回 false）。
	if _, err := r.RollbackResourceRecode(ctx, 0, "a", "b"); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("id=0 err = %v, want errs.ErrInvalid", err)
	}
}

// TestApplyResourceRecodeRequiresID：id=0 是参数错误。
func TestApplyResourceRecodeRequiresID(t *testing.T) {
	r, _ := recodeTestRepo(t)
	if _, err := r.ApplyResourceRecode(context.Background(), 0, "a", "b"); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("id=0 err = %v, want errs.ErrInvalid", err)
	}
}

// recodeLoad 读回一行（含软删过滤）。
func recodeLoad(t *testing.T, r *Repo, id uint64) *mechops.Resource {
	t.Helper()
	var out mechops.Resource
	if err := r.ctx(context.Background()).Where("id = ?", id).First(&out).Error; err != nil {
		t.Fatalf("load resource %d: %v", id, err)
	}
	return &out
}

// recodeIDs 把行投影成 id 列表（失败信息里好读）。
func recodeIDs(rows []*mechops.Resource) []uint64 {
	out := make([]uint64, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}
