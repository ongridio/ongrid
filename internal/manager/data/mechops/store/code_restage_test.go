package store

// ---------------------------------------------------------------------------
// C2（docs/21 §4.2）的**存储层**验证（真 SQLite；本机可跑）
//
// 这一组测的是"只有真库能回答"的东西：
//
//	① 两列同改成功：resource_code 与 equip_position_code 一起变，
//	   legacy_code / equip_position（位置名称）/ labels_json / code_state /
//	   status / updated_at **一个字节都不动**，也不写 asset_changes
//	② 两列**都**进 CAS 谓词：old_code 不符 → 0 行；old_position 不符 → 0 行
//	③ 软删行不被改（delete_marker = 0 在谓词里）
//	④ 撞既有活码（uk_res_code）→ 返回 errs.ErrConflict，不静默
//	⑤ 入参不全（空串谓词）→ errs.ErrInvalid，不冒险
//	⑥ ListResourcesForRestage 多带 site_code（C2 的位置段要从它查映射），
//	   且软删行不被选中
//
// 用词与 biz 的 code_restage_test.go 分开：那边测规划与摘要，这边测落库。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// restageSeed 插一行"47 形态"的存量资源（位置段是 ACC-* 站点码）。
func restageSeed(t *testing.T, r *Repo, siteCode, oldPos, oldCode string) uint64 {
	t.Helper()
	return recodeSeed(t, r, &mechops.Resource{
		ResourceCode: oldCode, LegacyCode: "ACC-LEGACY-001", Name: "射流风机 1#",
		ResourceType: "tunnel_device", SiteCode: siteCode,
		LabelsJSON: `["通风"]`, EquipNameCode: "SB010",
		EquipPositionCode: oldPos, EquipPosition: "1216 隧道",
		Status: mechops.StatusOnline, LifecycleState: mechops.LifecycleInService,
		CodeState: "approved",
	})
}

// restagePinUpdatedAt 把 updated_at 钉成一个过去的时间（GORM 的 Update/Updates
// 会刷它，UpdateColumns 不会 —— 这条断言就是那个区别的证据）。
func restagePinUpdatedAt(t *testing.T, r *Repo, id uint64) {
	t.Helper()
	past := time.Now().Add(-72 * time.Hour).Truncate(time.Second)
	if err := r.ctx(context.Background()).Model(&mechops.Resource{}).Where("id = ?", id).
		UpdateColumn("updated_at", past).Error; err != nil {
		t.Fatalf("pin updated_at: %v", err)
	}
}

// TestReassignResourceCodeAndPositionTouchesOnlyTwoColumns（①）：两列同改，其余逐列未变。
func TestReassignResourceCodeAndPositionTouchesOnlyTwoColumns(t *testing.T) {
	r, ctx := recodeTestRepo(t)
	id := restageSeed(t, r, "ACC-1216-TUN", "ACC-1216-TUN", "XT5-SB010-ACC-1216-TUN-0004")
	restagePinUpdatedAt(t, r, id)
	before := recodeLoad(t, r, id)

	ok, err := r.ReassignResourceCodeAndPosition(ctx, id,
		"XT5-SB010-ACC-1216-TUN-0004", "ACC-1216-TUN",
		"XT5-SB010-AZ0599-0001", "AZ0599")
	if err != nil {
		t.Fatalf("ReassignResourceCodeAndPosition: %v", err)
	}
	if !ok {
		t.Fatal("ReassignResourceCodeAndPosition applied=false, want true")
	}
	after := recodeLoad(t, r, id)
	if after.ResourceCode != "XT5-SB010-AZ0599-0001" {
		t.Errorf("resource_code = %q, want XT5-SB010-AZ0599-0001", after.ResourceCode)
	}
	if after.EquipPositionCode != "AZ0599" {
		t.Errorf("equip_position_code = %q, want AZ0599（两列同改：只改主码会让两列互不自洽）",
			after.EquipPositionCode)
	}
	for _, f := range []struct {
		name     string
		got, old string
	}{
		// legacy_code 是"迁移前的旧平台码"，C2 不动它（docs/21 §5.3）。
		{"legacy_code", after.LegacyCode, before.LegacyCode},
		// equip_position（**位置名称**列）不动：共码之后它是站点可读性的唯一承载。
		{"equip_position", after.EquipPosition, before.EquipPosition},
		{"equip_name_code", after.EquipNameCode, before.EquipNameCode},
		{"labels_json", after.LabelsJSON, before.LabelsJSON},
		{"code_state", after.CodeState, before.CodeState},
		{"status", after.Status, before.Status},
		{"lifecycle_state", after.LifecycleState, before.LifecycleState},
		{"name", after.Name, before.Name},
		{"site_code", after.SiteCode, before.SiteCode},
		{"dom", after.Dom, before.Dom},
	} {
		if f.got != f.old {
			t.Errorf("%s 被改动了：%q → %q（只该改 resource_code 与 equip_position_code）",
				f.name, f.old, f.got)
		}
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("updated_at 被刷新了：%v → %v（重赋不是业务编辑，不该刷 modified 时间）",
			before.UpdatedAt, after.UpdatedAt)
	}
	// 不写 asset_changes：重赋不是一次"资产变更"业务事件（与 T-66b 同纪律）。
	// 这张表在隔离库上不一定存在，所以只断言"没为这次改动新增行"是做不到的 ——
	// 改为断言方法本身不碰它：只写两列（上面 11 列逐列比对 + updated_at 已覆盖）。
}

// TestReassignResourceCodeAndPositionCASMissOnPosition（②）：old_position 不符 →
// 0 行受影响，**绝不**覆盖别人刚改过的位置码。
func TestReassignResourceCodeAndPositionCASMissOnPosition(t *testing.T) {
	r, ctx := recodeTestRepo(t)
	id := restageSeed(t, r, "ACC-1216-TUN", "ACC-1216-TUN", "XT5-SB010-ACC-1216-TUN-0004")
	// 模拟"别人先把位置码改了"（主码没动）：只有位置码这一半谓词会落空。
	if err := r.ctx(ctx).Model(&mechops.Resource{}).Where("id = ?", id).
		UpdateColumn("equip_position_code", "ACC-B-TUN1").Error; err != nil {
		t.Fatalf("准备步骤失败：%v", err)
	}
	ok, err := r.ReassignResourceCodeAndPosition(ctx, id,
		"XT5-SB010-ACC-1216-TUN-0004", "ACC-1216-TUN",
		"XT5-SB010-AZ0599-0009", "AZ0599")
	if err != nil {
		t.Fatalf("ReassignResourceCodeAndPosition(CAS miss): %v", err)
	}
	if ok {
		t.Fatal("位置码已被改过，居然还改成功了（两列谓词少了位置码这一半 → 会覆盖别人的改动）")
	}
	after := recodeLoad(t, r, id)
	if after.EquipPositionCode != "ACC-B-TUN1" {
		t.Errorf("equip_position_code = %q, want ACC-B-TUN1（没改成就不该动）", after.EquipPositionCode)
	}
	if after.ResourceCode != "XT5-SB010-ACC-1216-TUN-0004" {
		t.Errorf("resource_code = %q, want 原码（CAS 落空时一行都不该动）", after.ResourceCode)
	}
}

// TestReassignResourceCodeAndPositionCASMissOnCode（②）：old_code 不符 → 0 行。
func TestReassignResourceCodeAndPositionCASMissOnCode(t *testing.T) {
	r, ctx := recodeTestRepo(t)
	id := restageSeed(t, r, "ACC-1216-TUN", "ACC-1216-TUN", "XT5-SB010-ACC-1216-TUN-0004")
	// 先用正确的旧值改一次，再用**过期的**旧值改第二次（模拟重跑 / 并发）。
	if ok, err := r.ReassignResourceCodeAndPosition(ctx, id,
		"XT5-SB010-ACC-1216-TUN-0004", "ACC-1216-TUN",
		"XT5-SB010-AZ0599-0001", "AZ0599"); err != nil || !ok {
		t.Fatalf("准备步骤失败：ok=%v err=%v", ok, err)
	}
	ok, err := r.ReassignResourceCodeAndPosition(ctx, id,
		"XT5-SB010-ACC-1216-TUN-0004", "ACC-1216-TUN",
		"XT5-SB010-AZ0599-0002", "AZ0599")
	if err != nil {
		t.Fatalf("ReassignResourceCodeAndPosition(过期旧值): %v", err)
	}
	if ok {
		t.Fatal("用过期 old_code 居然改成功了（CAS 没生效 → 重跑会把已改的行再改一次）")
	}
	after := recodeLoad(t, r, id)
	if after.ResourceCode != "XT5-SB010-AZ0599-0001" || after.EquipPositionCode != "AZ0599" {
		t.Errorf("落空后行被改动了：code=%q pos=%q", after.ResourceCode, after.EquipPositionCode)
	}
	// 幂等：正确旧值的第二次调用必须落空（第二次 applay 的 applied=0 就靠这个）。
	if ok, err := r.ReassignResourceCodeAndPosition(ctx, id,
		"XT5-SB010-AZ0599-0001", "AZ0599", "XT5-SB010-AZ0599-0003", "AZ0599"); err != nil || !ok {
		t.Fatalf("沿新值再改一次失败：ok=%v err=%v", ok, err)
	}
}

// TestReassignResourceCodeAndPositionSkipsSoftDeleted（③）：软删行一行都不动。
func TestReassignResourceCodeAndPositionSkipsSoftDeleted(t *testing.T) {
	r, ctx := recodeTestRepo(t)
	id := restageSeed(t, r, "ACC-1216-TUN", "ACC-1216-TUN", "XT5-SB010-ACC-1216-TUN-0004")
	if err := r.ctx(ctx).Where("id = ?", id).Delete(&mechops.Resource{}).Error; err != nil {
		t.Fatalf("soft delete: %v", err)
	}
	ok, err := r.ReassignResourceCodeAndPosition(ctx, id,
		"XT5-SB010-ACC-1216-TUN-0004", "ACC-1216-TUN",
		"XT5-SB010-AZ0599-0001", "AZ0599")
	if err != nil {
		t.Fatalf("ReassignResourceCodeAndPosition(软删行): %v", err)
	}
	if ok {
		t.Fatal("软删行被改了（谓词里少了 delete_marker = 0）")
	}
}

// TestReassignResourceCodeAndPositionDuplicateKey（④）：目标码已被另一个活行占用
// → errs.ErrConflict（调用方记 conflict/duplicate），不静默换号。
func TestReassignResourceCodeAndPositionDuplicateKey(t *testing.T) {
	r, ctx := recodeTestRepo(t)
	id := restageSeed(t, r, "ACC-1216-TUN", "ACC-1216-TUN", "XT5-SB010-ACC-1216-TUN-0004")
	// 另一个活行已经占了我们要写的号。
	restageSeed(t, r, "ACC-B-TUN1", "ACC-B-TUN1", "XT5-SB010-AZ0599-0007")

	ok, err := r.ReassignResourceCodeAndPosition(ctx, id,
		"XT5-SB010-ACC-1216-TUN-0004", "ACC-1216-TUN",
		"XT5-SB010-AZ0599-0007", "AZ0599")
	if err == nil {
		t.Fatalf("撞 uk_res_code 居然没报错（ok=%v）—— 静默换号会让 CSV 与库里对不上", ok)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("撞键的错误 = %v, want errs.ErrConflict（调用方按它记 conflict/duplicate）", err)
	}
	after := recodeLoad(t, r, id)
	if after.ResourceCode != "XT5-SB010-ACC-1216-TUN-0004" {
		t.Errorf("resource_code = %q, want 原码（撞键时不得改）", after.ResourceCode)
	}
}

// TestReassignResourceCodeAndPositionRejectsEmptyPredicate（⑤）：空串谓词不是
// "匹配不到"，而是"把一批空位置码的行一起改掉"的隐患 → ErrInvalid。
func TestReassignResourceCodeAndPositionRejectsEmptyPredicate(t *testing.T) {
	r, ctx := recodeTestRepo(t)
	id := restageSeed(t, r, "ACC-1216-TUN", "ACC-1216-TUN", "XT5-SB010-ACC-1216-TUN-0004")
	cases := []struct {
		name                             string
		id                               uint64
		oldCode, oldPos, newCode, newPos string
	}{
		{"id=0", 0, "A", "AZ0599", "B", "AZ0399"},
		{"old_code 空", id, "", "ACC-1216-TUN", "XT5-SB010-AZ0599-0001", "AZ0599"},
		{"old_pos 空", id, "XT5-SB010-ACC-1216-TUN-0004", "", "XT5-SB010-AZ0599-0001", "AZ0599"},
		{"new_code 空", id, "XT5-SB010-ACC-1216-TUN-0004", "ACC-1216-TUN", "", "AZ0599"},
		{"new_pos 空", id, "XT5-SB010-ACC-1216-TUN-0004", "ACC-1216-TUN", "XT5-SB010-AZ0599-0001", ""},
		{"全空白", id, "   ", "  ", " ", "\t"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ok, err := r.ReassignResourceCodeAndPosition(ctx, c.id, c.oldCode, c.oldPos, c.newCode, c.newPos)
			if ok {
				t.Fatal("空入参居然 applied=true")
			}
			if !errors.Is(err, errs.ErrInvalid) {
				t.Fatalf("err = %v, want errs.ErrInvalid", err)
			}
		})
	}
	// 一行都没被改。
	after := recodeLoad(t, r, id)
	if after.EquipPositionCode != "ACC-1216-TUN" || after.ResourceCode != "XT5-SB010-ACC-1216-TUN-0004" {
		t.Errorf("空入参调用改动了行：code=%q pos=%q", after.ResourceCode, after.EquipPositionCode)
	}
}

// TestListResourcesForRestageCarriesSiteCode（⑥）：C2 的位置段按 site_code 查
// 映射表 —— 这一列必须在取数结果里；软删行不选、dom/limit 生效。
func TestListResourcesForRestageCarriesSiteCode(t *testing.T) {
	r, ctx := recodeTestRepo(t)
	a := restageSeed(t, r, "ACC-1216-TUN", "ACC-1216-TUN", "XT5-SB010-ACC-1216-TUN-0004")
	b := recodeSeed(t, r, &mechops.Resource{
		ResourceCode: "XT1-SB006-ACC-A-SITE-CAB01-0002", SiteCode: "ACC-A-SITE-CAB01",
		Dom: "dom:2", ResourceType: "camera", EquipNameCode: "SB006",
		EquipPositionCode: "ACC-A-SITE-CAB01",
	})
	deleted := restageSeed(t, r, "ACC-B-TUN1", "ACC-B-TUN1", "XT5-SB010-ACC-B-TUN1-0003")
	if err := r.ctx(ctx).Where("id = ?", deleted).Delete(&mechops.Resource{}).Error; err != nil {
		t.Fatalf("soft delete: %v", err)
	}

	rows, err := r.ListResourcesForRestage(ctx, "", 0)
	if err != nil {
		t.Fatalf("ListResourcesForRestage: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("全量 ⇒ %v, want [%d %d]（软删行不选、按 id 升序）", recodeIDs(rows), a, b)
	}
	if rows[0].SiteCode != "ACC-1216-TUN" || rows[0].EquipPositionCode != "ACC-1216-TUN" {
		t.Errorf("取了 site_code=%q equip_position_code=%q, want ACC-1216-TUN / ACC-1216-TUN（两个都在列白名单里）",
			rows[0].SiteCode, rows[0].EquipPositionCode)
	}
	// dom 过滤。
	dom2, err := r.ListResourcesForRestage(ctx, "dom:2", 0)
	if err != nil {
		t.Fatalf("ListResourcesForRestage(dom:2): %v", err)
	}
	if len(dom2) != 1 || dom2[0].ID != b {
		t.Fatalf("dom:2 ⇒ %v, want [%d]", recodeIDs(dom2), b)
	}
	// limit 试跑。
	one, err := r.ListResourcesForRestage(ctx, "", 1)
	if err != nil {
		t.Fatalf("ListResourcesForRestage(limit=1): %v", err)
	}
	if len(one) != 1 || one[0].ID != a {
		t.Fatalf("limit=1 ⇒ %v, want [%d]", recodeIDs(one), a)
	}
	// 已占号（含软删行）：软删行的号不许被回收 —— 规划的 reserved 判据就是这个集合。
	reserved, err := r.ListReservedCodes(ctx)
	if err != nil {
		t.Fatalf("ListReservedCodes: %v", err)
	}
	if _, ok := reserved["XT5-SB010-ACC-B-TUN1-0003"]; !ok {
		t.Error("软删行的主码不在 reserved 里（新号可能撞上它，标签还贴在现场）")
	}
}
