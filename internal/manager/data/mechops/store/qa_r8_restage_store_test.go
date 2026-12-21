package store

// ---------------------------------------------------------------------------
// r8 / C2（docs/21 §4.2）的**独立 QA 复核** —— 存储层（真 SQLite；本机可跑）
//
// 独立写的一套断言（辅助函数 `qaR8` 前缀）：只钉"只有真库能回答"的三件事，
// 并且每条都从 docs/21 §4.2 的"不碰的列"清单反推期望值，而不是照抄工程师
// store/code_restage_test.go。
//
// 覆盖（验收单要求的 a~c + 两列 CAS 的方向语义）：
//
//	a) 成功：resource_code 与 equip_position_code **同时**改成新值；updated_at
//	   保持钉住的旧值（用固定旧值断言，不是"两次读值相等"）；legacy_code /
//	   equip_position（名称）/ code_state / status / labels_json 一字不动；
//	   asset_changes **无新增行**；软删行的同 id 不会被改
//	b) 旧值不符（old_code 或 old_position_code 任一不匹配）→ ok=false 且 **err=nil**
//	   （CLI 靠这个区分 cas_miss → 退出码 2 与 DB 错误 → 退出码 1），行不变
//	c) 软删行（delete_marker<>0）→ 不命中、行不变
//	d) 反向调用就是回滚（docs/23 §9.2 K9 的"两列反向 CAS"）：换得回去、再换一次落空
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// qaR8Repo 建一套迁移好的隔离库 + Repo（每个 t 一个内存库）。
func qaR8Repo(t *testing.T) (*Repo, context.Context) {
	t.Helper()
	db := codeRequestTestDB(t)
	return New(db), context.Background()
}

// qaR8Seed 插一行"47 形态"的存量资源（位置段是 `ACC-*` 站点码）。
func qaR8Seed(t *testing.T, r *Repo, row *mechops.Resource) uint64 {
	t.Helper()
	if row.Name == "" {
		row.Name = "射流风机 1#"
	}
	if row.ResourceType == "" {
		row.ResourceType = "tunnel_device"
	}
	if row.Dom == "" {
		row.Dom = "dom:1"
	}
	if row.SectionCode == "" {
		row.SectionCode = "SEC-1"
	}
	if row.Status == "" {
		row.Status = mechops.StatusDegraded
	}
	if row.LifecycleState == "" {
		row.LifecycleState = mechops.LifecycleInService
	}
	if row.CodeState == "" {
		row.CodeState = "approved"
	}
	if err := r.ctx(context.Background()).Create(row).Error; err != nil {
		t.Fatalf("qa seed resource: %v", err)
	}
	return row.ID
}

// qaR8Load 按 id 读回一行（走活行过滤）。软删的读回用 qaR8LoadUnscoped。
func qaR8Load(t *testing.T, r *Repo, id uint64) *mechops.Resource {
	t.Helper()
	var out mechops.Resource
	if err := r.ctx(context.Background()).Where("id = ?", id).First(&out).Error; err != nil {
		t.Fatalf("qa load resource %d: %v", id, err)
	}
	return &out
}

// qaR8LoadUnscoped 连软删行一起读（断言"软删行也没被改"要用它）。
func qaR8LoadUnscoped(t *testing.T, r *Repo, id uint64) *mechops.Resource {
	t.Helper()
	var out mechops.Resource
	if err := r.ctx(context.Background()).Unscoped().Where("id = ?", id).First(&out).Error; err != nil {
		t.Fatalf("qa load(unscoped) resource %d: %v", id, err)
	}
	return &out
}

// qaR8AssetChangeCount 数 mechops_asset_changes 的行数（隔离库上应为 0）。
func qaR8AssetChangeCount(t *testing.T, r *Repo) int64 {
	t.Helper()
	var n int64
	if err := r.ctx(context.Background()).Model(&mechops.AssetChange{}).Count(&n).Error; err != nil {
		t.Fatalf("qa count asset_changes: %v", err)
	}
	return n
}

// qaR8PinUpdatedAt 把 updated_at 钉成一个**确定的过去时刻**并返回它读回来的值。
//
// 用固定旧值断言（不是"前后两次读值相等"）：如果哪天 UpdateColumns 被改成
// Updates/Update，刷新后的时间戳与这个钉住的值必然不同 —— 断言就会红。
func qaR8PinUpdatedAt(t *testing.T, r *Repo, id uint64) time.Time {
	t.Helper()
	past := time.Now().Add(-72 * time.Hour).UTC().Truncate(time.Second)
	if err := r.ctx(context.Background()).Model(&mechops.Resource{}).Where("id = ?", id).
		UpdateColumn("updated_at", past).Error; err != nil {
		t.Fatalf("qa pin updated_at: %v", err)
	}
	pinned := qaR8Load(t, r, id).UpdatedAt
	if time.Since(pinned) < 24*time.Hour {
		t.Fatalf("updated_at 没被钉住：%v（离现在 %v）", pinned, time.Since(pinned))
	}
	return pinned
}

// qaR8SeedRestageRow 插一行 47 形态的行并返回 (id, 钉住的 updated_at)。
func qaR8SeedRestageRow(t *testing.T, r *Repo) (uint64, time.Time) {
	t.Helper()
	id := qaR8Seed(t, r, &mechops.Resource{
		ResourceCode: "XT5-SB010-ACC-1216-TUN-0004", LegacyCode: "ACC-LEGACY-777",
		Name: "射流风机 1#", ResourceType: "tunnel_device", SiteCode: "ACC-1216-TUN",
		LabelsJSON: `["通风","隧道"]`, EquipNameCode: "SB010",
		EquipPositionCode: "ACC-1216-TUN", EquipPosition: "1216 隧道",
		Status: mechops.StatusDegraded, LifecycleState: mechops.LifecycleInService,
		CodeState: "approved",
	})
	return id, qaR8PinUpdatedAt(t, r, id)
}

// TestQAR8ReassignBothColumnsKeepsEverythingElse（a）：两列同改成功，其余逐列未变，
// asset_changes 无新增行，updated_at 保持钉住的旧值。
func TestQAR8ReassignBothColumnsKeepsEverythingElse(t *testing.T) {
	r, ctx := qaR8Repo(t)
	id, pinned := qaR8SeedRestageRow(t, r)
	changesBefore := qaR8AssetChangeCount(t, r)
	before := qaR8Load(t, r, id)

	ok, err := r.ReassignResourceCodeAndPosition(ctx, id,
		"XT5-SB010-ACC-1216-TUN-0004", "ACC-1216-TUN",
		"XT5-SB010-AZ0599-0001", "AZ0599")
	if err != nil {
		t.Fatalf("ReassignResourceCodeAndPosition: %v", err)
	}
	if !ok {
		t.Fatal("applied = false, want true（两列都匹配，CAS 该命中）")
	}
	after := qaR8Load(t, r, id)
	if after.ResourceCode != "XT5-SB010-AZ0599-0001" {
		t.Errorf("resource_code = %q, want XT5-SB010-AZ0599-0001", after.ResourceCode)
	}
	if after.EquipPositionCode != "AZ0599" {
		t.Errorf("equip_position_code = %q, want AZ0599（两列同改：只改主码会让两列互不自洽）",
			after.EquipPositionCode)
	}
	// updated_at 必须仍是**钉住的那个旧值**。
	if !after.UpdatedAt.Equal(pinned) {
		t.Errorf("updated_at = %v, want 钉住的旧值 %v（UpdateColumns 不该刷 modified 时间）",
			after.UpdatedAt, pinned)
	}
	// "不碰的列"逐列比对（docs/21 §4.2「不碰的列」清单）。
	for _, f := range []struct {
		name     string
		got, old string
	}{
		{"legacy_code", after.LegacyCode, before.LegacyCode},
		{"equip_position（位置名称）", after.EquipPosition, before.EquipPosition},
		{"equip_name_code", after.EquipNameCode, before.EquipNameCode},
		{"labels_json", after.LabelsJSON, before.LabelsJSON},
		{"code_state", after.CodeState, before.CodeState},
		{"status", after.Status, before.Status},
		{"lifecycle_state", after.LifecycleState, before.LifecycleState},
		{"name", after.Name, before.Name},
		{"resource_type", after.ResourceType, before.ResourceType},
		{"site_code", after.SiteCode, before.SiteCode},
		{"section_code", after.SectionCode, before.SectionCode},
		{"dom", after.Dom, before.Dom},
	} {
		if f.got != f.old {
			t.Errorf("%s 被改动了：%q → %q（只该改 resource_code 与 equip_position_code）",
				f.name, f.old, f.got)
		}
	}
	// 不写 asset_changes：重赋不是一次"资产变更"业务事件。
	if got := qaR8AssetChangeCount(t, r); got != changesBefore {
		t.Errorf("mechops_asset_changes 行数 %d → %d（重赋不该写变更事件）", changesBefore, got)
	}
	// 软删的那一列（delete_marker）也没被动过。
	if after.DeleteMarker != 0 {
		t.Errorf("delete_marker = %v, want 0（没被软删）", after.DeleteMarker)
	}
}

// TestQAR8ReassignCASMissIsNotAnError（b）：old_code 或 old_position_code 任一不符
// → ok=false 且 **err=nil**（cas_miss 不是数据库错误），且行一个字节不变。
//
// err=nil 这条是退出码契约的一半：CLI 把 (false, nil) 记成 conflict（退出码 2），
// 把 err!=nil 当致命错（退出码 1）。若这里返回 error，47 上的一次并发改动就会把
// 整条命令变成退出码 1。
func TestQAR8ReassignCASMissIsNotAnError(t *testing.T) {
	cases := []struct {
		name            string
		oldCode, oldPos string
	}{
		{"old_code 过期", "XT5-SB010-ACC-1216-TUN-9999", "ACC-1216-TUN"},
		{"old_position 过期", "XT5-SB010-ACC-1216-TUN-0004", "ACC-B-TUN1"},
		{"两列都不符", "XT5-SB010-ACC-B-TUN1-0001", "ACC-C-SITE-01"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, ctx := qaR8Repo(t)
			id, pinned := qaR8SeedRestageRow(t, r)
			before := qaR8Load(t, r, id)

			ok, err := r.ReassignResourceCodeAndPosition(ctx, id, c.oldCode, c.oldPos,
				"XT5-SB010-AZ0599-0001", "AZ0599")
			if err != nil {
				t.Fatalf("旧值不符时 err = %v, want nil（cas_miss 是「0 行受影响」，不是错误）", err)
			}
			if ok {
				t.Fatal("旧值不符却 applied=true（CAS 没生效 → 会覆盖别人刚改的值）")
			}
			after := qaR8Load(t, r, id)
			if after.ResourceCode != before.ResourceCode || after.EquipPositionCode != before.EquipPositionCode {
				t.Errorf("落空后行被改动了：code %q → %q，pos %q → %q",
					before.ResourceCode, after.ResourceCode,
					before.EquipPositionCode, after.EquipPositionCode)
			}
			if !after.UpdatedAt.Equal(pinned) {
				t.Errorf("落空后 updated_at 变了：%v → %v", pinned, after.UpdatedAt)
			}
		})
	}
}

// TestQAR8ReassignSkipsSoftDeletedSameID（c）：软删行（delete_marker<>0）即使
// 两列都逐字节匹配，也一行都不改。
func TestQAR8ReassignSkipsSoftDeletedSameID(t *testing.T) {
	r, ctx := qaR8Repo(t)
	id, pinned := qaR8SeedRestageRow(t, r)
	if err := r.ctx(ctx).Where("id = ?", id).Delete(&mechops.Resource{}).Error; err != nil {
		t.Fatalf("qa soft delete: %v", err)
	}
	before := qaR8LoadUnscoped(t, r, id)
	if before.DeleteMarker == 0 {
		t.Fatal("准备步骤失败：行还没被软删（delete_marker 仍是 0）")
	}

	ok, err := r.ReassignResourceCodeAndPosition(ctx, id,
		"XT5-SB010-ACC-1216-TUN-0004", "ACC-1216-TUN",
		"XT5-SB010-AZ0599-0001", "AZ0599")
	if err != nil {
		t.Fatalf("软删行上调用 err = %v, want nil（谓词该直接落空）", err)
	}
	if ok {
		t.Fatal("软删行被改了（谓词里少了 delete_marker = 0）—— 软删行的号还贴在现场标签上")
	}
	after := qaR8LoadUnscoped(t, r, id)
	if after.ResourceCode != "XT5-SB010-ACC-1216-TUN-0004" {
		t.Errorf("resource_code = %q, want 原码（软删行的同 id 不得被改）", after.ResourceCode)
	}
	if after.EquipPositionCode != "ACC-1216-TUN" {
		t.Errorf("equip_position_code = %q, want 原位置码（软删行的同 id 不得被改）",
			after.EquipPositionCode)
	}
	if !after.UpdatedAt.Equal(pinned) {
		t.Errorf("软删行的 updated_at 变了：%v → %v", pinned, after.UpdatedAt)
	}
	if after.DeleteMarker != before.DeleteMarker {
		t.Errorf("delete_marker 变了：%v → %v", before.DeleteMarker, after.DeleteMarker)
	}
}

// TestQAR8ReassignReverseIsRollback（d）：反向调用就是回滚（换得回去），再反向一次
// 必然落空（cas_miss）—— 这就是 docs/23 §9.2 K9 的"两列反向 CAS"在存储层的形态。
func TestQAR8ReassignReverseIsRollback(t *testing.T) {
	r, ctx := qaR8Repo(t)
	id, _ := qaR8SeedRestageRow(t, r)
	const (
		oldCode, oldPos = "XT5-SB010-ACC-1216-TUN-0004", "ACC-1216-TUN"
		newCode, newPos = "XT5-SB010-AZ0599-0001", "AZ0599"
	)
	if ok, err := r.ReassignResourceCodeAndPosition(ctx, id, oldCode, oldPos, newCode, newPos); err != nil || !ok {
		t.Fatalf("正向 apply：ok=%v err=%v", ok, err)
	}
	// 重跑同一份计划（正向往复）：old_* 已不在库里 → 落空（重跑 applied=0）。
	if ok, err := r.ReassignResourceCodeAndPosition(ctx, id, oldCode, oldPos, newCode, newPos); err != nil || ok {
		t.Fatalf("重跑：ok=%v err=%v, want 0 行受影响（幂等）", ok, err)
	}
	// 回滚：谓词是"现在挂的是 new_*"，写回 old_*（两列一起换回去）。
	if ok, err := r.ReassignResourceCodeAndPosition(ctx, id, newCode, newPos, oldCode, oldPos); err != nil || !ok {
		t.Fatalf("回滚：ok=%v err=%v", ok, err)
	}
	after := qaR8Load(t, r, id)
	if after.ResourceCode != oldCode || after.EquipPositionCode != oldPos {
		t.Errorf("回滚后 code=%q pos=%q, want %q / %q（两列都要换回去）",
			after.ResourceCode, after.EquipPositionCode, oldCode, oldPos)
	}
	// 回滚产物再回滚一次 → 必然落空（防二次回滚在存储层的兜底）。
	if ok, err := r.ReassignResourceCodeAndPosition(ctx, id, newCode, newPos, oldCode, oldPos); err != nil || ok {
		t.Fatalf("第二次回滚：ok=%v err=%v, want 落空", ok, err)
	}
}

// TestQAR8ReassignRawPositionPredicate（边界）：位置码谓词是**逐字节**比较的 ——
// 库里旧值是小写/带空白时，只有传原样值才命中。
//
// 规划侧因此必须把 `equip_position_code` 原样带出（见 biz 的
// qa_r8_restage_test.go 的 TestQAR8RestageKeepsRawOldPositionForCAS）。
// 反过来（传归一后的大写值必须落空）**故意不在这里断言**：MySQL 的默认排序规则
// 大小写不敏感，断言它会在 47 上翻假，而 SQLite 上又必然成立 —— 这种测在错误
// 方言上的结论不能当契约。
func TestQAR8ReassignRawPositionPredicate(t *testing.T) {
	r, ctx := qaR8Repo(t)
	const rawPos = " acc-a-site-ln01 "
	const rawCode = "XT2-SB158-acc-a-site-ln01-0003"
	id := qaR8Seed(t, r, &mechops.Resource{
		ResourceCode: rawCode, LegacyCode: "ACC-LEGACY-888", Name: "车道控制器",
		ResourceType: "lane_device", SiteCode: "acc-a-site-ln01",
		EquipNameCode: "SB158", EquipPositionCode: rawPos, EquipPosition: "A 站入口",
		LabelsJSON: `[]`, CodeState: "approved",
	})
	ok, err := r.ReassignResourceCodeAndPosition(ctx, id, rawCode, rawPos,
		"XT2-SB158-AZ0351-0001", "AZ0351")
	if err != nil {
		t.Fatalf("原样谓词 CAS：%v", err)
	}
	if !ok {
		t.Fatal("传原样的 old_position_code 也落空了（两列谓词把原始值弄丢了吗）")
	}
	after := qaR8Load(t, r, id)
	if after.ResourceCode != "XT2-SB158-AZ0351-0001" || after.EquipPositionCode != "AZ0351" {
		t.Errorf("改后 code=%q pos=%q, want XT2-SB158-AZ0351-0001 / AZ0351",
			after.ResourceCode, after.EquipPositionCode)
	}
	// 新写入的两列必须是**传进来的原值**（store 不做归一/改写）。
	if after.EquipPositionCode != "AZ0351" {
		t.Errorf("equip_position_code = %q, want 逐字节等于入参 AZ0351", after.EquipPositionCode)
	}
	// 空入参守卫（四列全必填）：空串谓词不是"匹配不到"而是"批量误改"，必须 ErrInvalid。
	if ok, err := r.ReassignResourceCodeAndPosition(ctx, id,
		"XT2-SB158-AZ0351-0001", "", "XT2-SB158-AZ0351-0002", "AZ0351"); ok || !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("空 old_pos：ok=%v err=%v, want false / ErrInvalid", ok, err)
	}
	if got := qaR8Load(t, r, id).ResourceCode; got != "XT2-SB158-AZ0351-0001" {
		t.Errorf("空入参调用改动了行：%q", got)
	}
}
