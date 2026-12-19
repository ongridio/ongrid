package store

// ---------------------------------------------------------------------------
// FR-108 / FR-109 存储层的**独立**验收（QA）
//
// 与工程师的 code_request_test.go 分开写，看的都是"只有真库能答、且出错代价
// 最高"的四件事：
//
//	① 45 张表（数出来，不是读常量）+ 重复 Migrate 幂等；
//	② 两张新表的唯一键确实收尾 delete_marker（撤销过的东西能重新登记）；
//	③ 赋码事务的原子性 —— 注入一条必定 CAS 失败的赋码，整单必须回滚
//	   （申请单还是 submitted、已改过的草稿回到 pending、新码一个字都没落库）；
//	④ 取号扫描的三个边界：脏尾（…-0009A）不参与、软删行参与、别的号段不串；
//	   legacy_code 分批回填的循环在多批场景下必须收敛（不是死循环）。
// ---------------------------------------------------------------------------

import (
	"context"
	"strings"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// qaBaseResource 造一行最小可用的资源（其它用例只关心指定的那几列）。
func qaBaseResource(code, dom string) *mechops.Resource {
	return &mechops.Resource{
		ResourceCode: code, Name: code, ResourceType: "switch",
		SiteID: 1, SiteCode: "SITE-QA", SectionCode: "SEC-QA", Dom: dom,
		Status: mechops.StatusUnknown, Reachability: mechops.ReachabilityUnknown,
		Health: mechops.HealthUnknown, Availability: mechops.AvailabilityUnknown,
		LifecycleState: mechops.LifecyclePlanning,
		LabelsJSON:     "{}", PropsJSON: "{}", Enabled: true,
	}
}

// TestQAFR109_TableCountIs45AndMigrateIsIdempotent 数真实表：45 张、重复迁移不增表。
func TestQAFR109_TableCountIs45AndMigrateIsIdempotent(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	if err := Migrate(db, true); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	countTables := func() int {
		var names []string
		if err := db.Raw("SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'").
			Scan(&names).Error; err != nil {
			t.Fatalf("list tables: %v", err)
		}
		n := 0
		for _, s := range names {
			if strings.HasPrefix(s, "mechops_") {
				n++
			}
		}
		return n
	}
	if got := countTables(); got != 45 {
		t.Fatalf("mechops_ 表数 = %d, want 45（FR-109 的第 44/45 张）", got)
	}
	if TableCount() != 45 {
		t.Errorf("TableCount() = %d, want 45", TableCount())
	}
	for _, table := range []string{"mechops_code_requests", "mechops_code_dict_versions"} {
		if !db.Migrator().HasTable(table) {
			t.Errorf("缺表 %s", table)
		}
	}
	// 重复迁移：表数不变，且不报错（滚动发布反复重启的形态）。
	if err := Migrate(db, true); err != nil {
		t.Fatalf("Migrate #2: %v", err)
	}
	if got := countTables(); got != 45 {
		t.Errorf("重复迁移后表数 = %d, want 45", got)
	}
	// 字典基线只种一次（v1 各一条），重跑不重复。
	for _, dictType := range []string{biz.DictTypeEquName, biz.DictTypeEquPosition} {
		var n int64
		db.Model(&mechops.CodeDictVersion{}).Where("dict_type = ?", dictType).Count(&n)
		if n != 1 {
			t.Errorf("%s 版本数 = %d, want 1（v1 基线只种一次）", dictType, n)
		}
	}
}

// TestQAFR109_UniqueIndexesCloseWithDeleteMarker 断言两个唯一键都收尾 delete_marker：
// 撤销过的单号 / 版本可以重新登记，而活着的重复必须被库挡住。
func TestQAFR109_UniqueIndexesCloseWithDeleteMarker(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)

	mk := func() *mechops.CodeRequest {
		return &mechops.CodeRequest{
			RequestNo: "CR-20261218-0001", ApplicantID: 1, Dom: "dom:1",
			SystemCode: "XT5", EquCode: "SB010", EquPositionCode: "ST-T01",
			Qty: 1, Status: biz.CodeRequestDraft,
			AssignedCodesJSON: "[]", AssignedResourceIDsJSON: "[]",
		}
	}
	first := mk()
	if err := db.Create(first).Error; err != nil {
		t.Fatalf("insert request: %v", err)
	}
	// 活着的同号 → 必须被唯一键挡住。
	if err := db.Create(mk()).Error; err == nil {
		t.Fatal("同一 request_no 被插了两次（uk_code_req_no 没生效）")
	}
	// 软删之后同号可以重新登记（撤销错了要能再建）。
	if err := db.Where("id = ?", first.ID).Delete(&mechops.CodeRequest{}).Error; err != nil {
		t.Fatalf("soft delete request: %v", err)
	}
	if err := db.Create(mk()).Error; err != nil {
		t.Fatalf("软删后重建同号失败：%v", err)
	}

	ver := func() *mechops.CodeDictVersion {
		return &mechops.CodeDictVersion{
			DictType: biz.DictTypeEquName, Version: "v9",
			AddedCodesJSON: `[{"code":"SB900","name":"x"}]`,
		}
	}
	v1 := ver()
	if err := db.Create(v1).Error; err != nil {
		t.Fatalf("insert dict version: %v", err)
	}
	if err := db.Create(ver()).Error; err == nil {
		t.Fatal("同一 (dict_type, version) 被插了两次（uk_code_dict_ver 没生效）")
	}
	if err := db.Where("id = ?", v1.ID).Delete(&mechops.CodeDictVersion{}).Error; err != nil {
		t.Fatalf("soft delete dict version: %v", err)
	}
	if err := db.Create(ver()).Error; err != nil {
		t.Fatalf("软删后重建同版本失败：%v", err)
	}
}

// TestQAFR109_AssignCodesAndApproveRollsBackOnCASFailure 注入一条必定失败的赋码，
// 断言整单回滚："单已通过但设备没有码"是最难被事后发现的一种形态。
func TestQAFR109_AssignCodesAndApproveRollsBackOnCASFailure(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)

	req := &mechops.CodeRequest{
		RequestNo: "CR-20261218-0002", ApplicantID: 1, Dom: "dom:1",
		SystemCode: "XT5", EquCode: "SB010", EquPositionCode: "ST-T01",
		Qty: 2, Status: biz.CodeRequestSubmitted,
		AssignedCodesJSON: "[]", AssignedResourceIDsJSON: "[]",
	}
	if err := repo.CreateCodeRequest(ctx, req); err != nil {
		t.Fatalf("create request: %v", err)
	}
	ids, codes, err := repo.EnsureCodeDrafts(ctx, req)
	if err != nil {
		t.Fatalf("EnsureCodeDrafts: %v", err)
	}
	if len(ids) != 2 {
		t.Fatalf("草稿 = %d, want 2", len(ids))
	}
	// 一台不属于本单的资源（code_state 是 approved）：拿它当第二条赋码的落点，
	// 谓词里的 code_request_id / code_state 两个条件都会不成立 → CAS 失败。
	stranger := qaBaseResource("QA-STRANGER-1", "dom:1")
	stranger.CodeState = biz.CodeStateApproved
	if err := repo.CreateResource(ctx, stranger); err != nil {
		t.Fatalf("create stranger: %v", err)
	}

	approverID := uint64(9)
	req.Status = biz.CodeRequestApproved
	req.ApproverID = &approverID
	req.Approver = "管理员"
	req.AssignedCodesJSON = mechops.MarshalStringList([]string{"XT5-SB010-ST-T01-0001", "XT5-SB010-ST-T01-0002"})
	req.AssignedResourceIDsJSON = biz.MarshalUintList(ids)
	assignments := []biz.CodeAssignment{
		{ResourceID: ids[0], Code: "XT5-SB010-ST-T01-0001", EquipNameCode: "SB010",
			EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
		{ResourceID: stranger.ID, Code: "XT5-SB010-ST-T01-0002", EquipNameCode: "SB010",
			EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
	}
	if err := repo.AssignCodesAndApprove(ctx, req, assignments); err == nil {
		t.Fatal("注入失败的赋码竟然成功了（CAS 谓词没生效）")
	}

	// ① 第一条草稿必须回到 pending + 占位码（事务回滚，不是"改了一半"）。
	var d0 mechops.Resource
	if err := db.First(&d0, ids[0]).Error; err != nil {
		t.Fatalf("read draft: %v", err)
	}
	if d0.CodeState != biz.CodeStatePending {
		t.Errorf("回滚后草稿 code_state = %q, want pending", d0.CodeState)
	}
	if d0.ResourceCode != codes[0] {
		t.Errorf("回滚后草稿 resource_code = %q, want 占位码 %q", d0.ResourceCode, codes[0])
	}
	// ② 申请单还是 submitted（没有"单通过了但没码"的中间态）。
	var after mechops.CodeRequest
	if err := db.First(&after, req.ID).Error; err != nil {
		t.Fatalf("read request: %v", err)
	}
	if after.Status != biz.CodeRequestSubmitted {
		t.Errorf("回滚后申请单 status = %q, want submitted", after.Status)
	}
	if after.ApprovedAt != nil || after.ApproverID != nil {
		t.Errorf("回滚后申请单不该有 approver/approved_at：%v / %v", after.ApproverID, after.ApprovedAt)
	}
	// ③ 新码一个字都没落库。
	var leaked int64
	db.Model(&mechops.Resource{}).Where("resource_code = ?", "XT5-SB010-ST-T01-0001").Count(&leaked)
	if leaked != 0 {
		t.Errorf("回滚后仍有 %d 条资源带着新码", leaked)
	}

	// ④ 正常路径：两条都指向 pending 草稿 → 通过；同一张单再来一次必须被 CAS 挡住
	//    （两个并发审批只有一个能落）。
	ok := []biz.CodeAssignment{
		assignments[0],
		{ResourceID: ids[1], Code: "XT5-SB010-ST-T01-0002", EquipNameCode: "SB010",
			EquipPositionCode: "ST-T01", EquipPosition: "蜀山隧道"},
	}
	if err := repo.AssignCodesAndApprove(ctx, req, ok); err != nil {
		t.Fatalf("合法赋码失败：%v", err)
	}
	var approved mechops.CodeRequest
	if err := db.First(&approved, req.ID).Error; err != nil {
		t.Fatalf("read request: %v", err)
	}
	if approved.Status != biz.CodeRequestApproved || approved.ApproverID == nil {
		t.Errorf("通过后申请单 = (%q, approver %v)", approved.Status, approved.ApproverID)
	}
	if got := biz.ParseStringList(approved.AssignedCodesJSON); len(got) != 2 {
		t.Errorf("assigned_codes_json = %v, want 2 个码", got)
	}
	if got := biz.ParseUintList(approved.AssignedResourceIDsJSON); len(got) != 2 {
		t.Errorf("assigned_resource_ids_json = %v, want 2 个 id", got)
	}
	if err := repo.AssignCodesAndApprove(ctx, req, ok); err == nil {
		t.Error("对已 approved 的单再次赋码竟然成功了（status CAS 没生效）")
	}
}

// TestQAFR109_MaxResourceCodeSeqBoundaries 取号扫描的三个边界。
func TestQAFR109_MaxResourceCodeSeqBoundaries(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)

	seed := []*mechops.Resource{
		qaBaseResource("XT5-SB010-ST-T01-0007", "dom:1"),  // 正常行 → 7
		qaBaseResource("XT5-SB010-ST-T01-0009A", "dom:1"), // 脏尾（不是四位数字）→ 忽略
		qaBaseResource("XT9-SB010-ST-T01-0050", "dom:1"),  // 别的号段 → 不串
		qaBaseResource("XT5-SB010-ST-T01-0012", "dom:1"),  // 软删行 → 仍算（标签还贴着）
		qaBaseResource("XT5-SB010-ST-T01-0003", "dom:1"),  // 正常行 → 3
	}
	for _, r := range seed {
		if err := repo.CreateResource(ctx, r); err != nil {
			t.Fatalf("create %s: %v", r.ResourceCode, err)
		}
	}
	if err := db.Where("resource_code = ?", "XT5-SB010-ST-T01-0012").
		Delete(&mechops.Resource{}).Error; err != nil {
		t.Fatalf("soft delete 0012: %v", err)
	}

	max, err := repo.MaxResourceCodeSeq(ctx, "XT5-SB010-ST-T01-")
	if err != nil {
		t.Fatalf("MaxResourceCodeSeq: %v", err)
	}
	if max != 12 {
		t.Errorf("最大序号 = %d, want 12（脏尾忽略、软删参与、别段不串）", max)
	}
	// 没有同前缀的行 → 0（首次赋码从 0001 开始）。
	fresh, err := repo.MaxResourceCodeSeq(ctx, "XT1-SB040-ST-C01-")
	if err != nil {
		t.Fatalf("MaxResourceCodeSeq (empty prefix): %v", err)
	}
	if fresh != 0 {
		t.Errorf("空号段最大序号 = %d, want 0", fresh)
	}
	// 空前缀是调用方错误（400），不是"扫全表"。
	if _, err := repo.MaxResourceCodeSeq(ctx, "  "); err == nil {
		t.Error("空前缀应报错，而不是扫全表")
	}
}

// TestQAFR108_LegacyBackfillLoopConverges 多批回填必须收敛（LIMIT 循环最容易死循环）。
func TestQAFR108_LegacyBackfillLoopConverges(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)

	const total = 7
	for i := 0; i < total; i++ {
		if err := repo.CreateResource(ctx, qaBaseResource("QA-BATCH-"+string(rune('A'+i)), "dom:1")); err != nil {
			t.Fatalf("create resource #%d: %v", i, err)
		}
	}
	// 批大小 2：7 条要走 4 批，循环必须自己收敛。
	n, err := backfillResourceLegacyCode(db, 2)
	if err != nil {
		t.Fatalf("backfill (batch=2): %v", err)
	}
	if n != total {
		t.Errorf("第一批回填行数 = %d, want %d", n, total)
	}
	var backfilled int64
	db.Model(&mechops.Resource{}).
		Where("legacy_code <> '' AND legacy_code = resource_code").Count(&backfilled)
	if backfilled != total {
		t.Errorf("回填到位 %d 行, want %d", backfilled, total)
	}
	// 再跑一次 0 变更。
	again, err := backfillResourceLegacyCode(db, 2)
	if err != nil {
		t.Fatalf("backfill #2: %v", err)
	}
	if again != 0 {
		t.Errorf("第二次回填改动 %d 行, want 0（幂等）", again)
	}
	// 占位码不进 legacy_code。
	if err := repo.CreateResource(ctx, qaBaseResource("PENDING-CR-20261218-0003-01", "dom:1")); err != nil {
		t.Fatalf("create pending resource: %v", err)
	}
	if _, err := backfillResourceLegacyCode(db, 2); err != nil {
		t.Fatalf("backfill #3: %v", err)
	}
	var pendingLegacy string
	db.Model(&mechops.Resource{}).Where("resource_code = ?", "PENDING-CR-20261218-0003-01").
		Select("legacy_code").Scan(&pendingLegacy)
	if pendingLegacy != "" {
		t.Errorf("占位码被抄进了 legacy_code = %q", pendingLegacy)
	}
	// 软删行不参与回填（回填只修活着的台账）。
	deleted := qaBaseResource("QA-DELETED-1", "dom:1")
	if err := repo.CreateResource(ctx, deleted); err != nil {
		t.Fatalf("create deleted: %v", err)
	}
	if err := db.Where("id = ?", deleted.ID).Delete(&mechops.Resource{}).Error; err != nil {
		t.Fatalf("soft delete: %v", err)
	}
	if _, err := backfillResourceLegacyCode(db, 2); err != nil {
		t.Fatalf("backfill #4: %v", err)
	}
	var delLegacy string
	if err := db.Unscoped().Model(&mechops.Resource{}).Where("id = ?", deleted.ID).
		Select("legacy_code").Scan(&delLegacy).Error; err != nil {
		t.Fatalf("read soft-deleted row: %v", err)
	}
	if delLegacy != "" {
		t.Errorf("软删行被回填了 legacy_code = %q", delLegacy)
	}
}

// TestQAFR109_QueryResourcesByCodeRespectsDomainsAndLegacyFlag 编码查询的两个口径：
// includeLegacy 决定旧码参不参与匹配、domains 决定看得到哪个中心。
func TestQAFR109_QueryResourcesByCodeRespectsDomainsAndLegacyFlag(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)

	a := qaBaseResource("XT5-SB010-ST-T01-0001", "dom:1")
	a.LegacyCode = "OLD-A-1"
	b := qaBaseResource("XT5-SB010-ST-T02-0001", "dom:9")
	b.LegacyCode = "OLD-B-1"
	for _, r := range []*mechops.Resource{a, b} {
		if err := repo.CreateResource(ctx, r); err != nil {
			t.Fatalf("create %s: %v", r.ResourceCode, err)
		}
	}

	rows, err := repo.QueryResourcesByCode(ctx, []string{"dom:1"}, "OLD-A-1", true, 200)
	if err != nil {
		t.Fatalf("query (legacy on): %v", err)
	}
	if len(rows) != 1 || rows[0].ID != a.ID {
		t.Errorf("includeLegacy=true 按旧码查 = %d 行, want 1 行且是 dom:1 的那台", len(rows))
	}
	rows, err = repo.QueryResourcesByCode(ctx, []string{"dom:1"}, "OLD-A-1", false, 200)
	if err != nil {
		t.Fatalf("query (legacy off): %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("includeLegacy=false 不该命中旧码，got %d 行", len(rows))
	}
	// 域过滤：dom:1 的调用者查 "XT5" 看不到 dom:9 的那台。
	rows, err = repo.QueryResourcesByCode(ctx, []string{"dom:1"}, "XT5", true, 200)
	if err != nil {
		t.Fatalf("query (dom filter): %v", err)
	}
	for _, r := range rows {
		if r.Dom != "dom:1" {
			t.Errorf("域过滤失效：返回了 %s 的行", r.Dom)
		}
	}
	// domains 为空 = 不限中心（超管口径）。
	rows, err = repo.QueryResourcesByCode(ctx, nil, "XT5", true, 200)
	if err != nil {
		t.Fatalf("query (all domains): %v", err)
	}
	if len(rows) != 2 {
		t.Errorf("不限中心查 XT5 = %d 行, want 2", len(rows))
	}
	// 空关键字不返回全表。
	rows, err = repo.QueryResourcesByCode(ctx, nil, "   ", true, 200)
	if err != nil {
		t.Fatalf("query (blank): %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("空关键字返回 %d 行, want 0", len(rows))
	}
	// limit 生效。
	rows, err = repo.QueryResourcesByCode(ctx, nil, "XT5", true, 1)
	if err != nil {
		t.Fatalf("query (limit): %v", err)
	}
	if len(rows) != 1 {
		t.Errorf("limit=1 返回 %d 行", len(rows))
	}
}

// TestQAFR109_UpdateResourceCannotWriteSystemColumns 整行 PATCH 的列白名单里没有
// legacy_code / code_state / code_request_id —— 否则守卫被一次 PATCH 静默解掉。
func TestQAFR109_UpdateResourceCannotWriteSystemColumns(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)

	reqID := uint64(77)
	res := qaBaseResource("PENDING-CR-20261218-0004-01", "dom:1")
	res.CodeState = biz.CodeStatePending
	res.CodeRequestID = &reqID
	res.LegacyCode = "ORIGINAL-LEGACY"
	if err := repo.CreateResource(ctx, res); err != nil {
		t.Fatalf("create resource: %v", err)
	}
	res.CodeState = biz.CodeStateApproved
	res.LegacyCode = "TAMPERED"
	res.CodeRequestID = nil
	res.Name = "改名（这一项该生效）"
	res.EquipNameCode = "SB010"
	if err := repo.UpdateResource(ctx, res); err != nil {
		t.Fatalf("UpdateResource: %v", err)
	}

	var got mechops.Resource
	if err := db.First(&got, res.ID).Error; err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got.CodeState != biz.CodeStatePending {
		t.Errorf("code_state 被整行更新改成了 %q", got.CodeState)
	}
	if got.LegacyCode != "ORIGINAL-LEGACY" {
		t.Errorf("legacy_code 被整行更新改写成了 %q", got.LegacyCode)
	}
	if got.CodeRequestID == nil || *got.CodeRequestID != reqID {
		t.Errorf("code_request_id 被整行更新改掉了：%v", got.CodeRequestID)
	}
	if got.Name != "改名（这一项该生效）" {
		t.Errorf("可写列 name 没落到库里：%q", got.Name)
	}
	if got.EquipNameCode != "SB010" {
		t.Errorf("可写列 equip_name_code 没落到库里：%q", got.EquipNameCode)
	}
}
