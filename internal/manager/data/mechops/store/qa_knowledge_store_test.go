package store

// ---------------------------------------------------------------------------
// QA 独立验证：T-44 的存储侧（真实 SQLite + 真实 GORM，不是替身）
//
// 为什么要走真实库：本任务最容易出错的四条都在**谓词与事务边界**上，而这三
// 样东西在内存替身里都不存在 ——
//
//	① `ListPurgeWork` 的判据（偏差 ①：indexed_at IS NOT NULL vs
//	   index_state='indexed'）。前者能捞到"归档后被置 pending"的条目，后者
//	   永远捞不到 ⇒ 已下架知识的 point 永久留在向量库，检索把它当候选（虽然
//	   二次回查会挡掉，但向量库里的垃圾会一直占 top-K 名额）。
//	② `uk_kb_source` 的 NULL 语义：手工条目 source_order_id=NULL 必须允许多行。
//	   这条只有真索引才验得出来（把列改成 NOT NULL 或用 0 表示手工，PRAGMA 看
//	   不出来）。
//	③ published 改正文 ⇒ 退回 draft + 清空审核证据，且**在同一个 UPDATE 里**
//	   （分两步会留下"published 且正文已变"的瞬间）。
//	④ `?self_reviewed=true` 的筛查（裁决 R-2 的配套）。
//
// 索引 worker 的断言用 QA 自己的向量索引替身（记录 delete 调用），不借用工程师
// 的 fake：他要证明的是同一件事，而验收要两个独立观察者都看到。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// qaStoreIndex 是存储侧用例用的向量索引替身：只计数 + 记下被删的 entry_code。
type qaStoreIndex struct {
	mu       sync.Mutex
	upserts  int
	deletes  int
	searches int
	embeds   int
	ensures  int
	deleted  []string
	docs     []biz.KnowledgeIndexDoc
}

func (f *qaStoreIndex) Ensure(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensures++
	return nil
}

func (f *qaStoreIndex) Embed(_ context.Context, texts []string) ([][]float32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.embeds++
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{0.25, 0.75}
	}
	return out, nil
}

func (f *qaStoreIndex) Upsert(_ context.Context, docs []biz.KnowledgeIndexDoc) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upserts++
	f.docs = append(f.docs, docs...)
	return nil
}

func (f *qaStoreIndex) DeleteByEntry(_ context.Context, entryCode string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes++
	f.deleted = append(f.deleted, entryCode)
	return nil
}

func (f *qaStoreIndex) Search(context.Context, []float32, biz.KnowledgeIndexQuery) ([]biz.KnowledgeIndexHit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searches++
	return nil, nil
}

func (f *qaStoreIndex) deleteCallsFor(code string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.deleted {
		if c == code {
			n++
		}
	}
	return n
}

// qaKnowledgeService 装一个"真实 store + QA 替身索引"的服务。
func qaKnowledgeService(db *gorm.DB) (*biz.Service, *qaStoreIndex) {
	idx := &qaStoreIndex{}
	svc := biz.New(biz.Options{
		KnowledgeRepo:  New(db),
		KnowledgeIndex: idx,
		Log:            quietLogger(),
	})
	return svc, idx
}

// qaStoreScope 是一个可写、不受中心限制的调用者。
func qaStoreScope() biz.Scope {
	return biz.Scope{UserID: 77, UserName: "王管理员", IsSuperuser: true}
}

// ---------------------------------------------------------------------------
// ① 偏差 ①：ListPurgeWork 的判据必须是 indexed_at IS NOT NULL
// ---------------------------------------------------------------------------

// TestQAPurgeWorkPredicateCatchesArchivedIndexedEntry 是偏差 ① 的核心。
//
// 构造（每一步都是真实 store 调用，不手改列）：
//
//	建 → 发布 → 索引成功（index_state=indexed, indexed_at 非空）
//	  → 归档（store 把 index_state 置回 pending，indexed_at 保持）
//	  → ListPurgeWork 必须**捞到它**
//
// 如果判据写成 `index_state='indexed'`，归档之后这一行永远匹配不到 ⇒ 向量库
// 里的 point 永久留着。这就是设计文档内部自相矛盾的那一处，工程师选择改判据
// 而不是照抄字面。
func TestQAPurgeWorkPredicateCatchesArchivedIndexedEntry(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	entry, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("栏杆机不落杆"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := repo.PublishEntryTx(ctx, entry.EntryCode, biz.KnowledgePublish{
		ReviewedBy: 1, ReviewedByName: "审核人", SelfReviewed: true,
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if err := repo.MarkIndexed(ctx, entry.ID, time.Now()); err != nil {
		t.Fatalf("MarkIndexed: %v", err)
	}
	// 归档前确认它不在清理轮里（published 的条目不该被清）。
	if rows, err := repo.ListPurgeWork(ctx, mechops.KnowledgeIndexBatch); err != nil {
		t.Fatalf("ListPurgeWork: %v", err)
	} else if len(rows) != 0 {
		t.Fatalf("published 且已索引的条目进了清理轮：%v", rows)
	}

	if _, err := repo.ArchiveEntryTx(ctx, entry.EntryCode, biz.KnowledgeArchive{
		ArchivedBy: 1, ArchiveReason: "该型号已全部退网",
	}); err != nil {
		t.Fatalf("archive: %v", err)
	}
	// 归档之后 index_state 被置回 pending —— 这正是"字面写法会漏"的那个瞬间。
	archived, err := repo.GetEntryByCode(ctx, entry.EntryCode)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if archived.IndexState == mechops.KnowledgeIndexIndexed {
		t.Fatalf("归档后 index_state 仍是 %q：archive 应当把它置回 pending（否则 purge 的语义不成立）",
			archived.IndexState)
	}
	if archived.IndexedAt == nil {
		t.Fatal("归档把 indexed_at 清了：那样 purge 就再也判不出「这条曾经进过向量库」")
	}

	rows, err := repo.ListPurgeWork(ctx, mechops.KnowledgeIndexBatch)
	if err != nil {
		t.Fatalf("ListPurgeWork: %v", err)
	}
	found := false
	for _, r := range rows {
		if r.EntryCode == entry.EntryCode {
			found = true
		}
	}
	if !found {
		t.Fatalf("归档后的条目没进清理轮（ListPurgeWork 返回 %d 条）—— "+
			"判据退回 index_state='indexed' 时就会这样，向量库里的 point 永久留着", len(rows))
	}
}

// TestQAPurgeWorkSkipsNeverIndexedDraft 是偏差 ① 的**反向**一半。
//
// 从没索引过的草稿不该进清理轮：否则每 30s 会有 20 条草稿被反复"删除不存在的
// point"，而清理轮永远清不完（永远有下一批草稿）。
func TestQAPurgeWorkSkipsNeverIndexedDraft(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if _, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("从没索引过的草稿")); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	rows, err := repo.ListPurgeWork(ctx, mechops.KnowledgeIndexBatch)
	if err != nil {
		t.Fatalf("ListPurgeWork: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("从没索引过的草稿进了清理轮（%d 条）—— 每 30s 会对不存在的 point 反复 delete", len(rows))
	}

	// 再验 MarkPurged 的"这次已经对齐过了"语义：清一次之后不该被再选中。
	published := knowledgeCreateInput("发布过的")
	e, err := repo.CreateEntryTx(ctx, published)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := repo.PublishEntryTx(ctx, e.EntryCode, biz.KnowledgePublish{ReviewedBy: 1}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if err := repo.MarkIndexed(ctx, e.ID, time.Now()); err != nil {
		t.Fatalf("MarkIndexed: %v", err)
	}
	if _, err := repo.ArchiveEntryTx(ctx, e.EntryCode, biz.KnowledgeArchive{ArchivedBy: 1, ArchiveReason: "退网下架"}); err != nil {
		t.Fatalf("archive: %v", err)
	}
	first, err := repo.ListPurgeWork(ctx, 100)
	if err != nil {
		t.Fatalf("ListPurgeWork: %v", err)
	}
	if len(first) != 1 {
		t.Fatalf("第一次清理轮应捞到 1 条，实得 %d 条", len(first))
	}
	if err := repo.MarkPurged(ctx, first[0].ID); err != nil {
		t.Fatalf("MarkPurged: %v", err)
	}
	second, err := repo.ListPurgeWork(ctx, 100)
	if err != nil {
		t.Fatalf("ListPurgeWork: %v", err)
	}
	if len(second) != 0 {
		t.Fatalf("清理完成（MarkPurged）之后又被选中了 %d 条 —— 清理轮会永远删同一批空 point", len(second))
	}
}

// ---------------------------------------------------------------------------
// ② 索引 worker 的端到端：归档 → 跑一拍 → point 必须被删
// ---------------------------------------------------------------------------

// TestQAIndexWorkerDeletesArchivedPointOnce 是偏差 ① 在"行为层"的验证。
//
// 存储层谓词对了，还要证明 worker 真的**用到**它并真的删了 point（用替身记录
// DeleteByEntry 的入参）。同时验"只清一次"：第二拍不该再删。
func TestQAIndexWorkerDeletesArchivedPointOnce(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	svc, idx := qaKnowledgeService(db)
	ctx := context.Background()

	// 建 → 发布（自审，note 必填）。
	view, err := svc.CreateKnowledge(ctx, qaStoreScope(), &biz.KnowledgeInput{
		Title: "栏杆机不落杆", Symptom: "车过不停", Cause: "限位开关失效",
		Actions: []string{"断电复位", "更换限位开关"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := svc.PublishKnowledge(ctx, qaStoreScope(), view.EntryCode, &biz.KnowledgeReviewInput{
		Decision: biz.KnowledgeDecisionApprove, Note: "现场验证通过，可以先上线",
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}

	// 第一拍：把待索引条目写进向量库。
	indexed, failed, purged, err := svc.IndexKnowledgeOnce(ctx)
	if err != nil {
		t.Fatalf("IndexKnowledgeOnce: %v", err)
	}
	if indexed != 1 || failed != 0 || purged != 0 {
		t.Fatalf("第一拍 indexed=%d failed=%d purged=%d, want 1/0/0", indexed, failed, purged)
	}
	if idx.upserts != 1 {
		t.Fatalf("第一拍 upsert %d 次，want 1", idx.upserts)
	}
	if len(idx.docs) == 0 {
		t.Fatal("第一拍一条 doc 都没写上来")
	}
	// doc 必须是四段（四段齐的条目）+ 带 anchor + 带 version。
	anchors := map[string]bool{}
	for _, d := range idx.docs {
		anchors[d.Anchor] = true
		if d.EntryCode != view.EntryCode {
			t.Fatalf("写上了不该索引的条目 %q", d.EntryCode)
		}
		if d.Version < 1 {
			t.Fatalf("doc 的 version = %d，want ≥1（引用带「第 N 版」）", d.Version)
		}
	}
	if !anchors[mechops.KnowledgeAnchorSymptom] || !anchors[mechops.KnowledgeAnchorActions] {
		t.Fatalf("索引 doc 缺段：%v（四段正文应当各成一段）", anchors)
	}

	// 归档（写路径，不该碰向量库）。
	beforeWrite := idx.deletes
	if _, err := svc.ArchiveKnowledge(ctx, qaStoreScope(), view.EntryCode, &biz.ArchiveInput{
		Reason: "该型号栏杆机已全部退网",
	}); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if idx.deletes != beforeWrite {
		t.Fatal("归档（写路径）自己调了 DeleteByEntry —— 写路径永不碰 Qdrant")
	}

	// 第二拍：清理轮必须删掉这条的 point。
	indexed, failed, purged, err = svc.IndexKnowledgeOnce(ctx)
	if err != nil {
		t.Fatalf("IndexKnowledgeOnce#2: %v", err)
	}
	if purged != 1 {
		t.Fatalf("第二拍 purged=%d, want 1（归档条目的 point 没被清）", purged)
	}
	if indexed != 0 || failed != 0 {
		t.Fatalf("第二拍 indexed=%d failed=%d, want 0/0（归档条目不该再被索引）", indexed, failed)
	}
	if got := idx.deleteCallsFor(view.EntryCode); got == 0 {
		t.Fatalf("没有对 %s 调 DeleteByEntry（deleted=%v）—— point 永久留在向量库", view.EntryCode, idx.deleted)
	}

	// 第三拍：不该再删（否则清理轮每 30s 对同一批反复 delete）。
	deletesBefore := idx.deletes
	if _, _, purged, err = svc.IndexKnowledgeOnce(ctx); err != nil {
		t.Fatalf("IndexKnowledgeOnce#3: %v", err)
	}
	if purged != 0 {
		t.Fatalf("第三拍 purged=%d, want 0（清理完成之后又被选中）", purged)
	}
	if idx.deletes != deletesBefore {
		t.Fatalf("第三拍又调了 %d 次 DeleteByEntry", idx.deletes-deletesBefore)
	}
}

// TestQAIndexWorkerLeavesDraftsAlone 验"从没索引过的草稿不进清理轮"在行为层成立。
func TestQAIndexWorkerLeavesDraftsAlone(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	svc, idx := qaKnowledgeService(db)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if _, err := svc.CreateKnowledge(ctx, qaStoreScope(), &biz.KnowledgeInput{
			Title: "从没发布过的草稿", Symptom: "现象", Cause: "原因", Actions: []string{"步骤一"},
		}); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	indexed, failed, purged, err := svc.IndexKnowledgeOnce(ctx)
	if err != nil {
		t.Fatalf("IndexKnowledgeOnce: %v", err)
	}
	if indexed != 0 || failed != 0 || purged != 0 {
		t.Fatalf("草稿被索引/清理了：indexed=%d failed=%d purged=%d", indexed, failed, purged)
	}
	if idx.deletes != 0 {
		t.Fatalf("对草稿调了 %d 次 DeleteByEntry（每 30s 对不存在的 point 反复 delete）", idx.deletes)
	}
	if idx.upserts != 0 {
		t.Fatalf("草稿被写进了向量库（%d 次 upsert）", idx.upserts)
	}
}

// ---------------------------------------------------------------------------
// ③ 唯一性与 NULL 语义（真索引）
// ---------------------------------------------------------------------------

// TestQAOneKnowledgePerOrderAndNullIsUnlimited 验两条唯一索引的真行为。
//
//  - uk_kb_source：同一工单第二条必须冲突（errs.ErrConflict，不是 500）
//  - 手工条目 source_order_id=NULL **允许多条**（MySQL/SQLite 的唯一索引都允许
//    多个 NULL；把列改成 NOT NULL 或用 0 表示手工，这条立刻红）
//  - uk_kb_code：同一编码只能有一条活行
func TestQAOneKnowledgePerOrderAndNullIsUnlimited(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()
	orderID := uint64(501)

	first := knowledgeCreateInput("这一单的第一条")
	first.SourceOrderID = &orderID
	first.SourceReviewedAt = timePtrNow()
	if _, err := repo.CreateEntryTx(ctx, first); err != nil {
		t.Fatalf("first: %v", err)
	}
	second := knowledgeCreateInput("这一单的第二条")
	second.SourceOrderID = &orderID
	second.SourceReviewedAt = timePtrNow()
	if _, err := repo.CreateEntryTx(ctx, second); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("同一工单的第二条 err = %v, want errs.ErrConflict（uk_kb_source 没兜住）", err)
	}

	// 手工条目（NULL）：三条都要建得出来。
	for i := 0; i < 3; i++ {
		if _, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("手工录入")); err != nil {
			t.Fatalf("第 %d 条手工条目失败：%v —— NULL 在唯一索引里必须允许多行", i+1, err)
		}
	}

	// 软删那条工单条目之后，同一个 source_order_id 仍然能建回来吗？
	// 唯一索引末列是 delete_marker，所以"删了再建"必须能走通。
	var rows []*mechops.KnowledgeEntry
	if err := db.Where("source_order_id = ?", orderID).Find(&rows).Error; err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("工单 501 有 %d 条知识，want 1", len(rows))
	}
	if err := repo.SoftDeleteEntry(ctx, rows[0].EntryCode); err != nil {
		t.Fatalf("soft delete: %v", err)
	}
	again := knowledgeCreateInput("删了再建")
	again.SourceOrderID = &orderID
	again.SourceReviewedAt = timePtrNow()
	if _, err := repo.CreateEntryTx(ctx, again); err != nil {
		t.Fatalf("软删之后同一工单建不回来：%v（唯一索引末列不是 delete_marker）", err)
	}
}

// TestQAEntryCodeIsUnique 是"entry_code 唯一"的存储侧证据。
func TestQAEntryCodeIsUnique(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	first, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("第一条"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !strings.HasPrefix(first.EntryCode, "KB-") {
		t.Fatalf("entry_code = %q，不符合 KB-YYYYMM-#### 的形状", first.EntryCode)
	}
	dup := &mechops.KnowledgeEntry{
		EntryCode: first.EntryCode, Title: "撞码", Symptom: "s", Cause: "c",
		ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]",
		Status: mechops.KnowledgeStatusDraft, IndexState: mechops.KnowledgeIndexPending,
	}
	if err := db.Create(dup).Error; err == nil {
		t.Fatal("同一 entry_code 两次插入竟然成功")
	} else if !errors.Is(uniqueViolation(err), errs.ErrConflict) {
		t.Fatalf("uniqueViolation 没把唯一冲突翻成 errs.ErrConflict：%v", err)
	}
}

// ---------------------------------------------------------------------------
// ④ published 改正文 ⇒ 退回 draft 并清空审核证据（含 tags 落库）
// ---------------------------------------------------------------------------

// TestQAPublishedContentEditClearsReviewEvidence 是"本次最容易漏"的那条。
//
// 逐列断言：status / reviewed_by / reviewed_by_name / reviewed_at /
// published_at / self_reviewed 六列必须一起回到初始态，且 index_state=pending
// （改了正文要重切段）。
func TestQAPublishedContentEditClearsReviewEvidence(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	entry, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("栏杆机不落杆"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := repo.PublishEntryTx(ctx, entry.EntryCode, biz.KnowledgePublish{
		ReviewedBy: 77, ReviewedByName: "王管理员", SelfReviewed: true,
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	published, err := repo.GetEntryByCode(ctx, entry.EntryCode)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if published.Status != mechops.KnowledgeStatusPublished || published.ReviewedBy == nil ||
		published.ReviewedAt == nil || published.PublishedAt == nil || !published.SelfReviewed ||
		published.Version != 1 {
		t.Fatalf("发布态不对：status=%s reviewed_by=%v reviewed_at=%v published_at=%v self=%v version=%d",
			published.Status, published.ReviewedBy, published.ReviewedAt, published.PublishedAt,
			published.SelfReviewed, published.Version)
	}

	// 改正文（symptom）。
	newSymptom := "车过不停，杆体停在水平位不动"
	if _, err := repo.UpdateEntryTx(ctx, entry.EntryCode, biz.KnowledgePatch{
		Symptom: &newSymptom, ContentChanged: true,
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	after, err := repo.GetEntryByCode(ctx, entry.EntryCode)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if after.Status != mechops.KnowledgeStatusDraft {
		t.Fatalf("status = %q, want draft", after.Status)
	}
	if after.ReviewedBy != nil {
		t.Fatalf("reviewed_by 没清（%d）", *after.ReviewedBy)
	}
	if after.ReviewedByName != "" {
		t.Fatalf("reviewed_by_name 没清（%q）", after.ReviewedByName)
	}
	if after.ReviewedAt != nil {
		t.Fatalf("reviewed_at 没清（%v）", after.ReviewedAt)
	}
	if after.PublishedAt != nil {
		t.Fatalf("published_at 没清（%v）", after.PublishedAt)
	}
	if after.SelfReviewed {
		t.Fatal("self_reviewed 没清 —— 未审核的新正文挂着旧的自审标记")
	}
	if after.Symptom != newSymptom {
		t.Fatalf("正文没落库：%q", after.Symptom)
	}
	if after.IndexState != mechops.KnowledgeIndexPending {
		t.Fatalf("改正文后 index_state = %q, want pending（要重切段）", after.IndexState)
	}
	if after.Version != 1 {
		t.Fatalf("版本号被改成了 %d：version 是「发布次数」，改正文不该动它", after.Version)
	}

	// 元数据改动（tags）不打回 draft，也必须真的落列（偏差 ②）。
	tags := mechops.MarshalStringList([]string{"电气", "机械"})
	if _, err := repo.UpdateEntryTx(ctx, entry.EntryCode, biz.KnowledgePatch{TagsJSON: &tags}); err != nil {
		t.Fatalf("update tags: %v", err)
	}
	meta, err := repo.GetEntryByCode(ctx, entry.EntryCode)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if meta.Status != mechops.KnowledgeStatusDraft {
		t.Fatalf("只改 tags 把状态改成了 %q（元数据不该触发退回）", meta.Status)
	}
	if got := strings.Join(meta.Tags(), ","); got != "电气,机械" {
		t.Fatalf("tags_json 没落库：读回 %q（接受了却丢掉＝静默数据丢失）", got)
	}
	if meta.IndexState != mechops.KnowledgeIndexPending {
		t.Fatalf("改 tags 后 index_state = %q, want pending（payload 要重写）", meta.IndexState)
	}
}

// TestQARestoreClearsReviewEvidence 是 Round 2 补的一条（Engineer 在 6d8e90f8 里
// 顺手把它从我记的"观察项"提升成修复）。
//
// **"回到 draft"有两条路（改正文 / 恢复归档），两边必须一样干净。** 逐列断言
// 五列：reviewed_by / reviewed_by_name / reviewed_at / published_at / self_reviewed。
func TestQARestoreClearsReviewEvidence(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	entry, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("栏杆机不落杆"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := repo.PublishEntryTx(ctx, entry.EntryCode, biz.KnowledgePublish{
		ReviewedBy: 77, ReviewedByName: "王管理员", SelfReviewed: true,
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if _, err := repo.ArchiveEntryTx(ctx, entry.EntryCode, biz.KnowledgeArchive{
		ArchivedBy: 77, ArchiveReason: "该型号栏杆机已全部退网",
	}); err != nil {
		t.Fatalf("archive: %v", err)
	}
	// 归档态仍保留审核证据（那是对的：它记录的是"这一版曾经审过"）。
	archived, err := repo.GetEntryByCode(ctx, entry.EntryCode)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if archived.ReviewedBy == nil || archived.PublishedAt == nil {
		t.Fatalf("归档之后审核证据就丢了（归档不该清它）：reviewed_by=%v published_at=%v",
			archived.ReviewedBy, archived.PublishedAt)
	}

	if _, err := repo.RestoreEntryTx(ctx, entry.EntryCode); err != nil {
		t.Fatalf("restore: %v", err)
	}
	restored, err := repo.GetEntryByCode(ctx, entry.EntryCode)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if restored.Status != mechops.KnowledgeStatusDraft {
		t.Fatalf("status = %q, want draft", restored.Status)
	}
	if restored.ReviewedBy != nil {
		t.Fatalf("reviewed_by 没清（%d）", *restored.ReviewedBy)
	}
	if restored.ReviewedByName != "" {
		t.Fatalf("reviewed_by_name 没清（%q）", restored.ReviewedByName)
	}
	if restored.ReviewedAt != nil {
		t.Fatalf("reviewed_at 没清（%v）", restored.ReviewedAt)
	}
	if restored.PublishedAt != nil {
		t.Fatalf("published_at 没清（%v）", restored.PublishedAt)
	}
	if restored.SelfReviewed {
		t.Fatal("self_reviewed 没清 —— draft 行上挂着「自审过」")
	}
	// 归档证据本身也已经清掉（原有行为，顺便确认没被这次改动碰坏）。
	if restored.ArchivedAt != nil || restored.ArchivedBy != nil || restored.ArchiveReason != "" {
		t.Fatalf("归档证据没清：archived_at=%v archived_by=%v reason=%q",
			restored.ArchivedAt, restored.ArchivedBy, restored.ArchiveReason)
	}
	// 恢复出来的是 draft ⇒ 不能被当成已发布条目返回（检索的二次回查按它过滤）。
	if got, err := repo.GetPublishedByCodes(ctx, []string{entry.EntryCode}); err != nil {
		t.Fatalf("GetPublishedByCodes: %v", err)
	} else if len(got) != 0 {
		t.Fatal("restore 之后的 draft 仍被当成已发布条目返回")
	}
}

// TestQAPublishedMetadataChangeKeepsPublished 验 published 只改元数据（tags）仍留在
// published，且审核证据不被动。
func TestQAPublishedMetadataChangeKeepsPublished(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	entry, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("栏杆机不落杆"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := repo.PublishEntryTx(ctx, entry.EntryCode, biz.KnowledgePublish{
		ReviewedBy: 77, ReviewedByName: "王管理员",
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	tags := mechops.MarshalStringList([]string{"栏杆机"})
	if _, err := repo.UpdateEntryTx(ctx, entry.EntryCode, biz.KnowledgePatch{
		TagsJSON: &tags, ContentChanged: false,
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	after, err := repo.GetEntryByCode(ctx, entry.EntryCode)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if after.Status != mechops.KnowledgeStatusPublished {
		t.Fatalf("只改元数据却退回 %q", after.Status)
	}
	if after.ReviewedBy == nil || after.PublishedAt == nil {
		t.Fatal("只改元数据却把审核证据清了")
	}
}

// TestQASelfReviewedScreeningThroughStore 验 `?self_reviewed=true` 的 SQL 侧。
//
// 裁决 R-2 的配套：单管理员部署里"自己建自己发"是常态，所以"哪些知识是自审
// 上线的"必须能随时筛出来（不靠人肉翻日志）。
func TestQASelfReviewedScreeningThroughStore(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	selfIn := knowledgeCreateInput("自审上线的一条")
	selfIn.CreatedBy = 77
	selfIn.Published = true
	selfIn.ReviewedBy = 77
	selfIn.ReviewedByName = "王管理员"
	if _, err := repo.CreateEntryTx(ctx, selfIn); err != nil {
		t.Fatalf("create self: %v", err)
	}
	otherIn := knowledgeCreateInput("别人审的一条")
	otherIn.CreatedBy = 88
	otherIn.Published = true
	otherIn.ReviewedBy = 77
	otherIn.ReviewedByName = "王管理员"
	if _, err := repo.CreateEntryTx(ctx, otherIn); err != nil {
		t.Fatalf("create other: %v", err)
	}

	yes := true
	rows, total, err := repo.ListEntries(ctx, biz.KnowledgeQuery{SelfReviewed: &yes})
	if err != nil {
		t.Fatalf("ListEntries: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("?self_reviewed=true 返回 %d 条（total=%d），want 1", len(rows), total)
	}
	if rows[0].CreatedBy != 77 || !rows[0].SelfReviewed {
		t.Fatalf("筛出来的不是那条自审条目：created_by=%d self=%v", rows[0].CreatedBy, rows[0].SelfReviewed)
	}

	no := false
	rows, total, err = repo.ListEntries(ctx, biz.KnowledgeQuery{SelfReviewed: &no})
	if err != nil {
		t.Fatalf("ListEntries: %v", err)
	}
	if total != 1 || rows[0].CreatedBy != 88 {
		t.Fatalf("?self_reviewed=false 返回 %d 条（total=%d），want 那条非自审的", len(rows), total)
	}

	// 不传则不筛（两条都给）。
	all, total, err := repo.ListEntries(ctx, biz.KnowledgeQuery{})
	if err != nil {
		t.Fatalf("ListEntries: %v", err)
	}
	if total != 2 || len(all) != 2 {
		t.Fatalf("不带 self_reviewed 过滤返回 %d 条（total=%d），want 2", len(all), total)
	}
}

// TestQAPublishedImpliesReviewedAcrossWholeTable 是 I1 的不变量扫描。
//
// 不变量落在 store 的一次 UPDATE 里，这里扫全表确认没有任何一行违反它：
// `status='published' ⇒ reviewed_by / reviewed_at / published_at 非空`。
func TestQAPublishedImpliesReviewedAcrossWholeTable(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	// 走一遍各种路径，让表里有 published / draft / archived 三类行。
	pub := knowledgeCreateInput("正常发布")
	if _, err := repo.CreateEntryTx(ctx, pub); err != nil {
		t.Fatalf("create: %v", err)
	}
	var rows []*mechops.KnowledgeEntry
	if err := db.Model(&mechops.KnowledgeEntry{}).Find(&rows).Error; err != nil {
		t.Fatalf("query: %v", err)
	}
	code := rows[0].EntryCode
	if _, err := repo.PublishEntryTx(ctx, code, biz.KnowledgePublish{ReviewedBy: 5, ReviewedByName: "审的人"}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	// 再建两条：一条草稿、一条发布后归档。
	if _, err := repo.CreateEntryTx(ctx, knowledgeCreateInput("草稿")); err != nil {
		t.Fatalf("create draft: %v", err)
	}
	arch := knowledgeCreateInput("发布后归档")
	if _, err := repo.CreateEntryTx(ctx, arch); err != nil {
		t.Fatalf("create arch: %v", err)
	}
	var archRow struct {
		ID        uint64
		EntryCode string
	}
	if err := db.Model(&mechops.KnowledgeEntry{}).Select("id, entry_code").
		Where("title = ?", "发布后归档").Scan(&archRow).Error; err != nil {
		t.Fatalf("query arch: %v", err)
	}
	if _, err := repo.PublishEntryTx(ctx, archRow.EntryCode, biz.KnowledgePublish{ReviewedBy: 5, ReviewedByName: "审的人"}); err != nil {
		t.Fatalf("publish arch: %v", err)
	}
	if _, err := repo.ArchiveEntryTx(ctx, archRow.EntryCode, biz.KnowledgeArchive{ArchivedBy: 5, ArchiveReason: "已下架处理"}); err != nil {
		t.Fatalf("archive: %v", err)
	}

	var published []*mechops.KnowledgeEntry
	if err := db.Model(&mechops.KnowledgeEntry{}).
		Where("status = ?", mechops.KnowledgeStatusPublished).Find(&published).Error; err != nil {
		t.Fatalf("query published: %v", err)
	}
	if len(published) != 1 {
		t.Fatalf("published 行 %d 条，want 1（样本不对的话这条扫描会空转）", len(published))
	}
	for _, e := range published {
		if e.ReviewedBy == nil || e.ReviewedAt == nil || e.PublishedAt == nil {
			t.Fatalf("%s 是 published 但审核证据不全：reviewed_by=%v reviewed_at=%v published_at=%v",
				e.EntryCode, e.ReviewedBy, e.ReviewedAt, e.PublishedAt)
		}
	}
}
