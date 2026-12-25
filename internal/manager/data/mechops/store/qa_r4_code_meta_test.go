package store

// ---------------------------------------------------------------------------
// r4 / T-66c 的**独立**存储层验收（真 SQLite，`596bd6df`）
//
// 这一层只有真库能回答的四件事 + 一件字典：
//
//	ListResourcesForCodeMeta   live 行在哪（软删行不参与）、dom/limit 生效、列白名单
//	CodeMetaSiteNames          site_id → name_zh 一次批量取（去重、0 与软删不吃）
//	UpdateResourceCodeMeta     **只写三列 + 只填空列**（CASE + OR 谓词）的 CAS
//	RevertResourceCodeMeta     回滚是反向 CAS（两列都要比）
//	EnsureCodeDictEntries      幂等追加一版字典（撞 uk_code_dict_ver 重读重算）
//
// 纪律断言（docs/17 §A-5 / §A-4）：
//
//	① 只写 equip_name_code / equip_position_code / equip_position 三列：
//	   **updated_at 不变**、resource_code / legacy_code / code_state / lifecycle_state /
//	   labels_json / props_json / name / status 一个字节都不动、**asset_changes 不新增行**
//	② 只填空列：半填行（只有 name 或只有 position）补上空的那一列，已填列不被改
//	③ 幂等：第二次 applied=false 且值不变（旧值不被覆盖）
//	④ 软删行不被列表选中、也 update 不到（delete_marker 谓词）
//	⑤ 回滚：按 CSV 的两列 new_* 反向 CAS，回到空值；二次回退落空；值被改过 → 落空
//	⑥ 字典：新条目追加成新版本（version/added_codes_json/effective_at/owner/remark）、
//	   幂等 no-op、已有码（基础字典 + 历史版本）跳过、非法条目整批失败、>200 自动切版
//
// 夹具一律自建（qaR4*），不复用工程师的 code_meta_test.go / code_dict_extend_test.go。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// qaR4DB 建一套迁移好的库 + Repo（每个 *testing.T 一个独立内存库）。
func qaR4DB(t *testing.T) (*Repo, context.Context) {
	t.Helper()
	return New(codeRequestTestDB(t)), context.Background()
}

// qaR4Past 是"很久以前"的 updated_at：补码之后它必须原封不动。
var qaR4Past = time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)

// qaR4ResSeq 让每个夹具行有唯一主码（uk_res_code 是唯一的）。
var qaR4ResSeq atomic.Int64

// qaR4SiteSeq 让每个夹具站点有唯一 site_code（uk_sites_code 是唯一的）。
var qaR4SiteSeq atomic.Int64

// qaR4SeedRes 插一行资源并把它钉成"一条存量行"（两列码空、updated_at 是过去）。
func qaR4SeedRes(t *testing.T, r *Repo, row *mechops.Resource) uint64 {
	t.Helper()
	ctx := context.Background()
	if row.ResourceCode == "" {
		row.ResourceCode = fmt.Sprintf("QA-R4-RES-%04d", qaR4ResSeq.Add(1))
	}
	if row.Name == "" {
		row.Name = "B3 摄像机01"
	}
	if row.ResourceType == "" {
		row.ResourceType = "camera"
	}
	if row.SiteCode == "" {
		row.SiteCode = "ACC-A-SITE-CAB01"
	}
	if row.SectionCode == "" {
		row.SectionCode = "SEC-1"
	}
	if row.Dom == "" {
		row.Dom = qaR3DomA()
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
	if row.LabelsJSON == "" {
		row.LabelsJSON = `["存量","过渡期"]`
	}
	if row.PropsJSON == "" {
		row.PropsJSON = `{"ip":"10.0.0.1"}`
	}
	if err := r.ctx(ctx).Create(row).Error; err != nil {
		t.Fatalf("seed resource: %v", err)
	}
	// 钉住 updated_at（GORM 的 autoUpdateTime 会把它刷成 now）。
	if err := r.ctx(ctx).Model(&mechops.Resource{}).Where("id = ?", row.ID).
		UpdateColumn("updated_at", qaR4Past).Error; err != nil {
		t.Fatalf("pin updated_at: %v", err)
	}
	return row.ID
}

// qaR4Reload 重读一行（Unscoped：软删行也要读得到）。
func qaR4Reload(t *testing.T, r *Repo, id uint64) mechops.Resource {
	t.Helper()
	var out mechops.Resource
	if err := r.ctx(context.Background()).Unscoped().First(&out, id).Error; err != nil {
		t.Fatalf("reload resource %d: %v", id, err)
	}
	return out
}

// qaR4SeedSite 插一个站点（site_code 唯一）。
func qaR4SeedSite(t *testing.T, r *Repo, site *mechops.Site) uint64 {
	t.Helper()
	if site.SiteCode == "" {
		site.SiteCode = fmt.Sprintf("QA-R4-SITE-%03d", qaR4SiteSeq.Add(1))
	}
	// NameZh 不设缺省：有用例要造"站点在但 name_zh 为空"的形状。
	if site.SiteType == "" {
		site.SiteType = mechops.SiteTypeTollStation
	}
	if site.SectionCode == "" {
		site.SectionCode = "SEC-1"
	}
	if site.Dom == "" {
		site.Dom = qaR3DomA()
	}
	if site.PropsJSON == "" {
		site.PropsJSON = "{}"
	}
	if err := r.ctx(context.Background()).Create(site).Error; err != nil {
		t.Fatalf("seed site: %v", err)
	}
	return site.ID
}

// qaR4AssetChangeCount 数变更事件表的总行数（补码不该新增任何一行）。
func qaR4AssetChangeCount(t *testing.T, r *Repo) int64 {
	t.Helper()
	var n int64
	if err := r.ctx(context.Background()).Model(&mechops.AssetChange{}).Count(&n).Error; err != nil {
		t.Fatalf("count asset_changes: %v", err)
	}
	return n
}

// ---------------------------------------------------------------------------
// ① 只写三列
// ---------------------------------------------------------------------------

func TestQAR4UpdateCodeMetaTouchesOnlyThreeColumns(t *testing.T) {
	r, ctx := qaR4DB(t)
	id := qaR4SeedRes(t, r, &mechops.Resource{
		ResourceCode: "OLD-XT5-0001", LegacyCode: "LEGACY-XT5-0001",
		Name: "B3 摄像机01", Status: mechops.StatusDegraded,
		LabelsJSON: `["a","b"]`, PropsJSON: `{"k":"v"}`,
	})
	pre := qaR4Reload(t, r, id)
	if pre.EquipNameCode != "" || pre.EquipPositionCode != "" || pre.EquipPosition != "" {
		t.Fatalf("夹具前提不成立：存量行两列码应该是空串，得到 %q/%q/%q",
			pre.EquipNameCode, pre.EquipPositionCode, pre.EquipPosition)
	}
	changesBefore := qaR4AssetChangeCount(t, r)

	applied, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-CAB01", "47 验收站点")
	if err != nil {
		t.Fatalf("UpdateResourceCodeMeta: %v", err)
	}
	if !applied {
		t.Fatal("applied = false, want true（两列都空，应该填上）")
	}
	post := qaR4Reload(t, r, id)

	// 该写的三列。
	if post.EquipNameCode != "SB006" {
		t.Errorf("equip_name_code = %q, want SB006", post.EquipNameCode)
	}
	if post.EquipPositionCode != "ACC-A-SITE-CAB01" {
		t.Errorf("equip_position_code = %q, want ACC-A-SITE-CAB01", post.EquipPositionCode)
	}
	if post.EquipPosition != "47 验收站点" {
		t.Errorf("equip_position = %q, want 47 验收站点", post.EquipPosition)
	}
	// updated_at 一个字节都不动（补登记信息不是业务编辑，否则台账"最近更新"列被集体刷一遍）。
	if !post.UpdatedAt.Equal(pre.UpdatedAt) {
		t.Errorf("updated_at 被改了：%v → %v", pre.UpdatedAt, post.UpdatedAt)
	}
	if !post.UpdatedAt.Equal(qaR4Past) {
		t.Errorf("updated_at = %v, want 钉住的 %v", post.UpdatedAt, qaR4Past)
	}
	// 其余列一个字节都不动。
	unchanged := []struct {
		name     string
		got, old string
	}{
		{"resource_code", post.ResourceCode, pre.ResourceCode},
		{"legacy_code", post.LegacyCode, pre.LegacyCode},
		{"code_state", post.CodeState, pre.CodeState},
		{"lifecycle_state", post.LifecycleState, pre.LifecycleState},
		{"labels_json", post.LabelsJSON, pre.LabelsJSON},
		{"props_json", post.PropsJSON, pre.PropsJSON},
		{"name", post.Name, pre.Name},
		{"status", post.Status, pre.Status},
		{"resource_type", post.ResourceType, pre.ResourceType},
		{"site_code", post.SiteCode, pre.SiteCode},
		{"dom", post.Dom, pre.Dom},
	}
	for _, u := range unchanged {
		if u.got != u.old {
			t.Errorf("%s 被改了：%q → %q", u.name, u.old, u.got)
		}
	}
	// 不写 asset_changes（不是一次业务编辑）。
	if got := qaR4AssetChangeCount(t, r); got != changesBefore {
		t.Errorf("asset_changes 新增了 %d 行，want 0（补码不该进变更事件流）", got-changesBefore)
	}
	// 软删标记没被顺手清掉、也没有被软删。
	if post.DeleteMarker != 0 {
		t.Errorf("delete_marker = %d, want 0", post.DeleteMarker)
	}
}

// ---------------------------------------------------------------------------
// ② 只填空列（半填行） + ③ 幂等
// ---------------------------------------------------------------------------

func TestQAR4UpdateCodeMetaHalfFilledAndIdempotent(t *testing.T) {
	r, ctx := qaR4DB(t)

	t.Run("只填了名称码 → 只补位置码与位置名", func(t *testing.T) {
		id := qaR4SeedRes(t, r, &mechops.Resource{
			Name: "半填-只有名称码", EquipNameCode: "SB010",
		})
		applied, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-CAB01", "47 验收站点")
		if err != nil {
			t.Fatalf("UpdateResourceCodeMeta: %v", err)
		}
		if !applied {
			t.Fatal("applied = false, want true（有一列空着就该被补上）")
		}
		post := qaR4Reload(t, r, id)
		if post.EquipNameCode != "SB010" {
			t.Errorf("equip_name_code = %q, want 旧值 SB010（已有值不能被覆盖）", post.EquipNameCode)
		}
		if post.EquipPositionCode != "ACC-A-SITE-CAB01" || post.EquipPosition != "47 验收站点" {
			t.Errorf("位置列没补上：%q / %q", post.EquipPositionCode, post.EquipPosition)
		}
	})

	t.Run("只填了位置码与位置名 → 只补名称码", func(t *testing.T) {
		id := qaR4SeedRes(t, r, &mechops.Resource{
			Name: "半填-只有位置码", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道",
		})
		applied, err := r.UpdateResourceCodeMeta(ctx, id, "SB039", "ACC-A-SITE-CAB01", "47 验收站点")
		if err != nil {
			t.Fatalf("UpdateResourceCodeMeta: %v", err)
		}
		if !applied {
			t.Fatal("applied = false, want true")
		}
		post := qaR4Reload(t, r, id)
		if post.EquipNameCode != "SB039" {
			t.Errorf("equip_name_code = %q, want SB039", post.EquipNameCode)
		}
		if post.EquipPositionCode != "ST-T01" {
			t.Errorf("equip_position_code = %q, want 旧值 ST-T01（不覆盖已有位置码）", post.EquipPositionCode)
		}
		if post.EquipPosition != "蜀山隧道" {
			t.Errorf("equip_position = %q, want 旧值 蜀山隧道", post.EquipPosition)
		}
	})

	t.Run("两列都已有值 → applied=false 且什么都不改", func(t *testing.T) {
		id := qaR4SeedRes(t, r, &mechops.Resource{
			Name: "已齐全", EquipNameCode: "SB010", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道",
		})
		applied, err := r.UpdateResourceCodeMeta(ctx, id, "SB999", "ZZZ-9999", "别的站点")
		if err != nil {
			t.Fatalf("UpdateResourceCodeMeta: %v", err)
		}
		if applied {
			t.Fatal("applied = true, want false（两列都有值 = 0 行受影响 = 幂等）")
		}
		post := qaR4Reload(t, r, id)
		if post.EquipNameCode != "SB010" || post.EquipPositionCode != "ST-T01" || post.EquipPosition != "蜀山隧道" {
			t.Errorf("旧值被覆盖了：%q/%q/%q", post.EquipNameCode, post.EquipPositionCode, post.EquipPosition)
		}
	})

	t.Run("幂等：连跑两次第二次 applied=false", func(t *testing.T) {
		id := qaR4SeedRes(t, r, &mechops.Resource{Name: "幂等行"})
		first, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-CAB01", "47 验收站点")
		if err != nil || !first {
			t.Fatalf("第一次 applied=%v err=%v, want true/nil", first, err)
		}
		second, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-CAB01", "47 验收站点")
		if err != nil {
			t.Fatalf("第二次 err = %v", err)
		}
		if second {
			t.Error("第二次 applied = true, want false（重跑必须零写入）")
		}
		// 换一组值再来一次：依旧是 0 行（两列都非空）。
		third, err := r.UpdateResourceCodeMeta(ctx, id, "SB178", "OTHER-SITE", "另一个")
		if err != nil {
			t.Fatalf("第三次 err = %v", err)
		}
		if third {
			t.Error("第三次 applied = true, want false")
		}
		post := qaR4Reload(t, r, id)
		if post.EquipNameCode != "SB006" || post.EquipPositionCode != "ACC-A-SITE-CAB01" {
			t.Errorf("值被第三次调用改了：%q/%q", post.EquipNameCode, post.EquipPositionCode)
		}
	})

	t.Run("软删行 update 不到", func(t *testing.T) {
		id := qaR4SeedRes(t, r, &mechops.Resource{Name: "软删行"})
		if err := r.ctx(ctx).Where("id = ?", id).Delete(&mechops.Resource{}).Error; err != nil {
			t.Fatalf("soft delete: %v", err)
		}
		applied, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-CAB01", "47 验收站点")
		if err != nil {
			t.Fatalf("UpdateResourceCodeMeta(soft deleted): %v", err)
		}
		if applied {
			t.Error("applied = true, want false（软删行不该被补码）")
		}
		post := qaR4Reload(t, r, id)
		if post.EquipNameCode != "" || post.EquipPositionCode != "" {
			t.Errorf("软删行被写了：%q/%q", post.EquipNameCode, post.EquipPositionCode)
		}
	})

	t.Run("id=0 → ErrInvalid", func(t *testing.T) {
		if _, err := r.UpdateResourceCodeMeta(ctx, 0, "SB006", "ACC-A-SITE-CAB01", "x"); !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("err = %v, want errors.Is errs.ErrInvalid", err)
		}
	})

	t.Run("不存在的 id → applied=false 且不报错（CAS 语义）", func(t *testing.T) {
		applied, err := r.UpdateResourceCodeMeta(ctx, 987654321, "SB006", "ACC-A-SITE-CAB01", "x")
		if err != nil {
			t.Errorf("err = %v, want nil（0 行受影响不是错误）", err)
		}
		if applied {
			t.Error("applied = true, want false")
		}
	})
}

// TestQAR4UpdateCodeMetaDoesNotInventPosName 是 QA N-2 的存储侧钉子：
// **位置名不该盖在别人填的位置码上**。
//
// 症状（半填行的一种）：`equip_position_code` 已有值（比如别人按另一条链路填的
// `ST-T01`），`equip_position`（可读位置名）为空。旧行为会在补名称码时顺手把
// "按 site_id 派生的站点名"写进 `equip_position` → 台账上出现"位置码是 A、
// 位置名是 B"的错配。
//
// 修法在 biz 侧（`PlanCodeMeta` 只在旧位置码为空时派生 `PosName`），store 侧
// 只保证"传空名字就写空名字"。这里按调用方的两种形状钉住：
//
//	① 位置码有值 + 位置名空 + 传空名字 → 名称码照补、位置码不覆盖、**位置名保持空**；
//	② 两列全空 → 位置名照写（正路径不退化）。
func TestQAR4UpdateCodeMetaDoesNotInventPosName(t *testing.T) {
	r, ctx := qaR4DB(t)

	t.Run("位置码有值 + 位置名空 → 不写入派生来的位置名", func(t *testing.T) {
		id := qaR4SeedRes(t, r, &mechops.Resource{
			Name: "半填-位置码有值", EquipPositionCode: "ST-T01",
		})
		applied, err := r.UpdateResourceCodeMeta(ctx, id, "SB039", "ACC-A-SITE-CAB01", "")
		if err != nil {
			t.Fatalf("UpdateResourceCodeMeta: %v", err)
		}
		if !applied {
			t.Fatal("applied = false, want true（名称码那列还空着，该被补上）")
		}
		post := qaR4Reload(t, r, id)
		if post.EquipNameCode != "SB039" {
			t.Errorf("equip_name_code = %q, want SB039", post.EquipNameCode)
		}
		if post.EquipPositionCode != "ST-T01" {
			t.Errorf("equip_position_code = %q, want 旧值 ST-T01（不许覆盖别人填的位置码）", post.EquipPositionCode)
		}
		if post.EquipPosition != "" {
			t.Errorf("equip_position = %q, want 空（派生名属于另一个位置语义，会写出「位置码 A / 位置名 B」）",
				post.EquipPosition)
		}
	})

	t.Run("两列全空 → 位置名照写（正路径不退化）", func(t *testing.T) {
		id := qaR4SeedRes(t, r, &mechops.Resource{Name: "全空行"})
		applied, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-CAB01", "47 验收站点")
		if err != nil {
			t.Fatalf("UpdateResourceCodeMeta: %v", err)
		}
		if !applied {
			t.Fatal("applied = false, want true")
		}
		post := qaR4Reload(t, r, id)
		if post.EquipPosition != "47 验收站点" {
			t.Errorf("equip_position = %q, want 47 验收站点", post.EquipPosition)
		}
		if post.EquipNameCode != "SB006" || post.EquipPositionCode != "ACC-A-SITE-CAB01" {
			t.Errorf("两码 = %q/%q, want SB006/ACC-A-SITE-CAB01", post.EquipNameCode, post.EquipPositionCode)
		}
	})
}

// ---------------------------------------------------------------------------
// ④ 取数：ListResourcesForCodeMeta
// ---------------------------------------------------------------------------

func TestQAR4ListResourcesForCodeMeta(t *testing.T) {
	r, ctx := qaR4DB(t)
	live1 := qaR4SeedRes(t, r, &mechops.Resource{Name: "活1", Dom: "dom:qa-r4-a"})
	live2 := qaR4SeedRes(t, r, &mechops.Resource{Name: "活2", Dom: "dom:qa-r4-a"})
	other := qaR4SeedRes(t, r, &mechops.Resource{Name: "别的中心", Dom: "dom:qa-r4-b"})
	gone := qaR4SeedRes(t, r, &mechops.Resource{Name: "软删", Dom: "dom:qa-r4-a"})
	if err := r.ctx(ctx).Where("id = ?", gone).Delete(&mechops.Resource{}).Error; err != nil {
		t.Fatalf("soft delete: %v", err)
	}

	all, err := r.ListResourcesForCodeMeta(ctx, "", 0)
	if err != nil {
		t.Fatalf("ListResourcesForCodeMeta: %v", err)
	}
	gotIDs := make([]uint64, 0, len(all))
	for _, row := range all {
		gotIDs = append(gotIDs, row.ID)
	}
	for _, id := range gotIDs {
		if id == gone {
			t.Errorf("软删行 %d 出现在补码清单里", id)
		}
	}
	if len(all) != 3 {
		t.Errorf("全量取到 %d 行, want 3（3 活 + 1 软删不算）", len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i-1].ID >= all[i].ID {
			t.Errorf("未按 id 升序：%d 在 %d 之前", all[i-1].ID, all[i].ID)
		}
	}

	// dom 过滤。
	onlyA, err := r.ListResourcesForCodeMeta(ctx, "dom:qa-r4-a", 0)
	if err != nil {
		t.Fatalf("ListResourcesForCodeMeta(dom): %v", err)
	}
	if len(onlyA) != 2 {
		t.Errorf("dom:qa-r4-a 取到 %d 行, want 2", len(onlyA))
	}
	for _, row := range onlyA {
		if row.Dom != "dom:qa-r4-a" {
			t.Errorf("dom 过滤失效：拿到 %q", row.Dom)
		}
	}

	// limit 生效（取 id 最小的 1 行 = 最早插的那行）。
	limited, err := r.ListResourcesForCodeMeta(ctx, "", 1)
	if err != nil {
		t.Fatalf("ListResourcesForCodeMeta(limit): %v", err)
	}
	if len(limited) != 1 {
		t.Fatalf("limit=1 取到 %d 行", len(limited))
	}
	if limited[0].ID != live1 {
		t.Errorf("limit=1 取到 id=%d, want %d（必须是最小的 id）", limited[0].ID, live1)
	}
	_ = live2

	// 投影列：规划要用的列必须在，且值可读。
	found := false
	for _, row := range all {
		if row.ID == other {
			found = true
			if row.Name != "别的中心" || row.ResourceType != "camera" ||
				row.SiteCode != "ACC-A-SITE-CAB01" || row.Dom != "dom:qa-r4-b" {
				t.Errorf("投影字段不对：%+v", row)
			}
			if row.EquipNameCode != "" || row.EquipPositionCode != "" {
				t.Errorf("存量行两列码应为空：%q/%q", row.EquipNameCode, row.EquipPositionCode)
			}
		}
	}
	if !found {
		t.Fatalf("没取到 id=%d", other)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 站点名一次批量取 + equ_position 条目现读
// ---------------------------------------------------------------------------

func TestQAR4CodeMetaSiteNames(t *testing.T) {
	r, ctx := qaR4DB(t)
	s1 := qaR4SeedSite(t, r, &mechops.Site{SiteCode: "ACC-A-SITE-CAB01", NameZh: "47 验收站点"})
	s2 := qaR4SeedSite(t, r, &mechops.Site{SiteCode: "ACC-A-SITE-CAB02", NameZh: ""}) // 站点在、名字空
	gone := qaR4SeedSite(t, r, &mechops.Site{SiteCode: "ACC-A-SITE-CAB03", NameZh: "已删站点"})
	if err := r.ctx(ctx).Where("id = ?", gone).Delete(&mechops.Site{}).Error; err != nil {
		t.Fatalf("soft delete site: %v", err)
	}

	names, err := r.CodeMetaSiteNames(ctx, []uint64{s1, s1, s2, 0, gone, 987654})
	if err != nil {
		t.Fatalf("CodeMetaSiteNames: %v", err)
	}
	if got := names[s1]; got != "47 验收站点" {
		t.Errorf("names[%d] = %q, want 47 验收站点", s1, got)
	}
	// 站点在但 name_zh 空 → **键必须在**（调用方用"键在不在"判站点行在不在），值 ""。
	name2, ok := names[s2]
	if !ok {
		t.Error("站点在但 name_zh 为空时，键丢了（会被误判成 no_site）")
	} else if name2 != "" {
		t.Errorf("names[%d] = %q, want 空串", s2, name2)
	}
	// 软删站点、不存在的 id、id=0 都不该出现在 map 里。
	if _, ok := names[gone]; ok {
		t.Error("已软删的站点出现在 map 里（该被当成 no_site）")
	}
	if _, ok := names[987654]; ok {
		t.Error("不存在的站点出现在 map 里")
	}
	if _, ok := names[0]; ok {
		t.Error("id=0 出现在 map 里（site_id 为 0 的行不该进 IN 列表）")
	}
	if len(names) != 2 {
		t.Errorf("map 有 %d 个键, want 2", len(names))
	}

	// 空输入 → 空 map 且不报错（零行也要能跑完）。
	empty, err := r.CodeMetaSiteNames(ctx, nil)
	if err != nil {
		t.Fatalf("CodeMetaSiteNames(nil): %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("空输入返回 %d 个键", len(empty))
	}
	// 全是 0 → 同样空 map（site_id 全为 0 的库不能因为 IN () 炸）。
	zeros, err := r.CodeMetaSiteNames(ctx, []uint64{0, 0})
	if err != nil {
		t.Fatalf("CodeMetaSiteNames(zeros): %v", err)
	}
	if len(zeros) != 0 {
		t.Errorf("全 0 输入返回 %d 个键", len(zeros))
	}
}

func TestQAR4ListSitePositionEntries(t *testing.T) {
	r, ctx := qaR4DB(t)
	qaR4SeedSite(t, r, &mechops.Site{SiteCode: "ACC-A-SITE-CAB01", NameZh: "47 验收站点"})
	qaR4SeedSite(t, r, &mechops.Site{SiteCode: "ACC-A-SITE-CAB02", NameZh: ""})
	// 站点码为空的那一行：走原始 Create（qaR4SeedSite 会给空码补一个缺省码）。
	emptyCode := &mechops.Site{
		SiteCode: "", NameZh: "没有站点码", SiteType: mechops.SiteTypeTollStation,
		SectionCode: "SEC-1", Dom: qaR3DomA(), PropsJSON: "{}",
	}
	if err := r.ctx(ctx).Create(emptyCode).Error; err != nil {
		t.Fatalf("seed site (empty code): %v", err)
	}
	qaR4SeedSite(t, r, &mechops.Site{SiteCode: "ACC-A-SITE-CAB01X", NameZh: "超 16 字符"}) // 跳过
	gone := qaR4SeedSite(t, r, &mechops.Site{SiteCode: "ACC-A-SITE-CAB09", NameZh: "已软删"})
	if err := r.ctx(ctx).Where("id = ?", gone).Delete(&mechops.Site{}).Error; err != nil {
		t.Fatalf("soft delete site: %v", err)
	}
	// 小写（且带空白）的站点码：字典条目必须归一成大写（QA-R4-01，见函数尾的硬断言）。
	qaR4SeedSite(t, r, &mechops.Site{SiteCode: "acc-a-site-cab05", NameZh: "小写站点"})
	qaR4SeedSite(t, r, &mechops.Site{SiteCode: "  acc-b-site-tn09  ", NameZh: "带空白小写"})

	entries, err := r.ListSitePositionEntries(ctx)
	if err != nil {
		t.Fatalf("ListSitePositionEntries: %v", err)
	}
	byCode := map[string]string{}
	for _, e := range entries {
		if _, dup := byCode[e.Code]; dup {
			t.Errorf("条目 %q 重复（同一版里两个同码）", e.Code)
		}
		byCode[e.Code] = e.Name
		if !biz.ValidDictCode(biz.DictTypeEquPosition, e.Code) {
			t.Errorf("条目码 %q 不是合法的 equ_position 码（字典里放不合法码 = 后续校验自相矛盾）", e.Code)
		}
		if strings.TrimSpace(e.Name) == "" {
			t.Errorf("条目 %q 缺名称", e.Code)
		}
	}
	if got := byCode["ACC-A-SITE-CAB01"]; got != "47 验收站点" {
		t.Errorf("ACC-A-SITE-CAB01 → %q, want 47 验收站点", got)
	}
	// name_zh 为空 → 名称回落成站点码（字典列表里不能是一列空白）。
	if got, ok := byCode["ACC-A-SITE-CAB02"]; !ok || got != "ACC-A-SITE-CAB02" {
		t.Errorf("ACC-A-SITE-CAB02 → %q（ok=%v）, want 回落成站点码", got, ok)
	}
	if _, ok := byCode[""]; ok {
		t.Error("空站点码进了字典条目（应该在进库前被 ValidDictCode 挡掉）")
	}
	if _, ok := byCode["ACC-A-SITE-CAB01X"]; ok {
		t.Error("17 字符的站点码进了字典条目（超 16 上限）")
	}
	if _, ok := byCode["ACC-A-SITE-CAB09"]; ok {
		t.Error("已软删站点进了字典条目")
	}
	if len(byCode) != 4 {
		t.Errorf("条目 %d 条, want 4（2 正常 + 2 小写归一后）；实际=%v", len(byCode), byCode)
	}

	// --- QA-R4-01（硬断言）：字典条目码必须与 biz.CodeMetaPosition **同口径大写** ---
	//
	// 为什么必须是硬断言：`CodeMetaPosition` 把派生出的位置码 `ToUpper` 写进资源的
	// `equip_position_code`，字典条目若留着站点表里的原始大小写，两处就对不上 →
	// 补出来的码过不了 `DictHasCode` → 后续提交/审批判 `code_dict_missing`
	// （"补了码却字典不认"）。这里钉三件事：
	//
	//	① 小写/带空白的站点码 → 条目码是大写、**名字保持原样**（名不该被大写）；
	//	② 小写条目不得残留（否则大小写两套并存 = 两个"同码"）；
	//	③ 端到端：派生值 == 条目码，且进字典后 `DictHasCode` 立即可用。
	if got, ok := byCode["ACC-A-SITE-CAB05"]; !ok {
		t.Errorf("小写站点码没归一成大写条目：缺 ACC-A-SITE-CAB05（实际=%v）", byCode)
	} else if got != "小写站点" {
		t.Errorf("ACC-A-SITE-CAB05 的名字 = %q, want 小写站点（名字不该被大写）", got)
	}
	if _, ok := byCode["ACC-B-SITE-TN09"]; !ok {
		t.Errorf("带空白的站点码没归一成大写条目：缺 ACC-B-SITE-TN09（实际=%v）", byCode)
	}
	if _, ok := byCode["acc-a-site-cab05"]; ok {
		t.Error("字典里仍有小写条目 acc-a-site-cab05（与 CodeMetaPosition 的 ToUpper 不同口径）")
	}
	posCode, _, posReason := biz.CodeMetaPosition("acc-a-site-cab05", "小写站点")
	if posReason != "" {
		t.Fatalf("CodeMetaPosition(小写站点码) reason = %q, want 空", posReason)
	}
	if got := byCode[posCode]; got != "小写站点" {
		t.Errorf("派生值 %q 在字典条目里的名字 = %q, want 小写站点（两处必须同码）", posCode, got)
	}
	if res, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquPosition, entries, 0, "qa", "QA-R4-01"); err != nil {
		t.Fatalf("EnsureCodeDictEntries: %v", err)
	} else if !res.Created || res.Added != len(entries) {
		t.Errorf("Created=%v Added=%d, want true/%d", res.Created, res.Added, len(entries))
	}
	posVersions, err := r.ListDictVersions(ctx, biz.DictTypeEquPosition)
	if err != nil {
		t.Fatalf("ListDictVersions: %v", err)
	}
	if !biz.DictHasCode(biz.DictTypeEquPosition, posCode, posVersions, time.Now()) {
		t.Errorf("DictHasCode(%s) = false（字典不认 → 后续提交判 code_dict_missing）", posCode)
	}
}

// ---------------------------------------------------------------------------
// ⑥ 回滚（反向 CAS）
// ---------------------------------------------------------------------------

func TestQAR4RevertResourceCodeMeta(t *testing.T) {
	r, ctx := qaR4DB(t)

	t.Run("按 CSV 的两列 new_* 反向 CAS → 回到空值；二次回退落空", func(t *testing.T) {
		id := qaR4SeedRes(t, r, &mechops.Resource{Name: "回滚行"})
		if applied, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-CAB01", "47 验收站点"); err != nil || !applied {
			t.Fatalf("前置补码失败：applied=%v err=%v", applied, err)
		}
		applied, err := r.RevertResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-CAB01")
		if err != nil {
			t.Fatalf("RevertResourceCodeMeta: %v", err)
		}
		if !applied {
			t.Fatal("applied = false, want true（谓词成立：现在挂的就是这组值）")
		}
		post := qaR4Reload(t, r, id)
		if post.EquipNameCode != "" || post.EquipPositionCode != "" || post.EquipPosition != "" {
			t.Errorf("回滚后三列没清干净：%q/%q/%q（只清位置码会留下没有码的位置名）",
				post.EquipNameCode, post.EquipPositionCode, post.EquipPosition)
		}
		// 第二次回退：谓词已经不成立（两列是空串）→ 落空。
		again, err := r.RevertResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-CAB01")
		if err != nil {
			t.Fatalf("第二次 RevertResourceCodeMeta err = %v", err)
		}
		if again {
			t.Error("第二次 applied = true, want false（回滚不幂等，第二次必须落空）")
		}
	})

	t.Run("期间被改成别的值 → 落空且不覆盖别人的改动", func(t *testing.T) {
		id := qaR4SeedRes(t, r, &mechops.Resource{Name: "被别人改过"})
		if _, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-CAB01", "47 验收站点"); err != nil {
			t.Fatalf("补码: %v", err)
		}
		// 别人把这行改成了 SB178（审批/人工改）。
		if err := r.ctx(ctx).Model(&mechops.Resource{}).Where("id = ?", id).
			UpdateColumns(map[string]any{"equip_name_code": "SB178"}).Error; err != nil {
			t.Fatalf("simulate other change: %v", err)
		}
		applied, err := r.RevertResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-CAB01")
		if err != nil {
			t.Fatalf("RevertResourceCodeMeta: %v", err)
		}
		if applied {
			t.Error("applied = true, want false（值不是我们补的那组，不许清）")
		}
		post := qaR4Reload(t, r, id)
		if post.EquipNameCode != "SB178" || post.EquipPositionCode != "ACC-A-SITE-CAB01" {
			t.Errorf("别人的改动被清了：%q/%q", post.EquipNameCode, post.EquipPositionCode)
		}
	})

	t.Run("软删行回滚不到", func(t *testing.T) {
		id := qaR4SeedRes(t, r, &mechops.Resource{Name: "回滚-软删"})
		if _, err := r.UpdateResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-CAB01", "47 验收站点"); err != nil {
			t.Fatalf("补码: %v", err)
		}
		if err := r.ctx(ctx).Where("id = ?", id).Delete(&mechops.Resource{}).Error; err != nil {
			t.Fatalf("soft delete: %v", err)
		}
		applied, err := r.RevertResourceCodeMeta(ctx, id, "SB006", "ACC-A-SITE-CAB01")
		if err != nil {
			t.Fatalf("RevertResourceCodeMeta: %v", err)
		}
		if applied {
			t.Error("applied = true, want false（软删行不该被回滚）")
		}
	})

	t.Run("参数校验：id=0 与空码 → ErrInvalid", func(t *testing.T) {
		if _, err := r.RevertResourceCodeMeta(ctx, 0, "SB006", "ACC-A-SITE-CAB01"); !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("id=0 err = %v, want ErrInvalid", err)
		}
		if _, err := r.RevertResourceCodeMeta(ctx, 1, "", "ACC-A-SITE-CAB01"); !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("空名称码 err = %v, want ErrInvalid（空串没法当谓词）", err)
		}
		if _, err := r.RevertResourceCodeMeta(ctx, 1, "SB006", "  "); !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("空位置码 err = %v, want ErrInvalid", err)
		}
	})
}

// ---------------------------------------------------------------------------
// ⑦ 字典幂等追加（EnsureCodeDictEntries）
// ---------------------------------------------------------------------------

func TestQAR4EnsureCodeDictEntriesAppendsVersion(t *testing.T) {
	r, ctx := qaR4DB(t)
	const owner = "qa-r4"

	// 迁移会先播 v1（内置基线 8 条 equ_name / 11 条 equ_position，ensureCodeDictV1），
	// 所以 T-66c 追加的是 **v2**（docs/18 §4 的口径）。
	before, err := r.ListDictVersions(ctx, biz.DictTypeEquName)
	if err != nil {
		t.Fatalf("ListDictVersions(before): %v", err)
	}
	if len(before) != 1 || before[0].Version != "v1" {
		t.Fatalf("夹具前提：迁移后的 equ_name 应有且只有 v1，得到 %d 版", len(before))
	}
	v1Entries := biz.ParseDictEntries(before[0].AddedCodesJSON)
	if len(v1Entries) != len(biz.SeededDict(biz.DictTypeEquName)) {
		t.Fatalf("v1 条目 %d 条, want %d（内置基线）", len(v1Entries), len(biz.SeededDict(biz.DictTypeEquName)))
	}

	res, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquName, biz.CodeMetaNewEquNameEntries,
		0, owner, biz.CodeMetaDictRemarkEquName)
	if err != nil {
		t.Fatalf("EnsureCodeDictEntries: %v", err)
	}
	if !res.Created {
		t.Fatal("Created = false, want true（库里还没有这 11 条，必须追加一版）")
	}
	if res.Version != "v2" {
		t.Errorf("Version = %q, want v2（v1 是迁移播的内置基线）", res.Version)
	}
	if res.Added != 11 || res.Skipped != 0 {
		t.Errorf("Added=%d Skipped=%d, want 11/0", res.Added, res.Skipped)
	}
	if len(res.Entries) != 11 {
		t.Errorf("Entries = %d 条, want 11", len(res.Entries))
	}

	versions, err := r.ListDictVersions(ctx, biz.DictTypeEquName)
	if err != nil {
		t.Fatalf("ListDictVersions: %v", err)
	}
	if len(versions) != 2 {
		t.Fatalf("版本 %d 个, want 2（v1 基线 + v2 追加）", len(versions))
	}
	v := versions[0] // ListDictVersions 是 id desc：第一个就是最新版
	if v.Version != "v2" || v.DictType != biz.DictTypeEquName {
		t.Errorf("版本行 = %s/%s, want equ_name/v2（最新版在最前）", v.DictType, v.Version)
	}
	if v.Owner != owner {
		t.Errorf("owner = %q, want %q（审计里要看得出是谁加的）", v.Owner, owner)
	}
	if v.Remark != biz.CodeMetaDictRemarkEquName {
		t.Errorf("remark = %q, want %q", v.Remark, biz.CodeMetaDictRemarkEquName)
	}
	// 立即生效（不排期）：字典变更走版本，但补码用的码必须"今天就能用"。
	if v.EffectiveAt.IsZero() {
		t.Error("effective_at 是零值（字典表 NOT NULL，且 v.EffectiveAt 决定可用性）")
	}
	if v.EffectiveAt.After(time.Now().Add(time.Minute)) {
		t.Errorf("effective_at = %v 在未来（补出来的码会不可用）", v.EffectiveAt)
	}
	// added_codes_json 的内容与顺序。
	gotEntries := biz.ParseDictEntries(v.AddedCodesJSON)
	if len(gotEntries) != 11 {
		t.Fatalf("added_codes_json 解出 %d 条, want 11", len(gotEntries))
	}
	for i, e := range gotEntries {
		if e != biz.CodeMetaNewEquNameEntries[i] {
			t.Errorf("第 %d 条 = %+v, want %+v", i, e, biz.CodeMetaNewEquNameEntries[i])
		}
	}
	// 立即可用：DictHasCode 必须认这些码（否则提交/审批判 code_dict_missing）。
	now := time.Now()
	for _, e := range biz.CodeMetaNewEquNameEntries {
		if !biz.DictHasCode(biz.DictTypeEquName, e.Code, versions, now) {
			t.Errorf("DictHasCode(%s) = false，新版本应立即可用", e.Code)
		}
		if biz.SeededDictName(biz.DictTypeEquName, e.Code) != "" {
			t.Errorf("%s 已在基础字典里（夹具前提不成立）", e.Code)
		}
	}
	// 候选清单里能看到（400 CODE_DICT_MISSING 的 data.candidates）。
	cands := map[string]bool{}
	for _, c := range biz.DictCandidates(biz.DictTypeEquName, versions, now) {
		cands[c] = true
	}
	for _, e := range biz.CodeMetaNewEquNameEntries {
		if !cands[e.Code] {
			t.Errorf("DictCandidates 缺 %s", e.Code)
		}
	}
	// 基础字典的码仍然在候选里（并集，不是替换）。
	if !cands["SB010"] {
		t.Error("DictCandidates 丢了基础字典的 SB010")
	}

	// --- 幂等：第二次 no-op ---
	res2, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquName, biz.CodeMetaNewEquNameEntries,
		0, owner, biz.CodeMetaDictRemarkEquName)
	if err != nil {
		t.Fatalf("第二次 EnsureCodeDictEntries: %v", err)
	}
	if res2.Created {
		t.Error("第二次 Created = true, want false（幂等 no-op）")
	}
	if res2.Added != 0 {
		t.Errorf("第二次 Added = %d, want 0", res2.Added)
	}
	if res2.Version != "v2" {
		t.Errorf("第二次 Version = %q, want 当前最新版本 v2", res2.Version)
	}
	if res2.Skipped != 11 {
		t.Errorf("第二次 Skipped = %d, want 11", res2.Skipped)
	}
	if len(res2.Entries) != 0 {
		t.Errorf("第二次 Entries = %d 条, want 0（没写就不该报写入条目）", len(res2.Entries))
	}
	versions2, err := r.ListDictVersions(ctx, biz.DictTypeEquName)
	if err != nil {
		t.Fatalf("ListDictVersions: %v", err)
	}
	if len(versions2) != 2 {
		t.Errorf("幂等调用后又多出了版本：%d 个, want 2（v1 基线 + v2）", len(versions2))
	}

	// --- 第三个调用：一批里既有已有码（SB002 基础字典 / SB006 上一版）又有新码 ---
	res3, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquName, []biz.DictEntry{
		{Code: "SB002", Name: "车道控制器"}, // 基础字典
		{Code: "SB006", Name: "摄像机"},   // 上一版
		{Code: "SB999", Name: "QA 专用测试设备"},
		{Code: "SB999", Name: "QA 专用测试设备"}, // 批内重复
		{Code: "SB998", Name: "QA 专用测试设备 2"},
	}, 0, owner, "QA r4：已有码跳过 + 批内重复")
	if err != nil {
		t.Fatalf("第三次 EnsureCodeDictEntries: %v", err)
	}
	if !res3.Created {
		t.Fatal("第三次 Created = false, want true（有新码就该建新版本）")
	}
	if res3.Version != "v3" {
		t.Errorf("第三次 Version = %q, want v3", res3.Version)
	}
	if res3.Added != 2 {
		t.Errorf("第三次 Added = %d, want 2（只加 SB999/SB998）", res3.Added)
	}
	if res3.Skipped != 3 {
		t.Errorf("第三次 Skipped = %d, want 3（SB002 + SB006 + 批内重复的 SB999）", res3.Skipped)
	}
	versions3, err := r.ListDictVersions(ctx, biz.DictTypeEquName)
	if err != nil {
		t.Fatalf("ListDictVersions: %v", err)
	}
	if len(versions3) != 3 {
		t.Fatalf("版本 %d 个, want 3（v1 基线 + v2 这 11 条 + v3 这 2 条）", len(versions3))
	}
	v3 := ""
	for _, vv := range versions3 {
		if vv.Version == "v3" {
			v3 = vv.AddedCodesJSON
		}
	}
	got3 := biz.ParseDictEntries(v3)
	if len(got3) != 2 || got3[0].Code != "SB999" || got3[1].Code != "SB998" {
		t.Errorf("v3 的条目 = %+v, want [SB999 SB998]", got3)
	}
}

func TestQAR4EnsureCodeDictEntriesEdges(t *testing.T) {
	r, ctx := qaR4DB(t)

	t.Run("非法 dict_type → ErrInvalid", func(t *testing.T) {
		_, err := r.EnsureCodeDictEntries(ctx, "equ_names", biz.CodeMetaNewEquNameEntries, 0, "qa", "x")
		if !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("err = %v, want errors.Is errs.ErrInvalid", err)
		}
	})

	t.Run("空 entries → no-op，返回当前版本号（不是错误）", func(t *testing.T) {
		before, _ := r.ListDictVersions(ctx, biz.DictTypeEquPosition)
		res, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquPosition, nil, 0, "qa", "空清单")
		if err != nil {
			t.Fatalf("err = %v, want nil（「这个中心一个站点都没有」不是参数错）", err)
		}
		if res.Created {
			t.Error("Created = true, want false")
		}
		if res.Version != "v1" {
			t.Errorf("Version = %q, want 当前最新版本 v1（迁移播的内置基线）", res.Version)
		}
		if res.Added != 0 || res.Skipped != 0 {
			t.Errorf("Added=%d Skipped=%d, want 0/0", res.Added, res.Skipped)
		}
		after, _ := r.ListDictVersions(ctx, biz.DictTypeEquPosition)
		if len(after) != len(before) {
			t.Errorf("空清单竟然建出了新版本：%d → %d 版", len(before), len(after))
		}
	})

	t.Run("整批校验：有一条不合法就整批失败且零写入", func(t *testing.T) {
		cases := []struct {
			name    string
			entries []biz.DictEntry
		}{
			{"码形状不合 SBxxx", []biz.DictEntry{{Code: "SB006", Name: "摄像机"}, {Code: "SB1", Name: "短码"}}},
			{"名称缺失", []biz.DictEntry{{Code: "SB006", Name: "摄像机"}, {Code: "SB131", Name: "  "}}},
			{"名称超 128", []biz.DictEntry{{Code: "SB132", Name: strings.Repeat("长", 129)}}},
			{"空码", []biz.DictEntry{{Code: "  ", Name: "空码"}}},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				before, _ := r.ListDictVersions(ctx, biz.DictTypeEquName)
				_, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquName, c.entries, 0, "qa", "校验")
				if !errors.Is(err, errs.ErrInvalid) {
					t.Errorf("err = %v, want errors.Is errs.ErrInvalid（半个字典比没有字典更难查）", err)
				}
				after, _ := r.ListDictVersions(ctx, biz.DictTypeEquName)
				if len(after) != len(before) {
					t.Errorf("校验失败却建了新版本：%d → %d 版（部分写入）", len(before), len(after))
				}
			})
		}
	})

	t.Run("码名两端空白被归一后入库", func(t *testing.T) {
		res, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeComponent, []biz.DictEntry{
			{Code: "  CMP-001  ", Name: "  部件一  "},
		}, 0, "  qa  ", "  备注  ")
		if err != nil {
			t.Fatalf("EnsureCodeDictEntries: %v", err)
		}
		if res.Added != 1 {
			t.Fatalf("Added = %d, want 1", res.Added)
		}
		if res.Entries[0].Code != "CMP-001" || res.Entries[0].Name != "部件一" {
			t.Errorf("归一后 = %+v", res.Entries[0])
		}
		versions, _ := r.ListDictVersions(ctx, biz.DictTypeComponent)
		if len(versions) != 1 {
			t.Fatalf("版本 %d 个, want 1", len(versions))
		}
		if versions[0].Owner != "qa" {
			t.Errorf("owner = %q, want 已去空白的 qa", versions[0].Owner)
		}
		if versions[0].Remark != "备注" {
			t.Errorf("remark = %q, want 已去空白的 备注", versions[0].Remark)
		}
	})

	t.Run("每次调用只动自己那个 dict_type（互不串版本）", func(t *testing.T) {
		if _, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeAttribute,
			[]biz.DictEntry{{Code: "ATTR-001", Name: "属性一"}}, 0, "qa", "attr"); err != nil {
			t.Fatalf("attr: %v", err)
		}
		v, _ := r.MaxDictVersion(ctx, biz.DictTypeAttribute)
		if v != "v1" {
			t.Errorf("attribute 最新版本 = %q, want v1", v)
		}
		v2, _ := r.MaxDictVersion(ctx, biz.DictTypeComponent)
		if v2 != "v1" {
			t.Errorf("component 最新版本 = %q, want v1（另一个字典不该被推进）", v2)
		}
	})
}

// TestQAR4EnsureCodeDictEntriesChunksOver200 单版 200 条上限：超了自动切版。
func TestQAR4EnsureCodeDictEntriesChunksOver200(t *testing.T) {
	r, ctx := qaR4DB(t)
	entries := make([]biz.DictEntry, 0, 210)
	for i := 1; i <= 210; i++ {
		entries = append(entries, biz.DictEntry{Code: fmt.Sprintf("P%04d", i), Name: fmt.Sprintf("点位 %d", i)})
	}
	res, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquPosition, entries, 0, "qa", "210 条")
	if err != nil {
		t.Fatalf("EnsureCodeDictEntries(210): %v", err)
	}
	if !res.Created {
		t.Fatal("Created = false, want true")
	}
	if res.Added != 210 {
		t.Errorf("Added = %d, want 210（切版不该丢条目）", res.Added)
	}
	if res.Version != "v3" {
		t.Errorf("Version = %q, want v3（v1 是迁移播的内置基线，200 条 → v2，余 10 条 → v3）", res.Version)
	}
	versions, err := r.ListDictVersions(ctx, biz.DictTypeEquPosition)
	if err != nil {
		t.Fatalf("ListDictVersions: %v", err)
	}
	// v1 是迁移播的内置基线（11 条 ST-*），本次调用只该新增 v2 / v3 两版。
	if len(versions) != 3 {
		t.Fatalf("版本 %d 个, want 3（v1 基线 + v2 200 条 + v3 10 条）", len(versions))
	}
	total := 0
	seen := map[string]bool{}
	for _, v := range versions {
		es := biz.ParseDictEntries(v.AddedCodesJSON)
		if v.Version == "v1" {
			continue // 内置基线不算本次写入
		}
		if len(es) > 200 {
			t.Errorf("版本 %s 有 %d 条（单版上限 200）", v.Version, len(es))
		}
		total += len(es)
		for _, e := range es {
			if seen[e.Code] {
				t.Errorf("条目 %q 出现在两个版本里", e.Code)
			}
			seen[e.Code] = true
		}
	}
	if total != 210 || len(seen) != 210 {
		t.Errorf("落库条目 %d 条（去重后 %d）, want 210", total, len(seen))
	}
	// 210 条全都立即可用。
	now := time.Now()
	for _, code := range []string{"P0001", "P0200", "P0201", "P0210"} {
		if !biz.DictHasCode(biz.DictTypeEquPosition, code, versions, now) {
			t.Errorf("DictHasCode(%s) = false", code)
		}
	}
}

// TestQAR4EnsureCodeDictEntriesConcurrent 两次并发调用：幂等不变式。
//
// SQLite（共享缓存内存库）在并发写下可能报 "table is locked"：那是测试环境限制，
// 不是被测逻辑的失败 —— 这里只断言"不丢条目、单版内不重复、至少写进去一次"，
// 并且**记录下来**一个已知的窄窗口（见下）。
//
// ⚠️ QA-R4-02 = **Known Low（主理人已裁定本轮不修，已记 docs/13 §14.8.6 与 docs/17）**：
// `EnsureCodeDictEntries` 里的「ListDictVersions → MaxDictVersion」是**两次独立读**、
// 没有包在事务里。并发下可能出现：B 的 ListDictVersions 只看到 v1（toAdd = 11 条），
// 随后 A 提交 v2，B 再读 MaxDictVersion 拿到 v2 → 算出 next=v3 并把**同一批 11 条**
// 又写进 v3。这时 uk_code_dict_ver 兜不住（版本号不同，不撞键），结果同一个码出现在
// 两个版本里。影响面窄（要两个 backfill 进程同时跑；本子命令是运维单人跑），且
// DictCodeExists / DictHasCode / DictCandidates（已去重）的结论不变，只是版本表里
// 多了一份重复条目。**这里不断言失败**（会把定向回归染红），只记日志 —— 日志里的
// "跨版本重复码" 就是这个 Known Low 的观测量（修好后它应该恒为 0）。
//
// 留给后续的修法（两点坑）：① `toAdd` 与 `next` 必须来自**同一快照**（读版本 + 算
// 下一版 + 建版同事务，或建版后复核 DictCodeExists 回退）；② 别把 `MaxDictVersion`
// （Unscoped：软删版本不复用号）替换成 `versions[0].Version` —— 那会重新启用被撤掉的
// 版本号。
func TestQAR4EnsureCodeDictEntriesConcurrent(t *testing.T) {
	r, ctx := qaR4DB(t)

	var wg sync.WaitGroup
	results := make([]biz.DictExtendResult, 2)
	errsOf := make([]error, 2)
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errsOf[i] = r.EnsureCodeDictEntries(ctx, biz.DictTypeEquName,
				biz.CodeMetaNewEquNameEntries, 0, "qa", biz.CodeMetaDictRemarkEquName)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errsOf {
		if err != nil && !strings.Contains(strings.ToLower(err.Error()), "lock") {
			t.Fatalf("并发第 %d 次返回意料外的错误：%v", i, err)
		}
	}
	versions, err := r.ListDictVersions(ctx, biz.DictTypeEquName)
	if err != nil {
		t.Fatalf("ListDictVersions: %v", err)
	}
	seenNew := map[string]int{}
	for _, v := range versions {
		es := biz.ParseDictEntries(v.AddedCodesJSON)
		if v.Version == "v1" {
			continue // 迁移播的内置基线
		}
		inVersion := map[string]bool{}
		for _, e := range es {
			if inVersion[e.Code] {
				t.Errorf("版本 %s 里同码 %q 出现两次（一版内自重复）", v.Version, e.Code)
			}
			inVersion[e.Code] = true
			seenNew[e.Code]++
		}
	}
	if len(seenNew) != 11 {
		t.Errorf("并发写入后字典里有 %d 个新码, want 11（并发不得丢条目）", len(seenNew))
	}
	for _, e := range biz.CodeMetaNewEquNameEntries {
		if seenNew[e.Code] == 0 {
			t.Errorf("条目 %s 没写进任何版本（并发下丢条目）", e.Code)
		}
	}
	// 至少有一次是 Created=true（否则等于两次都没写 → 幂等出口被走了两次 = 丢数据）。
	created := 0
	for _, res := range results {
		if res.Created {
			created++
		}
	}
	if created == 0 {
		t.Error("两次并发都没有 Created=true（11 条一条都没写进去）")
	}
	// QA-R4-02：同码进多版（当前实现的已知窄窗口，记日志不判失败）。
	dups := 0
	for _, n := range seenNew {
		if n > 1 {
			dups++
		}
	}
	t.Logf("并发结果：Created 次数=%d，版本数=%d，跨版本重复码=%d（QA-R4-02 的观测量）",
		created, len(versions), dups)
}
