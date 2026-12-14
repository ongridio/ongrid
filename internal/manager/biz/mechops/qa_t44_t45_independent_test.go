package mechops

// ---------------------------------------------------------------------------
// QA 独立验证：T-44 / T-45（知识线的写侧状态机 + 读侧拒答/降级/引用）
//
// 本文件与 knowledge_uc_test.go / knowledge_rag_test.go **互不共享替身**：
// 那几个文件是工程师自证的，这里的替身与断言是 QA 按验收原文重写的一份。
// 目的很直接 —— "工程师报 IS_PASS: YES" 不等于"验收通过"，所以判别式必须由
// 独立的观察者重新构建一次。
//
// 六个验证重点（对应 QA 派工单）：
//
//	A. 无证据拒答的三条路（空库 / 低于阈值 / 关键词无命中）都必须
//	   `answer == nil` + `refusal{reason,message}`，且 reason 能区分
//	   no_evidence / below_threshold；同时要有一条"检索没结果但照样返回构建好的
//	   答案"的反证用例不存在（正对照：高分命中 ⇒ answer != nil）。
//	B. 降级：retrieval_mode=keyword 且 degraded 落在 4 值闭集里，且
//	   embedder_unconfigured 与 qdrant_unavailable **可区分**；index_lagging
//	   在"刚发布就搜"时不产生假拒答。
//	C. retrieval_mode 只有 vector|keyword，全仓不得把 hybrid 作为取值。
//	D. 写路径（publish / archive / 改正文 / 再发布 / restore）对向量索引的
//	   调用次数恒为 0（自己的替身自己数）。
//	E. 引用可点击：每条 citation 的 URL 能解析出 (entry_code, anchor)，而这两个
//	   键在详情数据里真的取得到内容（不是拼不出东西的裸字符串）。
//	F. 状态机与留痕：published 改正文 ⇒ 退回 draft + 清空审核证据；
//	   draft→published 必须经过审核动作；自审 note 必填 + self_reviewed。
//
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// QA 自己的替身
// ---------------------------------------------------------------------------

// qaIndex 是一个只计数、不联网的向量索引替身。
//
// 每个计数器都单独存在（不合并成"调用总数"）：验收要区分 upsert / delete /
// search 三类调用，而"合并计数"会让"写路径调了一次 delete"看起来像一次无害的
// 检索。
type qaIndex struct {
	mu        sync.Mutex
	ensures   int
	embeds    int
	upserts   int
	deletes   int
	searches  int
	embedErr  error
	searchErr error
	// hits 是 Search 的返回值（按 Score 降序给出，模拟 Qdrant 的 top-K）。
	hits []KnowledgeIndexHit
	// deleted 记录每次 DeleteByEntry 的 entry_code（供"归档后 point 必须被删"用）。
	deleted []string
	// upserted 记录被写上来的 doc（供"索引 worker 真的写了四段"用）。
	upserted []KnowledgeIndexDoc
}

func (f *qaIndex) Ensure(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensures++
	return nil
}

func (f *qaIndex) Embed(_ context.Context, texts []string) ([][]float32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.embeds++
	if f.embedErr != nil {
		return nil, f.embedErr
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{0.5, 0.5, 0.5}
	}
	return out, nil
}

func (f *qaIndex) Upsert(_ context.Context, docs []KnowledgeIndexDoc) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upserts++
	f.upserted = append(f.upserted, docs...)
	return nil
}

func (f *qaIndex) DeleteByEntry(_ context.Context, entryCode string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes++
	f.deleted = append(f.deleted, entryCode)
	return nil
}

func (f *qaIndex) Search(_ context.Context, _ []float32, _ KnowledgeIndexQuery) ([]KnowledgeIndexHit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searches++
	if f.searchErr != nil {
		return nil, f.searchErr
	}
	return f.hits, nil
}

// qaCounts 是一次读取全部分计数的快照。
type qaCounts struct{ ensures, embeds, upserts, deletes, searches int }

func (f *qaIndex) counts() qaCounts {
	f.mu.Lock()
	defer f.mu.Unlock()
	return qaCounts{f.ensures, f.embeds, f.upserts, f.deletes, f.searches}
}

func (f *qaIndex) totalExternalCalls() int {
	c := f.counts()
	return c.ensures + c.embeds + c.upserts + c.deletes + c.searches
}

// qaRepo 是内存版的 KnowledgeRepo（自己实现状态迁移，不借用被测包的逻辑）。
//
// 唯一的"镜像"是 store 的语义本身（正文变更 ⇒ 退回 draft + 清空审核证据），
// 因为被验证的正是"biz 有没有把 ContentChanged 这个事实交给 store"。若 store
// 的真实实现在这里漏了，store 包的 qa_knowledge_store_test.go 会独立打红。
type qaRepo struct {
	KnowledgeRepo

	mu       sync.Mutex
	entries  map[string]*mechops.KnowledgeEntry
	seq      int
	orders   map[uint64]*mechops.WorkOrder
	publish  int
	update   int
	archives int
	restores int
	deletes  int
	creates  int
	// orderTaken 非空 ⇒ CreateEntryTx 报唯一冲突（模拟 uk_kb_source 命中）。
	orderTaken bool
	// candidateGroups 是 ListReviewCandidates 的返回值（409 回查既有条目用）。
	candidateGroups []*CandidateGroup
}

func newQARepo() *qaRepo {
	return &qaRepo{
		entries: map[string]*mechops.KnowledgeEntry{},
		orders:  map[uint64]*mechops.WorkOrder{},
	}
}

func (f *qaRepo) seed(e *mechops.KnowledgeEntry) *mechops.KnowledgeEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	if e.ID == 0 {
		e.ID = uint64(f.seq)
	}
	if e.EntryCode == "" {
		e.EntryCode = fmt.Sprintf("KB-202612-%04d", f.seq)
	}
	if e.Status == "" {
		e.Status = mechops.KnowledgeStatusDraft
	}
	if e.IndexState == "" {
		e.IndexState = mechops.KnowledgeIndexPending
	}
	f.entries[e.EntryCode] = e
	return e
}

func (f *qaRepo) CreateEntryTx(_ context.Context, in KnowledgeCreate) (*mechops.KnowledgeEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.orderTaken {
		return nil, fmt.Errorf("%w: duplicate", errs.ErrConflict)
	}
	f.creates++
	f.seq++
	e := &mechops.KnowledgeEntry{
		ID: uint64(f.seq), EntryCode: fmt.Sprintf("KB-202612-%04d", f.seq),
		Title: in.Title, FaultCode: in.FaultCode, FaultFamily: in.FaultFamily,
		ResourceType: in.ResourceType, Symptom: in.Symptom, Cause: in.Cause,
		ActionsJSON: in.ActionsJSON, ConditionsJSON: in.ConditionsJSON, TagsJSON: in.TagsJSON,
		CreatedBy: in.CreatedBy, CreatedByName: in.CreatedByName,
		SourceOrderID: in.SourceOrderID, SourceReviewedAt: in.SourceReviewedAt,
		Status: mechops.KnowledgeStatusDraft, IndexState: mechops.KnowledgeIndexPending,
	}
	if in.Published {
		by := in.ReviewedBy
		now := time.Now()
		e.Status = mechops.KnowledgeStatusPublished
		e.ReviewedBy = &by
		e.ReviewedByName = in.ReviewedByName
		e.ReviewedAt = &now
		e.PublishedAt = &now
		e.SelfReviewed = by != 0 && by == in.CreatedBy
		e.Version = 1
	}
	f.entries[e.EntryCode] = e
	return e, nil
}

func (f *qaRepo) GetEntryByCode(_ context.Context, code string) (*mechops.KnowledgeEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[code]
	if !ok {
		return nil, fmt.Errorf("%w: knowledge entry", errs.ErrNotFound)
	}
	return e, nil
}

func (f *qaRepo) ListEntries(_ context.Context, q KnowledgeQuery) ([]*mechops.KnowledgeEntry, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []*mechops.KnowledgeEntry{}
	for _, e := range f.entries {
		if q.Status != "" && e.Status != q.Status {
			continue
		}
		if q.SelfReviewed != nil && e.SelfReviewed != *q.SelfReviewed {
			continue
		}
		out = append(out, e)
	}
	return out, int64(len(out)), nil
}

func (f *qaRepo) UpdateEntryTx(_ context.Context, code string, p KnowledgePatch) (*mechops.KnowledgeEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[code]
	if !ok {
		return nil, fmt.Errorf("%w: knowledge entry", errs.ErrNotFound)
	}
	f.update++
	if p.Title != nil {
		e.Title = *p.Title
	}
	if p.Symptom != nil {
		e.Symptom = *p.Symptom
	}
	if p.Cause != nil {
		e.Cause = *p.Cause
	}
	if p.ActionsJSON != nil {
		e.ActionsJSON = *p.ActionsJSON
	}
	if p.ConditionsJSON != nil {
		e.ConditionsJSON = *p.ConditionsJSON
	}
	if p.TagsJSON != nil {
		e.TagsJSON = *p.TagsJSON
	}
	if p.FaultCode != nil {
		e.FaultCode = *p.FaultCode
	}
	if p.FaultFamily != nil {
		e.FaultFamily = *p.FaultFamily
	}
	if p.ResourceType != nil {
		e.ResourceType = *p.ResourceType
	}
	if p.ContentChanged && e.Status == mechops.KnowledgeStatusPublished {
		e.Status = mechops.KnowledgeStatusDraft
		e.ReviewedBy = nil
		e.ReviewedByName = ""
		e.ReviewedAt = nil
		e.PublishedAt = nil
		e.SelfReviewed = false
	}
	e.IndexState = mechops.KnowledgeIndexPending
	return e, nil
}

func (f *qaRepo) PublishEntryTx(_ context.Context, code string, in KnowledgePublish) (*mechops.KnowledgeEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[code]
	if !ok {
		return nil, fmt.Errorf("%w: knowledge entry", errs.ErrNotFound)
	}
	f.publish++
	by := in.ReviewedBy
	now := time.Now()
	e.Status = mechops.KnowledgeStatusPublished
	e.ReviewedBy = &by
	e.ReviewedByName = in.ReviewedByName
	e.ReviewedAt = &now
	e.PublishedAt = &now
	e.SelfReviewed = in.SelfReviewed
	e.Version++
	e.IndexState = mechops.KnowledgeIndexPending
	return e, nil
}

func (f *qaRepo) ArchiveEntryTx(_ context.Context, code string, in KnowledgeArchive) (*mechops.KnowledgeEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[code]
	if !ok {
		return nil, fmt.Errorf("%w: knowledge entry", errs.ErrNotFound)
	}
	f.archives++
	now := time.Now()
	by := in.ArchivedBy
	e.Status = mechops.KnowledgeStatusArchived
	e.ArchivedAt = &now
	e.ArchivedBy = &by
	e.ArchiveReason = in.ArchiveReason
	e.IndexState = mechops.KnowledgeIndexPending
	return e, nil
}

func (f *qaRepo) RestoreEntryTx(_ context.Context, code string) (*mechops.KnowledgeEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[code]
	if !ok {
		return nil, fmt.Errorf("%w: knowledge entry", errs.ErrNotFound)
	}
	f.restores++
	e.Status = mechops.KnowledgeStatusDraft
	e.ArchivedAt = nil
	e.ArchivedBy = nil
	e.ArchiveReason = ""
	// 与 store.RestoreEntryTx（6d8e90f8 之后）同形：**回到 draft 的两条路必须
	// 一样干净**。替身与真实现不一致会让"restore 清审核证据"这条断言在替身里
	// 假红（或假绿）—— 真实现那半边由 store 包的用例独立钉住。
	e.ReviewedBy = nil
	e.ReviewedByName = ""
	e.ReviewedAt = nil
	e.PublishedAt = nil
	e.SelfReviewed = false
	e.IndexState = mechops.KnowledgeIndexPending
	return e, nil
}

func (f *qaRepo) SoftDeleteEntry(_ context.Context, code string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.entries[code]; !ok {
		return fmt.Errorf("%w: knowledge entry", errs.ErrNotFound)
	}
	f.deletes++
	delete(f.entries, code)
	return nil
}

func (f *qaRepo) MarkIndexPending(_ context.Context, code string) (*mechops.KnowledgeEntry, error) {
	return f.GetEntryByCode(context.Background(), code)
}

func (f *qaRepo) GetPublishedByCodes(_ context.Context, codes []string) ([]*mechops.KnowledgeEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []*mechops.KnowledgeEntry{}
	for _, code := range codes {
		if e, ok := f.entries[code]; ok && e.Status == mechops.KnowledgeStatusPublished {
			out = append(out, e)
		}
	}
	return out, nil
}

// SearchPublishedKeyword 模拟 SQL LIKE 三字段（OR 展开），与 store 同口径。
func (f *qaRepo) SearchPublishedKeyword(_ context.Context, terms []string, q KnowledgeQuery, limit int) ([]*mechops.KnowledgeEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []*mechops.KnowledgeEntry{}
	for _, e := range f.entries {
		if e.Status != mechops.KnowledgeStatusPublished {
			continue
		}
		if q.FaultCode != "" && e.FaultCode != q.FaultCode {
			continue
		}
		if len(terms) == 0 {
			out = append(out, e)
			continue
		}
		for _, term := range terms {
			if strings.Contains(e.Title, term) || strings.Contains(e.Symptom, term) || strings.Contains(e.Cause, term) {
				out = append(out, e)
				break
			}
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *qaRepo) CountUnindexedPublished(_ context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for _, e := range f.entries {
		if e.Status == mechops.KnowledgeStatusPublished && e.IndexState != mechops.KnowledgeIndexIndexed {
			n++
		}
	}
	return n, nil
}

func (f *qaRepo) IncHitCount(_ context.Context, code string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[code]
	if !ok {
		return 0, fmt.Errorf("%w: knowledge entry", errs.ErrNotFound)
	}
	e.HitCount++
	return e.HitCount, nil
}

// ListReviewCandidates 是审核队列（translateKnowledgeWriteErr 回查"这张单产出过
// 哪一条"时会读它）。用例把要返回的组塞进 candidateGroups。
func (f *qaRepo) ListReviewCandidates(_ context.Context, q CandidateQuery) ([]*CandidateGroup, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []*CandidateGroup{}
	for _, g := range f.candidateGroups {
		if g.OrderID != 0 && !q.Since.IsZero() && g.ReviewedAt != nil && g.ReviewedAt.Before(q.Since) {
			continue
		}
		out = append(out, g)
	}
	return out, int64(len(out)), nil
}

// qaOrders 只实现 GetOrder（来源工单的两道校验用它）。
type qaOrders struct {
	OrderRepo
	orders map[uint64]*mechops.WorkOrder
}

func (o *qaOrders) GetOrder(_ context.Context, id uint64) (*mechops.WorkOrder, error) {
	order, ok := o.orders[id]
	if !ok {
		return nil, fmt.Errorf("%w: work order", errs.ErrNotFound)
	}
	return order, nil
}

// qaScope 是一个"能写且不受中心限制"的调用者（知识写侧用例的最小身份）。
func qaScope() Scope {
	return Scope{UserID: 7, UserName: "张技师", IsSuperuser: true}
}

// qaService 装一个只带知识读/写侧依赖的服务。
func qaService(repo KnowledgeRepo, index KnowledgeIndex) *Service {
	return New(Options{KnowledgeRepo: repo, KnowledgeIndex: index, Log: testLogger()})
}

// qaEntry 造一条已发布、已索引、四段齐的条目。
func qaEntry(code, title, symptom, cause string) *mechops.KnowledgeEntry {
	return &mechops.KnowledgeEntry{
		EntryCode:      code,
		Title:          title,
		Symptom:        symptom,
		Cause:          cause,
		ActionsJSON:    mechops.MarshalStringList([]string{"断电复位", "更换限位开关"}),
		ConditionsJSON: mechops.MarshalStringList([]string{"仅适用于直流栏杆机"}),
		TagsJSON:       mechops.MarshalStringList([]string{"栏杆机"}),
		Status:         mechops.KnowledgeStatusPublished,
		IndexState:     mechops.KnowledgeIndexIndexed,
		Version:        2,
	}
}

// ---------------------------------------------------------------------------
// A. 无证据拒答：三条路都必须 answer == nil
// ---------------------------------------------------------------------------

// TestQARefusalCoversAllThreeNoEvidencePaths 是 T-45 第一条硬验收。
//
// 三条路各一个用例（不合并成表驱动之外的捷径）：
//
//	① 空库检索（向量档 0 命中）
//	② 只有弱相关条目（top1 = 0.30 < KnowledgeMinScore 0.62）
//	③ 关键词档无命中（没有 embedder，走 LIKE）
//
// 每一条都必须：`answer == nil`、`refusal.refused == true`、`refusal.message`
// 非空、`refusal.reason ∈ {no_evidence, below_threshold}`。
//
// 最后一条是**正对照**：高分命中必须给出非 nil 的 answer。没有它，前三条
// 会被一个"永远拒答"的实现全绿通过 —— 那是最典型的假绿。
func TestQARefusalCoversAllThreeNoEvidencePaths(t *testing.T) {
	ctx := context.Background()

	t.Run("空库检索", func(t *testing.T) {
		repo := newQARepo()
		idx := &qaIndex{} // 向量档 0 命中
		svc := qaService(repo, idx)

		res, err := svc.SearchKnowledge(ctx, qaScope(), KnowledgeSearchQuery{Q: "栏杆机 不落杆"})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if !res.Refusal.Refused || res.Refusal.Reason != mechops.RefusalNoEvidence {
			t.Fatalf("空库检索应拒答 no_evidence，实得 refused=%v reason=%q",
				res.Refusal.Refused, res.Refusal.Reason)
		}
		if res.Answer != nil {
			t.Fatal("拒答时必须 answer == nil —— 非 nil 的 answer 在前端就是「有答案」")
		}
		if strings.TrimSpace(res.Refusal.Message) == "" {
			t.Fatal("拒答必须带 message（只说没有答案会让人以为系统坏了）")
		}
		if res.RetrievalMode != mechops.RetrievalModeVector {
			t.Fatalf("空库 + embedder 可用时应停在 vector 档，实得 %q", res.RetrievalMode)
		}
	})

	t.Run("弱相关低于阈值", func(t *testing.T) {
		repo := newQARepo()
		e := repo.seed(qaEntry("KB-202612-0001", "摄像机离线", "画面黑屏", "取流失败"))
		idx := &qaIndex{hits: []KnowledgeIndexHit{
			{EntryCode: e.EntryCode, Anchor: mechops.KnowledgeAnchorSymptom, Score: 0.30},
		}}
		svc := qaService(repo, idx)

		res, err := svc.SearchKnowledge(ctx, qaScope(), KnowledgeSearchQuery{Q: "摄像机 黑屏"})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if !res.Refusal.Refused || res.Refusal.Reason != mechops.RefusalBelowThreshold {
			t.Fatalf("top1 0.30 < %.2f 应拒答 below_threshold，实得 refused=%v reason=%q",
				mechops.KnowledgeMinScore, res.Refusal.Refused, res.Refusal.Reason)
		}
		if res.Answer != nil {
			t.Fatal("below_threshold 也必须 answer == nil（线索可以给，答案不能给）")
		}
		// 线索仍要给，但每条都标 weak：拒答不等于隐瞒线索。
		if len(res.Citations) == 0 {
			t.Fatal("below_threshold 应仍附上线索引用（否则用户拿不到「为什么不答」）")
		}
		for i, c := range res.Citations {
			if !c.Weak {
				t.Fatalf("第 %d 条引用 weak=false：below_threshold 的线索必须标 weak", i)
			}
		}
	})

	t.Run("关键词档无命中", func(t *testing.T) {
		repo := newQARepo()
		repo.seed(qaEntry("KB-202612-0001", "摄像机离线", "画面黑屏", "取流失败"))
		// index 为 nil = 没配密钥 = 固定走关键词。
		svc := qaService(repo, nil)

		res, err := svc.SearchKnowledge(ctx, qaScope(), KnowledgeSearchQuery{Q: "栏杆机 不落杆"})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if res.RetrievalMode != mechops.RetrievalModeKeyword {
			t.Fatalf("没装配 embedder 时 retrieval_mode 必须是 keyword，实得 %q", res.RetrievalMode)
		}
		if !res.Refusal.Refused || res.Refusal.Reason != mechops.RefusalNoEvidence {
			t.Fatalf("关键词档无命中应拒答 no_evidence，实得 refused=%v reason=%q",
				res.Refusal.Refused, res.Refusal.Reason)
		}
		if res.Answer != nil {
			t.Fatal("拒答时必须 answer == nil")
		}
		if len(res.Citations) != 0 {
			t.Fatalf("no_evidence 时不该有引用（没有线索可给），实得 %d 条", len(res.Citations))
		}
	})

	t.Run("正对照：高分命中必须给答案", func(t *testing.T) {
		repo := newQARepo()
		e := repo.seed(qaEntry("KB-202612-0001", "栏杆机不落杆", "车过不停", "限位开关失效"))
		idx := &qaIndex{hits: []KnowledgeIndexHit{
			{EntryCode: e.EntryCode, Anchor: mechops.KnowledgeAnchorSymptom, Score: 0.91},
		}}
		svc := qaService(repo, idx)

		res, err := svc.SearchKnowledge(ctx, qaScope(), KnowledgeSearchQuery{Q: "栏杆机不落杆"})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if res.Refusal.Refused {
			t.Fatalf("0.91 ≥ %.2f 不该拒答，实得 reason=%q", mechops.KnowledgeMinScore, res.Refusal.Reason)
		}
		if res.Answer == nil {
			t.Fatal("未拒答时 answer 必须非 nil")
		}
		if res.Answer.Mode != mechops.AnswerModeExtractive {
			t.Fatalf("answer.mode = %q, want %q（裁决 R-1：本期只有抽取式）",
				res.Answer.Mode, mechops.AnswerModeExtractive)
		}
		if len(res.Answer.Sections) == 0 {
			t.Fatal("抽取式答案必须有段落 —— 空段落等于「构建好的答案」是空壳")
		}
	})
}

// TestQARefusalReasonClosedSet 钉住拒答原因只有两个取值且可区分。
func TestQARefusalReasonClosedSet(t *testing.T) {
	reasons := mechops.AllRefusalReasons()
	if len(reasons) != 2 {
		t.Fatalf("拒答原因应为 2 值闭集，实得 %v", reasons)
	}
	if mechops.RefusalNoEvidence == mechops.RefusalBelowThreshold {
		t.Fatal("no_evidence 与 below_threshold 必须是两个不同的取值（否则排障分不清「没捞到」与「不够像」）")
	}
	for _, r := range reasons {
		if !mechops.IsRefusalReason(r) {
			t.Fatalf("%q 不在拒答闭集里", r)
		}
	}
	if mechops.IsRefusalReason("low_score") {
		t.Fatal("闭集外的值不该被接受")
	}
}

// ---------------------------------------------------------------------------
// B. 降级：4 值闭集 + 两个原因可区分 + index_lagging 不是假拒答
// ---------------------------------------------------------------------------

// TestQADegradedReasonsAreClosedAndDistinguishable 是 T-45 第三条硬验收。
func TestQADegradedReasonsAreClosedAndDistinguishable(t *testing.T) {
	ctx := context.Background()

	t.Run("embedder 未配置", func(t *testing.T) {
		repo := newQARepo()
		repo.seed(qaEntry("KB-202612-0001", "栏杆机不落杆", "车过不停", "限位开关失效"))
		svc := qaService(repo, nil)

		res, err := svc.SearchKnowledge(ctx, qaScope(), KnowledgeSearchQuery{Q: "栏杆机"})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if res.RetrievalMode != mechops.RetrievalModeKeyword {
			t.Fatalf("retrieval_mode = %q, want keyword", res.RetrievalMode)
		}
		if res.Degraded != mechops.DegradedEmbedderUnconfigured {
			t.Fatalf("degraded = %q, want %q", res.Degraded, mechops.DegradedEmbedderUnconfigured)
		}
	})

	t.Run("Qdrant 挂了", func(t *testing.T) {
		repo := newQARepo()
		repo.seed(qaEntry("KB-202612-0001", "栏杆机不落杆", "车过不停", "限位开关失效"))
		idx := &qaIndex{searchErr: errors.New("qdrant: connection refused")}
		svc := qaService(repo, idx)

		res, err := svc.SearchKnowledge(ctx, qaScope(), KnowledgeSearchQuery{Q: "栏杆机"})
		if err != nil {
			t.Fatalf("Qdrant 挂了不该让整次检索失败（降级存在的理由就是别拿可用性换）：%v", err)
		}
		if res.RetrievalMode != mechops.RetrievalModeKeyword {
			t.Fatalf("retrieval_mode = %q, want keyword", res.RetrievalMode)
		}
		if res.Degraded != mechops.DegradedQdrantUnavailable {
			t.Fatalf("degraded = %q, want %q", res.Degraded, mechops.DegradedQdrantUnavailable)
		}
		// 两个原因必须**可区分**：合成一个值会让值班在错的方向上排查一小时
		// （配密钥 vs 查 Qdrant）。
		if res.Degraded == mechops.DegradedEmbedderUnconfigured {
			t.Fatal("「没配密钥」与「依赖挂了」被合成了同一个 degraded 值")
		}
		// 熔断：第一次失败后窗口内不再打 Qdrant（否则每次检索都要等满 3s）。
		before := idx.counts().searches
		if _, err := svc.SearchKnowledge(ctx, qaScope(), KnowledgeSearchQuery{Q: "栏杆机"}); err != nil {
			t.Fatalf("第二次 search: %v", err)
		}
		if after := idx.counts().searches; after != before {
			t.Fatalf("熔断窗口内又调了 Qdrant（searches %d → %d）：每次检索都要等满 3s", before, after)
		}
	})

	t.Run("embed 失败也算 Qdrant 不可用", func(t *testing.T) {
		repo := newQARepo()
		repo.seed(qaEntry("KB-202612-0001", "栏杆机不落杆", "车过不停", "限位开关失效"))
		idx := &qaIndex{embedErr: errors.New("embedding: 401 unauthorized")}
		svc := qaService(repo, idx)

		res, err := svc.SearchKnowledge(ctx, qaScope(), KnowledgeSearchQuery{Q: "栏杆机"})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if res.RetrievalMode != mechops.RetrievalModeKeyword || res.Degraded != mechops.DegradedQdrantUnavailable {
			t.Fatalf("mode=%q degraded=%q, want keyword / %q",
				res.RetrievalMode, res.Degraded, mechops.DegradedQdrantUnavailable)
		}
	})

	t.Run("index_lagging 不是假拒答", func(t *testing.T) {
		repo := newQARepo()
		// 刚发布还没进向量库：status=published 且 index_state=pending。
		e := qaEntry("KB-202612-0001", "栏杆机不落杆", "车过不停", "限位开关失效")
		e.IndexState = mechops.KnowledgeIndexPending
		repo.seed(e)
		idx := &qaIndex{} // 向量 0 命中（还没索引）
		svc := qaService(repo, idx)

		res, err := svc.SearchKnowledge(ctx, qaScope(), KnowledgeSearchQuery{Q: "栏杆机 不落杆"})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if res.Degraded != mechops.DegradedIndexLagging {
			t.Fatalf("degraded = %q, want %q（发布后 30s 内检索是验收现场第一件事）",
				res.Degraded, mechops.DegradedIndexLagging)
		}
		if res.RetrievalMode != mechops.RetrievalModeKeyword {
			t.Fatalf("retrieval_mode = %q, want keyword", res.RetrievalMode)
		}
		// 关键词档把它捞到了 ⇒ **不能**假拒答。
		if res.Refusal.Refused {
			t.Fatalf("刚发布的条目已在库里、关键词档也命中了，却给了一个假拒答（reason=%q）",
				res.Refusal.Reason)
		}
		if res.Answer == nil || len(res.Answer.Sections) == 0 {
			t.Fatal("index_lagging 降级后应给出关键词档的答案，而不是空答案")
		}
	})

	t.Run("index_stale：向量命中但条目已下架", func(t *testing.T) {
		repo := newQARepo()
		archived := qaEntry("KB-202612-0001", "栏杆机不落杆", "车过不停", "限位开关失效")
		archived.Status = mechops.KnowledgeStatusArchived
		repo.seed(archived)
		idx := &qaIndex{hits: []KnowledgeIndexHit{
			{EntryCode: archived.EntryCode, Anchor: mechops.KnowledgeAnchorSymptom, Score: 0.95},
		}}
		svc := qaService(repo, idx)

		res, err := svc.SearchKnowledge(ctx, qaScope(), KnowledgeSearchQuery{Q: "栏杆机"})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if res.Degraded != mechops.DegradedIndexStale {
			t.Fatalf("degraded = %q, want %q", res.Degraded, mechops.DegradedIndexStale)
		}
		if res.Answer != nil {
			t.Fatal("已下架的条目不能出现在答案里（答案里的每一条都必须是 published）")
		}
	})

	// 闭集自校验：四个值都在闭集里，空串是「未降级」。
	for _, d := range mechops.AllDegradedReasons() {
		if !mechops.IsDegradedReason(d) {
			t.Fatalf("%q 不在降级闭集里", d)
		}
	}
	if len(mechops.AllDegradedReasons()) != 4 {
		t.Fatalf("降级原因应为 4 值闭集，实得 %v", mechops.AllDegradedReasons())
	}
	if mechops.IsDegradedReason("qdrant_timeout") {
		t.Fatal("闭集外的降级原因不该被接受")
	}
	if !mechops.IsDegradedReason(mechops.DegradedNone) {
		t.Fatal("空串是「未降级」，必须被接受")
	}
}

// ---------------------------------------------------------------------------
// C. retrieval_mode 只有 vector|keyword；全仓不把 hybrid 当取值
// ---------------------------------------------------------------------------

// TestQARetrievalModeIsTwoValuedAndHybridIsNotAValue 是 T-45 第四条。
func TestQARetrievalModeIsTwoValuedAndHybridIsNotAValue(t *testing.T) {
	modes := mechops.AllRetrievalModes()
	if len(modes) != 2 {
		t.Fatalf("retrieval_mode 应为 2 值闭集，实得 %v", modes)
	}
	want := map[string]bool{mechops.RetrievalModeVector: true, mechops.RetrievalModeKeyword: true}
	for _, m := range modes {
		if !want[m] {
			t.Fatalf("闭集里出现意外取值 %q（want vector / keyword）", m)
		}
	}
	if mechops.IsRetrievalMode("hybrid") {
		t.Fatal("hybrid 被当成了一个合法取值 —— 口径未定稿不预埋")
	}
	if mechops.IsRetrievalMode("") {
		t.Fatal("空串不是检索模式")
	}

	// 注释里说"不预埋 hybrid"是允许的（甚至有价值的），所以这里扫的是
	// **代码行**：去掉行注释与整行注释后仍出现 hybrid ⇒ 它已经是一个取值/分支。
	roots := []string{
		".",
		"../../model/mechops",
		"../../server/mechops",
		filepath.Join("..", "..", "..", "..", "web", "src"),
	}
	re := regexp.MustCompile(`(?i)hybrid`)
	for _, root := range roots {
		walkAndAssertNoHybridCode(t, root, re)
	}
}

// walkAndAssertNoHybridCode 扫一个目录下的所有源码，断言 hybrid 只出现在注释里。
func walkAndAssertNoHybridCode(t *testing.T, root string, re *regexp.Regexp) {
	t.Helper()
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		t.Skipf("目录 %q 不在（分层位置变化），跳过这一根", root)
	}
	err = filepath.Walk(root, func(path string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if fi.IsDir() {
			if fi.Name() == "node_modules" || fi.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		if ext != ".go" && ext != ".ts" && ext != ".tsx" {
			return nil
		}
		// 本文件自己在断言里写着 hybrid 这个字符串（作为"非法取值"的探针），
		// 不算"把 hybrid 当成取值"。
		if strings.HasPrefix(fi.Name(), "qa_") {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		for i, line := range strings.Split(string(raw), "\n") {
			if !re.MatchString(line) {
				continue
			}
			trimmed := strings.TrimSpace(line)
			// 整行注释 / 行尾注释 / 块注释行 都不算取值。
			if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "*") ||
				strings.HasPrefix(trimmed, "/*") || strings.HasPrefix(trimmed, "#") {
				continue
			}
			if idx := strings.Index(line, "//"); idx >= 0 && re.MatchString(line[:idx]) {
				t.Errorf("%s:%d 把 hybrid 写进了代码（不是注释）：%s", path, i+1, trimmed)
				continue
			}
			if idx := strings.Index(line, "//"); idx >= 0 {
				continue // 只剩注释部分命中
			}
			t.Errorf("%s:%d 把 hybrid 写进了代码（不是注释）：%s", path, i+1, trimmed)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %q: %v", root, err)
	}
}

// ---------------------------------------------------------------------------
// D. 写路径永不调 Qdrant（自己的替身自己数）
// ---------------------------------------------------------------------------

// TestQAWritePathNeverTouchesIndex 是"结构性保证"第一条。
//
// 工程师的 TestWritePathNeverTouchesIndex 用的是他自己的替身；这里是QA 的
// 独立一份：跑完 建 → 发布 → 改正文 → 再发布 → 归档 → 恢复 整条链，断言
// 向量索引端口**一次都没被调**（ensures + embeds + upserts + deletes +
// searches 全为 0）。
//
// 为什么这条是结构性而不是性能：Qdrant 抖动会变成"管理员发不出去知识"。
func TestQAWritePathNeverTouchesIndex(t *testing.T) {
	ctx := context.Background()
	repo := newQARepo()
	idx := &qaIndex{}
	svc := qaService(repo, idx)

	// 建（草稿）。
	view, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title:      "栏杆机不落杆",
		Symptom:    "车过不停",
		Cause:      "限位开关失效",
		Actions:    []string{"断电复位", "更换限位开关"},
		Conditions: []string{"仅适用于直流栏杆机"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	code := view.EntryCode

	// 发布（自审，note 必填）。
	if _, err := svc.PublishKnowledge(ctx, qaScope(), code, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove,
		Note:     "现场验证过：断复位后恢复，归档时附现场照片",
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}

	// 改正文（published ⇒ 退回 draft）。
	newSymptom := "车过不停，杆体不动"
	if _, err := svc.UpdateKnowledge(ctx, qaScope(), code, &KnowledgePatchInput{Symptom: &newSymptom}); err != nil {
		t.Fatalf("patch: %v", err)
	}

	// 再发布。
	if _, err := svc.PublishKnowledge(ctx, qaScope(), code, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove,
		Note:     "改了症状描述之后重新审过一遍",
	}); err != nil {
		t.Fatalf("republish: %v", err)
	}

	// 归档。
	if _, err := svc.ArchiveKnowledge(ctx, qaScope(), code, &ArchiveInput{Reason: "该型号栏杆机已全部退网"}); err != nil {
		t.Fatalf("archive: %v", err)
	}

	// 恢复（→ draft）。
	if _, err := svc.RestoreKnowledge(ctx, qaScope(), code); err != nil {
		t.Fatalf("restore: %v", err)
	}

	if got := idx.totalExternalCalls(); got != 0 {
		t.Fatalf("写路径调了向量索引 %d 次（%+v）—— 必须为 0：Qdrant 抖动不能变成「管理员发不出去知识」",
			got, idx.counts())
	}
	// 反向确认这条链真的跑过（否则上面那条是全绿的空转）。
	if repo.publish != 2 || repo.archives != 1 || repo.restores != 1 || repo.update != 1 {
		t.Fatalf("写路径的调用次数不对：publish=%d archives=%d restores=%d update=%d",
			repo.publish, repo.archives, repo.restores, repo.update)
	}
	if repo.publish == 0 {
		t.Fatal("publish 一次都没发生：这条用例是空转的")
	}
}

// ---------------------------------------------------------------------------
// E. 引用可点击 + 与答案段落一一对应
// ---------------------------------------------------------------------------

// TestQACitationsLinkToResolvableContent 是 T-45 第二条硬验收。
//
// "引用可点击"不是"有一个字符串字段"，而是：
//
//	① 每条 citation 的 url 能解析出 (entry_code, anchor)；
//	② entry_code 能在详情数据里取到（GetKnowledge 成功）；
//	③ anchor 落在该条目的四段锚点里，且那一段**真的有文本**（否则点进去是
//	   空白，等于引用指向空气）；
//	④ answer.sections 与 citations 一一对应（同一 (entry_code, anchor) 不多不少）。
func TestQACitationsLinkToResolvableContent(t *testing.T) {
	ctx := context.Background()
	repo := newQARepo()
	e := repo.seed(qaEntry("KB-202612-0001", "栏杆机不落杆", "车过不停", "限位开关失效"))
	idx := &qaIndex{hits: []KnowledgeIndexHit{
		{EntryCode: e.EntryCode, Anchor: mechops.KnowledgeAnchorSymptom, Score: 0.93},
		{EntryCode: e.EntryCode, Anchor: mechops.KnowledgeAnchorActions, Score: 0.88},
	}}
	svc := qaService(repo, idx)

	res, err := svc.SearchKnowledge(ctx, qaScope(), KnowledgeSearchQuery{Q: "栏杆机 不落杆"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if res.Refusal.Refused || res.Answer == nil {
		t.Fatalf("高分命中却拒答/无答案：refused=%v reason=%q", res.Refusal.Refused, res.Refusal.Reason)
	}
	if len(res.Citations) == 0 {
		t.Fatal("未拒答却没有引用：答案是抽取式的，没有引用就没有出处")
	}

	type key struct{ code, anchor string }
	fromSections := map[key]int{}
	for _, s := range res.Answer.Sections {
		fromSections[key{s.EntryCode, s.Anchor}]++
	}
	fromCitations := map[key]int{}

	for i, c := range res.Citations {
		if c.EntryCode == "" || c.Anchor == "" {
			t.Fatalf("第 %d 条引用缺 entry_code/anchor：%+v", i, c)
		}
		// ① URL 必须能解析回 (code, anchor)，且与字段自洽。
		code, anchor, ok := parseQACitationURL(c.URL)
		if !ok {
			t.Fatalf("第 %d 条引用的 url 不可解析：%q（前端点不开＝引用不可点击）", i, c.URL)
		}
		if code != c.EntryCode || anchor != c.Anchor {
			t.Fatalf("第 %d 条引用 url 解析出的 (%q,%q) 与字段 (%q,%q) 不一致",
				i, code, anchor, c.EntryCode, c.Anchor)
		}
		// ② id 真的能取到内容。
		detail, err := svc.GetKnowledge(ctx, qaScope(), c.EntryCode)
		if err != nil {
			t.Fatalf("第 %d 条引用指向的 %q 在详情里取不到：%v（引用指向空气）", i, c.EntryCode, err)
		}
		// ③ anchor 落在四段闭集里，且那一段有文本。
		if !mechops.IsKnowledgeAnchor(anchor) {
			t.Fatalf("第 %d 条引用的 anchor %q 不在四段闭集里（前端定位不到段落）", i, anchor)
		}
		found := false
		for _, a := range detail.Anchors {
			if a == anchor {
				found = true
			}
		}
		if !found {
			t.Fatalf("详情响应的 anchors %v 里没有 %q（前端拿不到该段落的分段标题）", detail.Anchors, anchor)
		}
		if strings.TrimSpace(c.Snippet) == "" {
			t.Fatalf("第 %d 条引用 snippet 为空：点进去看不到摘要", i)
		}
		if c.Heading == "" {
			t.Fatalf("第 %d 条引用缺 heading（前端无法渲染「处置步骤」这类小标题）", i)
		}
		if c.Version != e.Version {
			t.Fatalf("第 %d 条引用 version=%d，条目当前 version=%d（「你看到的是第 N 版」错了）",
				i, c.Version, e.Version)
		}
		fromCitations[key{c.EntryCode, c.Anchor}]++
	}

	// ④ 一一对应：两个方向的计数必须相等。
	if len(fromSections) != len(fromCitations) {
		t.Fatalf("answer.sections 有 %d 个 (code,anchor)，citations 有 %d 个：必须一一对应",
			len(fromSections), len(fromCitations))
	}
	for k, n := range fromCitations {
		if fromSections[k] != n {
			t.Fatalf("(code=%s anchor=%s) 在 citations 里出现 %d 次，在 sections 里 %d 次",
				k.code, k.anchor, n, fromSections[k])
		}
	}
}

// parseQACitationURL 把引用深链接解析成 (entry_code, anchor)。
//
// 只认 /mechops/knowledge?code=X#anchor 这一种形状：形状一变，前端就得跟着改，
// 而"引用可点击"的验收就是"前端能直接跳过去"。
func parseQACitationURL(u string) (code, anchor string, ok bool) {
	if !strings.HasPrefix(u, "/mechops/knowledge?code=") {
		return "", "", false
	}
	rest := strings.TrimPrefix(u, "/mechops/knowledge?code=")
	hash := strings.Index(rest, "#")
	if hash < 0 {
		return "", "", false
	}
	code = rest[:hash]
	anchor = rest[hash+1:]
	if code == "" || anchor == "" {
		return "", "", false
	}
	return code, anchor, true
}

// TestQACitationURLIsStableAcrossModes 确认降级到关键词档时引用仍然是可点的。
func TestQACitationURLIsStableAcrossModes(t *testing.T) {
	ctx := context.Background()
	repo := newQARepo()
	repo.seed(qaEntry("KB-202612-0001", "栏杆机不落杆", "车过不停", "限位开关失效"))
	svc := qaService(repo, nil) // 关键词档

	res, err := svc.SearchKnowledge(ctx, qaScope(), KnowledgeSearchQuery{Q: "栏杆机 不落杆"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if res.Refusal.Refused || res.Answer == nil {
		t.Fatalf("关键词档命中却拒答：reason=%q", res.Refusal.Reason)
	}
	for i, c := range res.Citations {
		if _, _, ok := parseQACitationURL(c.URL); !ok {
			t.Fatalf("关键词档第 %d 条引用的 url 不可解析：%q", i, c.URL)
		}
	}
}

// ---------------------------------------------------------------------------
// F. 状态机与留痕
// ---------------------------------------------------------------------------

// TestQAPublishedContentChangeResetsReview 是本次最容易漏的一条。
//
// published 条目改正文 ⇒ **自动退回 draft 并清空审核证据**
// （reviewed_by / reviewed_at / published_at / self_reviewed）。
// 元数据（tags / resource_type）改动则保持 published。
func TestQAPublishedContentChangeResetsReview(t *testing.T) {
	ctx := context.Background()
	repo := newQARepo()
	svc := qaService(repo, &qaIndex{})

	view, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "栏杆机不落杆", Symptom: "车过不停", Cause: "限位开关失效",
		Actions: []string{"断电复位"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	code := view.EntryCode
	if _, err := svc.PublishKnowledge(ctx, qaScope(), code, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove, Note: "现场已复核，可以发布",
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}

	// 先确认发布态确实带审核证据（否则下面的"清空"断言没有意义）。
	before, err := svc.GetKnowledge(ctx, qaScope(), code)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if before.Status != mechops.KnowledgeStatusPublished || before.ReviewedBy == nil ||
		before.ReviewedAt == nil || before.PublishedAt == nil {
		t.Fatalf("发布后审核证据不全：status=%s reviewed_by=%v reviewed_at=%v published_at=%v",
			before.Status, before.ReviewedBy, before.ReviewedAt, before.PublishedAt)
	}

	// 改正文（symptom 属正文级字段）。
	newSymptom := "车过不停，杆体停在水平位"
	after, err := svc.UpdateKnowledge(ctx, qaScope(), code, &KnowledgePatchInput{Symptom: &newSymptom})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if after.Status != mechops.KnowledgeStatusDraft {
		t.Fatalf("published 改正文后 status = %q, want draft（否则「已发布内容都经过审核」是假的）",
			after.Status)
	}
	if after.ReviewedBy != nil || after.ReviewedAt != nil || after.PublishedAt != nil || after.SelfReviewed {
		t.Fatalf("改正文后审核证据没清干净：reviewed_by=%v reviewed_at=%v published_at=%v self_reviewed=%v",
			after.ReviewedBy, after.ReviewedAt, after.PublishedAt, after.SelfReviewed)
	}
	if !after.RequiresReview || !after.ReviewReset {
		t.Fatalf("响应缺 requires_review/review_reset（%v/%v）：前端会把「保存成功但状态变了」渲染成失败",
			after.RequiresReview, after.ReviewReset)
	}

	// 元数据改动（tags）不应打回 draft。
	if _, err := svc.PublishKnowledge(ctx, qaScope(), code, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove, Note: "重新审过一遍，可以再发",
	}); err != nil {
		t.Fatalf("republish: %v", err)
	}
	tags := []string{"栏杆机", "限位开关"}
	meta, err := svc.UpdateKnowledge(ctx, qaScope(), code, &KnowledgePatchInput{Tags: &tags})
	if err != nil {
		t.Fatalf("patch tags: %v", err)
	}
	if meta.Status != mechops.KnowledgeStatusPublished {
		t.Fatalf("只改 tags 却把条目打回 %q（元数据不是正文）", meta.Status)
	}
	if len(meta.Tags) != 2 {
		t.Fatalf("tags 没落库：%v（接受了却丢掉＝死字段）", meta.Tags)
	}
}

// TestQAPublishNeedsReviewAction 验"draft → published 必须带审核动作"。
//
// 三条：
//
//	① `POST /entries` 不带 review ⇒ 只能建出草稿，不会自己变成 published；
//	② draft → published 只能走 PublishKnowledge（带 decision=approve），
//	   没有别的写方法能把它变成 published；
//	③ archived → published 是非法迁移（归档再恢复不能免审核）。
func TestQAPublishNeedsReviewAction(t *testing.T) {
	ctx := context.Background()
	repo := newQARepo()
	svc := qaService(repo, &qaIndex{})

	view, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "栏杆机不落杆", Symptom: "车过不停", Cause: "限位开关失效",
		Actions: []string{"断电复位"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if view.Status != mechops.KnowledgeStatusDraft {
		t.Fatalf("不带 review 建出来的条目 status = %q, want draft（不能一步直发）", view.Status)
	}
	if repo.publish != 0 {
		t.Fatalf("建一条草稿就调了 %d 次 PublishEntryTx（发布必须是一个独立的审核动作）", repo.publish)
	}

	// 改正文不能把草稿变成 published。
	newTitle := "栏杆机不落杆（改标题）"
	patched, err := svc.UpdateKnowledge(ctx, qaScope(), view.EntryCode, &KnowledgePatchInput{Title: &newTitle})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if patched.Status != mechops.KnowledgeStatusDraft {
		t.Fatalf("PATCH 把草稿变成了 %q —— 存在一条免审核上线通道", patched.Status)
	}

	// 发布。
	if _, err := svc.PublishKnowledge(ctx, qaScope(), view.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove, Note: "已复核，同意发布",
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if repo.publish != 1 {
		t.Fatalf("PublishEntryTx 调用 %d 次，want 1", repo.publish)
	}

	// archived → published 不允许。
	if _, err := svc.ArchiveKnowledge(ctx, qaScope(), view.EntryCode, &ArchiveInput{Reason: "型号退网，下架处理"}); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if _, err := svc.PublishKnowledge(ctx, qaScope(), view.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove, Note: "想直接再发一次",
	}); err == nil {
		t.Fatal("archived 条目被直接发布了 —— 归档再发布等于免审核上线")
	} else if !errors.Is(err, ErrKnowledgeNotDraft) {
		t.Fatalf("archived 发布应报 knowledge_not_draft，实得 %v", err)
	}
	// restore 只能回到 draft。
	restored, err := svc.RestoreKnowledge(ctx, qaScope(), view.EntryCode)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if restored.Status != mechops.KnowledgeStatusDraft {
		t.Fatalf("restore 之后 status = %q, want draft（restore 绝不能直接回 published）", restored.Status)
	}
	// 审核证据也一并清空（我在 Round 1 把它记成观察项，Engineer 在 6d8e90f8 里
	// 顺手补齐了）：**"回到 draft"有两条路（改正文 / 恢复归档），两边必须一样
	// 干净** —— 否则一条 draft 行上挂着 reviewed_by，说的却是"被归档的那一版
	// 审过了"，也就是归档理由里判"不能用"的那一版。
	if restored.ReviewedBy != nil || restored.ReviewedAt != nil || restored.PublishedAt != nil || restored.SelfReviewed {
		t.Fatalf("restore 之后审核证据没清：reviewed_by=%v reviewed_at=%v published_at=%v self_reviewed=%v",
			restored.ReviewedBy, restored.ReviewedAt, restored.PublishedAt, restored.SelfReviewed)
	}
}

// TestQASelfReviewLeavesATrace 是裁决 R-2 的落点。
//
// 同一个 A 建同一条又审同一条：note 必填（空 note 拒）+ 落库 self_reviewed=1
// + 审计带该标记（审计在 handler 层，server 包的用例盖它）。这里盖前两条，
// 外加"别人审就不算自审"。
func TestQASelfReviewLeavesATrace(t *testing.T) {
	ctx := context.Background()
	repo := newQARepo()
	svc := qaService(repo, &qaIndex{})

	view, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "栏杆机不落杆", Symptom: "车过不停", Cause: "限位开关失效",
		Actions: []string{"断电复位"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// 空 note 必须拒。
	if _, err := svc.PublishKnowledge(ctx, qaScope(), view.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove, Note: "",
	}); err == nil {
		t.Fatal("自审 + 空 note 竟然发布成功了 —— R-2 的留痕就变成形式")
	} else if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("自审空 note 应报 invalid，实得 %v", err)
	}

	// 空白 note 也必须拒（"   " 与 "" 在语义上是同一件事）。
	for _, note := range []string{"", "   ", "\t\n"} {
		if _, err := svc.PublishKnowledge(ctx, qaScope(), view.EntryCode, &KnowledgeReviewInput{
			Decision: KnowledgeDecisionApprove, Note: note,
		}); err == nil {
			t.Fatalf("自审 note=%q 竟然通过了（R-2：自审必须填写审核意见）", note)
		}
	}
	// ⚠️ 已知口径不一致（QA 已记录，见报告「已知问题」）：错误文案写着
	// 「≥5 字」、常量 KnowledgeMinNoteLen=5 也这么注释，但这里的判据只判**空**，
	// 于是 "ok" 能过。R-2 的验收原文是「note 必填」，本条已满足，所以不在这里
	// 钉死"必须 ≥5 字"（那会与本条验收冲突），也不把"2 字能过"写成断言。
	// 被拒之后状态没变。
	if cur, _ := svc.GetKnowledge(ctx, qaScope(), view.EntryCode); cur.Status != mechops.KnowledgeStatusDraft {
		t.Fatalf("被拒的发布把状态改成了 %q", cur.Status)
	}

	// 合法 note ⇒ self_reviewed=1。
	published, err := svc.PublishKnowledge(ctx, qaScope(), view.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove,
		Note:     "单管理员部署，现场已验证：断电复位后可恢复落杆",
	})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if !published.SelfReviewed {
		t.Fatal("created_by == reviewed_by 时 self_reviewed 必须为 true（R-2 的落库事实）")
	}

	// 换个人审：不算自审，且 note 可以短（非自审不要求 note）。
	other := Scope{UserID: 99, UserName: "李段长", IsSuperuser: true}
	view2, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "费显不亮", Symptom: "屏幕全黑", Cause: "电源模块失效",
		Actions: []string{"更换电源模块"},
	})
	if err != nil {
		t.Fatalf("create2: %v", err)
	}
	pub2, err := svc.PublishKnowledge(ctx, other, view2.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove, Note: "我看了，可以发",
	})
	if err != nil {
		t.Fatalf("publish2: %v", err)
	}
	if pub2.SelfReviewed {
		t.Fatal("created_by != reviewed_by 却标了 self_reviewed")
	}
}

// TestQASelfReviewNoteMinimumLengthIsFiveRunes 是 QA 发现的**缺陷一**的钉住用例。
//
// 设计 §4.1（`deliverables/T-44-45-知识线-增量设计-v1.0.md:209`）写的是：
//
//	`approve` 且 `created_by == sc.UserID` 时 `note` 必填 **≥5 字**
//
// 同一句话也印在错误文案里（knowledge_uc.go:888 的 "≥%d 字" +
// mechops.KnowledgeMinNoteLen=5，"审核/归档意见的最小长度"），驳回路径与归档
// 路径都真的按 5 字判。但 approve + 自审这条判据只判了**空**（`== ""`）。
//
// 后果不是"文案不严谨"，是留痕归零：`{"decision":"approve","note":"ok"}` 就能
// 上线，而那句审核意见是单管理员部署里唯一能留给审计的判断依据。
//
// 本用例按设计断言（短 note 必须拒）。它红了 = 源码与设计/文案不一致，
// 修法是一行：`utf8.RuneCountInString(strings.TrimSpace(in.Note)) < mechops.KnowledgeMinNoteLen`。
func TestQASelfReviewNoteMinimumLengthIsFiveRunes(t *testing.T) {
	ctx := context.Background()
	repo := newQARepo()
	svc := qaService(repo, &qaIndex{})

	view, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "栏杆机不落杆", Symptom: "车过不停", Cause: "限位开关失效",
		Actions: []string{"断电复位"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	for _, note := range []string{"ok", "行", "嗯", "已看过", "abc"} {
		if utf8.RuneCountInString(note) >= mechops.KnowledgeMinNoteLen {
			t.Fatalf("样本 %q 本身已 ≥%d 字，选错了", note, mechops.KnowledgeMinNoteLen)
		}
		_, err := svc.PublishKnowledge(ctx, qaScope(), view.EntryCode, &KnowledgeReviewInput{
			Decision: KnowledgeDecisionApprove, Note: note,
		})
		if err == nil {
			t.Fatalf("自审 note=%q（%d 字）竟然发布成功：设计 §4.1 要求 ≥%d 字，"+
				"而错误文案与 KnowledgeMinNoteLen 也这么承诺", note,
				utf8.RuneCountInString(note), mechops.KnowledgeMinNoteLen)
		}
		if !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("自审 note=%q 的拒绝应是 400 invalid，实得 %v", note, err)
		}
	}

	// 对照：够长的 note 必须能过（否则修成"永远拒绝"就假绿了）。
	if _, err := svc.PublishKnowledge(ctx, qaScope(), view.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove, Note: "现场核对了三台同型号栏杆机，可发布",
	}); err != nil {
		t.Fatalf("合法的自审 note 被拒：%v", err)
	}
}

// TestQASelfReviewNoteCannotBeBypassedOnTheCreateWithReviewPath 是**缺陷二**的钉住用例。
//
// `POST /knowledge/entries` 带 `review{decision:approve}` 时会在同一个事务里
// 直接发布（设计 §5 允许），但那条路**完全没有查 note**：
// prepareKnowledgeCreate 只调 validateReviewDecision（它只管 reject），于是
//
//	{"review":{"decision":"approve","note":""}} → 201 / published /
//	self_reviewed=true / 一句意见都没留
//
// 同一份内容走 draft → publish 会 400。也就是说 R-2 的「自审必须留痕」存在一条
// 免检通道 —— 一把比"note 只有 2 个字"严重得多的口子。
//
// 断言写成**行为级**：任何"published 且 self_reviewed=true"的行都不允许在没有
// 审核意见的情况下产生。两种合理的修法（建单时拒，或建单时要求 ≥5 字）都能让它
// 变绿，而不是把某一种实现钉死。
func TestQASelfReviewNoteCannotBeBypassedOnTheCreateWithReviewPath(t *testing.T) {
	ctx := context.Background()
	repo := newQARepo()
	svc := qaService(repo, &qaIndex{})

	out, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "栏杆机不落杆", Symptom: "车过不停", Cause: "限位开关失效",
		Actions: []string{"断电复位"},
		Review:  &KnowledgeReviewInput{Decision: KnowledgeDecisionApprove, Note: ""},
	})
	if err == nil {
		if out.Status == mechops.KnowledgeStatusPublished && out.SelfReviewed {
			t.Fatalf("带 review{approve, note:\"\"} 建单直接发布了，且 self_reviewed=true："+
				"R-2 的自审留痕被整条绕过（条目 %s，version=%d）", out.EntryCode, out.Version)
		}
		t.Logf("建单返回非发布态（%s）：这一条修法可接受", out.Status)
	}

	// 对照：带合法 note 时，这条路必须走得通（设计 §5 允许"建完直接发布"）。
	okNote := "建单时已核对现场，可以直接发布"
	pub, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "费显不亮", Symptom: "屏幕全黑", Cause: "电源模块失效",
		Actions: []string{"更换电源模块"},
		Review:  &KnowledgeReviewInput{Decision: KnowledgeDecisionApprove, Note: okNote},
	})
	if err != nil {
		t.Fatalf("带合法 note 的建单发布被拒：%v", err)
	}
	if pub.Status != mechops.KnowledgeStatusPublished || !pub.SelfReviewed {
		t.Fatalf("带合法 note 的建单发布没生效：status=%s self_reviewed=%v", pub.Status, pub.SelfReviewed)
	}
}

// TestQASelfReviewFlagIsRecomputedAfterCandidateAdoption 是 Round 2 新增的口子（③）。
//
// 候选采纳这条路上 `created_by` 会被 `review_json.submitted_by` **覆盖**，
// 所以"是不是自审"必须在覆盖**之后**重算 —— 两个方向都要对，只有一个方向对
// 就说明判据放错了位置：
//
//	方向一 别人提、A 批  → self_reviewed=false，且**不该**要求 note（空 note 放行）
//	方向二 A 自己提、A 批 → self_reviewed=true，空 note 必须拒
//
// 只判"等于就置 true"会漏掉方向一（别人的稿子被标成自审）；在
// prepareKnowledgeCreate 里判（created_by 还是调用者）会把方向一判反 ——
// 要求一句本该不需要的意见，同时把"别人提"的条目记成自审。
func TestQASelfReviewFlagIsRecomputedAfterCandidateAdoption(t *testing.T) {
	ctx := context.Background()
	reviewed := time.Now().Add(-time.Hour)

	newStack := func(orders ...*mechops.WorkOrder) (*Service, *qaRepo) {
		repo := newQARepo()
		byID := map[uint64]*mechops.WorkOrder{}
		for _, o := range orders {
			byID[o.ID] = o
		}
		svc := New(Options{
			KnowledgeRepo: repo, Orders: &qaOrders{orders: byID},
			KnowledgeIndex: &qaIndex{}, Log: testLogger(),
		})
		return svc, repo
	}

	// 方向一：别人（11）提的候选，A（7）采纳并发布，note 为空。
	other := &mechops.WorkOrder{
		ID: 701, OrderNo: "WO-202612-0701", Dom: "dom:G3", Title: "栏杆机不落杆",
		ReviewedAt: &reviewed,
		ReviewJSON: `{"knowledge_candidates":[{"title":"栏杆机不落杆处置","body":"车过不过杆","submitted_by":11}]}`,
	}
	svc, _ := newStack(other)
	idx := 0
	pub, err := svc.CreateFromCandidate(ctx, qaScope(), 701, idx, &KnowledgeInput{
		Cause: "限位开关失效", Actions: []string{"断电复位"},
		Review: &KnowledgeReviewInput{Decision: KnowledgeDecisionApprove, Note: ""},
	})
	if err != nil {
		t.Fatalf("别人提、A 批的候选被要求 note 了：%v（方向一被误判成自审）", err)
	}
	if pub.SelfReviewed {
		t.Fatalf("created_by(submitted_by=11) != 审核人(7)，却落 self_reviewed=true：%s", pub.EntryCode)
	}
	if pub.Status != mechops.KnowledgeStatusPublished {
		t.Fatalf("别人提、A 批之后 status = %q, want published", pub.Status)
	}
	if pub.CreatedBy != 11 {
		t.Fatalf("created_by = %d, want 11（投稿人取 submitted_by，不是当前调用者）", pub.CreatedBy)
	}

	// 方向二：A（7）自己提的候选，A 自己采纳并发布。
	own := &mechops.WorkOrder{
		ID: 702, OrderNo: "WO-202612-0702", Dom: "dom:G3", Title: "费显不亮",
		ReviewedAt: &reviewed,
		ReviewJSON: `{"knowledge_candidates":[{"title":"费显不亮处置","body":"屏幕全黑","submitted_by":7}]}`,
	}
	svc2, _ := newStack(own)
	if _, err := svc2.CreateFromCandidate(ctx, qaScope(), 702, 0, &KnowledgeInput{
		Cause: "电源模块失效", Actions: []string{"更换电源模块"},
		Review: &KnowledgeReviewInput{Decision: KnowledgeDecisionApprove, Note: ""},
	}); err == nil {
		t.Fatal("A 自己提、自己批的候选 + 空 note 竟然发布成功（方向二的自审留痕被绕过）")
	} else if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("自审空 note 应报 400 invalid，实得 %v", err)
	}

	// 方向二 + 合法 note：必须 published + self_reviewed=true。
	svc3, _ := newStack(&mechops.WorkOrder{
		ID: 703, OrderNo: "WO-202612-0703", Dom: "dom:G3", Title: "费显不亮",
		ReviewedAt: &reviewed,
		ReviewJSON: `{"knowledge_candidates":[{"title":"费显不亮处置","body":"屏幕全黑","submitted_by":7}]}`,
	})
	ok, err := svc3.CreateFromCandidate(ctx, qaScope(), 703, 0, &KnowledgeInput{
		Cause: "电源模块失效", Actions: []string{"更换电源模块"},
		Review: &KnowledgeReviewInput{
			Decision: KnowledgeDecisionApprove, Note: "自己提的稿，现场复核后同意发布",
		},
	})
	if err != nil {
		t.Fatalf("自审带合法 note 却失败：%v", err)
	}
	if !ok.SelfReviewed {
		t.Fatal("A 自己提、自己批，self_reviewed 却是 false —— 留痕标记错了方向")
	}
	if ok.Status != mechops.KnowledgeStatusPublished {
		t.Fatalf("status = %q, want published", ok.Status)
	}

	// 方向四（fail-safe）：候选没写 submitted_by ⇒ 投稿人未知，按自审处理。
	// 反过来（当成"别人提的"）会让一句来历不明的经验免掉 note。
	svc5, _ := newStack(&mechops.WorkOrder{
		ID: 705, OrderNo: "WO-202612-0705", Dom: "dom:G3", Title: "无投稿人的候选",
		ReviewedAt: &reviewed,
		ReviewJSON: `{"knowledge_candidates":[{"title":"无投稿人的候选处置","body":"现象"}]}`,
	})
	if _, err := svc5.CreateFromCandidate(ctx, qaScope(), 705, 0, &KnowledgeInput{
		Cause: "原因", Actions: []string{"步骤一"},
		Review: &KnowledgeReviewInput{Decision: KnowledgeDecisionApprove, Note: ""},
	}); err == nil {
		t.Fatal("候选没有 submitted_by（投稿人未知）+ 空 note 竟然发布成功：未知作者必须按自审处理")
	}

	// 方向三（对照）：不带 review ⇒ 只建草稿，任何 note 都不该被要求。
	svc4, _ := newStack(&mechops.WorkOrder{
		ID: 704, OrderNo: "WO-202612-0704", Dom: "dom:G3", Title: "栏杆机异响",
		ReviewedAt: &reviewed,
		ReviewJSON: `{"knowledge_candidates":[{"title":"栏杆机异响处置","body":"杆体摩擦","submitted_by":7}]}`,
	})
	draft, err := svc4.CreateFromCandidate(ctx, qaScope(), 704, 0, &KnowledgeInput{
		Cause: "导轨缺润滑", Actions: []string{"润滑导轨"},
	})
	if err != nil {
		t.Fatalf("不带 review 的候选采纳失败：%v", err)
	}
	if draft.Status != mechops.KnowledgeStatusDraft || draft.SelfReviewed {
		t.Fatalf("不带 review 应建草稿且不标自审：status=%s self_reviewed=%v", draft.Status, draft.SelfReviewed)
	}
}

// TestQASelfReviewNoteCountsRunesNotBytes 钉住"中文按字算"这个坑。
//
// 用 `len(note)` 的实现在这里会红：「审核通过」是 4 个字、12 个字节 —— 按字节
// 算它"够了"，按字算它不够。所以两个边界各一条：
//
//	4 字「审核通过」   → 必须拒
//	5 字「审核通过了」 → 必须过
func TestQASelfReviewNoteCountsRunesNotBytes(t *testing.T) {
	ctx := context.Background()
	repo := newQARepo()
	svc := qaService(repo, &qaIndex{})
	view, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "栏杆机不落杆", Symptom: "车过不停", Cause: "限位开关失效",
		Actions: []string{"断电复位"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	short := "审核通过" // 4 runes / 12 bytes
	if utf8.RuneCountInString(short) != 4 || len(short) != 12 {
		t.Fatalf("样本长度自检失败：runes=%d bytes=%d", utf8.RuneCountInString(short), len(short))
	}
	if _, err := svc.PublishKnowledge(ctx, qaScope(), view.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove, Note: short,
	}); err == nil {
		t.Fatalf("4 字 note %q（%d 字节）竟然通过：判据用了字节数而不是字数", short, len(short))
	} else if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want 400 invalid", err)
	}

	// 带前后空白的 5 字也要按 trim 之后算（"  审核通过了  " 仍然是 5 字）。
	exact := "  审核通过了  "
	if utf8.RuneCountInString(strings.TrimSpace(exact)) != mechops.KnowledgeMinNoteLen {
		t.Fatalf("样本 trim 后字数不对：%d", utf8.RuneCountInString(strings.TrimSpace(exact)))
	}
	out, err := svc.PublishKnowledge(ctx, qaScope(), view.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove, Note: exact,
	})
	if err != nil {
		t.Fatalf("恰好 %d 字的 note 被拒：%v（边界应当是「<5 拒」，不是「≤5 拒」）",
			mechops.KnowledgeMinNoteLen, err)
	}
	if !out.SelfReviewed || out.Status != mechops.KnowledgeStatusPublished {
		t.Fatalf("发布后 self_reviewed=%v status=%s", out.SelfReviewed, out.Status)
	}
}

// TestQAPublishRejectWritesNothing 验"驳回只留审计、一行不改"。
//
// review_json 不能回写候选标记（它每次覆写），所以"审过但没通过"的唯一证据
// 是审计行 —— 而那一行由 handler 在事务外写。用例侧必须证明 store 被调 0 次。
func TestQAPublishRejectWritesNothing(t *testing.T) {
	ctx := context.Background()
	repo := newQARepo()
	svc := qaService(repo, &qaIndex{})

	view, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "栏杆机不落杆", Symptom: "车过不停", Cause: "限位开关失效",
		Actions: []string{"断电复位"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	before, _ := svc.GetKnowledge(ctx, qaScope(), view.EntryCode)

	out, err := svc.PublishKnowledge(ctx, qaScope(), view.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionReject, Note: "步骤太笼统，补充具体接线端子号",
	})
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if repo.publish != 0 {
		t.Fatalf("驳回调了 %d 次 PublishEntryTx —— 驳回不该写库", repo.publish)
	}
	if repo.update != 0 {
		t.Fatalf("驳回调了 %d 次 UpdateEntryTx —— 驳回不该改写条目", repo.update)
	}
	if out.Status != mechops.KnowledgeStatusDraft {
		t.Fatalf("驳回之后 status = %q, want draft", out.Status)
	}
	if out.Version != before.Version {
		t.Fatalf("驳回把 version 从 %d 改成了 %d", before.Version, out.Version)
	}

	// 驳回没有 note 也不行（"审过但没通过"要留得下理由）。
	if _, err := svc.PublishKnowledge(ctx, qaScope(), view.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionReject, Note: "",
	}); err == nil {
		t.Fatal("驳回不填理由竟然通过了")
	}
	// decision 必须是二值闭集。
	if _, err := svc.PublishKnowledge(ctx, qaScope(), view.EntryCode, &KnowledgeReviewInput{
		Decision: "maybe", Note: "拿不准，先放着",
	}); err == nil {
		t.Fatal("decision=maybe 竟然通过了")
	}
}

// ---------------------------------------------------------------------------
// G. 设计偏差逐条核实
// ---------------------------------------------------------------------------

// TestQAFaultFamilyFollowsFaultCode 是偏差 ③。
//
// fault_code 非空时**以推导值覆盖**传入的 fault_family（两个来源同时可写必然
// 漂，而检索过滤信任的是列里的值）；fault_code 为空时校验 6 值闭集。
func TestQAFaultFamilyFollowsFaultCode(t *testing.T) {
	ctx := context.Background()
	repo := newQARepo()
	types := &typeFake{types: map[string]*mechops.ResourceType{
		"camera": {Name: "camera"},
	}}
	rules := &ruleFake{codes: []string{"camera_offline", "server_cpu_high"}}
	svc := New(Options{
		KnowledgeRepo: repo, KnowledgeIndex: &qaIndex{},
		Alerts: rules, Types: types, Log: testLogger(),
	})

	// 建一条通用条目（fault_code 空）。
	view, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "通用处置", Symptom: "现象", Cause: "原因", Actions: []string{"步骤一"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if view.FaultFamily != "" {
		t.Fatalf("fault_code 为空时 fault_family 应为空串，实得 %q", view.FaultFamily)
	}

	// 传一个与推导值不同的 family，同时传 fault_code ⇒ 推导值赢。
	bad := FaultFamilyPerformance
	fc := "camera_offline"
	got, err := svc.UpdateKnowledge(ctx, qaScope(), view.EntryCode, &KnowledgePatchInput{
		FaultCode:   &fc,
		FaultFamily: &bad,
	})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	want := FaultFamilyOfTemplate("camera_offline")
	if got.FaultFamily != want {
		t.Fatalf("fault_family = %q, want %q（fault_code 非空时以推导值为准）", got.FaultFamily, want)
	}
	if got.FaultFamily == FaultFamilyPerformance {
		t.Fatal("传入的 fault_family 覆盖了 fault_code 推导值 —— 两个来源同时可写必然漂")
	}

	// fault_code 为空时，fault_family 必须在 6 值闭集里。
	empty := ""
	view2, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "另一条", Symptom: "现象", Cause: "原因", Actions: []string{"步骤一"},
	})
	if err != nil {
		t.Fatalf("create2: %v", err)
	}
	bogus := "not_a_family"
	if _, err := svc.UpdateKnowledge(ctx, qaScope(), view2.EntryCode, &KnowledgePatchInput{
		FaultFamily: &bogus,
	}); err == nil {
		t.Fatal("fault_family=not_a_family 竟然通过了（6 值闭集没校验）")
	}
	good := FaultFamilyServiceDown
	if _, err := svc.UpdateKnowledge(ctx, qaScope(), view2.EntryCode, &KnowledgePatchInput{
		FaultFamily: &good,
	}); err != nil {
		t.Fatalf("合法的 fault_family 被拒：%v", err)
	}
	if _, err := svc.UpdateKnowledge(ctx, qaScope(), view2.EntryCode, &KnowledgePatchInput{
		FaultCode: &empty,
	}); err != nil {
		t.Fatalf("清空 fault_code: %v", err)
	}

	// 建的时候带 fault_code，family 也应自动推导（不能只在 PATCH 上做）。
	created, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "摄像机离线", Symptom: "画面黑屏", Cause: "网络中断",
		Actions: []string{"检查网线"}, FaultCode: "camera_offline",
	})
	if err != nil {
		t.Fatalf("create with fault_code: %v", err)
	}
	if created.FaultFamily != want {
		t.Fatalf("建单时 fault_family = %q, want %q", created.FaultFamily, want)
	}
}

// TestQATagsRoundTripThroughPatch 是偏差 ②。
//
// "接受 tags 然后丢掉"是本条偏差要防的那个缺陷：PATCH 白名单里有 tags，如果
// 不落列，就是死字段 + 静默数据丢失。这里验"写进去、读回来"。
func TestQATagsRoundTripThroughPatch(t *testing.T) {
	ctx := context.Background()
	repo := newQARepo()
	svc := qaService(repo, &qaIndex{})

	tags := []string{"栏杆机", "限位开关", "  ", "栏杆机"}
	view, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "栏杆机不落杆", Symptom: "车过不停", Cause: "限位开关失效",
		Actions: []string{"断电复位"}, Tags: tags,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(view.Tags) != 2 {
		t.Fatalf("建单后的 tags = %v，want 去空去重后的 2 条", view.Tags)
	}
	if view.Tags[0] != "栏杆机" || view.Tags[1] != "限位开关" {
		t.Fatalf("tags 顺序/内容不对：%v（顺序要保序）", view.Tags)
	}

	newTags := []string{"电气", "机械"}
	patched, err := svc.UpdateKnowledge(ctx, qaScope(), view.EntryCode, &KnowledgePatchInput{Tags: &newTags})
	if err != nil {
		t.Fatalf("patch tags: %v", err)
	}
	if len(patched.Tags) != 2 || patched.Tags[0] != "电气" || patched.Tags[1] != "机械" {
		t.Fatalf("PATCH tags 之后读回 %v，want [电气 机械]（接受了却丢掉＝静默数据丢失）", patched.Tags)
	}
	// 再从详情端点读一次（证明不是只在响应里回显）。
	detail, err := svc.GetKnowledge(ctx, qaScope(), view.EntryCode)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(detail.Tags) != 2 || detail.Tags[1] != "机械" {
		t.Fatalf("详情读回的 tags = %v，PATCH 没落库", detail.Tags)
	}
}

// TestQACreateFromCandidateBothShapesWork 是偏差 ④。
//
// `POST /entries` 带不带 `source.candidate_index` 两条路都要通：
//
//	带 candidate_index → 采纳候选（比对 title 防串行，投稿人取 candidates.submitted_by）
//	不带               → 手工录入 / 摘自该单（不比对候选）
func TestQACreateFromCandidateBothShapesWork(t *testing.T) {
	ctx := context.Background()
	repo := newQARepo()
	orders := &qaOrders{orders: map[uint64]*mechops.WorkOrder{}}
	reviewed := time.Now().Add(-2 * time.Hour)
	orders.orders[501] = &mechops.WorkOrder{
		ID: 501, OrderNo: "WO-202612-0501", Dom: "dom:G3", Title: "栏杆机不落杆",
		ReviewedAt: &reviewed,
		ReviewJSON: `{"knowledge_candidates":[` +
			`{"title":"栏杆机不落杆处置","body":"车过不停","tags":["栏杆机"],"submitted_by":11},` +
			`{"title":"栏杆机异响处置","body":"杆体摩擦","tags":["机械"],"submitted_by":11}]}`,
	}
	svc := New(Options{KnowledgeRepo: repo, Orders: orders, KnowledgeIndex: &qaIndex{}, Log: testLogger()})

	idx := 0
	// 路径 A：带 source.candidate_index。
	viaInput, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Cause: "限位开关失效", Actions: []string{"断电复位"},
		Source: &KnowledgeSourceRef{OrderID: 501, CandidateIndex: &idx},
	})
	if err != nil {
		t.Fatalf("带 candidate_index 建单失败：%v", err)
	}
	if viaInput.Title != "栏杆机不落杆处置" {
		t.Fatalf("采纳候选的 title = %q，应取候选的标题", viaInput.Title)
	}
	if viaInput.Symptom != "车过不停" {
		t.Fatalf("候选的 body 没落成 symptom：%q", viaInput.Symptom)
	}
	if viaInput.CreatedBy != 11 {
		t.Fatalf("投稿人 created_by = %d，应取 candidates.submitted_by=11（不是当前调用者 7）", viaInput.CreatedBy)
	}
	if viaInput.SourceOrderID == nil || *viaInput.SourceOrderID != 501 {
		t.Fatalf("source_order_id 没落库：%v", viaInput.SourceOrderID)
	}

	// 路径 B：CreateFromCandidate 方法（同一实现，两个入口）。
	second := 1
	viaMethod, err := svc.CreateFromCandidate(ctx, qaScope(), 501, second, &KnowledgeInput{
		Cause: "杆体摩擦", Actions: []string{"润滑导轨"},
	})
	if err != nil {
		t.Fatalf("CreateFromCandidate 失败：%v", err)
	}
	if viaMethod.Title != "栏杆机异响处置" {
		t.Fatalf("CreateFromCandidate 的 title = %q", viaMethod.Title)
	}

	// 路径 C：带 source 但不带 candidate_index = 手工摘录（同一张单允许只有 1 条，
	// 但这里两个 candidate 已经各占了一条 → 由 store 的唯一索引兜住；用另一张单验）。
	orders.orders[502] = &mechops.WorkOrder{
		ID: 502, OrderNo: "WO-202612-0502", Dom: "dom:G3", Title: "费显不亮",
		ReviewedAt: &reviewed, ReviewJSON: `{}`,
	}
	manual, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "费显不亮处置", Symptom: "屏幕全黑", Cause: "电源模块失效",
		Actions: []string{"更换电源模块"},
		Source: &KnowledgeSourceRef{OrderID: 502},
	})
	if err != nil {
		t.Fatalf("带 source 不带 candidate_index 建单失败：%v", err)
	}
	if manual.Title != "费显不亮处置" {
		t.Fatalf("手工摘录的 title = %q", manual.Title)
	}
	if manual.SourceOrderID == nil || *manual.SourceOrderID != 502 {
		t.Fatal("手工摘录没记 source_order_id")
	}

	// 路径 D：title 与候选不一致 ⇒ candidate_stale（候选无 ID，位置就是身份）。
	stale := 0
	_, err = svc.CreateFromCandidate(ctx, qaScope(), 501, stale, &KnowledgeInput{
		Title: "有人手改过的标题", Cause: "x", Actions: []string{"y"},
	})
	if err == nil {
		t.Fatal("title 与候选不一致竟然采纳成功了（复盘被修订后会同一次点击采纳另一条候选）")
	}
	var staleErr *CandidateStaleError
	if !errors.As(err, &staleErr) {
		t.Fatalf("应报 CandidateStaleError，实得 %v", err)
	}
	if len(staleErr.Candidates) == 0 {
		t.Fatal("candidate_stale 的 details 必须回带当前候选列表（否则人只能重新翻复盘）")
	}

	// 路径 E：来源工单没复盘 ⇒ source_not_reviewed（409，不是 400）。
	orders.orders[503] = &mechops.WorkOrder{ID: 503, OrderNo: "WO-202612-0503", Dom: "dom:G3"}
	if _, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "x", Symptom: "y", Cause: "z", Actions: []string{"w"},
		Source: &KnowledgeSourceRef{OrderID: 503},
	}); err == nil {
		t.Fatal("未复盘的工单竟然能作为知识来源")
	} else if !errors.Is(err, ErrKnowledgeSourceNotReviewed) {
		t.Fatalf("应报 knowledge_source_not_reviewed，实得 %v", err)
	}
}

// ---------------------------------------------------------------------------
// H. 同一工单最多 1 条（409 + details 给既有 entry_code）
// ---------------------------------------------------------------------------

// TestQAOrderTaken409CarriesExistingEntryCode 验 uk_kb_source 的 409 details。
//
// 只说"重复"会让人去翻列表，而他要的动作是**去改那一条**。
func TestQAOrderTaken409CarriesExistingEntryCode(t *testing.T) {
	ctx := context.Background()
	repo := newQARepo()
	repo.orderTaken = true
	repo.seed(&mechops.KnowledgeEntry{
		EntryCode: "KB-202612-0009", Title: "已有那条", Status: mechops.KnowledgeStatusDraft,
		SourceOrderID: qaU64(501),
	})
	repo.candidateGroups = []*CandidateGroup{{
		OrderID: 501, OrderNo: "WO-202612-0501", OrderTitle: "栏杆机不落杆",
		PromotedEntryCode: "KB-202612-0009", PromotedEntryTitle: "已有那条",
		BlockedReason: "该工单已产出知识 KB-202612-0009（同一工单最多 1 条）",
	}}
	orders := &qaOrders{orders: map[uint64]*mechops.WorkOrder{}}
	reviewed := time.Now()
	orders.orders[501] = &mechops.WorkOrder{
		ID: 501, OrderNo: "WO-202612-0501", Dom: "dom:G3", ReviewedAt: &reviewed,
		ReviewJSON: `{"knowledge_candidates":[{"title":"已有那条","body":"b"}]}`,
	}
	svc := New(Options{KnowledgeRepo: repo, Orders: orders, KnowledgeIndex: &qaIndex{}, Log: testLogger()})

	_, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "已有那条", Symptom: "s", Cause: "c", Actions: []string{"a"},
		Source: &KnowledgeSourceRef{OrderID: 501},
	})
	if err == nil {
		t.Fatal("同一工单的第二条知识竟然建成功了")
	}
	var taken *OrderTakenError
	if !errors.As(err, &taken) {
		t.Fatalf("应报 OrderTakenError，实得 %v", err)
	}
	if taken.EntryCode != "KB-202612-0009" {
		t.Fatalf("details 里的 entry_code = %q，want KB-202612-0009（不给我就没法去改那一条）", taken.EntryCode)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatal("order_taken 必须同时命中 errs.ErrConflict（否则 handler 拿不到 409）")
	}

	// 手工条目（source 为空）撞的是 uk_kb_code，不该被翻成 order_taken。
	if _, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{
		Title: "手工条目", Symptom: "s", Cause: "c", Actions: []string{"a"},
	}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("手工条目的冲突应是普通 conflict，实得 %v", err)
	} else if errors.As(err, &taken) {
		t.Fatal("手工条目的冲突被误判成 order_taken（会指向一条不存在的既有条目）")
	}
}

func qaU64(v uint64) *uint64 { return &v }

// ---------------------------------------------------------------------------
// I. review_json 只读：grep 式断言
// ---------------------------------------------------------------------------

// TestQAReviewJSONIsOnlyEverRead 验"结构性保证"第二条。
//
// `review_json` 每次复盘整列覆写，所以知识线绝对不能回写它。这里的断言直接
// 扫源码：任何对 ReviewJSON 的赋值 / UPDATE 都是违规。
func TestQAReviewJSONIsOnlyEverRead(t *testing.T) {
	files := []string{
		"knowledge_uc.go",
		"knowledge_index.go",
		filepath.Join("..", "..", "data", "mechops", "store", "knowledge.go"),
	}
	assign := regexp.MustCompile(`ReviewJSON\s*(=|:=|\+=)`)
	update := regexp.MustCompile(`(?i)"review_json"\s*:`)
	scanned := 0
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("读不到 %s：%v", f, err)
		}
		scanned++
		for i, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			// 去掉行尾注释再判，避免"注释里的示例代码"造成误报。
			code := line
			if idx := strings.Index(code, "//"); idx >= 0 {
				code = code[:idx]
			}
			if assign.MatchString(code) {
				t.Errorf("%s:%d 给 ReviewJSON 赋了值：%s", f, i+1, strings.TrimSpace(line))
			}
			if update.MatchString(code) {
				t.Errorf("%s:%d 把 review_json 放进了 UPDATE 列集：%s", f, i+1, strings.TrimSpace(line))
			}
		}
	}
	if scanned != len(files) {
		t.Fatalf("只扫了 %d/%d 个文件：这条断言会空转", scanned, len(files))
	}
}

// ---------------------------------------------------------------------------
// J. 根因端口：Score ∈ 1..100、Citation 非空
// ---------------------------------------------------------------------------

// TestQASuggestRootCausesScoreAndCitation 验 RootCauseKnowledgePort 的实现。
//
// 两条口径（mergeKnowledge 丢弃 Score<=0，且 Citation 是根因面板的唯一出口）：
//
//	① 真命中 ⇒ Score ∈ 1..100（向量档 max(1, round(score*100))，关键词档固定 55）
//	② Citation 非空且可解析成 (entry_code, anchor)
func TestQASuggestRootCausesScoreAndCitation(t *testing.T) {
	ctx := context.Background()

	t.Run("向量档按分数映射", func(t *testing.T) {
		repo := newQARepo()
		e := repo.seed(qaEntry("KB-202612-0001", "栏杆机不落杆", "车过不停", "限位开关失效"))
		idx := &qaIndex{hits: []KnowledgeIndexHit{
			{EntryCode: e.EntryCode, Anchor: mechops.KnowledgeAnchorSymptom, Score: 0.004},
			{EntryCode: e.EntryCode, Anchor: mechops.KnowledgeAnchorCause, Score: 0.734},
		}}
		svc := qaService(repo, idx)

		out, err := svc.SuggestRootCauses(ctx, RootCauseKnowledgeQuery{Keyword: "栏杆机不落杆"})
		if err != nil {
			t.Fatalf("suggest: %v", err)
		}
		if len(out) == 0 {
			t.Fatal("有命中却返回空切片")
		}
		for i, c := range out {
			if c.Score < 1 || c.Score > 100 {
				t.Fatalf("第 %d 条候选 Score=%d 不在 1..100（mergeKnowledge 会丢弃 Score<=0）", i, c.Score)
			}
			if c.Citation == "" {
				t.Fatalf("第 %d 条候选没有 Citation（根因面板点不开）", i)
			}
			if _, _, ok := parseQACitationURL(c.Citation); !ok {
				t.Fatalf("第 %d 条候选的 Citation 不可解析：%q", i, c.Citation)
			}
			if c.EntryCode == "" {
				t.Fatalf("第 %d 条候选缺 entry_code", i)
			}
		}
		// 极小分数也必须 ≥1（否则真命中被 mergeKnowledge 当成"没有"）。
		if out[len(out)-1].Score < 1 {
			t.Fatalf("最低分候选 Score=%d < 1", out[len(out)-1].Score)
		}
	})

	t.Run("关键词档固定 55", func(t *testing.T) {
		repo := newQARepo()
		repo.seed(qaEntry("KB-202612-0001", "栏杆机不落杆", "车过不停", "限位开关失效"))
		svc := qaService(repo, nil)

		out, err := svc.SuggestRootCauses(ctx, RootCauseKnowledgeQuery{Keyword: "栏杆机 不落杆"})
		if err != nil {
			t.Fatalf("suggest: %v", err)
		}
		if len(out) == 0 {
			t.Fatal("关键词档有命中却返回空切片")
		}
		if out[0].Score != 55 {
			t.Fatalf("关键词档 Score = %d, want 55", out[0].Score)
		}
		if out[0].Citation == "" {
			t.Fatal("关键词档候选缺 Citation")
		}
	})

	t.Run("没命中就是空切片不是错误", func(t *testing.T) {
		repo := newQARepo()
		svc := qaService(repo, nil)
		out, err := svc.SuggestRootCauses(ctx, RootCauseKnowledgeQuery{Keyword: "完全无关的查询词"})
		if err != nil {
			t.Fatalf("没命中不该报错（空列表表示没命中，不是错误）：%v", err)
		}
		if len(out) != 0 {
			t.Fatalf("空库返回了 %d 条候选", len(out))
		}
	})

	t.Run("两种检索都查不了才报错", func(t *testing.T) {
		repo := newQARepo()
		svc := qaService(repo, nil)
		// 关键词档的 DB 读失败：用一个必然出错的 repo。
		bad := &qaBrokenRepo{qaRepo: newQARepo()}
		svcBad := New(Options{KnowledgeRepo: bad, Log: testLogger()})
		if _, err := svcBad.SuggestRootCauses(ctx, RootCauseKnowledgeQuery{Keyword: "栏杆机"}); err == nil {
			t.Fatal("两种检索都查不了却不报错（会把「知识库挂了」记成「没有相关知识」）")
		}
		_ = svc
	})
}

// qaBrokenRepo 是一个 SearchPublishedKeyword 必然失败的 repo（验"查不了"分支）。
type qaBrokenRepo struct{ *qaRepo }

func (f *qaBrokenRepo) SearchPublishedKeyword(context.Context, []string, KnowledgeQuery, int) ([]*mechops.KnowledgeEntry, error) {
	return nil, errors.New("db: connection lost")
}

// ---------------------------------------------------------------------------
// K. 索引 worker（用 QA 的替身）
// ---------------------------------------------------------------------------

// TestQAIndexWorkerPurgesArchivedPointThenIndexes 验偏差 ① 的 worker 侧。
//
// 归档时 store 把 index_state 置 pending ⇒ purge 若按 `index_state='indexed'`
// 判，永远匹配不到被归档的条目，point 永久留在向量库。这里用"曾被索引过的
// 归档条目"跑一拍 worker，断言 DeleteByEntry 真的被调（用替身记录）。
func TestQAIndexWorkerPurgesArchivedPointThenIndexes(t *testing.T) {
	idx := &qaIndex{}
	now := time.Now()
	indexedAt := now.Add(-time.Hour)

	archived := qaEntry("KB-202612-0001", "已归档的知识", "s", "c")
	archived.ID = 1
	archived.Status = mechops.KnowledgeStatusArchived
	archived.IndexState = mechops.KnowledgeIndexPending // archive 之后就是这样
	archived.IndexedAt = &indexedAt

	draftNeverIndexed := &mechops.KnowledgeEntry{
		ID: 2, EntryCode: "KB-202612-0002", Title: "从没索引过的草稿",
		Symptom: "s", Cause: "c", ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]",
		Status: mechops.KnowledgeStatusDraft, IndexState: mechops.KnowledgeIndexPending,
	}

	fresh := qaEntry("KB-202612-0003", "刚发布待索引", "s", "c")
	fresh.ID = 3
	fresh.Status = mechops.KnowledgeStatusPublished
	fresh.IndexState = mechops.KnowledgeIndexPending
	fresh.NextIndexAt = &now

	repo := &qaWorkerRepo{qaRepo: newQARepo(), purge: []*mechops.KnowledgeEntry{archived}, work: []*mechops.KnowledgeEntry{fresh}}
	svc := qaService(repo, idx)

	indexed, failed, purged, err := svc.IndexKnowledgeOnce(context.Background())
	if err != nil {
		t.Fatalf("IndexKnowledgeOnce: %v", err)
	}
	if purged != 1 {
		t.Fatalf("purged = %d, want 1（归档条目必须被清一次，否则 point 永久留在向量库）", purged)
	}
	if indexed != 1 || failed != 0 {
		t.Fatalf("indexed=%d failed=%d, want 1/0", indexed, failed)
	}
	deletedArchived := false
	for _, code := range idx.deleted {
		if code == archived.EntryCode {
			deletedArchived = true
		}
	}
	if !deletedArchived {
		t.Fatalf("没有对被归档条目 %s 调 DeleteByEntry（deleted=%v）", archived.EntryCode, idx.deleted)
	}
	if !repo.purgedIDs[archived.ID] {
		t.Fatal("清理完成没有调 MarkPurged（下一次清理轮会反复选中它）")
	}
	if repo.purgedIDs[draftNeverIndexed.ID] {
		t.Fatal("从没索引过的草稿进了清理轮（每 30s 对不存在的 point 反复 delete）")
	}
	if len(idx.upserted) == 0 {
		t.Fatal("待索引条目一条 doc 都没写上来")
	}
	for _, d := range idx.upserted {
		if d.EntryCode != fresh.EntryCode {
			t.Fatalf("写上了不该索引的条目 %q", d.EntryCode)
		}
		if !mechops.IsKnowledgeAnchor(d.Anchor) {
			t.Fatalf("doc 的 anchor %q 不在四段闭集里", d.Anchor)
		}
		if strings.TrimSpace(d.Text) == "" {
			t.Fatal("写了一个空文本的 doc")
		}
	}
}

// qaWorkerRepo 在 qaRepo 之上覆写 worker 用的三个方法（清理/索引队列由用例给定）。
type qaWorkerRepo struct {
	*qaRepo
	purge     []*mechops.KnowledgeEntry
	work      []*mechops.KnowledgeEntry
	purgedIDs map[uint64]bool
}

func (f *qaWorkerRepo) ListPurgeWork(_ context.Context, _ int) ([]*mechops.KnowledgeEntry, error) {
	return f.purge, nil
}

func (f *qaWorkerRepo) MarkPurged(_ context.Context, id uint64) error {
	if f.purgedIDs == nil {
		f.purgedIDs = map[uint64]bool{}
	}
	f.purgedIDs[id] = true
	return nil
}

func (f *qaWorkerRepo) ListIndexWork(_ context.Context, _ time.Time, _ int) ([]*mechops.KnowledgeEntry, error) {
	return f.work, nil
}

func (f *qaWorkerRepo) MarkIndexed(_ context.Context, id uint64, _ time.Time) error {
	for _, e := range f.work {
		if e.ID == id {
			e.IndexState = mechops.KnowledgeIndexIndexed
		}
	}
	return nil
}

func (f *qaWorkerRepo) MarkIndexFailed(_ context.Context, id uint64, msg string, attempts int, next time.Time) error {
	for _, e := range f.work {
		if e.ID == id {
			e.IndexState = mechops.KnowledgeIndexFailed
			e.IndexAttempts = attempts
			e.NextIndexAt = &next
			e.IndexError = msg
		}
	}
	return nil
}

// TestQAIndexFailureIsVisibleAndStillKeywordSearchable 验"索引失败不丢条目"。
func TestQAIndexFailureIsVisibleAndStillKeywordSearchable(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	entry := qaEntry("KB-202612-0001", "栏杆机不落杆", "车过不停", "限位开关失效")
	entry.ID = 1
	entry.IndexState = mechops.KnowledgeIndexPending
	entry.NextIndexAt = &now

	repo := &qaWorkerRepo{qaRepo: newQARepo(), work: []*mechops.KnowledgeEntry{entry}}
	repo.qaRepo.seed(entry)
	idx := &qaIndex{embedErr: errors.New("embedding: 503 unavailable")}
	svc := qaService(repo, idx)

	indexed, failed, _, err := svc.IndexKnowledgeOnce(ctx)
	if err != nil {
		t.Fatalf("IndexKnowledgeOnce: %v", err)
	}
	if indexed != 0 || failed != 1 {
		t.Fatalf("indexed=%d failed=%d, want 0/1", indexed, failed)
	}
	if entry.IndexAttempts != 1 {
		t.Fatalf("index_attempts = %d, want 1", entry.IndexAttempts)
	}
	if entry.IndexError == "" {
		t.Fatal("index_error 空：排障时看不到「这条为什么没进向量库」")
	}
	if entry.NextIndexAt == nil || !entry.NextIndexAt.After(time.Now()) {
		t.Fatalf("next_index_at 没有推到未来（退避没生效）：%v", entry.NextIndexAt)
	}

	// 关键：索引失败之后条目仍然能被关键词档检索到（failed 不按 index_state 过滤）。
	svcSearch := qaService(repo.qaRepo, nil)
	res, err := svcSearch.SearchKnowledge(ctx, qaScope(), KnowledgeSearchQuery{Q: "栏杆机 不落杆"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if res.Refusal.Refused || res.Answer == nil {
		t.Fatalf("索引失败的条目在关键词档检索不到了：reason=%q", res.Refusal.Reason)
	}
}

// ---------------------------------------------------------------------------
// L. 未装配 ⇒ 501（不返回空列表）
// ---------------------------------------------------------------------------

// TestQANotWiredIsA501NotAnEmptyList 验"装配缺陷不被当成运维还没开始用"。
func TestQANotWiredIsA501NotAnEmptyList(t *testing.T) {
	ctx := context.Background()
	svc := New(Options{Log: testLogger()}) // KnowledgeRepo 为 nil

	if _, err := svc.SearchKnowledge(ctx, qaScope(), KnowledgeSearchQuery{Q: "x"}); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("检索应报 not_wired，实得 %v", err)
	}
	if _, _, err := svc.ListKnowledge(ctx, qaScope(), KnowledgeQuery{}); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("列表应报 not_wired，实得 %v", err)
	}
	if _, err := svc.CreateKnowledge(ctx, qaScope(), &KnowledgeInput{Title: "x"}); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("建单应报 not_wired，实得 %v", err)
	}
	if _, err := svc.SuggestRootCauses(ctx, RootCauseKnowledgeQuery{Keyword: "x"}); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("根因端口应报 not_wired，实得 %v", err)
	}
	if _, _, _, err := svc.IndexKnowledgeOnce(ctx); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("索引 worker 应报 not_wired，实得 %v", err)
	}
}

// TestQAAnswerJSONShapeIsExtractiveOnly 钉住 answer 的线上形状。
//
// 裁决 R-1 要求 `answer.mode` 默认 `extractive`，且**不得存在生成式路径**：
// 因此 answer 里只能有 mode + sections（每段是 entry_code/anchor/heading/text），
// 不该出现 generated_text / model / prompt / tokens 这类只有生成式才有的字段。
func TestQAAnswerJSONShapeIsExtractiveOnly(t *testing.T) {
	ctx := context.Background()
	repo := newQARepo()
	e := repo.seed(qaEntry("KB-202612-0001", "栏杆机不落杆", "车过不停", "限位开关失效"))
	idx := &qaIndex{hits: []KnowledgeIndexHit{
		{EntryCode: e.EntryCode, Anchor: mechops.KnowledgeAnchorSymptom, Score: 0.95},
	}}
	svc := qaService(repo, idx)

	res, err := svc.SearchKnowledge(ctx, qaScope(), KnowledgeSearchQuery{Q: "栏杆机 不落杆"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var body struct {
		Answer map[string]json.RawMessage `json:"answer"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.Answer == nil {
		t.Fatal("未拒答时 answer 不该是 null")
	}
	allowed := map[string]bool{"mode": true, "sections": true}
	for k := range body.Answer {
		if !allowed[k] {
			t.Errorf("answer 里出现了非抽取式的字段 %q（裁决 R-1：本期不接 LLM，不留生成式骨架）", k)
		}
	}
	var mode string
	if err := json.Unmarshal(body.Answer["mode"], &mode); err != nil {
		t.Fatalf("answer.mode 解析失败：%v", err)
	}
	if mode != mechops.AnswerModeExtractive {
		t.Fatalf("answer.mode = %q, want %q", mode, mechops.AnswerModeExtractive)
	}
	// sections 的字段也只能是抽取式的四件套。
	var sections []map[string]json.RawMessage
	if err := json.Unmarshal(body.Answer["sections"], &sections); err != nil {
		t.Fatalf("answer.sections 解析失败：%v", err)
	}
	if len(sections) == 0 {
		t.Fatal("答案没有任何 section")
	}
	allowedSection := map[string]bool{"entry_code": true, "anchor": true, "heading": true, "text": true}
	for i, s := range sections {
		for k := range s {
			if !allowedSection[k] {
				t.Errorf("第 %d 个 section 出现意外字段 %q", i, k)
			}
		}
	}
}
