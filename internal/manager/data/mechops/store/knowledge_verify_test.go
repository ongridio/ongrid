package store

// ---------------------------------------------------------------------------
// T-44 存储层验证：第 37 张表落地、两条唯一索引的**语义**、状态机的不变量
//
// 与 migrate_indexes_test.go 分工：
//
//	那个文件从 PRAGMA 读**列序**（索引"长对了没有"）；
//	本文件从**真实写入行为**读语义（索引"管不管用"）。
//
// 只看列序是不够的：`uk_kb_source(source_order_id, delete_marker)` 的列序完全
// 正确、但只要 source_order_id 被改成 NOT NULL，"手工条目不受限"就立刻不成立
// —— 而 PRAGMA 看不出这个。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// knowledgeTestDB 建库并迁表（本文件的每个用例一个隔离库）。
func knowledgeTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return db
}

// knowledgeCreateInput 造一份合法的建单入参。
func knowledgeCreateInput(title string) biz.KnowledgeCreate {
	return biz.KnowledgeCreate{
		Title:          title,
		Symptom:        "栏杆不落杆，车过不停",
		Cause:          "栏杆机限位开关失效",
		ActionsJSON:    mechops.MarshalStringList([]string{"断电复位", "更换限位开关"}),
		ConditionsJSON: mechops.MarshalStringList([]string{"仅适用于直流栏杆机"}),
		TagsJSON:       mechops.MarshalStringList([]string{"栏杆机"}),
		CreatedBy:      7,
		CreatedByName:  "张技师",
	}
}

// TestKnowledgeTableRegistered 是 T-44 的**登记**门禁。
//
// 表数的双向集合比对由 TestVerifyTableCountMatchesModels /
// TestVerifyAllModelsMatchesRealSchema 承担；本用例补的是"这张表在清单里，而且
// 表名没被改过"—— 只见总数的话，"加一张表、删一张别的"照样绿。
func TestKnowledgeTableRegistered(t *testing.T) {
	t.Parallel()
	if n := len(allModels()); n != mechopsTableCount {
		t.Fatalf("allModels() = %d 项, want %d（migrate.go 的 mechopsTableCount）", n, mechopsTableCount)
	}
	// T-49 的绩效快照（第 38 张）、T-50 的跑批行（第 39 张）之后是 39；
	// T-46 的两张 AI 评测表（第 40/41 张）之后是 41。
	if mechopsTableCount != 45 {
		t.Fatalf("mechopsTableCount = %d, want 45（T-44 第 37、T-49 第 38、T-50 第 39、T-46 第 40/41、FR-703 第 42、FR-905 第 43、FR-109 第 44/45）", mechopsTableCount)
	}
	found := false
	for _, m := range allModels() {
		if namer, ok := m.(tableNamer); ok && namer.TableName() == "mechops_knowledge_entries" {
			found = true
		}
	}
	if !found {
		t.Fatal("allModels() 里缺少 mechops_knowledge_entries")
	}
	if got := (mechops.KnowledgeEntry{}).TableName(); got != "mechops_knowledge_entries" {
		t.Fatalf("KnowledgeEntry.TableName() = %q：改名会让 AutoMigrate 悄悄建出第二张表", got)
	}
	db := knowledgeTestDB(t)
	if !db.Migrator().HasTable("mechops_knowledge_entries") {
		t.Fatal("迁移后没有 mechops_knowledge_entries 表")
	}
}

// TestKnowledgeEntryCodeUnique 钉住 uk_kb_code：同一个编码只能有一条活行。
//
// 这是验收"`entry_code` 唯一"的存储侧证据 —— 用例层"先查后建"挡不住并发，
// 只有唯一索引能。
func TestKnowledgeEntryCodeUnique(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	first, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("第一条"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// 直接插一条同码行（绕过取号），模拟"取号并发撞车"或手改库。
	dup := &mechops.KnowledgeEntry{
		EntryCode: first.EntryCode, Title: "撞码", Symptom: "s", Cause: "c",
		ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]",
		Status: mechops.KnowledgeStatusDraft, IndexState: mechops.KnowledgeIndexPending,
	}
	err = db.Create(dup).Error
	if err == nil {
		t.Fatal("同一 entry_code 两次插入竟然成功：uk_kb_code 不存在或没过 delete_marker")
	}
	// 走 store 的入口也必须翻成 ErrConflict（否则用例层拿不到 409，只会 500）。
	if got := uniqueViolation(err); !errors.Is(got, errs.ErrConflict) {
		t.Fatalf("uniqueViolation(%v) 没有命中 errs.ErrConflict", err)
	}
}

// TestKnowledgeOneEntryPerOrder 钉住 uk_kb_source —— "同一工单最多 1 条"。
//
// 同时钉住另一半：**手工条目 source_order_id 为 NULL 时不受限**。这一半更
// 容易被做错（把列改成 NOT NULL、或用 0 表示手工），而缺陷形状是"第二条手工
// 知识永远建不出来，错误只说重复"。
func TestKnowledgeOneEntryPerOrder(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()
	orderID := uint64(9001)

	in := knowledgeCreateInput("复盘产出")
	in.SourceOrderID = &orderID
	in.SourceReviewedAt = timePtrNow()
	if _, err := repo.CreateEntryTx(ctx, in); err != nil {
		t.Fatalf("first create: %v", err)
	}
	second := knowledgeCreateInput("同一单的第二条")
	second.SourceOrderID = &orderID
	if _, err := repo.CreateEntryTx(ctx, second); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("同一工单的第二条知识 err = %v, want errs.ErrConflict（uk_kb_source 没兜住）", err)
	}

	// 手工条目：source_order_id = NULL，多条共存。
	for i := 0; i < 3; i++ {
		if _, err := repo.CreateEntryTx(ctx, knowledgeCreateInput(fmt.Sprintf("手工第 %d 条", i))); err != nil {
			t.Fatalf("手工条目第 %d 条失败：%v（NULL 在唯一索引里必须允许多行）", i, err)
		}
	}
}

// TestKnowledgeEntryCodeIsMonotonic 钉住取号：删掉之后号不回收。
//
// 用 COUNT 取号的实现会在这里红：删掉 #1 之后 COUNT 回到 0，下一条又拿 #1，
// 于是"删了一条之后再也建不出来"（uk_kb_code 撞已删行）。
func TestKnowledgeEntryCodeIsMonotonic(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()
	prefix := "KB-" + time.Now().Format("200601") + "-"

	codes := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		e, err := repo.CreateEntryTx(ctx, knowledgeCreateInput(fmt.Sprintf("第 %d 条", i)))
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
		codes = append(codes, e.EntryCode)
	}
	for i, want := range []string{prefix + "0001", prefix + "0002", prefix + "0003"} {
		if codes[i] != want {
			t.Fatalf("第 %d 个编码 = %q, want %q（人可读编码 KB-YYYYMM-####）", i, codes[i], want)
		}
	}
	if err := repo.SoftDeleteEntry(ctx, codes[0]); err != nil {
		t.Fatalf("soft delete: %v", err)
	}
	next, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("删后新增"))
	if err != nil {
		t.Fatalf("删后新增失败（号被回收了？）：%v", err)
	}
	if next.EntryCode != prefix+"0004" {
		t.Fatalf("删后新增的编码 = %q, want %q（号必须单调，不能回收）", next.EntryCode, prefix+"0004")
	}
}

// TestKnowledgePublishedImpliesReviewed 是不变量 I1 的**扫全表**断言。
//
// 验收原文是"发布需审核"。它不是靠 code review 保证的，而是靠这一条：
// 任何 status='published' 的行都必须三列非空。扫全表而不是只看刚发的那一条，
// 是因为这条不变量最容易被破坏的地方是**别的写路径**（比如某天有人给
// PATCH 加了一条"顺手置 published"）。
func TestKnowledgePublishedImpliesReviewed(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	e, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("待发布"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if e.Status != mechops.KnowledgeStatusDraft || e.Version != 0 {
		t.Fatalf("新建条目 status=%q version=%d, want draft/0", e.Status, e.Version)
	}
	published, err := repo.PublishEntryTx(ctx, e.EntryCode, biz.KnowledgePublish{
		ReviewedBy: 1, ReviewedByName: "李管理员", SelfReviewed: false,
	})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if published.Status != mechops.KnowledgeStatusPublished {
		t.Fatalf("发布后 status = %q", published.Status)
	}
	if published.Version != 1 {
		t.Fatalf("首次发布后 version = %d, want 1（version 是**发布次数**）", published.Version)
	}

	var rows []mechops.KnowledgeEntry
	if err := db.Where("status = ?", mechops.KnowledgeStatusPublished).Find(&rows).Error; err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(rows) == 0 {
		t.Fatal("没有任何已发布行：这条断言会空转")
	}
	for _, row := range rows {
		if row.ReviewedBy == nil || row.ReviewedAt == nil || row.PublishedAt == nil {
			t.Fatalf("I1 破了：%s 已发布但 reviewed_by/reviewed_at/published_at 有空值（%+v）",
				row.EntryCode, row)
		}
	}

	// 再发布一次（draft 才能发，所以先改正文退回 draft）。
	if _, err := repo.UpdateEntryTx(ctx, e.EntryCode, biz.KnowledgePatch{
		Symptom:        strPtrValue("新的症状描述"),
		ContentChanged: true,
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	again, err := repo.PublishEntryTx(ctx, e.EntryCode, biz.KnowledgePublish{ReviewedBy: 1})
	if err != nil {
		t.Fatalf("re-publish: %v", err)
	}
	if again.Version != 2 {
		t.Fatalf("第二次发布后 version = %d, want 2", again.Version)
	}
}

// TestKnowledgeBodyChangeResetsToDraft 是"published 条目改正文 ⇒ 退回 draft 并
// **清空审核证据**"的存储侧证据。
//
// 如果只退回 draft 却留着 reviewed_by，审计会看到"某人审过"却看不到"审的不是
// 这一版" —— 那正是这条不变量存在的理由。
func TestKnowledgeBodyChangeResetsToDraft(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	e, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("会被改正文"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := repo.PublishEntryTx(ctx, e.EntryCode, biz.KnowledgePublish{
		ReviewedBy: 1, ReviewedByName: "李管理员",
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	updated, err := repo.UpdateEntryTx(ctx, e.EntryCode, biz.KnowledgePatch{
		Cause:          strPtrValue("换了一个原因判断"),
		ContentChanged: true,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Status != mechops.KnowledgeStatusDraft {
		t.Fatalf("改正文后 status = %q, want draft", updated.Status)
	}
	if updated.ReviewedBy != nil || updated.ReviewedAt != nil || updated.PublishedAt != nil {
		t.Fatalf("改正文后审核证据没清空：reviewed_by=%v reviewed_at=%v published_at=%v",
			updated.ReviewedBy, updated.ReviewedAt, updated.PublishedAt)
	}
	if updated.SelfReviewed {
		t.Fatal("改正文后 self_reviewed 仍为 true：它属于上一版")
	}
	if updated.IndexState != mechops.KnowledgeIndexPending {
		t.Fatalf("改正文后 index_state = %q, want pending", updated.IndexState)
	}
}

// TestKnowledgeMetadataChangeKeepsPublished 是反面：只改元数据不退回 draft。
//
// 元数据（设备类型 / 族 / 标签）只改变"能不能被检索到"，不改变"怎么修" ——
// 把它也算成正文会让"给一条已发布知识补个设备类型"变成"重新走一次审核"。
func TestKnowledgeMetadataChangeKeepsPublished(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	e, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("只改元数据"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := repo.PublishEntryTx(ctx, e.EntryCode, biz.KnowledgePublish{ReviewedBy: 1}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	updated, err := repo.UpdateEntryTx(ctx, e.EntryCode, biz.KnowledgePatch{
		ResourceType: strPtrValue("vms"),
		TagsJSON:     strPtrValue(mechops.MarshalStringList([]string{"情报板", "通信"})),
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Status != mechops.KnowledgeStatusPublished {
		t.Fatalf("改元数据后 status = %q, want published（不该退回 draft）", updated.Status)
	}
	if updated.ReviewedBy == nil {
		t.Fatal("改元数据清掉了审核证据：那会让一次补标签变成重新审核")
	}
	if updated.ResourceType != "vms" {
		t.Fatalf("resource_type = %q, want vms", updated.ResourceType)
	}
	// 但索引必须重写（载荷里的 resource_type 变了），否则"改完类型之后按新类型
	// 搜不到"这条缺陷会一直存在到有人手动 reindex。
	if updated.IndexState != mechops.KnowledgeIndexPending {
		t.Fatalf("改元数据后 index_state = %q, want pending（载荷要重写）", updated.IndexState)
	}
}

// TestKnowledgeIndexWorkAndPurge 钉住索引 worker 的两条扫描谓词。
//
// 两条谓词都是"看不见的形状"：`next_index_at IS NULL` 漏掉会让手动 reindex
// 永远无效（按了按钮没反应）；purge 只扫 index_state='indexed' 漏掉会让
// "已归档的条目永远留在向量库"（检索侧二次回查能兜住，但垃圾会一直涨）。
func TestKnowledgeIndexWorkAndPurge(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()
	// "扫描时刻"取在发布之后一点点：store 写入的 next_index_at 是它自己那次
	// time.Now()，比这里捕获的时刻可能晚几微秒 —— 用严格相等的 now 会让
	// `next_index_at <= now` 偶发不成立（一次真实的、与逻辑无关的抖动）。
	now := time.Now().Add(time.Second)

	e, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("待索引"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// 草稿不进索引扫描（没有可索引的内容）。
	if rows, err := repo.ListIndexWork(ctx, now, 20); err != nil || len(rows) != 0 {
		t.Fatalf("草稿进了待索引扫描：%v / %d 行", err, len(rows))
	}
	if _, err := repo.PublishEntryTx(ctx, e.EntryCode, biz.KnowledgePublish{ReviewedBy: 1}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	rows, err := repo.ListIndexWork(ctx, now, 20)
	if err != nil || len(rows) != 1 {
		t.Fatalf("发布后待索引行数 = %d, err = %v, want 1", len(rows), err)
	}
	if err := repo.MarkIndexed(ctx, rows[0].ID, now); err != nil {
		t.Fatalf("mark indexed: %v", err)
	}
	if rows, err := repo.ListIndexWork(ctx, now, 20); err != nil || len(rows) != 0 {
		t.Fatalf("indexed 之后仍在待索引里：%v / %d 行", err, len(rows))
	}
	// 手动 reindex 把 next_index_at 置 NULL（"立即可做"）—— 必须被扫到。
	if _, err := repo.MarkIndexPending(ctx, e.EntryCode); err != nil {
		t.Fatalf("mark pending: %v", err)
	}
	if rows, err := repo.ListIndexWork(ctx, now, 20); err != nil || len(rows) != 1 {
		t.Fatalf("手动 reindex 之后待索引行数 = %d, err = %v, want 1（next_index_at IS NULL 必须命中）",
			len(rows), err)
	}
	if err := repo.MarkIndexed(ctx, rows[0].ID, now); err != nil {
		t.Fatalf("mark indexed: %v", err)
	}

	// 归档 → 进待清理。
	if _, err := repo.ArchiveEntryTx(ctx, e.EntryCode, biz.KnowledgeArchive{
		ArchivedBy: 1, ArchiveReason: "设备已退网",
	}); err != nil {
		t.Fatalf("archive: %v", err)
	}
	purge, err := repo.ListPurgeWork(ctx, 20)
	if err != nil || len(purge) != 1 {
		t.Fatalf("归档后待清理行数 = %d, err = %v, want 1", len(purge), err)
	}
	if purge[0].EntryCode != e.EntryCode {
		t.Fatalf("待清理的是 %q, want %q", purge[0].EntryCode, e.EntryCode)
	}
}

// TestKnowledgeMarkIndexFailedBacksOff 钉住失败退避：attempts 递增 + 错误截断。
func TestKnowledgeMarkIndexFailedBacksOff(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	e, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("索引会失败"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := repo.PublishEntryTx(ctx, e.EntryCode, biz.KnowledgePublish{ReviewedBy: 1}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	rows, err := repo.ListIndexWork(ctx, time.Now(), 20)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListIndexWork: %v / %d", err, len(rows))
	}
	next := time.Now().Add(mechops.IndexBackoff(1))
	long := make([]byte, mechops.KnowledgeIndexErrorMax+200)
	for i := range long {
		long[i] = 'x'
	}
	if err := repo.MarkIndexFailed(ctx, rows[0].ID, string(long), 1, next); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	failed, err := repo.GetEntryByCode(ctx, e.EntryCode)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if failed.IndexState != mechops.KnowledgeIndexFailed || failed.IndexAttempts != 1 {
		t.Fatalf("index_state=%q attempts=%d, want failed/1", failed.IndexState, failed.IndexAttempts)
	}
	if len(failed.IndexError) != mechops.KnowledgeIndexErrorMax {
		t.Fatalf("index_error 长度 = %d, want %d（截断到列宽）",
			len(failed.IndexError), mechops.KnowledgeIndexErrorMax)
	}
	// 退避未到 → 不再被扫到（"别把 Qdrant 打爆"）。
	if rows, err := repo.ListIndexWork(ctx, time.Now(), 20); err != nil || len(rows) != 0 {
		t.Fatalf("退避期内仍被扫到：%v / %d 行", err, len(rows))
	}
	// 退避到点 → 重新出现（**不设上限次数**：长期不可用之后能自动补上）。
	if rows, err := repo.ListIndexWork(ctx, next.Add(time.Second), 20); err != nil || len(rows) != 1 {
		t.Fatalf("退避到点后待索引行数 = %d, err = %v, want 1", len(rows), err)
	}
}

// TestKnowledgeCountUnindexedPublished 钉住 index_lagging 的判据。
//
// 没有它，"发布后 30s 内检索"会给出**假拒答** —— 而验收现场的第一件事就是
// 发一条再去搜。
func TestKnowledgeCountUnindexedPublished(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	if n, err := repo.CountUnindexedPublished(ctx); err != nil || n != 0 {
		t.Fatalf("空库的未索引已发布数 = %d, err = %v, want 0", n, err)
	}
	e, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("刚发布"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if n, _ := repo.CountUnindexedPublished(ctx); n != 0 {
		t.Fatalf("草稿被算进未索引已发布：%d", n)
	}
	if _, err := repo.PublishEntryTx(ctx, e.EntryCode, biz.KnowledgePublish{ReviewedBy: 1}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if n, err := repo.CountUnindexedPublished(ctx); err != nil || n != 1 {
		t.Fatalf("发布未索引后 = %d, err = %v, want 1（index_lagging 的判据）", n, err)
	}
	rows, _ := repo.ListIndexWork(ctx, time.Now(), 20)
	if err := repo.MarkIndexed(ctx, rows[0].ID, time.Now()); err != nil {
		t.Fatalf("mark indexed: %v", err)
	}
	if n, _ := repo.CountUnindexedPublished(ctx); n != 0 {
		t.Fatalf("索引完成之后仍报未索引：%d", n)
	}
}

// TestKnowledgeReviewCandidatesFromReviewJSON 钉住"候选不在表里"这件事。
//
// 候选是工单 `review_json.knowledge_candidates[]` 的数组元素（≤5 条、**没有
// ID**）。跨方言铁律禁止在 SQL 里解析 JSON，所以这里只能"索引窗口 + LIMIT
// 收窄扫描，再在 Go 侧解析" —— 本用例同时钉住解析与"已产出的单不出现在队列
// 可用行里"（promoted_entry_code）。
func TestKnowledgeReviewCandidatesFromReviewJSON(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	reviewedAt := time.Now().Add(-time.Hour)
	order := &mechops.WorkOrder{
		OrderNo: "MO-TEST-1", Title: "栏杆机不落杆", Status: "closed", Dom: "dom:G3",
		ReviewJSON: `{"parts_used":{"status":"none"},"knowledge_candidates":[` +
			`{"title":"栏杆机限位开关失效","body":"断电复位后更换限位开关","tags":["栏杆机"],` +
			`"status":"pending_review","submitted_by":42,"submitted_at":"2026-12-01T10:00:00Z"},` +
			`{"title":"","body":"空标题应被跳过","submitted_by":42}]}`,
		ReviewedAt: &reviewedAt,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("seed order: %v", err)
	}
	// 一张没复盘的工单：不该出现在队列里。
	if err := db.Create(&mechops.WorkOrder{
		OrderNo: "MO-TEST-2", Title: "未复盘", Status: "closed", ReviewJSON: `{}`,
	}).Error; err != nil {
		t.Fatalf("seed order 2: %v", err)
	}

	groups, total, err := repo.ListReviewCandidates(ctx, biz.CandidateQuery{
		Since: time.Now().Add(-24 * time.Hour), Limit: 50,
	})
	if err != nil {
		t.Fatalf("list candidates: %v", err)
	}
	if total != 1 || len(groups) != 1 {
		t.Fatalf("候选组数 = %d (total %d), want 1（没复盘的、没候选的都不进队列）", len(groups), total)
	}
	g := groups[0]
	if g.OrderNo != "MO-TEST-1" || g.OrderTitle != "栏杆机不落杆" {
		t.Fatalf("候选组的工单信息不对：%+v", g)
	}
	if len(g.Candidates) != 1 {
		t.Fatalf("候选数 = %d, want 1（空标题的那条被跳过）", len(g.Candidates))
	}
	if g.Candidates[0].SubmittedBy != 42 {
		t.Fatalf("submitted_by = %d, want 42（投稿人来自 review_json，不是当前调用者）",
			g.Candidates[0].SubmittedBy)
	}
	if g.PromotedEntryCode != "" {
		t.Fatalf("还没采纳过，promoted_entry_code 却是 %q", g.PromotedEntryCode)
	}

	// 采纳之后：同一组的 promoted_entry_code 必须填上（读侧的"一单一知识"）。
	orderID := order.ID
	in := knowledgeCreateInput("栏杆机限位开关失效")
	in.SourceOrderID = &orderID
	e, err := repo.CreateEntryTx(ctx, in)
	if err != nil {
		t.Fatalf("create from candidate: %v", err)
	}
	groups, _, err = repo.ListReviewCandidates(ctx, biz.CandidateQuery{
		Since: time.Now().Add(-24 * time.Hour), Limit: 50,
	})
	if err != nil {
		t.Fatalf("list candidates: %v", err)
	}
	if len(groups) != 1 || groups[0].PromotedEntryCode != e.EntryCode {
		t.Fatalf("promoted_entry_code = %q, want %q", groups[0].PromotedEntryCode, e.EntryCode)
	}
	if groups[0].BlockedReason == "" {
		t.Fatal("已产出知识的组没有 blocked_reason：前端会以为还能再采纳一次")
	}
}

// TestKnowledgeArchivedNotRetrievable 是不变量 I3 的存储侧一半。
//
// worker 没跑（point 还在向量库）也必须通过：检索侧靠**二次回查**
// （GetPublishedByCodes 只看 published）兜住归档后 30s 的窗口。
func TestKnowledgeArchivedNotRetrievable(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	e, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("会被归档"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := repo.PublishEntryTx(ctx, e.EntryCode, biz.KnowledgePublish{ReviewedBy: 1}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if rows, _ := repo.GetPublishedByCodes(ctx, []string{e.EntryCode}); len(rows) != 1 {
		t.Fatalf("发布后回查行数 = %d, want 1", len(rows))
	}
	if _, err := repo.ArchiveEntryTx(ctx, e.EntryCode, biz.KnowledgeArchive{
		ArchivedBy: 1, ArchiveReason: "这条写错了",
	}); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if rows, _ := repo.GetPublishedByCodes(ctx, []string{e.EntryCode}); len(rows) != 0 {
		t.Fatalf("归档后回查仍有 %d 行：二次回查没生效（会给出一个已下架的答案）", len(rows))
	}
	// 恢复只回 draft，不回 published。
	restored, err := repo.RestoreEntryTx(ctx, e.EntryCode)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if restored.Status != mechops.KnowledgeStatusDraft {
		t.Fatalf("恢复后 status = %q, want draft（archived → published 会绕开审核）", restored.Status)
	}
	if restored.ArchiveReason != "" {
		t.Fatalf("恢复后 archive_reason = %q, want 空（上一轮的归档理由不该留在活行上）",
			restored.ArchiveReason)
	}
	// 审核证据同样清空："回到 draft"的两条路（改正文 / 恢复归档）必须一样干净
	// —— 一条 draft 行上挂着 reviewed_by 的意思是"这一版审过"，而它审的是被
	// 归档的那一版（归档理由里说"不能用了"的那一版）。
	if restored.ReviewedBy != nil || restored.ReviewedAt != nil || restored.PublishedAt != nil || restored.SelfReviewed {
		t.Fatalf("恢复后审核证据没清：reviewed_by=%v reviewed_at=%v published_at=%v self_reviewed=%v",
			restored.ReviewedBy, restored.ReviewedAt, restored.PublishedAt, restored.SelfReviewed)
	}
}

func timePtrNow() *time.Time {
	now := time.Now()
	return &now
}

func strPtrValue(v string) *string { return &v }
