package store

// ---------------------------------------------------------------------------
// r3 / T-66b 的**存储层**独立验收（真 SQLite）：单行 CAS 只改 resource_code
//
// 这一层只有三件事，而它们都必须是"只有真库能回答"的（docs/15 §6.4 / §6.5）：
//
//	ListResourcesForRecode   live 行在哪、按什么顺序（软删行不参与）
//	ListReservedCodes        哪些主码已经被占（**含软删行**：标签还贴在现场）
//	ApplyResourceRecode      这一行现在还挂着 oldCode 吗（CAS；不是就 RowsAffected=0）
//
// 断言清单：
//
//	① 只碰 resource_code：legacy_code / name / status / updated_at / labels_json
//	   一个字节都不动
//	② CAS：别人先改过 → applied=false，且不覆盖
//	③ 幂等：连跑两次 → 第二次 applied=false（行已不挂旧码），跳过不重复改
//	④ 软删行不被列表选中、但它的码仍在 reserved 里
//	⑤ dom 过滤只影响该中心；空 dom = 全部；limit 生效
//	⑥ 撞既有活码 → errs.ErrConflict（不静默换号）
//	⑦ 回滚方向同样是 CAS（RollbackResourceRecode）
//
// 用词与工程师的 `code_reassign_test.go` 分开（qaR3* 前缀），夹具自建。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// qaR3RecodeRepo 建一套迁移好的库 + Repo。
func qaR3RecodeRepo(t *testing.T) (*Repo, context.Context) {
	t.Helper()
	db := codeRequestTestDB(t)
	return New(db), context.Background()
}

// qaR3PastTime 是一个"很久以前"的时间戳：重赋之后它必须原封不动。
var qaR3PastTime = time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)

// qaR3SeedResource 插一行资源（返回 id）。updated_at 显式写成一个过去的时间，
// 这样"有没有被刷新"是可判的 —— 这是"只碰 resource_code"那条纪律的核心证据。
func qaR3SeedResource(t *testing.T, r *Repo, row *mechops.Resource) uint64 {
	t.Helper()
	ctx := context.Background()
	if row.Name == "" {
		row.Name = "QA 射流风机"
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
		row.LabelsJSON = `["老旧","过渡期"]`
	}
	if row.PropsJSON == "" {
		row.PropsJSON = `{}`
	}
	// GORM 的 autoCreateTime/autoUpdateTime 会覆盖零值，所以用 UpdateColumns 把
	// updated_at 钉成过去的时间（模拟一条存量行）。
	if err := r.ctx(ctx).Create(row).Error; err != nil {
		t.Fatalf("seed resource: %v", err)
	}
	if err := r.ctx(ctx).Model(&mechops.Resource{}).Where("id = ?", row.ID).
		UpdateColumn("updated_at", qaR3PastTime).Error; err != nil {
		t.Fatalf("pin updated_at: %v", err)
	}
	return row.ID
}

// TestQAR3ApplyResourceRecodeOnlyTouchesResourceCode（①）。
func TestQAR3ApplyResourceRecodeOnlyTouchesResourceCode(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	before := &mechops.Resource{
		ResourceCode: "OLD-XT5-0007", LegacyCode: "LEGACY-XT5-0007",
		Name: "蜀山隧道 7# 射流风机", Status: mechops.StatusDegraded,
		LabelsJSON: `["a","b"]`,
	}
	id := qaR3SeedResource(t, r, before)

	var pre mechops.Resource
	if err := r.ctx(ctx).First(&pre, id).Error; err != nil {
		t.Fatalf("read seeded row: %v", err)
	}
	applied, err := r.ApplyResourceRecode(ctx, id, "OLD-XT5-0007", "XT5-SB010-ST-T01-0001")
	if err != nil {
		t.Fatalf("ApplyResourceRecode: %v", err)
	}
	if !applied {
		t.Fatal("applied = false, want true（应改到 1 行）")
	}

	var after mechops.Resource
	if err := r.ctx(ctx).Unscoped().First(&after, id).Error; err != nil {
		t.Fatalf("read row: %v", err)
	}
	if after.ResourceCode != "XT5-SB010-ST-T01-0001" {
		t.Errorf("resource_code = %q, want 新码", after.ResourceCode)
	}
	// 其余列一个字节都不该变。legacy_code 是"换码之前的编码"，扫码旧码反查靠它。
	if after.LegacyCode != pre.LegacyCode {
		t.Errorf("legacy_code = %q, want %q（旧码不能被覆盖）", after.LegacyCode, pre.LegacyCode)
	}
	if after.Name != pre.Name {
		t.Errorf("name = %q, want %q", after.Name, pre.Name)
	}
	if after.Status != pre.Status {
		t.Errorf("status = %q, want %q", after.Status, pre.Status)
	}
	if after.LabelsJSON != pre.LabelsJSON {
		t.Errorf("labels_json = %q, want %q（运营标签不该被重赋动到）", after.LabelsJSON, pre.LabelsJSON)
	}
	if after.PropsJSON != pre.PropsJSON {
		t.Errorf("props_json = %q, want %q", after.PropsJSON, pre.PropsJSON)
	}
	if after.CodeState != pre.CodeState || after.LifecycleState != pre.LifecycleState {
		t.Errorf("code_state/lifecycle_state 被改了：%q/%q → %q/%q",
			pre.CodeState, pre.LifecycleState, after.CodeState, after.LifecycleState)
	}
	// updated_at 不动：重赋不是"业务编辑"，不该把台账的 modified 时间全部刷一遍。
	if !after.UpdatedAt.UTC().Equal(qaR3PastTime) {
		t.Errorf("updated_at = %v, want %v（UpdateColumn 不该触发 autoUpdateTime）",
			after.UpdatedAt.UTC(), qaR3PastTime)
	}
	if !after.UpdatedAt.UTC().Equal(pre.UpdatedAt.UTC()) {
		t.Errorf("updated_at 变了：%v → %v", pre.UpdatedAt.UTC(), after.UpdatedAt.UTC())
	}
}

// TestQAR3ApplyResourceRecodeCASMissDoesNotOverwrite（②）。
func TestQAR3ApplyResourceRecodeCASMissDoesNotOverwrite(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	id := qaR3SeedResource(t, r, &mechops.Resource{ResourceCode: "OLD-1"})

	// 期间别人把这一行的码改掉了（或有人重跑了另一个计划）。
	if err := r.ctx(ctx).Model(&mechops.Resource{}).Where("id = ?", id).
		UpdateColumn("resource_code", "SOMEONE-ELSE-CODE").Error; err != nil {
		t.Fatalf("tamper row: %v", err)
	}
	applied, err := r.ApplyResourceRecode(ctx, id, "OLD-1", "XT5-SB010-ST-T01-0001")
	if err != nil {
		t.Fatalf("CAS 落空不该报错（它是 cas_miss 计数，不是故障）：%v", err)
	}
	if applied {
		t.Fatal("applied = true, want false（谓词 resource_code = oldCode 不成立）")
	}
	var after mechops.Resource
	if err := r.ctx(ctx).Unscoped().First(&after, id).Error; err != nil {
		t.Fatalf("read row: %v", err)
	}
	if after.ResourceCode != "SOMEONE-ELSE-CODE" {
		t.Errorf("resource_code = %q, want SOMEONE-ELSE-CODE（绝不能被覆盖）", after.ResourceCode)
	}
}

// TestQAR3ApplyResourceRecodeIsIdempotent（③）。
func TestQAR3ApplyResourceRecodeIsIdempotent(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	id := qaR3SeedResource(t, r, &mechops.Resource{ResourceCode: "OLD-2"})

	first, err := r.ApplyResourceRecode(ctx, id, "OLD-2", "XT5-SB010-ST-T01-0002")
	if err != nil || !first {
		t.Fatalf("第一次 apply = (%v, %v), want (true, nil)", first, err)
	}
	// 幂等：重跑同一份计划 → 这一行已经不挂旧码了 → applied=false（跳过，不重复改）。
	second, err := r.ApplyResourceRecode(ctx, id, "OLD-2", "XT5-SB010-ST-T01-0002")
	if err != nil {
		t.Fatalf("第二次 apply 报错：%v", err)
	}
	if second {
		t.Fatal("第二次 applied = true, want false（幂等：已改过的行不该再改）")
	}
	// 反过来再"重跑一次新码 → 新码"：**引擎相关**，不作契约断言。
	//
	// SQLite 的 changes() 数的是"命中 WHERE 的行数"，所以同码重写也报 1；MySQL 的
	// 默认 affected-rows 数的是"真的变了的行"。两种都无害：CLI 永远不会把一行
	// 规划成它自己已有的码（合法省标码 → skippedExisting，不进 plan），所以
	// "同码重写"在真实跑批里不会发生。这里只记录观察到的值。
	third, err := r.ApplyResourceRecode(ctx, id, "XT5-SB010-ST-T01-0002", "XT5-SB010-ST-T01-0002")
	if err != nil {
		t.Fatalf("第三次 apply 报错：%v", err)
	}
	t.Logf("同码重写 applied=%v（SQLite 数命中行 → 通常为 true；MySQL 数变更行 → 通常为 false，均无害）", third)
	var after mechops.Resource
	if err := r.ctx(ctx).Unscoped().First(&after, id).Error; err != nil {
		t.Fatalf("read row: %v", err)
	}
	if after.ResourceCode != "XT5-SB010-ST-T01-0002" {
		t.Errorf("resource_code = %q, want 第二次之后的码", after.ResourceCode)
	}
}

// TestQAR3ListResourcesForRecodeExcludesSoftDeletedButKeepsReserved（④）。
func TestQAR3ListResourcesForRecodeExcludesSoftDeletedButKeepsReserved(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	liveID := qaR3SeedResource(t, r, &mechops.Resource{ResourceCode: "LIVE-1"})
	goneID := qaR3SeedResource(t, r, &mechops.Resource{ResourceCode: "XT5-SB010-ST-T01-0009"})
	if err := r.ctx(ctx).Where("id = ?", goneID).Delete(&mechops.Resource{}).Error; err != nil {
		t.Fatalf("soft delete: %v", err)
	}

	rows, err := r.ListResourcesForRecode(ctx, "", 0)
	if err != nil {
		t.Fatalf("ListResourcesForRecode: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != liveID {
		ids := make([]uint64, 0, len(rows))
		for _, x := range rows {
			ids = append(ids, x.ID)
		}
		t.Fatalf("选中 %v, want 只有 live 的 %d（软删行不参与重赋）", ids, liveID)
	}
	// 列白名单：只搬规划要的列（大列不进来）。
	if rows[0].PropsJSON != "" || rows[0].LabelsJSON != "" {
		t.Error("ListResourcesForRecode 把大列也读进来了（列白名单失效）")
	}

	reserved, err := r.ListReservedCodes(ctx)
	if err != nil {
		t.Fatalf("ListReservedCodes: %v", err)
	}
	if _, ok := reserved["XT5-SB010-ST-T01-0009"]; !ok {
		t.Errorf("软删行的码不在 reserved 里：%v（= 它的号会被回收，现场旧标签指错设备）", reserved)
	}
	if _, ok := reserved["LIVE-1"]; !ok {
		t.Errorf("活行的码不在 reserved 里：%v", reserved)
	}
	// 空码不入集（历史上未赋码的行不是"被占用的号"）。
	if _, ok := reserved[""]; ok {
		t.Error("reserved 里出现了空串（未赋码的行不是占用的号）")
	}
}

// TestQAR3ListResourcesForRecodeDomFilterAndLimit（⑤）。
func TestQAR3ListResourcesForRecodeDomFilterAndLimit(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	a1 := qaR3SeedResource(t, r, &mechops.Resource{ResourceCode: "A-1", Dom: qaR3DomA()})
	a2 := qaR3SeedResource(t, r, &mechops.Resource{ResourceCode: "A-2", Dom: qaR3DomA()})
	b1 := qaR3SeedResource(t, r, &mechops.Resource{ResourceCode: "B-1", Dom: "dom:qa-r3-2"})

	onlyB, err := r.ListResourcesForRecode(ctx, "dom:qa-r3-2", 0)
	if err != nil {
		t.Fatalf("ListResourcesForRecode(dom:qa-r3-2): %v", err)
	}
	if len(onlyB) != 1 || onlyB[0].ID != b1 {
		t.Fatalf("dom 过滤选中 %d 条, want 只有 %d", len(onlyB), b1)
	}

	all, err := r.ListResourcesForRecode(ctx, "  ", 0)
	if err != nil {
		t.Fatalf("ListResourcesForRecode(空 dom): %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("空 dom 选中 %d 条, want 3（空 = 不限中心）", len(all))
	}
	// 按 id 升序（apply 的顺序就是它，CSV 的行序也就是它）。
	if all[0].ID != a1 || all[1].ID != a2 || all[2].ID != b1 {
		t.Errorf("顺序 = %v, want id 升序 [%d %d %d]", []uint64{all[0].ID, all[1].ID, all[2].ID}, a1, a2, b1)
	}

	// limit：只取 id 最小的 N 行（试跑用）。
	limited, err := r.ListResourcesForRecode(ctx, "", 2)
	if err != nil {
		t.Fatalf("ListResourcesForRecode(limit=2): %v", err)
	}
	if len(limited) != 2 || limited[0].ID != a1 || limited[1].ID != a2 {
		t.Fatalf("limit=2 选中 %d 条, want id 最小的两条 [%d %d]", len(limited), a1, a2)
	}
}

// TestQAR3ApplyResourceRecodeDuplicateCodeIsConflict（⑥）。
func TestQAR3ApplyResourceRecodeDuplicateCodeIsConflict(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	qaR3SeedResource(t, r, &mechops.Resource{ResourceCode: "XT5-SB010-ST-T01-0003"}) // 活行占着这个号
	id := qaR3SeedResource(t, r, &mechops.Resource{ResourceCode: "OLD-3"})

	applied, err := r.ApplyResourceRecode(ctx, id, "OLD-3", "XT5-SB010-ST-T01-0003")
	if err == nil {
		t.Fatalf("撞既有活码应报错（applied=%v），不能静默换号", applied)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want errors.Is errs.ErrConflict（调用方据此记 duplicate conflict）", err)
	}
	if applied {
		t.Error("撞键时 applied 必须是 false")
	}
	// 失败路径不能留下半截改动。
	var after mechops.Resource
	if err := r.ctx(ctx).Unscoped().First(&after, id).Error; err != nil {
		t.Fatalf("read row: %v", err)
	}
	if after.ResourceCode != "OLD-3" {
		t.Errorf("resource_code = %q, want OLD-3（撞键失败不能改到行）", after.ResourceCode)
	}
}

// TestQAR3RollbackResourceRecodeIsCAS（⑦）：回滚方向同样是单行 CAS。
func TestQAR3RollbackResourceRecodeIsCAS(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	id := qaR3SeedResource(t, r, &mechops.Resource{ResourceCode: "OLD-4", LegacyCode: "LEGACY-4"})

	if ok, err := r.ApplyResourceRecode(ctx, id, "OLD-4", "XT5-SB010-ST-T01-0004"); err != nil || !ok {
		t.Fatalf("apply = (%v, %v), want (true, nil)", ok, err)
	}
	// 回滚：谓词是"现在挂的是 newCode"，把 oldCode 写回去。
	ok, err := r.RollbackResourceRecode(ctx, id, "XT5-SB010-ST-T01-0004", "OLD-4")
	if err != nil || !ok {
		t.Fatalf("rollback = (%v, %v), want (true, nil)", ok, err)
	}
	var after mechops.Resource
	if err := r.ctx(ctx).Unscoped().First(&after, id).Error; err != nil {
		t.Fatalf("read row: %v", err)
	}
	if after.ResourceCode != "OLD-4" {
		t.Errorf("resource_code = %q, want OLD-4", after.ResourceCode)
	}
	// legacy_code 不回滚（它本来就是旧码 —— 回滚后两者相等，双码查询仍命中主码）。
	if after.LegacyCode != "LEGACY-4" {
		t.Errorf("legacy_code = %q, want LEGACY-4（回滚不动 legacy_code）", after.LegacyCode)
	}
	// 第二次回滚：CAS 落空（行已挂 OLD-4，不是 newCode）。
	again, err := r.RollbackResourceRecode(ctx, id, "XT5-SB010-ST-T01-0004", "OLD-4")
	if err != nil {
		t.Fatalf("第二次 rollback 报错：%v", err)
	}
	if again {
		t.Error("第二次 rollback = true, want false（CAS 落空 → cas_miss）")
	}
}

// TestQAR3ApplyResourceRecodeRejectsZeroID：id=0 是调用方写错，不是"没改到行"。
func TestQAR3ApplyResourceRecodeRejectsZeroID(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	if _, err := r.ApplyResourceRecode(ctx, 0, "a", "b"); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("ApplyResourceRecode(id=0) err = %v, want errs.ErrInvalid", err)
	}
	if _, err := r.RollbackResourceRecode(ctx, 0, "a", "b"); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("RollbackResourceRecode(id=0) err = %v, want errs.ErrInvalid", err)
	}
}
