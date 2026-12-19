package store

// ---------------------------------------------------------------------------
// FR-108 / FR-109 的**存储层**验证（T-61 / T-66）
//
// 这一组测的是"只有真库能回答"的东西：
//
//	① 两张新表与 8 个新列真的建出来了，且新列带上了滚动发布需要的默认值
//	   （存量行读出来是空串（legacy_code/equip_*）与 approved（code_state））；
//	② 字典 v1 种子幂等（重跑 0 变更、不覆盖已追加的版本）；
//	③ legacy_code 回填幂等（重跑 0 变更、只填空、跳过 PENDING- 占位码）；
//	④ 草稿对齐幂等（少补多删、认领不看 lifecycle）；
//	⑤ 赋码事务原子（任一步失败整单回滚 —— 单还是 submitted、草稿还是 pending）；
//	⑥ 取号单调（按日 / 按主码前缀；含软删行，不回收）。
//
// 用词与 biz 的 code_request_uc_test.go 分开：那边测判定，这边测落库。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func codeRequestTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := testDB(t)
	if err := Migrate(db, true); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return db
}

// TestCodeRequestSchemaColumns 断言 FR-108 的 8 个新列都在，且默认值符合滚动发布
// 的要求（NOT NULL + DEFAULT）。
func TestCodeRequestSchemaColumns(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	assertColumns(t, db, "mechops_resources", []columnSpec{
		{Name: "legacy_code", NotNull: true, Default: `""`},
		{Name: "equip_name_code", NotNull: true, Default: `""`},
		{Name: "equip_position_code", NotNull: true, Default: `""`},
		{Name: "equip_position", NotNull: true, Default: `""`},
		{Name: "longitude", NumType: "decimal"},
		{Name: "latitude", NumType: "decimal"},
		{Name: "code_state", NotNull: true, Default: `"approved"`},
		{Name: "code_request_id", NumType: "integer"},
	})
	for _, table := range []string{"mechops_code_requests", "mechops_code_dict_versions"} {
		if !db.Migrator().HasTable(table) {
			t.Fatalf("缺表 %s（FR-109 的第 44/45 张）", table)
		}
	}
	// 两张新表的 TEXT 列必须 NOT NULL 且**不带** DDL 默认值（MySQL 8 的 TEXT 不接受
	// 字面量 DEFAULT，写成 default:'[]' 会让生产启动即崩 —— 见
	// migrate_text_default_test.go 的那条闸门）。
	assertColumns(t, db, "mechops_code_requests", []columnSpec{
		{Name: "request_no", NotNull: true},
		{Name: "status", NotNull: true, Default: "draft"},
		{Name: "assigned_codes_json", NotNull: true, NumType: "text"},
		{Name: "assigned_resource_ids_json", NotNull: true, NumType: "text"},
	})
	assertColumns(t, db, "mechops_code_dict_versions", []columnSpec{
		{Name: "dict_type", NotNull: true},
		{Name: "version", NotNull: true},
		{Name: "added_codes_json", NotNull: true},
		{Name: "effective_at", NotNull: true},
	})
	// 存量行（在这一列存在之前写进去的）读出来必须是 approved：判成 pending 会把
	// 整张台账当成"未审批草稿"，三处守卫会集体拒掉在役/采集/打印。
	var n int64
	db.Model(&mechops.Resource{}).Where("code_state = ?", biz.CodeStateApproved).Count(&n)
	if n != 0 {
		t.Fatalf("空库不该有资源行，got %d", n)
	}
	row := &mechops.Resource{ResourceCode: "OLD-1", Name: "存量设备", ResourceType: "camera",
		SiteCode: "S1", SectionCode: "SEC", Dom: "dom:1", LabelsJSON: "{}", PropsJSON: "{}"}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("insert legacy resource: %v", err)
	}
	var got mechops.Resource
	if err := db.First(&got, row.ID).Error; err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got.CodeState != biz.CodeStateApproved {
		t.Errorf("新行 code_state = %q, want %q（DB 默认值必须生效）", got.CodeState, biz.CodeStateApproved)
	}
	if got.LegacyCode != "" || got.EquipNameCode != "" || got.EquipPositionCode != "" {
		t.Errorf("新行省标列应为空串，got legacy=%q equip=%q/%q",
			got.LegacyCode, got.EquipNameCode, got.EquipPositionCode)
	}
	if got.CodeRequestID != nil {
		t.Errorf("新行 code_request_id 应为 NULL，got %v", *got.CodeRequestID)
	}
}

// TestEnsureCodeDictV1IsIdempotent 断言字典 v1 种子：写了 8+11 条，重跑 0 变更，
// 且不覆盖运维追加过的版本。
func TestEnsureCodeDictV1IsIdempotent(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	count := func(dictType string) int64 {
		var n int64
		db.Model(&mechops.CodeDictVersion{}).Where("dict_type = ?", dictType).Count(&n)
		return n
	}
	if got := count(biz.DictTypeEquName); got != 1 {
		t.Fatalf("equ_name 版本数 = %d, want 1（v1 基线）", got)
	}
	if got := count(biz.DictTypeEquPosition); got != 1 {
		t.Fatalf("equ_position 版本数 = %d, want 1（v1 基线）", got)
	}
	var v1 mechops.CodeDictVersion
	if err := db.Where("dict_type = ? AND version = ?", biz.DictTypeEquName, "v1").First(&v1).Error; err != nil {
		t.Fatalf("读 v1: %v", err)
	}
	if got := len(biz.ParseDictEntries(v1.AddedCodesJSON)); got != 8 {
		t.Errorf("equ_name v1 条目数 = %d, want 8", got)
	}
	var v1p mechops.CodeDictVersion
	db.Where("dict_type = ? AND version = ?", biz.DictTypeEquPosition, "v1").First(&v1p)
	if got := len(biz.ParseDictEntries(v1p.AddedCodesJSON)); got != 11 {
		t.Errorf("equ_position v1 条目数 = %d, want 11", got)
	}
	// 再跑一次 Migrate：版本数不变（不重种）。
	if err := Migrate(db, true); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	if got := count(biz.DictTypeEquName); got != 1 {
		t.Errorf("重跑后 equ_name 版本数 = %d, want 1", got)
	}
	// 追加一版后重跑：不许把 v1 再写一遍、也不许删掉 v2。
	if err := db.Create(&mechops.CodeDictVersion{
		DictType: biz.DictTypeEquName, Version: "v2",
		AddedCodesJSON: `[{"code":"SB900","name":"新增"}]`, EffectiveAt: v1.EffectiveAt,
	}).Error; err != nil {
		t.Fatalf("append v2: %v", err)
	}
	if err := Migrate(db, true); err != nil {
		t.Fatalf("third Migrate: %v", err)
	}
	if got := count(biz.DictTypeEquName); got != 2 {
		t.Errorf("重跑后 equ_name 版本数 = %d, want 2（v1 + v2）", got)
	}
}

// TestBackfillResourceLegacyCodeIdempotent 断言回填：只填空、跳过占位码、重跑 0 变更。
func TestBackfillResourceLegacyCodeIdempotent(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	seed := []*mechops.Resource{
		{ResourceCode: "CAM-001", Name: "旧码设备 1", ResourceType: "camera", SiteCode: "S1", SectionCode: "SEC", Dom: "dom:1", LabelsJSON: "{}", PropsJSON: "{}"},
		{ResourceCode: "CAM-002", Name: "旧码设备 2", ResourceType: "camera", SiteCode: "S1", SectionCode: "SEC", Dom: "dom:1", LabelsJSON: "{}", PropsJSON: "{}"},
		{ResourceCode: "XT5-SB010-ST-T01-0001", Name: "已有旧码", ResourceType: "camera", SiteCode: "S1", SectionCode: "SEC", Dom: "dom:1",
			LabelsJSON: "{}", PropsJSON: "{}", LegacyCode: "KEEP-ME"},
		// 待赋码草稿：占位码**不能**被抄进 legacy_code。
		{ResourceCode: "PENDING-CR-20261217-0001-01", Name: "草稿", ResourceType: "SB010", SiteCode: "S1", SectionCode: "SEC", Dom: "dom:1",
			LabelsJSON: "{}", PropsJSON: "{}", CodeState: biz.CodeStatePending},
	}
	for _, r := range seed {
		if err := db.Create(r).Error; err != nil {
			t.Fatalf("seed resource: %v", err)
		}
	}
	n, err := backfillResourceLegacyCode(db, 1) // batch=1 强制走多批循环
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if n != 2 {
		t.Fatalf("回填行数 = %d, want 2（两条空 legacy_code 的活行）", n)
	}
	// 重跑 0 变更（幂等）。
	again, err := backfillResourceLegacyCode(db, 10)
	if err != nil {
		t.Fatalf("second backfill: %v", err)
	}
	if again != 0 {
		t.Errorf("重跑回填行数 = %d, want 0", again)
	}
	var rows []mechops.Resource
	db.Order("id asc").Find(&rows)
	for _, r := range rows {
		switch r.ResourceCode {
		case "CAM-001", "CAM-002":
			if r.LegacyCode != r.ResourceCode {
				t.Errorf("%s legacy_code = %q, want 等于 resource_code", r.ResourceCode, r.LegacyCode)
			}
		case "XT5-SB010-ST-T01-0001":
			if r.LegacyCode != "KEEP-ME" {
				t.Errorf("已有旧码被覆盖成 %q（回填只许填空）", r.LegacyCode)
			}
		case "PENDING-CR-20261217-0001-01":
			if r.LegacyCode != "" {
				t.Errorf("占位码被抄进 legacy_code：%q", r.LegacyCode)
			}
		}
	}
}

// TestEnsureCodeDraftsAlignsQty 断言草稿对齐：少补、多删、等则不动，且占位码
// 形如 PENDING-{requestNo}-{NN}。
func TestEnsureCodeDraftsAlignsQty(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)
	req := &mechops.CodeRequest{
		RequestNo: "CR-20261217-0001", ApplicantID: 1, Dom: "dom:1",
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
		Qty: 3, Status: biz.CodeRequestSubmitted, AssignedCodesJSON: "[]",
	}
	if err := repo.CreateCodeRequest(ctx, req); err != nil {
		t.Fatalf("create request: %v", err)
	}
	ids, codes, err := repo.EnsureCodeDrafts(ctx, req)
	if err != nil {
		t.Fatalf("EnsureCodeDrafts: %v", err)
	}
	if len(ids) != 3 || len(codes) != 3 {
		t.Fatalf("草稿 = %d 条 / 码 %d 个, want 3/3", len(ids), len(codes))
	}
	for i, code := range codes {
		if want := biz.PendingCodeOf(req.RequestNo, i+1); code != want {
			t.Errorf("草稿 %d 占位码 = %q, want %q", i, code, want)
		}
	}
	// 幂等：再调一次不新增。
	ids2, codes2, err := repo.EnsureCodeDrafts(ctx, req)
	if err != nil {
		t.Fatalf("EnsureCodeDrafts again: %v", err)
	}
	if len(ids2) != 3 || ids2[0] != ids[0] || codes2[2] != codes[2] {
		t.Errorf("第二次对齐改动了已有草稿：%v vs %v", ids2, ids)
	}
	// 数量改成 2 → 从末尾删一条（软删）。
	req.Qty = 2
	ids3, _, err := repo.EnsureCodeDrafts(ctx, req)
	if err != nil {
		t.Fatalf("prune drafts: %v", err)
	}
	if len(ids3) != 2 {
		t.Fatalf("删除后草稿 = %d 条, want 2", len(ids3))
	}
	var live int64
	db.Model(&mechops.Resource{}).Where("code_request_id = ? AND code_state = ?", req.ID, biz.CodeStatePending).Count(&live)
	if live != 2 {
		t.Errorf("库里 pending 草稿 = %d, want 2（多删的那条已软删）", live)
	}
	// 数量改回 3 → 补一条新的（占位码用第 3 号，与软删的那条同码不冲突）。
	req.Qty = 3
	ids4, _, err := repo.EnsureCodeDrafts(ctx, req)
	if err != nil {
		t.Fatalf("backfill drafts: %v", err)
	}
	if len(ids4) != 3 {
		t.Fatalf("补回后草稿 = %d 条, want 3", len(ids4))
	}
	// 草稿的省标字段与 lifecycle 必须是文档要求的那组值。
	var draft mechops.Resource
	if err := db.First(&draft, ids4[0]).Error; err != nil {
		t.Fatalf("read draft: %v", err)
	}
	if draft.LifecycleState != mechops.LifecyclePlanning {
		t.Errorf("草稿 lifecycle_state = %q, want planning", draft.LifecycleState)
	}
	if draft.CodeState != biz.CodeStatePending {
		t.Errorf("草稿 code_state = %q, want pending", draft.CodeState)
	}
	if draft.LegacyCode != "" {
		t.Errorf("草稿不该有旧码：%q", draft.LegacyCode)
	}
	if draft.EquipPosition != "蜀山隧道" {
		t.Errorf("草稿 equip_position = %q, want 从字典取到「蜀山隧道」", draft.EquipPosition)
	}
}

// TestRemovePendingDraftsKeepsApproved 断言取消只删 pending 草稿：已赋码的
// 资源不是草稿，删它等于删设备。
func TestRemovePendingDraftsKeepsApproved(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)
	req := &mechops.CodeRequest{
		RequestNo: "CR-20261217-0002", ApplicantID: 1, Dom: "dom:1",
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
		Qty: 2, Status: biz.CodeRequestDraft, AssignedCodesJSON: "[]",
	}
	if err := repo.CreateCodeRequest(ctx, req); err != nil {
		t.Fatalf("create request: %v", err)
	}
	ids, _, err := repo.EnsureCodeDrafts(ctx, req)
	if err != nil {
		t.Fatalf("EnsureCodeDrafts: %v", err)
	}
	// 把第一条改成"已赋码"（模拟已审批的一部分），再取消。
	if err := db.Model(&mechops.Resource{}).Where("id = ?", ids[0]).
		Updates(map[string]any{"code_state": biz.CodeStateApproved, "resource_code": "XT5-SB010-ST-T01-0001"}).Error; err != nil {
		t.Fatalf("mark approved: %v", err)
	}
	n, err := repo.RemovePendingDrafts(ctx, req.ID)
	if err != nil {
		t.Fatalf("RemovePendingDrafts: %v", err)
	}
	if n != 1 {
		t.Fatalf("删掉的草稿 = %d 条, want 1（只删 pending）", n)
	}
	var alive []mechops.Resource
	db.Where("code_request_id = ?", req.ID).Find(&alive)
	if len(alive) != 1 || alive[0].ID != ids[0] {
		t.Errorf("取消后应只剩已赋码那条，got %+v", alive)
	}
}

// TestAssignCodesAndApproveIsAtomic 断言赋码事务的原子性：
// 任一条草稿已不在 pending → 整单回滚（申请单还是 submitted、其他草稿还是 pending）。
func TestAssignCodesAndApproveIsAtomic(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)
	req := &mechops.CodeRequest{
		RequestNo: "CR-20261217-0003", ApplicantID: 1, Dom: "dom:1",
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
		Qty: 2, Status: biz.CodeRequestSubmitted, AssignedCodesJSON: "[]",
	}
	if err := repo.CreateCodeRequest(ctx, req); err != nil {
		t.Fatalf("create request: %v", err)
	}
	ids, _, err := repo.EnsureCodeDrafts(ctx, req)
	if err != nil {
		t.Fatalf("EnsureCodeDrafts: %v", err)
	}
	// 先让第二条草稿"不再 pending"（模拟被别的路径改过）。
	if err := db.Model(&mechops.Resource{}).Where("id = ?", ids[1]).
		Update("code_state", biz.CodeStateApproved).Error; err != nil {
		t.Fatalf("tamper draft: %v", err)
	}
	approver := uint64(99)
	now := time.Now()
	approved := *req
	approved.Status = biz.CodeRequestApproved
	approved.ApproverID = &approver
	approved.Approver = "管理员"
	approved.ApprovedAt = &now
	approved.AssignedCodesJSON = `["XT5-SB010-ST-T01-0001","XT5-SB010-ST-T01-0002"]`
	err = repo.AssignCodesAndApprove(ctx, &approved, []biz.CodeAssignment{
		{ResourceID: ids[0], Code: "XT5-SB010-ST-T01-0001", EquipNameCode: "SB010", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
		{ResourceID: ids[1], Code: "XT5-SB010-ST-T01-0002", EquipNameCode: "SB010", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
	})
	if err == nil {
		t.Fatal("AssignCodesAndApprove 应该失败（第二条草稿已不是 pending）")
	}
	// ① 申请单必须还在 submitted（事务回滚带走了状态迁移）。
	fresh, gerr := repo.GetCodeRequest(ctx, req.ID)
	if gerr != nil {
		t.Fatalf("re-read request: %v", gerr)
	}
	if fresh.Status != biz.CodeRequestSubmitted {
		t.Errorf("回滚后申请单状态 = %q, want submitted", fresh.Status)
	}
	if fresh.ApproverID != nil {
		t.Errorf("回滚后 approver_id = %v, want nil", *fresh.ApproverID)
	}
	// ② 第一条草稿必须还是 pending 且没有主码（第一条的 UPDATE 被回滚）。
	var d mechops.Resource
	if err := db.First(&d, ids[0]).Error; err != nil {
		t.Fatalf("read draft 0: %v", err)
	}
	if d.CodeState != biz.CodeStatePending {
		t.Errorf("回滚后草稿 0 code_state = %q, want pending", d.CodeState)
	}
	if d.ResourceCode != biz.PendingCodeOf(req.RequestNo, 1) {
		t.Errorf("回滚后草稿 0 resource_code = %q, want 占位码", d.ResourceCode)
	}
	// ③ 修好第二条后重试 → 一次成功（正路径）。
	if err := db.Model(&mechops.Resource{}).Where("id = ?", ids[1]).Update("code_state", biz.CodeStatePending).Error; err != nil {
		t.Fatalf("restore draft: %v", err)
	}
	if err := repo.AssignCodesAndApprove(ctx, &approved, []biz.CodeAssignment{
		{ResourceID: ids[0], Code: "XT5-SB010-ST-T01-0001", EquipNameCode: "SB010", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
		{ResourceID: ids[1], Code: "XT5-SB010-ST-T01-0002", EquipNameCode: "SB010", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
	}); err != nil {
		t.Fatalf("AssignCodesAndApprove 正路径失败：%v", err)
	}
	fresh, _ = repo.GetCodeRequest(ctx, req.ID)
	if fresh.Status != biz.CodeRequestApproved {
		t.Errorf("审批后状态 = %q, want approved", fresh.Status)
	}
	if fresh.ApprovedAt == nil {
		t.Error("审批后 approved_at 必须写")
	}
	if got := biz.ParseStringList(fresh.AssignedCodesJSON); len(got) != 2 {
		t.Errorf("assigned_codes_json = %v, want 2 个码", got)
	}
	var d0 mechops.Resource
	db.First(&d0, ids[0])
	if d0.CodeState != biz.CodeStateApproved || d0.ResourceCode != "XT5-SB010-ST-T01-0001" {
		t.Errorf("草稿 0 赋码后 = (%q,%q)", d0.CodeState, d0.ResourceCode)
	}
	if d0.EquipPosition != "蜀山隧道" {
		t.Errorf("赋码后 equip_position = %q", d0.EquipPosition)
	}
	if d0.LifecycleState != mechops.LifecyclePlanning {
		t.Errorf("赋码后 lifecycle_state = %q, want 保持 planning（投运走正常迁移）", d0.LifecycleState)
	}
	// ④ 同一张单再批一次 → 已不是 submitted，必须失败（并发审批的 CAS）。
	if err := repo.AssignCodesAndApprove(ctx, &approved, []biz.CodeAssignment{
		{ResourceID: ids[0], Code: "XT5-SB010-ST-T01-0009"},
	}); err == nil {
		t.Error("重复审批应失败（status=submitted 的 CAS 必须挡住）")
	}
}

// TestMaxResourceCodeSeq 断言取号：含软删行、只认四位尾部、按前缀分段。
func TestMaxResourceCodeSeq(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)
	mk := func(code string) *mechops.Resource {
		return &mechops.Resource{ResourceCode: code, Name: code, ResourceType: "camera",
			SiteCode: "S1", SectionCode: "SEC", Dom: "dom:1", LabelsJSON: "{}", PropsJSON: "{}"}
	}
	for _, code := range []string{
		"XT5-SB010-ST-T01-0001",
		"XT5-SB010-ST-T01-0007",
		"XT5-SB010-ST-T01-0007A", // 脏尾部：不算 7、更不算 70
		"XT5-SB010-ST-T02-0042",  // 另一个位置段
	} {
		if err := db.Create(mk(code)).Error; err != nil {
			t.Fatalf("seed %s: %v", code, err)
		}
	}
	got, err := repo.MaxResourceCodeSeq(ctx, "XT5-SB010-ST-T01-")
	if err != nil {
		t.Fatalf("MaxResourceCodeSeq: %v", err)
	}
	if got != 7 {
		t.Errorf("最大序号 = %d, want 7", got)
	}
	// 软删的行仍然占号（现场那张标签还贴着）。
	if err := db.Where("resource_code = ?", "XT5-SB010-ST-T01-0007").Delete(&mechops.Resource{}).Error; err != nil {
		t.Fatalf("soft delete: %v", err)
	}
	got, err = repo.MaxResourceCodeSeq(ctx, "XT5-SB010-ST-T01-")
	if err != nil {
		t.Fatalf("MaxResourceCodeSeq after delete: %v", err)
	}
	if got != 7 {
		t.Errorf("软删后最大序号 = %d, want 7（号不回收）", got)
	}
	if _, err := repo.MaxResourceCodeSeq(ctx, ""); err == nil {
		t.Error("空前缀必须被拒（否则会扫全表）")
	}
}

// TestNextCodeRequestSeq 断言按日取号单调且不回收（含软删行）。
func TestNextCodeRequestSeq(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)
	prefix := "CR-20261217-"
	seq, err := repo.NextCodeRequestSeq(ctx, prefix)
	if err != nil || seq != 1 {
		t.Fatalf("空表单号序号 = (%d, %v), want (1, nil)", seq, err)
	}
	for i := 0; i < 2; i++ {
		req := &mechops.CodeRequest{
			RequestNo: prefix + "000" + string(rune('1'+i)), ApplicantID: 1, Dom: "dom:1",
			SystemCode: "XT5", EquCode: "SB010", EquPositionCode: "ST-T01", Qty: 1,
			Status: biz.CodeRequestDraft, AssignedCodesJSON: "[]",
		}
		if err := repo.CreateCodeRequest(ctx, req); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	if seq, _ := repo.NextCodeRequestSeq(ctx, prefix); seq != 3 {
		t.Errorf("序号 = %d, want 3", seq)
	}
	// 软删最新那张 → 号仍然前进（不回收）。
	if err := db.Where("request_no = ?", prefix+"0002").Delete(&mechops.CodeRequest{}).Error; err != nil {
		t.Fatalf("soft delete request: %v", err)
	}
	if seq, _ := repo.NextCodeRequestSeq(ctx, prefix); seq != 3 {
		t.Errorf("软删后序号 = %d, want 3（不回收）", seq)
	}
	// 别的日期不受影响。
	if seq, _ := repo.NextCodeRequestSeq(ctx, "CR-20261218-"); seq != 1 {
		t.Errorf("另一天序号 = %d, want 1", seq)
	}
}

// TestGetResourceByLegacyCode 断言旧码反查（过渡期双码查询的存储半边）。
func TestGetResourceByLegacyCode(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)
	row := &mechops.Resource{ResourceCode: "XT5-SB010-ST-T01-0001", LegacyCode: "CAM-701",
		Name: "摄像机", ResourceType: "camera", SiteCode: "S1", SectionCode: "SEC",
		Dom: "dom:1", LabelsJSON: "{}", PropsJSON: "{}"}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("seed: %v", err)
	}
	got, err := repo.GetResourceByLegacyCode(ctx, "CAM-701")
	if err != nil {
		t.Fatalf("GetResourceByLegacyCode: %v", err)
	}
	if got.ID != row.ID {
		t.Errorf("命中 id = %d, want %d", got.ID, row.ID)
	}
	if _, err := repo.GetResourceByLegacyCode(ctx, "NOPE-1"); err == nil {
		t.Error("未命中必须报错（不是返回空行）")
	}
	if _, err := repo.GetResourceByLegacyCode(ctx, ""); err == nil {
		t.Error("空旧码必须被拒（否则一条未命中会被解释成命中）")
	}
}

// TestSetResourceProvinceFieldsIsNarrow 断言省标元数据是**窄更新**：只动那五列，
// 不覆盖并发编辑的其它列（ip / owner_team 等）。
func TestSetResourceProvinceFieldsIsNarrow(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)
	row := &mechops.Resource{ResourceCode: "CAM-701", Name: "原名", ResourceType: "camera",
		SiteCode: "S1", SectionCode: "SEC", Dom: "dom:1", IP: "10.0.0.1",
		OwnerTeam: "机电班", LabelsJSON: "{}", PropsJSON: "{}"}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("seed: %v", err)
	}
	law, lat := 117.283042, 31.86119
	if err := repo.SetResourceProvinceFields(ctx, row.ID, biz.ProvinceFields{
		EquipNameCode: "SB020", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道",
		Longitude: &law, Latitude: &lat,
	}); err != nil {
		t.Fatalf("SetResourceProvinceFields: %v", err)
	}
	var got mechops.Resource
	db.First(&got, row.ID)
	if got.EquipNameCode != "SB020" || got.EquipPositionCode != "ST-T01" || got.EquipPosition != "蜀山隧道" {
		t.Errorf("省标字段没写进去：%+v", got)
	}
	if got.Longitude == nil || got.Latitude == nil {
		t.Errorf("经纬度没写进去")
	}
	if got.IP != "10.0.0.1" || got.OwnerTeam != "机电班" || got.Name != "原名" {
		t.Errorf("窄更新覆盖了别的列：ip=%q owner=%q name=%q", got.IP, got.OwnerTeam, got.Name)
	}
	if err := repo.SetResourceProvinceFields(ctx, 99999, biz.ProvinceFields{}); err == nil {
		t.Error("不存在的资源必须 404（不是静默成功）")
	}
}

// TestQueryResourcesByCode 断言编码查询的取数面：匹配面、域过滤、旧码开关。
func TestQueryResourcesByCode(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)
	seed := []*mechops.Resource{
		{ResourceCode: "XT5-SB010-ST-T01-0001", LegacyCode: "CAM-701", Name: "蜀山 1 号风机",
			ResourceType: "fan", SiteCode: "S1", SectionCode: "SEC", Dom: "dom:1", LabelsJSON: "{}", PropsJSON: "{}"},
		{ResourceCode: "XT5-SB020-ST-T01-0001", LegacyCode: "CAM-702", Name: "蜀山摄像机",
			ResourceType: "camera", SiteCode: "S1", SectionCode: "SEC", Dom: "dom:9", LabelsJSON: "{}", PropsJSON: "{}"},
	}
	for _, r := range seed {
		if err := db.Create(r).Error; err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	// 按名称模糊命中两条（不限中心）。
	rows, err := repo.QueryResourcesByCode(ctx, nil, "蜀山", false, 50)
	if err != nil || len(rows) != 2 {
		t.Fatalf("按名称命中 = %d 条 (%v), want 2", len(rows), err)
	}
	// 域过滤生效。
	rows, err = repo.QueryResourcesByCode(ctx, []string{"dom:1"}, "蜀山", false, 50)
	if err != nil || len(rows) != 1 || rows[0].Dom != "dom:1" {
		t.Fatalf("域过滤后 = %v (%v), want 只剩 dom:1", rows, err)
	}
	// 旧码：不开开关搜不到，开了才搜到。
	if rows, _ := repo.QueryResourcesByCode(ctx, nil, "CAM-701", false, 50); len(rows) != 0 {
		t.Errorf("不开 include_legacy 不该按旧码命中：%d 条", len(rows))
	}
	if rows, _ := repo.QueryResourcesByCode(ctx, nil, "CAM-701", true, 50); len(rows) != 1 {
		t.Errorf("include_legacy 应命中 1 条，got %d", len(rows))
	}
	// 空关键字不返回任何行（不是"整张台账"）。
	if rows, _ := repo.QueryResourcesByCode(ctx, nil, "  ", false, 50); len(rows) != 0 {
		t.Errorf("空关键字应返回 0 行，got %d", len(rows))
	}
}

// ---------------------------------------------------------------------------
// 并发重试的存储层两件事（docs/15 §5.5）
// ---------------------------------------------------------------------------

// TestAssignCodesAndApproveSeqConflictOnDraftUpdate 断言"撞 uk_res_code"这件事
// 被说清楚了：草稿更新的唯一键冲突 → `biz.ErrCodeSeqConflict`（同时命中
// errs.ErrConflict，故 HTTP 仍是 409 mechops.conflict），且**事务已回滚**。
//
// 为什么这条必须是真库：唯一的判据是 SQLite / MySQL 的驱动原文
// （"UNIQUE constraint failed" / "Duplicate entry"），内存替身测不到它。
func TestAssignCodesAndApproveSeqConflictOnDraftUpdate(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)
	req := &mechops.CodeRequest{
		RequestNo: "CR-20261217-0010", ApplicantID: 1, Dom: "dom:1",
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
		Qty: 1, Status: biz.CodeRequestSubmitted, AssignedCodesJSON: "[]",
	}
	if err := repo.CreateCodeRequest(ctx, req); err != nil {
		t.Fatalf("create request: %v", err)
	}
	ids, _, err := repo.EnsureCodeDrafts(ctx, req)
	if err != nil {
		t.Fatalf("EnsureCodeDrafts: %v", err)
	}
	// 另一个活行先占了这张单想要的号（模拟"并发的另一张单先落了库"）。
	if err := db.Create(&mechops.Resource{
		ResourceCode: "XT5-SB020-ST-T01-0001", Name: "另一张单的草稿",
		ResourceType: "tunnel_device", SiteCode: "ST-T01", SectionCode: "SEC-1", Dom: "dom:1",
		Status: mechops.StatusUnknown, LifecycleState: mechops.LifecycleInService,
		CodeState: "approved",
	}).Error; err != nil {
		t.Fatalf("occupy target code: %v", err)
	}

	approver := uint64(99)
	now := time.Now()
	approved := *req
	approved.Status = biz.CodeRequestApproved
	approved.ApproverID = &approver
	approved.Approver = "管理员"
	approved.ApprovedAt = &now
	approved.AssignedCodesJSON = `["XT5-SB020-ST-T01-0001"]`
	err = repo.AssignCodesAndApprove(ctx, &approved, []biz.CodeAssignment{{
		ResourceID: ids[0], Code: "XT5-SB020-ST-T01-0001",
		EquipNameCode: "SB010", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道",
	}})
	if err == nil {
		t.Fatal("AssignCodesAndApprove 应该撞 uk_res_code 失败")
	}
	// ① 撞键哨兵：biz 的重试谓词靠它。
	if !errors.Is(err, biz.ErrCodeSeqConflict) {
		t.Errorf("err = %v, want 命中 biz.ErrCodeSeqConflict（biz 的重试谓词）", err)
	}
	// ② 仍然落 409（mapError 走 errs.ErrConflict → mechops.conflict）。
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want 命中 errs.ErrConflict", err)
	}
	// ③ 事务已整单回滚：单还是 submitted、草稿还是 pending 且挂着占位码。
	fresh, gerr := repo.GetCodeRequest(ctx, req.ID)
	if gerr != nil {
		t.Fatalf("re-read request: %v", gerr)
	}
	if fresh.Status != biz.CodeRequestSubmitted {
		t.Errorf("回滚后申请单状态 = %q, want submitted", fresh.Status)
	}
	var d mechops.Resource
	if err := db.First(&d, ids[0]).Error; err != nil {
		t.Fatalf("read draft: %v", err)
	}
	if d.CodeState != biz.CodeStatePending {
		t.Errorf("回滚后草稿 code_state = %q, want pending（重试才安全）", d.CodeState)
	}
	if d.ResourceCode != biz.PendingCodeOf(req.RequestNo, 1) {
		t.Errorf("回滚后草稿 resource_code = %q, want 占位码", d.ResourceCode)
	}
	// ④ "撞键以外的冲突"（草稿不再是 pending）**不能**被标成撞键哨兵，否则 biz 会
	//    白白重试三轮。用一条已 approved 的草稿证明两者的区别。
	ids2, _, err := repo.EnsureCodeDrafts(ctx, req)
	if err != nil {
		t.Fatalf("EnsureCodeDrafts(2): %v", err)
	}
	if err := db.Model(&mechops.Resource{}).Where("id = ?", ids2[0]).
		Update("code_state", biz.CodeStateApproved).Error; err != nil {
		t.Fatalf("tamper draft: %v", err)
	}
	err = repo.AssignCodesAndApprove(ctx, &approved, []biz.CodeAssignment{{
		ResourceID: ids2[0], Code: "XT5-SB020-ST-T01-0002",
	}})
	if err == nil {
		t.Fatal("非 pending 草稿应失败")
	}
	if errors.Is(err, biz.ErrCodeSeqConflict) {
		t.Errorf("err = %v, 不该被标成撞键哨兵（会触发无意义的三轮重取号）", err)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want 命中 errs.ErrConflict", err)
	}
}

// TestIsDuplicateKey 断言判重谓词本身：认驱动原文，**不认**已经包装好的业务哨兵。
//
// 后者是关键：`errors.Is(err, errs.ErrConflict)` 为真不代表"数据库刚报了一次
// 唯一键"。把它算进去，AssignCodesAndApprove 的"撞键以外冲突"会被当成可重试
// 的撞键，biz 就会对着同一个已决状态重试三轮。
func TestIsDuplicateKey(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"sqlite 真唯一冲突", recodeRealUniqueViolation(t, db), true},
		{"mysql 1062 原文", errors.New("Error 1062 (23000): Duplicate entry 'X-0' for key 'mechops_resources.uk_res_code'"), true},
		{"postgres 唯一冲突原文", errors.New("pq: duplicate key value violates unique constraint \"uk_res_code\""), true},
		{"sqlite 唯一约束原文", errors.New("UNIQUE constraint failed: mechops_resources.resource_code"), true},
		{"普通错误", errors.New("database is locked"), false},
		{"已是业务哨兵（包装过的 ErrConflict）", fmt.Errorf("%w: draft is not pending", errs.ErrConflict), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isDuplicateKey(c.err); got != c.want {
				t.Errorf("isDuplicateKey(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}
	// uniqueViolation 的行为一字不变：撞键 → 409 哨兵；非撞键 → 原样返回。
	if err := uniqueViolation(errors.New("Error 1062 (23000): Duplicate entry 'X' for key 'uk'")); !errors.Is(err, errs.ErrConflict) {
		t.Errorf("uniqueViolation(1062) = %v, want 命中 errs.ErrConflict", err)
	}
	if err := uniqueViolation(errors.New("database is locked")); err == nil || errors.Is(err, errs.ErrConflict) {
		t.Errorf("uniqueViolation(非撞键) = %v, want 原样返回", err)
	}
}

// recodeRealUniqueViolation 用真 SQLite 造一次唯一键冲突（不走驱动字符串猜测）。
//
// 任何一次 Create 撞唯一索引的插入都行 —— 这里用 sites 表的 uk_sites_code：
// 它只有两列（code + delete_marker），不依赖业务夹具。
func recodeRealUniqueViolation(t *testing.T, db *gorm.DB) error {
	t.Helper()
	mk := func() *mechops.Site {
		return &mechops.Site{
			SiteCode: "UK-PROBE-1", NameZh: "唯一性测试点", SiteType: "tunnel",
			SectionCode: "SEC-1", Dom: "dom:1",
		}
	}
	if err := db.Create(mk()).Error; err != nil {
		t.Fatalf("seed site for unique probe: %v", err)
	}
	err := db.Create(mk()).Error
	if err == nil {
		t.Fatal("第二次 Create 应该撞 uk_sites_code")
	}
	return err
}

// ---------------------------------------------------------------------------
// r52 孤儿草稿：已结束的单（approved / cancelled）不再造、也不再删草稿
// ---------------------------------------------------------------------------

// TestEnsureCodeDraftsRefusesFinishedRequest 钉住 r52 压测查库查出来的那个孤儿：
// 失败方某轮 ① 读到 submitted → 胜者提交审批（草稿全 approved、单 approved）→
// 失败方 ③ EnsureCodeDrafts 只查到 0 条 pending → **又按 qty 造了一批** → 随后
// 申请单的 CAS 失败，但草稿已经落库 → 单已 approved 却挂着 pending 草稿。
func TestEnsureCodeDraftsRefusesFinishedRequest(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)
	req := &mechops.CodeRequest{
		RequestNo: "CR-20261218-0020", ApplicantID: 1, Dom: "dom:1",
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
		Qty: 2, Status: biz.CodeRequestSubmitted, AssignedCodesJSON: "[]",
	}
	if err := repo.CreateCodeRequest(ctx, req); err != nil {
		t.Fatalf("create request: %v", err)
	}
	ids, _, err := repo.EnsureCodeDrafts(ctx, req)
	if err != nil {
		t.Fatalf("EnsureCodeDrafts: %v", err)
	}
	if len(ids) != 2 {
		t.Fatalf("草稿 = %d, want 2", len(ids))
	}
	// 场景 A（r50 #12 的真实形状）：胜者批完 —— 草稿转 approved（拿真码）、单转 approved。
	if err := db.Model(&mechops.Resource{}).Where("id IN ?", ids).Updates(map[string]any{
		"code_state":    biz.CodeStateApproved,
		"resource_code": gorm.Expr("CONCAT('XT5-SB010-ST-T01-000', id % 10)"),
	}).Error; err != nil {
		// SQLite 没有 CONCAT：退回逐条更新（两条而已）。
		for i, id := range ids {
			if err := db.Model(&mechops.Resource{}).Where("id = ?", id).Updates(map[string]any{
				"code_state":    biz.CodeStateApproved,
				"resource_code": fmt.Sprintf("XT5-SB010-ST-T01-000%d", i+1),
			}).Error; err != nil {
				t.Fatalf("mark draft approved: %v", err)
			}
		}
	}
	if err := db.Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).
		Update("status", biz.CodeRequestApproved).Error; err != nil {
		t.Fatalf("mark request approved: %v", err)
	}

	// 失败方现在再来对齐草稿：必须被拒，且**一条都不许造**。
	again, _, err := repo.EnsureCodeDrafts(ctx, req)
	if err == nil {
		t.Fatalf("已 approved 的单仍被对齐出了 %d 条草稿（就是 r52 的孤儿）", len(again))
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want 命中 errs.ErrConflict（biz 据此收敛成 409 状态错）", err)
	}
	var pending int64
	db.Model(&mechops.Resource{}).Where("code_request_id = ? AND code_state = ? AND delete_marker = 0",
		req.ID, biz.CodeStatePending).Count(&pending)
	if pending != 0 {
		t.Errorf("已 approved 的单名下还有 %d 条 pending 草稿（孤儿）", pending)
	}
	var approved int64
	db.Model(&mechops.Resource{}).Where("code_request_id = ? AND code_state = ? AND delete_marker = 0",
		req.ID, biz.CodeStateApproved).Count(&approved)
	if approved != 2 {
		t.Errorf("已赋码草稿 = %d 条, want 2（守卫不该动已经落库的码）", approved)
	}

	// 场景 B：单是 approved 但草稿还挂着 pending（脏状态）—— 守卫必须**既不造也不删**。
	req2 := &mechops.CodeRequest{
		RequestNo: "CR-20261218-0021", ApplicantID: 1, Dom: "dom:1",
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
		Qty: 2, Status: biz.CodeRequestSubmitted, AssignedCodesJSON: "[]",
	}
	if err := repo.CreateCodeRequest(ctx, req2); err != nil {
		t.Fatalf("create request 2: %v", err)
	}
	if _, _, err := repo.EnsureCodeDrafts(ctx, req2); err != nil {
		t.Fatalf("EnsureCodeDrafts 2: %v", err)
	}
	if err := db.Model(&mechops.CodeRequest{}).Where("id = ?", req2.ID).
		Update("status", biz.CodeRequestApproved).Error; err != nil {
		t.Fatalf("mark request 2 approved: %v", err)
	}
	if _, _, err := repo.EnsureCodeDrafts(ctx, req2); !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want errs.ErrConflict", err)
	}
	var stillPending int64
	db.Model(&mechops.Resource{}).Where("code_request_id = ? AND code_state = ? AND delete_marker = 0",
		req2.ID, biz.CodeStatePending).Count(&stillPending)
	if stillPending != 2 {
		t.Errorf("pending 草稿 = %d 条, want 2（守卫既不该造新的，也不该删已有的）", stillPending)
	}
}

// TestEnsureCodeDraftsRefusesCancelledRequest：取消掉的单同样不再造草稿。
//
// 这条同时挡住「submit vs cancel」那个对称窗口：cancel 已清掉草稿并把单改
// cancelled，失败方的 submit 若照原逻辑对齐，会把 qty 条草稿重新造出来（而
// 随后的 UpdateCodeRequest 没有状态谓词，还会把 cancelled 写回 submitted）。
func TestEnsureCodeDraftsRefusesCancelledRequest(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)
	req := &mechops.CodeRequest{
		RequestNo: "CR-20261218-0022", ApplicantID: 1, Dom: "dom:1",
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
		Qty: 2, Status: biz.CodeRequestDraft, AssignedCodesJSON: "[]",
	}
	if err := repo.CreateCodeRequest(ctx, req); err != nil {
		t.Fatalf("create request: %v", err)
	}
	if _, _, err := repo.EnsureCodeDrafts(ctx, req); err != nil {
		t.Fatalf("EnsureCodeDrafts: %v", err)
	}
	// 取消：先清 pending 草稿，再把单改 cancelled（biz.CancelCodeRequest 的顺序）。
	if n, err := repo.RemovePendingDrafts(ctx, req.ID); err != nil || n != 2 {
		t.Fatalf("RemovePendingDrafts = (%d, %v), want (2, nil)", n, err)
	}
	if err := db.Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).
		Update("status", biz.CodeRequestCancelled).Error; err != nil {
		t.Fatalf("mark request cancelled: %v", err)
	}

	ids, _, err := repo.EnsureCodeDrafts(ctx, req)
	if err == nil {
		t.Fatalf("已 cancelled 的单仍被对齐出了 %d 条草稿", len(ids))
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want errs.ErrConflict", err)
	}
	var pending int64
	db.Model(&mechops.Resource{}).Where("code_request_id = ? AND code_state = ? AND delete_marker = 0",
		req.ID, biz.CodeStatePending).Count(&pending)
	if pending != 0 {
		t.Errorf("已 cancelled 的单名下又冒出 %d 条 pending 草稿", pending)
	}
}

// TestEnsureCodeDraftsStillWorksForOpenStatuses 是上面两条守卫的回归对照：
// draft / rejected / submitted 三个"还活着"的状态**照原逻辑**（少补多删）。
//
// 尤其是 rejected：驳回后申请人改一改再提交走的就是这条路径，守卫一旦把 rejected
// 也拦掉，整条"驳回 → 改 → 重提"的链路就断了。
func TestEnsureCodeDraftsStillWorksForOpenStatuses(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)
	for i, status := range []string{
		biz.CodeRequestDraft, biz.CodeRequestRejected, biz.CodeRequestSubmitted,
	} {
		req := &mechops.CodeRequest{
			RequestNo: fmt.Sprintf("CR-20261218-003%d", i), ApplicantID: 1, Dom: "dom:1",
			SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
			Qty: 2, Status: status, AssignedCodesJSON: "[]",
		}
		if err := repo.CreateCodeRequest(ctx, req); err != nil {
			t.Fatalf("create request (%s): %v", status, err)
		}
		ids, codes, err := repo.EnsureCodeDrafts(ctx, req)
		if err != nil {
			t.Fatalf("状态 %s 的草稿对齐被拒了：%v（守卫只该拦 approved/cancelled）", status, err)
		}
		if len(ids) != 2 || len(codes) != 2 {
			t.Fatalf("状态 %s：草稿 = %d 条 / 码 %d 个, want 2/2", status, len(ids), len(codes))
		}
		// 多删：qty 改成 1 → 从末尾删一条。
		req.Qty = 1
		ids2, _, err := repo.EnsureCodeDrafts(ctx, req)
		if err != nil {
			t.Fatalf("状态 %s 裁剪草稿失败：%v", status, err)
		}
		if len(ids2) != 1 {
			t.Errorf("状态 %s：裁剪后草稿 = %d 条, want 1", status, len(ids2))
		}
	}
}

// TestEnsureCodeDraftsRaceWithApproveLeavesNoOrphan 是真库上的并发回归：
// 两个 goroutine 同时走"对齐草稿 → 赋码通过"，多跑几轮，最后断言那条不变式 ——
// **已 approved 的单名下不得有任何 pending 草稿**。
//
// 断言只看不变式、不看谁赢/谁报什么错：SQLite 的共享内存库在并发写时会给
// SQLITE_BUSY / table locked，那些是"没成"而不是"坏了"，被容忍（打日志）。
func TestEnsureCodeDraftsRaceWithApproveLeavesNoOrphan(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)

	for round := 0; round < 8; round++ {
		req := &mechops.CodeRequest{
			RequestNo: fmt.Sprintf("CR-20261218-80%02d", round), ApplicantID: 1, Dom: "dom:1",
			SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
			Qty: 2, Status: biz.CodeRequestSubmitted, AssignedCodesJSON: "[]",
		}
		if err := repo.CreateCodeRequest(ctx, req); err != nil {
			t.Fatalf("create request: %v", err)
		}

		var wg sync.WaitGroup
		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				// g1 随机晚 0~4ms 才去对齐草稿 —— 这样它的 EnsureCodeDrafts 常常落在
				// g0 已经批完（草稿转 approved、单 approved）**之后**，正是 r52 的那个
				// 窗口。没有守卫时这一支就会造出孤儿（已验证：把守卫关掉本用例会红）。
				if g == 1 {
					time.Sleep(time.Duration(rand.IntN(5)) * time.Millisecond)
				}
				// 失败方的典型路径：先对齐草稿（这一步在旧实现里会造孤儿）。
				if _, _, err := repo.EnsureCodeDrafts(ctx, req); err != nil {
					t.Logf("round %d g%d EnsureCodeDrafts: %v（容忍：并发下的冲突/忙）", round, g, err)
				}
				approver := uint64(90 + g)
				now := time.Now()
				approved := *req
				approved.Status = biz.CodeRequestApproved
				approved.ApproverID = &approver
				approved.Approver = fmt.Sprintf("审批人%d", g)
				approved.ApprovedAt = &now
				codes := []string{
					fmt.Sprintf("XT5-SB010-ST-T01-%04d", round*10+g*2+1),
					fmt.Sprintf("XT5-SB010-ST-T01-%04d", round*10+g*2+2),
				}
				approved.AssignedCodesJSON = mechops.MarshalStringList(codes)
				drafts, err := repo.ListCodeDrafts(ctx, req.ID)
				if err != nil || len(drafts) != 2 {
					t.Logf("round %d g%d ListCodeDrafts = (%d, %v)（容忍）", round, g, len(drafts), err)
					return
				}
				ids := []uint64{drafts[0].ID, drafts[1].ID}
				approved.AssignedResourceIDsJSON = biz.MarshalUintList(ids)
				err = repo.AssignCodesAndApprove(ctx, &approved, []biz.CodeAssignment{
					{ResourceID: ids[0], Code: codes[0], EquipNameCode: "SB010", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
					{ResourceID: ids[1], Code: codes[1], EquipNameCode: "SB010", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
				})
				if err != nil {
					t.Logf("round %d g%d AssignCodesAndApprove: %v（容忍：另一个赢了/忙）", round, g, err)
				}
			}(g)
		}
		wg.Wait()

		// 不变式：单已 approved ⇒ 名下 pending 草稿必须是 0。
		var status string
		if err := db.Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).
			Pluck("status", &status).Error; err != nil {
			t.Fatalf("round %d: read status: %v", round, err)
		}
		var pending int64
		db.Model(&mechops.Resource{}).
			Where("code_request_id = ? AND code_state = ? AND delete_marker = 0", req.ID, biz.CodeStatePending).
			Count(&pending)
		if status == biz.CodeRequestApproved && pending != 0 {
			t.Fatalf("round %d：单已 approved 却挂着 %d 条 pending 草稿（r52 的孤儿）", round, pending)
		}
	}
}

// ---------------------------------------------------------------------------
// QA-R3-03：取消必须是**一步**（CAS 改状态 + 同一事务删草稿），提交要带状态谓词
// ---------------------------------------------------------------------------

// crCancellableStatuses 是"可取消"的状态集合 —— 与 biz 的状态机同口径（这里手写
// 一份是因为 store 包看不到 biz 的私有迁移表；biz 侧传进来的就是这三态）。
func crCancellableStatuses() []string {
	return []string{biz.CodeRequestDraft, biz.CodeRequestSubmitted, biz.CodeRequestRejected}
}

// TestCancelCodeRequestAtomicIsOneStep 钉住 QA-R3-03 的两个形态：
//
//	形态 A：取消**之后**再对齐草稿 → 撞 Ensure 守卫（不会补出孤儿）
//	形态 B：取消**之后**再审批 → 申请单 CAS 失败（不会把 cancelled 批成 approved）
//
// 关键在"取消是原子的"：旧实现先删草稿、再盲写状态，中间那一瞬两者都不成立。
func TestCancelCodeRequestAtomicIsOneStep(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)

	// 形态 A 的前置：rejected + 2 条 pending 草稿。
	rej := &mechops.CodeRequest{
		RequestNo: "CR-20261218-4001", ApplicantID: 1, Dom: "dom:1",
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
		Qty: 2, Status: biz.CodeRequestRejected, AssignedCodesJSON: "[]",
	}
	if err := repo.CreateCodeRequest(ctx, rej); err != nil {
		t.Fatalf("create request: %v", err)
	}
	if _, _, err := repo.EnsureCodeDrafts(ctx, rej); err != nil {
		t.Fatalf("EnsureCodeDrafts: %v", err)
	}

	if err := repo.CancelCodeRequestAtomic(ctx, rej.ID, crCancellableStatuses()); err != nil {
		t.Fatalf("CancelCodeRequestAtomic: %v", err)
	}
	// 状态与草稿必须**同时**生效。
	var status string
	db.Model(&mechops.CodeRequest{}).Where("id = ?", rej.ID).Pluck("status", &status)
	if status != biz.CodeRequestCancelled {
		t.Errorf("status = %q, want cancelled", status)
	}
	var pending int64
	db.Model(&mechops.Resource{}).Where("code_request_id = ? AND code_state = ? AND delete_marker = 0",
		rej.ID, biz.CodeStatePending).Count(&pending)
	if pending != 0 {
		t.Errorf("取消后仍挂着 %d 条 pending 草稿", pending)
	}
	// 形态 A 的后半：失败方现在再来对齐草稿 → 撞守卫（不补孤儿）。
	if _, _, err := repo.EnsureCodeDrafts(ctx, rej); !errors.Is(err, errs.ErrConflict) {
		t.Errorf("已 cancelled 的单对齐草稿 err = %v, want errs.ErrConflict", err)
	}
	db.Model(&mechops.Resource{}).Where("code_request_id = ? AND code_state = ? AND delete_marker = 0",
		rej.ID, biz.CodeStatePending).Count(&pending)
	if pending != 0 {
		t.Errorf("已 cancelled 的单名下又冒出 %d 条 pending 草稿（形态 A 的孤儿）", pending)
	}

	// 形态 B：submitted + 2 条 pending → 取消之后审批必须失败（approved 不被覆盖）。
	sub := &mechops.CodeRequest{
		RequestNo: "CR-20261218-4002", ApplicantID: 1, Dom: "dom:1",
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
		Qty: 2, Status: biz.CodeRequestSubmitted, AssignedCodesJSON: "[]",
	}
	if err := repo.CreateCodeRequest(ctx, sub); err != nil {
		t.Fatalf("create request 2: %v", err)
	}
	ids, _, err := repo.EnsureCodeDrafts(ctx, sub)
	if err != nil {
		t.Fatalf("EnsureCodeDrafts 2: %v", err)
	}
	if err := repo.CancelCodeRequestAtomic(ctx, sub.ID, crCancellableStatuses()); err != nil {
		t.Fatalf("CancelCodeRequestAtomic 2: %v", err)
	}
	approver := uint64(99)
	now := time.Now()
	approved := *sub
	approved.Status = biz.CodeRequestApproved
	approved.ApproverID = &approver
	approved.Approver = "管理员"
	approved.ApprovedAt = &now
	approved.AssignedCodesJSON = `["XT5-SB010-ST-T01-0001","XT5-SB010-ST-T01-0002"]`
	approved.AssignedResourceIDsJSON = biz.MarshalUintList(ids)
	err = repo.AssignCodesAndApprove(ctx, &approved, []biz.CodeAssignment{
		{ResourceID: ids[0], Code: "XT5-SB010-ST-T01-0001", EquipNameCode: "SB010", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
		{ResourceID: ids[1], Code: "XT5-SB010-ST-T01-0002", EquipNameCode: "SB010", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
	})
	if err == nil {
		t.Fatal("已 cancelled 的单居然被批成了 approved（cancel 被覆盖）")
	}
	db.Model(&mechops.CodeRequest{}).Where("id = ?", sub.ID).Pluck("status", &status)
	if status != biz.CodeRequestCancelled {
		t.Errorf("取消后状态 = %q, want 保持 cancelled（不能被审批覆盖）", status)
	}
	var approvedDrafts int64
	db.Model(&mechops.Resource{}).Where("code_request_id = ? AND code_state = ? AND delete_marker = 0",
		sub.ID, biz.CodeStateApproved).Count(&approvedDrafts)
	if approvedDrafts != 0 {
		t.Errorf("已 cancelled 的单名下出现了 %d 条 approved 草稿", approvedDrafts)
	}
}

// TestCancelCodeRequestAtomicRejectsFinishedAndRepeat：已结束的单不能再取消；
// 取消两次第二次落空（CAS），且不重复删。
func TestCancelCodeRequestAtomicRejectsFinishedAndRepeat(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)

	// 不可取消的状态：approved / cancelled。
	for i, st := range []string{biz.CodeRequestApproved, biz.CodeRequestCancelled} {
		req := &mechops.CodeRequest{
			RequestNo: fmt.Sprintf("CR-20261218-41%02d", i), ApplicantID: 1, Dom: "dom:1",
			SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
			Qty: 1, Status: biz.CodeRequestSubmitted, AssignedCodesJSON: "[]",
		}
		if err := repo.CreateCodeRequest(ctx, req); err != nil {
			t.Fatalf("create request: %v", err)
		}
		if err := db.Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).Update("status", st).Error; err != nil {
			t.Fatalf("seed status %s: %v", st, err)
		}
		err := repo.CancelCodeRequestAtomic(ctx, req.ID, crCancellableStatuses())
		if !errors.Is(err, errs.ErrConflict) {
			t.Errorf("状态 %s 的取消 err = %v, want errs.ErrConflict", st, err)
		}
		var got string
		db.Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).Pluck("status", &got)
		if got != st {
			t.Errorf("状态 %s 被改成了 %q", st, got)
		}
	}

	// 取消两次：第二次 409（CAS 落空），终态仍是 cancelled。
	req := &mechops.CodeRequest{
		RequestNo: "CR-20261218-4109", ApplicantID: 1, Dom: "dom:1",
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
		Qty: 2, Status: biz.CodeRequestDraft, AssignedCodesJSON: "[]",
	}
	if err := repo.CreateCodeRequest(ctx, req); err != nil {
		t.Fatalf("create request: %v", err)
	}
	if _, _, err := repo.EnsureCodeDrafts(ctx, req); err != nil {
		t.Fatalf("EnsureCodeDrafts: %v", err)
	}
	if err := repo.CancelCodeRequestAtomic(ctx, req.ID, crCancellableStatuses()); err != nil {
		t.Fatalf("第一次取消: %v", err)
	}
	if err := repo.CancelCodeRequestAtomic(ctx, req.ID, crCancellableStatuses()); !errors.Is(err, errs.ErrConflict) {
		t.Errorf("第二次取消 err = %v, want errs.ErrConflict", err)
	}
	var status string
	db.Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).Pluck("status", &status)
	if status != biz.CodeRequestCancelled {
		t.Errorf("终态 = %q, want cancelled", status)
	}
	// 空 id / 空白名单是参数错误。
	if err := repo.CancelCodeRequestAtomic(ctx, 0, crCancellableStatuses()); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("id=0 err = %v, want errs.ErrInvalid", err)
	}
	if err := repo.CancelCodeRequestAtomic(ctx, req.ID, nil); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("allowedFrom 为空 err = %v, want errs.ErrInvalid", err)
	}
}

// TestUpdateCodeRequestIfStatusCas：提交用的带谓词写入 —— 谓词不成立就 409，
// 而且**一个字段都不写**（否则 cancelled 的单会被"复活"成 submitted）。
func TestUpdateCodeRequestIfStatusCas(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)
	req := &mechops.CodeRequest{
		RequestNo: "CR-20261218-4201", ApplicantID: 1, Dom: "dom:1",
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
		Qty: 2, Status: biz.CodeRequestDraft, AssignedCodesJSON: "[]",
	}
	if err := repo.CreateCodeRequest(ctx, req); err != nil {
		t.Fatalf("create request: %v", err)
	}
	// 正路径：draft → submitted。
	now := time.Now()
	req.Status = biz.CodeRequestSubmitted
	req.SubmittedAt = &now
	if err := repo.UpdateCodeRequestIfStatus(ctx, req, []string{biz.CodeRequestDraft, biz.CodeRequestRejected}); err != nil {
		t.Fatalf("UpdateCodeRequestIfStatus(draft→submitted): %v", err)
	}
	var got mechops.CodeRequest
	db.First(&got, req.ID)
	if got.Status != biz.CodeRequestSubmitted || got.SubmittedAt == nil {
		t.Errorf("提交后 = (%q, %v), want (submitted, 非 nil submitted_at)", got.Status, got.SubmittedAt)
	}

	// 谓词不成立：把单改成 cancelled 之后再"提交" → 409 且状态不变（不复活）。
	if err := db.Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).
		Update("status", biz.CodeRequestCancelled).Error; err != nil {
		t.Fatalf("seed cancelled: %v", err)
	}
	req.Status = biz.CodeRequestSubmitted
	if err := repo.UpdateCodeRequestIfStatus(ctx, req, []string{biz.CodeRequestDraft, biz.CodeRequestRejected}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("对 cancelled 的单提交 err = %v, want errs.ErrConflict", err)
	}
	db.First(&got, req.ID)
	if got.Status != biz.CodeRequestCancelled {
		t.Errorf("状态被盲写成了 %q（应保持 cancelled）", got.Status)
	}
	// 参数校验。
	if err := repo.UpdateCodeRequestIfStatus(ctx, req, nil); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("allowedFrom 为空 err = %v, want errs.ErrInvalid", err)
	}
	if err := repo.UpdateCodeRequestIfStatus(ctx, &mechops.CodeRequest{}, []string{"draft"}); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("id=0 err = %v, want errs.ErrInvalid", err)
	}
}

// TestCancelVsApproveRaceLeavesNoInconsistentRow 是真库上的并发回归（QA-R3-03
// 形态 B 的并发版）：两个 goroutine 同时「取消」和「审批」同一张单，多轮之后断言
// 终局只会是两种自洽形态之一 ——
//
//	① 取消失败、审批成功：status=approved、2 条 approved 草稿、pending=0
//	② 取消成功、审批失败：status=cancelled、pending=0、approved 草稿=0
//
// 绝不允许出现「approved 被覆盖成 cancelled 但草稿已赋码」或「cancelled + pending」。
// 断言只看不变式；SQLite 的 busy/locked 之类只打日志（那是"没成"不是"坏了"）。
func TestCancelVsApproveRaceLeavesNoInconsistentRow(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)

	for round := 0; round < 8; round++ {
		req := &mechops.CodeRequest{
			RequestNo: fmt.Sprintf("CR-20261218-82%02d", round), ApplicantID: 1, Dom: "dom:1",
			SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
			Qty: 2, Status: biz.CodeRequestSubmitted, AssignedCodesJSON: "[]",
		}
		if err := repo.CreateCodeRequest(ctx, req); err != nil {
			t.Fatalf("create request: %v", err)
		}
		ids, _, err := repo.EnsureCodeDrafts(ctx, req)
		if err != nil {
			t.Fatalf("EnsureCodeDrafts: %v", err)
		}

		var wg sync.WaitGroup
		// 两个 goroutine 各自只写自己的那个变量：wg.Wait() 之后读它们是有同步保证的。
		var cancelErr, approveErr error
		wg.Add(2)
		go func() { // 取消方：偶数回合晚 0~3ms（让审批先跑），奇数回合立刻跑（让取消先赢）
			defer wg.Done()
			if round%2 == 0 {
				time.Sleep(time.Duration(rand.IntN(4)) * time.Millisecond)
			}
			cancelErr = repo.CancelCodeRequestAtomic(ctx, req.ID, crCancellableStatuses())
			if cancelErr != nil {
				t.Logf("round %d cancel: %v（容忍：审批赢了/忙）", round, cancelErr)
			}
		}()
		go func() { // 审批方：奇数回合晚 0~3ms（对称地让取消先赢）
			defer wg.Done()
			if round%2 == 1 {
				time.Sleep(time.Duration(rand.IntN(4)) * time.Millisecond)
			}
			approver := uint64(99)
			now := time.Now()
			approved := *req
			approved.Status = biz.CodeRequestApproved
			approved.ApproverID = &approver
			approved.Approver = "管理员"
			approved.ApprovedAt = &now
			approved.AssignedCodesJSON = mechops.MarshalStringList([]string{
				fmt.Sprintf("XT5-SB010-ST-T01-%04d", round*2+1),
				fmt.Sprintf("XT5-SB010-ST-T01-%04d", round*2+2),
			})
			approved.AssignedResourceIDsJSON = biz.MarshalUintList(ids)
			approveErr = repo.AssignCodesAndApprove(ctx, &approved, []biz.CodeAssignment{
				{ResourceID: ids[0], Code: fmt.Sprintf("XT5-SB010-ST-T01-%04d", round*2+1), EquipNameCode: "SB010", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
				{ResourceID: ids[1], Code: fmt.Sprintf("XT5-SB010-ST-T01-%04d", round*2+2), EquipNameCode: "SB010", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
			})
			if approveErr != nil {
				t.Logf("round %d approve: %v（容忍：取消赢了/忙）", round, approveErr)
			}
		}()
		wg.Wait()

		// 失败方的错误**只能是 409 语义**（errs.ErrConflict）：这正是 r54 的 1213 兜底
		// 要保证的 —— 锁竞争 / 输掉竞争都不能变成 500。SQLite 上的
		// `database table is locked: database is deadlocked (6)` 现在也走这条映射。
		if cancelErr != nil && !errors.Is(cancelErr, errs.ErrConflict) {
			t.Fatalf("round %d：cancel 返回了非 409 语义的错误：%v", round, cancelErr)
		}
		if approveErr != nil && !errors.Is(approveErr, errs.ErrConflict) {
			t.Fatalf("round %d：approve 返回了非 409 语义的错误：%v", round, approveErr)
		}

		var status string
		if err := db.Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).Pluck("status", &status).Error; err != nil {
			t.Fatalf("round %d: read status: %v", round, err)
		}
		var pending, approvedDrafts int64
		db.Model(&mechops.Resource{}).
			Where("code_request_id = ? AND code_state = ? AND delete_marker = 0", req.ID, biz.CodeStatePending).
			Count(&pending)
		db.Model(&mechops.Resource{}).
			Where("code_request_id = ? AND code_state = ? AND delete_marker = 0", req.ID, biz.CodeStateApproved).
			Count(&approvedDrafts)

		switch status {
		case biz.CodeRequestApproved:
			if pending != 0 || approvedDrafts != 2 {
				t.Fatalf("round %d：status=approved 但 pending=%d approved=%d（want 0/2）",
					round, pending, approvedDrafts)
			}
		case biz.CodeRequestCancelled:
			if pending != 0 || approvedDrafts != 0 {
				t.Fatalf("round %d：status=cancelled 但 pending=%d approved=%d（want 0/0）",
					round, pending, approvedDrafts)
			}
		default:
			// 两边都没成（SQLite 共享内存库偶发的 database is locked / deadlocked）——
			// 那不是"不一致"，只是这一轮没分出胜负。这时断言**谁也没写坏**：
			// 单还是 submitted，2 条 pending 草稿原样在，一个 approved 都没有。
			// （若哪天真出现「状态没变但草稿被删了」，就是旧的两步走版本，这里会红。）
			t.Logf("round %d：未分胜负（status=%s, pending=%d, approved=%d）", round, status, pending, approvedDrafts)
			if status != biz.CodeRequestSubmitted {
				t.Fatalf("round %d：意外的终态 %q", round, status)
			}
			if pending != 2 || approvedDrafts != 0 {
				t.Fatalf("round %d：单仍是 submitted 但 pending=%d approved=%d（want 2/0）—— 半途的写入",
					round, pending, approvedDrafts)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// r54 的 1213 死锁：AssignCodesAndApprove 也要「先锁申请单行」再动草稿行
// ---------------------------------------------------------------------------

// TestAssignCodesAndApproveRefusesNonSubmittedRequest 钉住新加的"持锁状态下校验
// 状态"这一步（SQLite 上没有 FOR UPDATE，所以这里验的是**逻辑**那一半：
// 单已不是 submitted 时，赋值入口就必须拒绝，且**一个资源字段都不写**）。
//
// MySQL 上同一段代码还带 `SELECT … FOR UPDATE`，把加锁顺序统一成
// 「申请单行 → 草稿行」——那是 1213（r54 的 500）的解法，锁本身只能在 47 上验。
func TestAssignCodesAndApproveRefusesNonSubmittedRequest(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)

	for i, st := range []string{biz.CodeRequestCancelled, biz.CodeRequestApproved, biz.CodeRequestDraft} {
		req := &mechops.CodeRequest{
			RequestNo: fmt.Sprintf("CR-20261218-43%02d", i), ApplicantID: 1, Dom: "dom:1",
			SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
			Qty: 2, Status: biz.CodeRequestSubmitted, AssignedCodesJSON: "[]",
		}
		if err := repo.CreateCodeRequest(ctx, req); err != nil {
			t.Fatalf("create request: %v", err)
		}
		ids, _, err := repo.EnsureCodeDrafts(ctx, req)
		if err != nil {
			t.Fatalf("EnsureCodeDrafts: %v", err)
		}
		// 把单改成"不是 submitted"（模拟并发取消/别的审批先落了库）。
		if err := db.Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).
			Update("status", st).Error; err != nil {
			t.Fatalf("seed status %s: %v", st, err)
		}

		approver := uint64(99)
		now := time.Now()
		approved := *req
		approved.Status = biz.CodeRequestApproved
		approved.ApproverID = &approver
		approved.Approver = "管理员"
		approved.ApprovedAt = &now
		approved.AssignedCodesJSON = mechops.MarshalStringList([]string{
			fmt.Sprintf("XT5-SB010-ST-T01-%04d", 500+i*2+1),
			fmt.Sprintf("XT5-SB010-ST-T01-%04d", 500+i*2+2),
		})
		approved.AssignedResourceIDsJSON = biz.MarshalUintList(ids)
		err = repo.AssignCodesAndApprove(ctx, &approved, []biz.CodeAssignment{
			{ResourceID: ids[0], Code: fmt.Sprintf("XT5-SB010-ST-T01-%04d", 500+i*2+1), EquipNameCode: "SB010", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
			{ResourceID: ids[1], Code: fmt.Sprintf("XT5-SB010-ST-T01-%04d", 500+i*2+2), EquipNameCode: "SB010", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
		})
		if !errors.Is(err, errs.ErrConflict) {
			t.Errorf("状态 %s 下赋值 err = %v, want errs.ErrConflict（biz 据此收敛成 409 状态错，不是 500）", st, err)
		}
		// 一个字节都没写：草稿还是 pending、还是占位码；单的状态也没被改成 approved。
		var d0 mechops.Resource
		if err := db.First(&d0, ids[0]).Error; err != nil {
			t.Fatalf("read draft: %v", err)
		}
		if d0.CodeState != biz.CodeStatePending || d0.ResourceCode != biz.PendingCodeOf(req.RequestNo, 1) {
			t.Errorf("状态 %s 下草稿被改动了：(%q, %q)", st, d0.CodeState, d0.ResourceCode)
		}
		var gotStatus string
		db.Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).Pluck("status", &gotStatus)
		if gotStatus != st {
			t.Errorf("申请单状态 = %q, want 保持 %q", gotStatus, st)
		}
	}

	// 单不存在（软删/没落库）→ 404 语义，不写任何草稿。
	ghost := &mechops.CodeRequest{ID: 999999, RequestNo: "CR-20261218-4399", Qty: 1}
	err := repo.AssignCodesAndApprove(ctx, ghost, []biz.CodeAssignment{{ResourceID: 1, Code: "XT5-SB010-ST-T01-0999"}})
	if !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("单不存在 err = %v, want errs.ErrNotFound", err)
	}
}

// TestAssignCodesAndApproveKeepsLockOrderOnHappyPath 是回归：加了"持锁校验"之后
// 正路径仍然一次成功（锁读 → 逐条赋码 → 申请单 CAS），别把正常审批弄坏。
func TestAssignCodesAndApproveKeepsLockOrderOnHappyPath(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)
	req := &mechops.CodeRequest{
		RequestNo: "CR-20261218-4401", ApplicantID: 1, Dom: "dom:1",
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
		Qty: 2, Status: biz.CodeRequestSubmitted, AssignedCodesJSON: "[]",
	}
	if err := repo.CreateCodeRequest(ctx, req); err != nil {
		t.Fatalf("create request: %v", err)
	}
	ids, _, err := repo.EnsureCodeDrafts(ctx, req)
	if err != nil {
		t.Fatalf("EnsureCodeDrafts: %v", err)
	}
	approver := uint64(99)
	now := time.Now()
	approved := *req
	approved.Status = biz.CodeRequestApproved
	approved.ApproverID = &approver
	approved.Approver = "管理员"
	approved.ApprovedAt = &now
	approved.AssignedCodesJSON = `["XT5-SB010-ST-T01-0001","XT5-SB010-ST-T01-0002"]`
	approved.AssignedResourceIDsJSON = biz.MarshalUintList(ids)
	if err := repo.AssignCodesAndApprove(ctx, &approved, []biz.CodeAssignment{
		{ResourceID: ids[0], Code: "XT5-SB010-ST-T01-0001", EquipNameCode: "SB010", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
		{ResourceID: ids[1], Code: "XT5-SB010-ST-T01-0002", EquipNameCode: "SB010", EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
	}); err != nil {
		t.Fatalf("正路径被锁序改动弄坏了：%v", err)
	}
	var got mechops.CodeRequest
	db.First(&got, req.ID)
	if got.Status != biz.CodeRequestApproved {
		t.Errorf("status = %q, want approved", got.Status)
	}
	var d0 mechops.Resource
	db.First(&d0, ids[0])
	if d0.CodeState != biz.CodeStateApproved || d0.ResourceCode != "XT5-SB010-ST-T01-0001" {
		t.Errorf("草稿 0 = (%q, %q), want (approved, XT5-SB010-ST-T01-0001)", d0.CodeState, d0.ResourceCode)
	}
}

// ---------------------------------------------------------------------------
// 锁竞争 → 409（r54 的 1213 兜底）
// ---------------------------------------------------------------------------

// TestLockContentionMapping 钉住「锁竞争失败 → 409 而不是 500」这条兜底的四件事：
//
//	① isLockContention 认 InnoDB 1213/1205 与 SQLite 的 locked/busy 原文；
//	② 1213 **不是** 撞键（isDuplicateKey 必须为 false）—— 否则会被 biz 的
//	   "重取号重试"吃掉，锁竞争重试只会放大争用；
//	③ lockContention 包出来的错误：命中 errs.ErrConflict（→ 409 mechops.conflict）、
//	   **不**命中 biz.ErrCodeSeqConflict，且**保留驱动原文**（4xx 不打服务端日志，
//	   审计行里的 ErrorMessage 是唯一能把原始原因带回去的通道）；
//	④ 已经是业务哨兵的错误原样返回（不重复包、不改写）。
func TestLockContentionMapping(t *testing.T) {
	t.Parallel()

	lockErrs := []struct {
		name string
		err  error
	}{
		{"InnoDB 1213 死锁", errors.New("Error 1213 (40001): Deadlock found when trying to get lock; try restarting transaction")},
		{"InnoDB 1205 锁等待超时", errors.New("Error 1205 (HY000): Lock wait timeout exceeded; try restarting transaction")},
		{"SQLite 表锁死锁", errors.New("database table is locked: database is deadlocked (6)")},
		{"SQLite busy", errors.New("database is locked")},
		{"SQLite SQLITE_BUSY", errors.New("sqlite3: SQLITE_BUSY")},
	}
	for _, c := range lockErrs {
		t.Run(c.name, func(t *testing.T) {
			if !isLockContention(c.err) {
				t.Errorf("isLockContention(%v) = false, want true", c.err)
			}
			// ② 1213 绝不能被当成撞键。
			if isDuplicateKey(c.err) {
				t.Errorf("isDuplicateKey(%v) = true —— 锁竞争被误判成撞键，会被 biz 重试放大争用", c.err)
			}
			wrapped := lockContention(c.err)
			if !errors.Is(wrapped, errs.ErrConflict) {
				t.Errorf("lockContention(%v) = %v, want 命中 errs.ErrConflict（→ 409）", c.err, wrapped)
			}
			if errors.Is(wrapped, biz.ErrCodeSeqConflict) {
				t.Errorf("lockContention(%v) 命中了 ErrCodeSeqConflict —— 锁竞争不该进「重取号重试」", c.err)
			}
			// ③ 原文保留（运维要能区分"锁竞争"与"真冲突"）。
			if !strings.Contains(wrapped.Error(), c.err.Error()) {
				t.Errorf("包装后的错误丢了驱动原文：%q", wrapped.Error())
			}
		})
	}

	// 非锁竞争的错误：判据必须为 false，且 lockContention 原样返回（不误包）。
	otherErrs := []error{
		errors.New("database is locked up: schema mismatch"), // 只是含 locked 但不是那句 —— 见下断言
		errors.New("no such table: mechops_resources"),
		errors.New("context deadline exceeded"),
	}
	for _, err := range otherErrs {
		if err.Error() == "database is locked up: schema mismatch" {
			// 这条其实含 "database is locked" 前缀 → 会被判成锁竞争。留着确认判据是
			// 子串匹配（宁可多认也不要把真 1213 漏成 500）。这里明确断言它的行为。
			if !isLockContention(err) {
				t.Errorf("含 database is locked 子串的错误应判成锁竞争：%v", err)
			}
			continue
		}
		if isLockContention(err) {
			t.Errorf("isLockContention(%v) = true, want false", err)
		}
		if got := lockContention(err); got != err {
			t.Errorf("lockContention(%v) = %v, want 原样返回", err, got)
		}
	}

	// ④ 已经是业务哨兵：原样返回，不重复包（否则消息会一层层套下去）。
	already := fmt.Errorf("%w: duplicate key", errs.ErrConflict)
	if got := lockContention(already); got != already {
		t.Errorf("lockContention(已包过的 ErrConflict) = %v, want 原样返回", got)
	}
	if isLockContention(already) {
		t.Error("errors.Is(err, errs.ErrConflict) 为真的错误不该再被判成锁竞争")
	}
	// uniqueViolation 与 lockContention 的合成：真撞键仍然是撞键（不是锁竞争）。
	dupErr := errors.New("Error 1062 (23000): Duplicate entry 'A-0' for key 'uk_res_code'")
	if got := lockContention(uniqueViolation(dupErr)); errors.Is(got, biz.ErrCodeSeqConflict) {
		t.Errorf("撞键被包成了锁竞争：%v", got)
	} else if !errors.Is(got, errs.ErrConflict) || got.Error() != "conflict: duplicate key" {
		t.Errorf("撞键在 lockContention 之后变了形状：%v", got)
	}
	if nil != lockContention(nil) {
		t.Error("lockContention(nil) 必须是 nil")
	}
}
