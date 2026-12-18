package store

// ---------------------------------------------------------------------------
// T-66c 补码的**存储层**验证（真 SQLite；本机可跑）
//
// 这一组测的是"只有真库能回答"的东西（docs/17 §A-9）：
//
//	① 只写三列：equip_name_code / equip_position_code / equip_position ——
//	   updated_at / resource_code / legacy_code / code_state / lifecycle_state /
//	   labels_json / name / status 一个字节都不动
//	② CAS：两列都已有值 → RowsAffected=0（幂等）；半填行只填空的那一列
//	③ 取数：dom 过滤、limit、id 升序、软删行不参与
//	④ 站点名批量取（CodeMetaSiteNames）：含空名站点、跳软删、去重
//	⑤ 站点位置码字典条目（ListSitePositionEntries）：site_code 合规才进、
//	   空名回落站点码
//	⑥ revert：两列的 CAS 清空（含位置名）；重复 revert 落空；空谓词是参数错
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
)

// codeMetaTestRepo 建一套迁移好的库 + Repo。
func codeMetaTestRepo(t *testing.T) (*Repo, context.Context) {
	t.Helper()
	return New(codeRequestTestDB(t)), context.Background()
}

// codeMetaSeedSite 插一个站点（返回 id）。
func codeMetaSeedSite(t *testing.T, r *Repo, siteCode, nameZh, siteType, dom string) uint64 {
	t.Helper()
	s := &mechops.Site{
		SiteCode: siteCode, NameZh: nameZh, SiteType: siteType, Dom: dom,
		SectionCode: "SEC-1", PropsJSON: "{}", Enabled: true,
	}
	if err := r.ctx(context.Background()).Create(s).Error; err != nil {
		t.Fatalf("seed site %s: %v", siteCode, err)
	}
	return s.ID
}

// ① 只写三列（updated_at 等一律不动）。
func TestUpdateResourceCodeMetaTouchesOnlyThreeColumns(t *testing.T) {
	r, ctx := codeMetaTestRepo(t)
	id := recodeSeed(t, r, &mechops.Resource{
		ResourceCode: "XT1-OLD-0001", LegacyCode: "CAM-001", Name: "验收摄像机001",
		ResourceType: "camera", LabelsJSON: `["视频"]`, Dom: "dom:1",
		SiteCode: "ACC-A-SITE-TN01", Status: mechops.StatusOnline,
		LifecycleState: mechops.LifecycleInService, CodeState: "approved",
	})
	// 把 updated_at 钉成过去的时间：UpdateColumns(map) 不写 updated_at，这条断言
	// 就是那个区别的证据（换成 Updates 会把它刷成 now）。
	past := time.Now().Add(-72 * time.Hour).Truncate(time.Second)
	if err := r.ctx(ctx).Model(&mechops.Resource{}).Where("id = ?", id).
		UpdateColumn("updated_at", past).Error; err != nil {
		t.Fatalf("pin updated_at: %v", err)
	}
	before := recodeLoad(t, r, id)

	ok, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-TN01", "验收隧道TN01")
	if err != nil {
		t.Fatalf("UpdateResourceCodeMeta: %v", err)
	}
	if !ok {
		t.Fatal("applied=false, want true")
	}
	after := recodeLoad(t, r, id)
	if after.EquipNameCode != "SB006" || after.EquipPositionCode != "ACC-A-SITE-TN01" ||
		after.EquipPosition != "验收隧道TN01" {
		t.Errorf("三列 = (%q,%q,%q), want (SB006, ACC-A-SITE-TN01, 验收隧道TN01)",
			after.EquipNameCode, after.EquipPositionCode, after.EquipPosition)
	}
	for _, f := range []struct {
		name     string
		got, old string
	}{
		{"resource_code", after.ResourceCode, before.ResourceCode},
		{"legacy_code", after.LegacyCode, before.LegacyCode},
		{"name", after.Name, before.Name},
		{"resource_type", after.ResourceType, before.ResourceType},
		{"site_code", after.SiteCode, before.SiteCode},
		{"labels_json", after.LabelsJSON, before.LabelsJSON},
		{"status", after.Status, before.Status},
		{"lifecycle_state", after.LifecycleState, before.LifecycleState},
		{"code_state", after.CodeState, before.CodeState},
	} {
		if f.got != f.old {
			t.Errorf("%s 被改动了：%q → %q（补码只该写三列）", f.name, f.old, f.got)
		}
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("updated_at 被刷新了：%v → %v（补登记信息不是业务编辑）",
			before.UpdatedAt, after.UpdatedAt)
	}
}

// ② CAS：两列齐全 → 0 行（幂等）；半填行只填空的那一列。
func TestUpdateResourceCodeMetaHalfFilledAndIdempotent(t *testing.T) {
	r, ctx := codeMetaTestRepo(t)

	t.Run("两列齐全：第二次 applied=false", func(t *testing.T) {
		id := recodeSeed(t, r, &mechops.Resource{ResourceCode: "R-1"})
		ok, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-TN01", "验收隧道TN01")
		if err != nil || !ok {
			t.Fatalf("第一次：ok=%v err=%v", ok, err)
		}
		// 重跑同一份计划：两列都已有值 → 谓词为假 → 0 行。
		ok, err = r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-TN01", "验收隧道TN01")
		if err != nil {
			t.Fatalf("第二次: %v", err)
		}
		if ok {
			t.Error("第二次 applied=true（重跑会重复计数；幂等破了）")
		}
		got := recodeLoad(t, r, id)
		if got.EquipNameCode != "SB006" || got.EquipPositionCode != "ACC-A-SITE-TN01" {
			t.Errorf("重跑后两列 = (%q,%q)，不该被改动", got.EquipNameCode, got.EquipPositionCode)
		}
	})

	t.Run("半填（只有名称码）：只补位置码，名称码保持", func(t *testing.T) {
		id := recodeSeed(t, r, &mechops.Resource{
			ResourceCode: "R-2", EquipNameCode: "SB074",
		})
		ok, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-TN01", "验收隧道TN01")
		if err != nil || !ok {
			t.Fatalf("半填行补码：ok=%v err=%v（双空谓词会让它永远补不上）", ok, err)
		}
		got := recodeLoad(t, r, id)
		if got.EquipNameCode != "SB074" {
			t.Errorf("equip_name_code = %q, want 保持 SB074（已有一列不许被覆盖）", got.EquipNameCode)
		}
		if got.EquipPositionCode != "ACC-A-SITE-TN01" || got.EquipPosition != "验收隧道TN01" {
			t.Errorf("位置列 = (%q,%q), want 被补上", got.EquipPositionCode, got.EquipPosition)
		}
		// 补完之后再跑一次 → 0 行。
		ok, err = r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-TN01", "验收隧道TN01")
		if err != nil || ok {
			t.Errorf("补完再跑：ok=%v err=%v, want false/nil", ok, err)
		}
	})

	t.Run("半填（只有位置码）：只补名称码", func(t *testing.T) {
		id := recodeSeed(t, r, &mechops.Resource{
			ResourceCode: "R-3", EquipPositionCode: "ACC-A-SITE-TN01", EquipPosition: "验收隧道TN01",
		})
		ok, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "别的站点码", "别的站点")
		if err != nil || !ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
		got := recodeLoad(t, r, id)
		if got.EquipNameCode != "SB006" {
			t.Errorf("equip_name_code = %q, want SB006", got.EquipNameCode)
		}
		if got.EquipPositionCode != "ACC-A-SITE-TN01" || got.EquipPosition != "验收隧道TN01" {
			t.Errorf("位置列被覆盖成 (%q,%q)（半填行不该动已有列）", got.EquipPositionCode, got.EquipPosition)
		}
	})

	t.Run("软删行与不存在的行：applied=false", func(t *testing.T) {
		id := recodeSeed(t, r, &mechops.Resource{ResourceCode: "R-4"})
		if err := r.ctx(ctx).Where("id = ?", id).Delete(&mechops.Resource{}).Error; err != nil {
			t.Fatalf("soft delete: %v", err)
		}
		ok, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-TN01", "验收隧道TN01")
		if err != nil || ok {
			t.Errorf("软删行：ok=%v err=%v, want false/nil", ok, err)
		}
		ok, err = r.UpdateResourceCodeMeta(ctx, 987654, "SB006", "ACC-A-SITE-TN01", "验收隧道TN01")
		if err != nil || ok {
			t.Errorf("不存在的行：ok=%v err=%v, want false/nil", ok, err)
		}
	})

	t.Run("id=0 是参数错误", func(t *testing.T) {
		if _, err := r.UpdateResourceCodeMeta(ctx, 0, "SB006", "ACC-A-SITE-TN01", "x"); !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("err = %v, want errors.Is errs.ErrInvalid", err)
		}
	})

	// QA-R4 N-2：位置名只在"位置码也是我们补的"时才传（见 store 的注释）；
	// 这里钉 store 侧的行为 —— 传空名进去，`equip_position` 就保持空。
	t.Run("旧位置码非空 + 位置名空：不许把派生名写进去", func(t *testing.T) {
		id := recodeSeed(t, r, &mechops.Resource{
			ResourceCode: "R-N2", EquipPositionCode: "ACC-OLD-SITE", EquipPosition: "",
		})
		// 调用方（biz.PlanCodeMeta）在"旧位置码非空"时不传名字 → 第三个参数空串。
		ok, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-TN01", "")
		if err != nil || !ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
		got := recodeLoad(t, r, id)
		if got.EquipPosition != "" {
			t.Errorf("equip_position = %q, want 保持空串（位置码是别人填的，名字不该由"+
				" site_id 派生 —— 否则位置码 A、位置名 B 错配）", got.EquipPosition)
		}
		if got.EquipPositionCode != "ACC-OLD-SITE" {
			t.Errorf("equip_position_code = %q, want 保持 ACC-OLD-SITE", got.EquipPositionCode)
		}
		if got.EquipNameCode != "SB006" {
			t.Errorf("equip_name_code = %q, want 被补上 SB006", got.EquipNameCode)
		}
	})

	t.Run("两列全空：位置名正常写", func(t *testing.T) {
		id := recodeSeed(t, r, &mechops.Resource{ResourceCode: "R-N2B"})
		ok, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-TN01", "验收隧道TN01")
		if err != nil || !ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
		got := recodeLoad(t, r, id)
		if got.EquipPosition != "验收隧道TN01" || got.EquipPositionCode != "ACC-A-SITE-TN01" {
			t.Errorf("位置列 = (%q,%q), want 都被补上", got.EquipPositionCode, got.EquipPosition)
		}
	})
}

// ③ 取数：dom 过滤 / limit / id 升序 / 软删行不参与。
func TestListResourcesForCodeMeta(t *testing.T) {
	r, ctx := codeMetaTestRepo(t)
	a := recodeSeed(t, r, &mechops.Resource{ResourceCode: "CM-A", Dom: "dom:1", Name: "A", ResourceType: "camera"})
	b := recodeSeed(t, r, &mechops.Resource{ResourceCode: "CM-B", Dom: "dom:2", Name: "B", ResourceType: "camera"})
	gone := recodeSeed(t, r, &mechops.Resource{ResourceCode: "CM-C", Dom: "dom:1", Name: "C", ResourceType: "camera"})
	if err := r.ctx(ctx).Where("id = ?", gone).Delete(&mechops.Resource{}).Error; err != nil {
		t.Fatalf("soft delete: %v", err)
	}

	all, err := r.ListResourcesForCodeMeta(ctx, "", 0)
	if err != nil {
		t.Fatalf("ListResourcesForCodeMeta: %v", err)
	}
	if len(all) != 2 || all[0].ID != a || all[1].ID != b {
		t.Fatalf("全量 ⇒ %d 行（按 id 升序）, want [%d %d]（软删行不参与）", len(all), a, b)
	}
	one, err := r.ListResourcesForCodeMeta(ctx, "dom:2", 0)
	if err != nil {
		t.Fatalf("dom 过滤: %v", err)
	}
	if len(one) != 1 || one[0].ID != b {
		t.Fatalf("dom:2 ⇒ %d 行, want 只有 [%d]", len(one), b)
	}
	limited, err := r.ListResourcesForCodeMeta(ctx, "", 1)
	if err != nil {
		t.Fatalf("limit=1: %v", err)
	}
	if len(limited) != 1 || limited[0].ID != a {
		t.Fatalf("limit=1 ⇒ %d 行, want [%d]", len(limited), a)
	}
	// 列白名单里必须有规划要用的那几个字段（带出来是空串也算"取到了"）。
	if limited[0].ResourceType != "camera" || limited[0].Name != "A" {
		t.Errorf("取数缺列：type=%q name=%q", limited[0].ResourceType, limited[0].Name)
	}
}

// ④ 站点名批量取。
func TestCodeMetaSiteNames(t *testing.T) {
	r, ctx := codeMetaTestRepo(t)
	s1 := codeMetaSeedSite(t, r, "ACC-A-SITE-TN01", "验收隧道TN01", mechops.SiteTypeTunnel, "dom:1")
	s2 := codeMetaSeedSite(t, r, "ACC-A-SITE-ST01", "", mechops.SiteTypeTollStation, "dom:1")
	gone := codeMetaSeedSite(t, r, "ACC-A-SITE-GONE", "已软删站点", mechops.SiteTypeTunnel, "dom:1")
	if err := r.ctx(ctx).Where("id = ?", gone).Delete(&mechops.Site{}).Error; err != nil {
		t.Fatalf("soft delete site: %v", err)
	}

	names, err := r.CodeMetaSiteNames(ctx, []uint64{s1, s1, s2, gone, 0, 987654})
	if err != nil {
		t.Fatalf("CodeMetaSiteNames: %v", err)
	}
	if len(names) != 2 {
		t.Fatalf("map = %v, want 2 个键（去重 + 跳软删 + 跳 0/不存在）", names)
	}
	if got, ok := names[s1]; !ok || got != "验收隧道TN01" {
		t.Errorf("names[%d] = (%q,%v), want (验收隧道TN01,true)", s1, got, ok)
	}
	// 站点存在但 name_zh 为空 → **键必须还在**（调用方用"键在不在"判 no_site）。
	if got, ok := names[s2]; !ok || got != "" {
		t.Errorf("name_zh 为空的站点：(%q,%v), want (\u0022\u0022,true)（键在 = 站点行在）", got, ok)
	}
	if _, ok := names[gone]; ok {
		t.Error("软删的站点出现在 map 里（会被当成有站点）")
	}
	// 空入参直接返回空 map（不是 nil，也不是错误）。
	empty, err := r.CodeMetaSiteNames(ctx, nil)
	if err != nil {
		t.Fatalf("CodeMetaSiteNames(nil): %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Errorf("空入参 ⇒ %v, want 空 map", empty)
	}
}

// ⑤ 站点位置码字典条目：只收合规且非空的 site_code，空名回落站点码。
func TestListSitePositionEntries(t *testing.T) {
	r, ctx := codeMetaTestRepo(t)
	codeMetaSeedSite(t, r, "ACC-A-SITE-MOC", "验收管理中心A", mechops.SiteTypeManagementOffice, "dom:1")
	codeMetaSeedSite(t, r, "ACC-A-SITE-CAB01", "", mechops.SiteTypeCabinet, "dom:1")
	codeMetaSeedSite(t, r, "ACC-A-SITE-CAB01X", "超 16 字符的站点码", mechops.SiteTypeCabinet, "dom:1")
	codeMetaSeedSite(t, r, "", "没有站点码", mechops.SiteTypeTunnel, "dom:1")
	// QA-R4-01：站点码存成小写也要进位字典成**大写**（与 biz.CodeMetaPosition 的
	// ToUpper 同口径 —— 否则补出来的位置码是 ACC-…，字典里却是 acc-… →
	// 提交/审批路径判 code_dict_missing）。
	codeMetaSeedSite(t, r, "acc-b-sec1", "验收B-路段", mechops.SiteTypeSection, "dom:1")
	gone := codeMetaSeedSite(t, r, "ACC-A-SITE-GONE", "已软删", mechops.SiteTypeTunnel, "dom:1")
	if err := r.ctx(ctx).Where("id = ?", gone).Delete(&mechops.Site{}).Error; err != nil {
		t.Fatalf("soft delete site: %v", err)
	}

	entries, err := r.ListSitePositionEntries(ctx)
	if err != nil {
		t.Fatalf("ListSitePositionEntries: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("条目 = %v, want 3 条（超长码 / 空码 / 软删都要被过滤）", entries)
	}
	if entries[0].Code != "ACC-A-SITE-MOC" || entries[0].Name != "验收管理中心A" {
		t.Errorf("首条 = %+v, want ACC-A-SITE-MOC / 验收管理中心A", entries[0])
	}
	// name_zh 为空 → 位置名回落站点码（字典条目不能有空名字）。
	if entries[1].Code != "ACC-A-SITE-CAB01" || entries[1].Name != "ACC-A-SITE-CAB01" {
		t.Errorf("次条 = %+v, want 名称回落成站点码", entries[1])
	}
	// 小写站点码 → 字典条目是大写（位置名保持原样，只有**码**归一大写）。
	if entries[2].Code != "ACC-B-SEC1" || entries[2].Name != "验收B-路段" {
		t.Errorf("小写站点码那条 = %+v, want Code=ACC-B-SEC1（大写）/ Name=验收B-路段", entries[2])
	}
	// 字典条目必须过 equ_position 的形状校验（大写后仍然合规）。
	for _, e := range entries {
		if !biz.ValidDictCode(biz.DictTypeEquPosition, e.Code) {
			t.Errorf("条目 %+v 的码不是合法 equ_position 码（补出来会判 code_dict_missing）", e)
		}
	}
}

// ⑥ revert：两列的 CAS 清空（同时清位置名）；重复 revert 落空；空谓词是参数错。
func TestRevertResourceCodeMeta(t *testing.T) {
	r, ctx := codeMetaTestRepo(t)
	id := recodeSeed(t, r, &mechops.Resource{ResourceCode: "R-9"})
	if ok, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-TN01", "验收隧道TN01"); err != nil || !ok {
		t.Fatalf("准备步骤：ok=%v err=%v", ok, err)
	}
	ok, err := r.RevertResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-TN01")
	if err != nil || !ok {
		t.Fatalf("Revert: ok=%v err=%v", ok, err)
	}
	got := recodeLoad(t, r, id)
	if got.EquipNameCode != "" || got.EquipPositionCode != "" || got.EquipPosition != "" {
		t.Errorf("回滚后三列 = (%q,%q,%q), want 全空", got.EquipNameCode, got.EquipPositionCode, got.EquipPosition)
	}
	// 再回滚一次：谓词不成立（两列已经空了）→ 落空。
	ok, err = r.RevertResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-TN01")
	if err != nil {
		t.Fatalf("第二次 Revert: %v", err)
	}
	if ok {
		t.Error("第二次 revert 也 applied=true（应 cas_miss）")
	}
	// 谓词对不上（期间被别人改过）→ 落空，且不覆盖别人的值。
	id2 := recodeSeed(t, r, &mechops.Resource{
		ResourceCode: "R-10", EquipNameCode: "SB074", EquipPositionCode: "ACC-B-SEC1",
		EquipPosition: "验收B-路段",
	})
	ok, err = r.RevertResourceCodeMeta(ctx, id2, "SB006", "ACC-A-SITE-TN01")
	if err != nil || ok {
		t.Errorf("谓词不匹配：ok=%v err=%v, want false/nil", ok, err)
	}
	if got := recodeLoad(t, r, id2); got.EquipNameCode != "SB074" || got.EquipPositionCode != "ACC-B-SEC1" {
		t.Errorf("谓词不匹配却改动了值：(%q,%q)", got.EquipNameCode, got.EquipPositionCode)
	}
	// 参数校验：空谓词不能拿去清一批空行。
	if _, err := r.RevertResourceCodeMeta(ctx, id2, "", "ACC-B-SEC1"); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("空名称码 err = %v, want errors.Is errs.ErrInvalid", err)
	}
	if _, err := r.RevertResourceCodeMeta(ctx, 0, "SB006", "ACC-B-SEC1"); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("id=0 err = %v, want errors.Is errs.ErrInvalid", err)
	}
}
