package mechops

// ---------------------------------------------------------------------------
// T-44 用例与状态机验证（写作侧）
//
// 三条最容易被做成"看起来对"的地方，各自一条断言：
//
//	① 状态机：6 条合法迁移 + 3 条非法组合。非法组合里 `archived → published`
//	   是**安全性质**：允许它等于给"归档再恢复"开一条免审核上线通道。
//	② 自审留痕：`approve` 且 created_by == 审核人 时 note 必填。不做这条，
//	   单管理员部署里的"审核"就只剩一个没人看的按钮。
//	③ 驳回不写库：`review_json` 不能回写候选标记（每次覆写），所以"审过但没
//	   通过"的唯一证据是审计 —— 用例必须原样返回、一行不改。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// fake repo（只实现本文件用到的部分；其余嵌接口，调用到会 nil panic）
// ---------------------------------------------------------------------------

type fakeKnowledgeRepo struct {
	KnowledgeRepo

	entries  map[string]*mechops.KnowledgeEntry
	next     int
	publish  int
	update   int
	archives int
	deletes  int
	// indexCalls 记录端口被调用的次数（"写路径永不碰 Qdrant"的断言靠它）。
	indexCalls int
}

func newFakeKnowledgeRepo() *fakeKnowledgeRepo {
	return &fakeKnowledgeRepo{entries: map[string]*mechops.KnowledgeEntry{}}
}

func (f *fakeKnowledgeRepo) put(e *mechops.KnowledgeEntry) *mechops.KnowledgeEntry {
	f.next++
	if e.EntryCode == "" {
		e.EntryCode = fmt.Sprintf("KB-202612-%04d", f.next)
	}
	if e.ID == 0 {
		e.ID = uint64(f.next)
	}
	if e.Status == "" {
		e.Status = mechops.KnowledgeStatusDraft
	}
	if e.IndexState == "" {
		e.IndexState = mechops.KnowledgeIndexPending
	}
	e.UpdatedAt = time.Now()
	f.entries[e.EntryCode] = e
	return e
}

func (f *fakeKnowledgeRepo) CreateEntryTx(_ context.Context, in KnowledgeCreate) (*mechops.KnowledgeEntry, error) {
	e := f.put(&mechops.KnowledgeEntry{
		Title: in.Title, Symptom: in.Symptom, Cause: in.Cause,
		FaultCode: in.FaultCode, FaultFamily: in.FaultFamily, ResourceType: in.ResourceType,
		ActionsJSON: in.ActionsJSON, ConditionsJSON: in.ConditionsJSON, TagsJSON: in.TagsJSON,
		CreatedBy: in.CreatedBy, CreatedByName: in.CreatedByName,
		SourceOrderID: in.SourceOrderID, Status: mechops.KnowledgeStatusDraft,
	})
	if in.Published {
		by := in.ReviewedBy
		e.Status = mechops.KnowledgeStatusPublished
		e.ReviewedBy = &by
		e.ReviewedByName = in.ReviewedByName
		e.ReviewedAt = ptrTime(time.Now())
		e.PublishedAt = ptrTime(time.Now())
		e.SelfReviewed = in.SelfReviewed
		e.Version = 1
	}
	return e, nil
}

func (f *fakeKnowledgeRepo) GetEntryByCode(_ context.Context, code string) (*mechops.KnowledgeEntry, error) {
	e, ok := f.entries[code]
	if !ok {
		return nil, fmt.Errorf("%w: knowledge entry", errs.ErrNotFound)
	}
	return e, nil
}

func (f *fakeKnowledgeRepo) ListEntries(_ context.Context, _ KnowledgeQuery) ([]*mechops.KnowledgeEntry, int64, error) {
	out := make([]*mechops.KnowledgeEntry, 0, len(f.entries))
	for _, e := range f.entries {
		out = append(out, e)
	}
	return out, int64(len(out)), nil
}

func (f *fakeKnowledgeRepo) UpdateEntryTx(_ context.Context, code string, p KnowledgePatch) (*mechops.KnowledgeEntry, error) {
	e, err := f.GetEntryByCode(context.Background(), code)
	if err != nil {
		return nil, err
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
		e.ReviewedAt = nil
		e.PublishedAt = nil
		e.SelfReviewed = false
	}
	e.IndexState = mechops.KnowledgeIndexPending
	return e, nil
}

func (f *fakeKnowledgeRepo) PublishEntryTx(_ context.Context, code string, in KnowledgePublish) (*mechops.KnowledgeEntry, error) {
	e, err := f.GetEntryByCode(context.Background(), code)
	if err != nil {
		return nil, err
	}
	f.publish++
	by := in.ReviewedBy
	e.Status = mechops.KnowledgeStatusPublished
	e.ReviewedBy = &by
	e.ReviewedByName = in.ReviewedByName
	e.ReviewedAt = ptrTime(time.Now())
	e.PublishedAt = ptrTime(time.Now())
	e.SelfReviewed = in.SelfReviewed
	e.Version++
	e.IndexState = mechops.KnowledgeIndexPending
	return e, nil
}

func (f *fakeKnowledgeRepo) ArchiveEntryTx(_ context.Context, code string, in KnowledgeArchive) (*mechops.KnowledgeEntry, error) {
	e, err := f.GetEntryByCode(context.Background(), code)
	if err != nil {
		return nil, err
	}
	f.archives++
	e.Status = mechops.KnowledgeStatusArchived
	e.ArchiveReason = in.ArchiveReason
	e.ArchivedAt = ptrTime(time.Now())
	return e, nil
}

func (f *fakeKnowledgeRepo) RestoreEntryTx(_ context.Context, code string) (*mechops.KnowledgeEntry, error) {
	e, err := f.GetEntryByCode(context.Background(), code)
	if err != nil {
		return nil, err
	}
	e.Status = mechops.KnowledgeStatusDraft
	e.ArchiveReason = ""
	return e, nil
}

func (f *fakeKnowledgeRepo) SoftDeleteEntry(_ context.Context, code string) error {
	if _, err := f.GetEntryByCode(context.Background(), code); err != nil {
		return err
	}
	f.deletes++
	delete(f.entries, code)
	return nil
}

func (f *fakeKnowledgeRepo) MarkIndexPending(_ context.Context, code string) (*mechops.KnowledgeEntry, error) {
	e, err := f.GetEntryByCode(context.Background(), code)
	if err != nil {
		return nil, err
	}
	e.IndexState = mechops.KnowledgeIndexPending
	return e, nil
}

func (f *fakeKnowledgeRepo) SearchPublishedKeyword(_ context.Context, terms []string, q KnowledgeQuery, limit int) ([]*mechops.KnowledgeEntry, error) {
	out := []*mechops.KnowledgeEntry{}
	for _, e := range f.entries {
		if e.Status != mechops.KnowledgeStatusPublished {
			continue
		}
		hit := len(terms) == 0
		for _, term := range terms {
			if strings.Contains(e.Title+e.Symptom+e.Cause, term) {
				hit = true
				break
			}
		}
		if hit {
			out = append(out, e)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeKnowledgeRepo) GetPublishedByCodes(_ context.Context, codes []string) ([]*mechops.KnowledgeEntry, error) {
	out := []*mechops.KnowledgeEntry{}
	for _, code := range codes {
		if e, ok := f.entries[code]; ok && e.Status == mechops.KnowledgeStatusPublished {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *fakeKnowledgeRepo) CountUnindexedPublished(_ context.Context) (int64, error) {
	var n int64
	for _, e := range f.entries {
		if e.Status == mechops.KnowledgeStatusPublished && e.IndexState != mechops.KnowledgeIndexIndexed {
			n++
		}
	}
	return n, nil
}

func (f *fakeKnowledgeRepo) IncHitCount(_ context.Context, code string) (int, error) {
	e, err := f.GetEntryByCode(context.Background(), code)
	if err != nil {
		return 0, err
	}
	e.HitCount++
	return e.HitCount, nil
}

// ptrInt 取一个 int 的指针（候选序号要的可选值形状）。
func ptrInt(v int) *int { return &v }

// knowledgeDetailedError 是"这个错误要在 409 body 里带 details"的契约
// （server 包有一份同形的，但 biz 不能 import server）。
type knowledgeDetailedError interface{ ErrorDetail() any }

// newKnowledgeService 建一个只装了知识端口的服务（其它端口 nil 不影响写侧）。
func newKnowledgeService(repo KnowledgeRepo) *Service {
	return New(Options{KnowledgeRepo: repo, Log: testLogger()})
}

// ---------------------------------------------------------------------------
// ① 状态机矩阵
// ---------------------------------------------------------------------------

// TestKnowledgeStatusTransitionMatrix 是 3×3 全矩阵。
//
// 逐格断言而不是只测合法的几条：非法格才是重点（`archived → published` 一旦
// 被"顺手放开"，审核就绕过去了，而所有别的用例仍然绿）。
func TestKnowledgeStatusTransitionMatrix(t *testing.T) {
	draft := mechops.KnowledgeStatusDraft
	published := mechops.KnowledgeStatusPublished
	archived := mechops.KnowledgeStatusArchived

	cases := []struct {
		from, to string
		ok       bool
		why      string
	}{
		{draft, draft, true, "编辑草稿 / 发布被拒（原地）"},
		{draft, published, true, "发布通过"},
		{draft, archived, false, "没上线过的东西谈不上下架（先删掉重来）"},
		{published, draft, true, "正文变更 ⇒ 隐式下架"},
		{published, published, true, "只改元数据（原地）"},
		{published, archived, true, "归档"},
		{archived, draft, true, "恢复（只回 draft）"},
		{archived, published, false, "归档再恢复 = 免审核上线通道"},
		{archived, archived, false, "重复归档没有新信息"},
	}
	if len(cases) != 9 {
		t.Fatalf("矩阵应有 9 格（3×3），实际 %d", len(cases))
	}
	for _, c := range cases {
		if got := CanTransitionPlaceholder(c.from, c.to); got != c.ok {
			t.Fatalf("CanTransition(%s → %s) = %v, want %v（%s）",
				c.from, c.to, got, c.ok, c.why)
		}
	}
	// 闭集外的值一律 false（不 fail-open）。
	for _, bad := range []string{"", "deleted", "Draft", "published "} {
		if CanTransitionPlaceholder(bad, published) || CanTransitionPlaceholder(draft, bad) {
			t.Fatalf("闭集外的状态 %q 被当成了合法迁移", bad)
		}
	}
}

// CanTransitionPlaceholder 只是为了让本文件不直接依赖函数名（模型层改名时
// 只有这一处要跟着改）。
func CanTransitionPlaceholder(from, to string) bool { return mechops.CanTransition(from, to) }

// TestKnowledgeIndexBackoffSequence 钉住退避表。
//
// **不设上限次数**是刻意的：一次长时间不可用之后，运维修好 Qdrant，条目会在
// 6 小时内自动补上，不需要人工重发全部条目。
func TestKnowledgeIndexBackoffSequence(t *testing.T) {
	want := []time.Duration{
		30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour, 6 * time.Hour,
	}
	for i, w := range want {
		if got := mechops.IndexBackoff(i + 1); got != w {
			t.Fatalf("IndexBackoff(%d) = %v, want %v", i+1, got, w)
		}
	}
	// 超过表长恒 6h（不设上限）。
	for _, n := range []int{6, 7, 50, 1000} {
		if got := mechops.IndexBackoff(n); got != 6*time.Hour {
			t.Fatalf("IndexBackoff(%d) = %v, want 6h（不设上限次数）", n, got)
		}
	}
	// 0 / 负数按 1 处理（手改库的兜底，退到最短档最安全）。
	if got := mechops.IndexBackoff(0); got != 30*time.Second {
		t.Fatalf("IndexBackoff(0) = %v, want 30s", got)
	}
}

// TestKnowledgeContentFieldsAreTheSameSet 钉住正文集合。
//
// 这份集合决定"改哪个字段要退回 draft"。漏一个（比如 fault_code）会造成
// "改了检索命中面却仍算审过"的静默缺陷。
func TestKnowledgeContentFieldsAreTheSameSet(t *testing.T) {
	for _, name := range []string{"title", "symptom", "cause", "actions", "conditions", "fault_code"} {
		if !mechops.IsContentField(name) {
			t.Fatalf("%q 应该是正文级字段（改它要退回 draft）", name)
		}
	}
	for _, name := range []string{"resource_type", "fault_family", "tags", "", "status"} {
		if mechops.IsContentField(name) {
			t.Fatalf("%q 不是正文级字段（它只改变「能不能被检索到」，不改变「怎么修」）", name)
		}
	}
	if n := len(mechops.AllContentFields()); n != 6 {
		t.Fatalf("正文级字段数 = %d, want 6", n)
	}
}

// ---------------------------------------------------------------------------
// ② 自审留痕（裁决 R-2）
// ---------------------------------------------------------------------------

// TestSelfReviewRequiresNote 是 R-2 的核心断言。
//
// `knowledge:write` 只给 A（键面冻结 45），所以单管理员部署里"自己建、自己发"
// 是常态。**不做硬性四眼原则**（那会让发布功能直接不可用），改为强制留一句
// 审核意见 —— "为什么可以发布"是审计唯一能看到的判断依据。
func TestSelfReviewRequiresNote(t *testing.T) {
	repo := newFakeKnowledgeRepo()
	s := newKnowledgeService(repo)
	ctx := context.Background()
	// 调用者就是创建者（user 7）。
	sc := Scope{UserID: 7, UserName: "李管理员"}

	e := repo.put(&mechops.KnowledgeEntry{
		Title: "自审的条目", Symptom: "s", Cause: "c",
		ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]",
		CreatedBy: 7, CreatedByName: "李管理员",
	})
	if _, err := s.PublishKnowledge(ctx, sc, e.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove,
	}); err == nil {
		t.Fatal("自审且没写 note 竟然发布成功：留痕变成了一句空话")
	} else if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want errs.ErrInvalid（400）", err)
	}

	view, err := s.PublishKnowledge(ctx, sc, e.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove, Note: "现场已验证三次，处置步骤可复用",
	})
	if err != nil {
		t.Fatalf("带 note 的自审发布失败：%v", err)
	}
	if !view.SelfReviewed {
		t.Fatal("自审发布后 self_reviewed = false：库里的留痕标记没打上")
	}
	if view.Version != 1 {
		t.Fatalf("version = %d, want 1（发布次数）", view.Version)
	}

	// 另一个人审同一批：不需要 note，也不该留 self_reviewed 标记。
	other := repo.put(&mechops.KnowledgeEntry{
		Title: "别人提的", Symptom: "s", Cause: "c",
		ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]", CreatedBy: 42,
	})
	view2, err := s.PublishKnowledge(ctx, sc, other.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove,
	})
	if err != nil {
		t.Fatalf("审核他人的条目不该要求 note：%v", err)
	}
	if view2.SelfReviewed {
		t.Fatal("审核他人条目却打了 self_reviewed 标记")
	}
}

// TestPublishRejectKeepsRowAndDoesNotWrite 钉住"驳回只留审计"。
//
// 用例层必须**一行不改**地返回：`review_json` 不能回写候选标记（那里每次
// 覆写），所以"审过但没通过"的证据只在 handler 写的审计行里。如果这里偷偷
// 把 status 改成什么，就会出现一个没人定义过的第四种状态。
func TestPublishRejectKeepsRowAndDoesNotWrite(t *testing.T) {
	repo := newFakeKnowledgeRepo()
	s := newKnowledgeService(repo)
	ctx := context.Background()
	sc := Scope{UserID: 1, UserName: "李管理员"}
	e := repo.put(&mechops.KnowledgeEntry{
		Title: "会被驳回", Symptom: "s", Cause: "c",
		ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]", CreatedBy: 42,
	})
	// 缺理由 → 400。
	if _, err := s.PublishKnowledge(ctx, sc, e.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionReject,
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("驳回无理由 err = %v, want ErrInvalid", err)
	}
	view, err := s.PublishKnowledge(ctx, sc, e.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionReject, Note: "正文太笼统，补充限位开关型号后再提",
	})
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if view.Status != mechops.KnowledgeStatusDraft {
		t.Fatalf("驳回后 status = %q, want draft（驳回不改状态）", view.Status)
	}
	if repo.publish != 0 {
		t.Fatalf("驳回触发了 %d 次发布写库，want 0", repo.publish)
	}
}

// TestPublishNotDraftGivesActions 是 409 的 details 契约（R-C-3：报错给下一步）。
func TestPublishNotDraftGivesActions(t *testing.T) {
	repo := newFakeKnowledgeRepo()
	s := newKnowledgeService(repo)
	ctx := context.Background()
	sc := Scope{UserID: 1}
	e := repo.put(&mechops.KnowledgeEntry{
		Title: "已发布的", Symptom: "s", Cause: "c",
		ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]",
		CreatedBy: 1, Status: mechops.KnowledgeStatusPublished,
	})
	_, err := s.PublishKnowledge(ctx, sc, e.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove, Note: "再发一次",
	})
	if err == nil {
		t.Fatal("对已发布条目发布竟然成功")
	}
	if !errors.Is(err, ErrKnowledgeNotDraft) {
		t.Fatalf("err = %v, want ErrKnowledgeNotDraft", err)
	}
	var detailed knowledgeDetailedError
	if !errors.As(err, &detailed) {
		t.Fatal("409 没有 ErrorDetail：前端拿不到 status 与 actions")
	}
	details, ok := detailed.ErrorDetail().(map[string]any)
	if !ok {
		t.Fatalf("details 类型 = %T", detailed.ErrorDetail())
	}
	if details["status"] != mechops.KnowledgeStatusPublished {
		t.Fatalf("details.status = %v, want published", details["status"])
	}
	actions, _ := details["actions"].([]KnowledgeAction)
	if len(actions) == 0 {
		t.Fatal("details.actions 为空：报错没有给下一步")
	}
}

// TestDeletePublishedGivesArchiveAction 钉住"已发布不能直接删，要给 archive"。
func TestDeletePublishedGivesArchiveAction(t *testing.T) {
	repo := newFakeKnowledgeRepo()
	s := newKnowledgeService(repo)
	ctx := context.Background()
	e := repo.put(&mechops.KnowledgeEntry{
		Title: "已发布", Symptom: "s", Cause: "c",
		ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]",
		Status: mechops.KnowledgeStatusPublished, CreatedBy: 1,
	})
	err := s.DeleteKnowledge(ctx, Scope{UserID: 1}, e.EntryCode)
	if !errors.Is(err, ErrKnowledgePublished) {
		t.Fatalf("err = %v, want ErrKnowledgePublished", err)
	}
	var detailed knowledgeDetailedError
	if !errors.As(err, &detailed) {
		t.Fatal("409 没有 ErrorDetail")
	}
	details := detailed.ErrorDetail().(map[string]any)
	actions := details["actions"].([]KnowledgeAction)
	if len(actions) != 1 || actions[0].Action != "archive" {
		t.Fatalf("details.actions = %+v, want 一个 archive 动作", actions)
	}
	if !strings.HasSuffix(actions[0].Path, "/archive") {
		t.Fatalf("archive 动作的 path = %q", actions[0].Path)
	}
	if repo.deletes != 0 {
		t.Fatal("已发布条目被删了：那是不可逆的动作")
	}
}

// TestArchiveRequiresReason 钉住"下架必须写理由"。
func TestArchiveRequiresReason(t *testing.T) {
	repo := newFakeKnowledgeRepo()
	s := newKnowledgeService(repo)
	ctx := context.Background()
	e := repo.put(&mechops.KnowledgeEntry{
		Title: "已发布", Symptom: "s", Cause: "c",
		ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]",
		Status: mechops.KnowledgeStatusPublished, CreatedBy: 1,
	})
	if _, err := s.ArchiveKnowledge(ctx, Scope{UserID: 1}, e.EntryCode, &ArchiveInput{Reason: "错"}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("理由太短 err = %v, want ErrInvalid", err)
	}
	view, err := s.ArchiveKnowledge(ctx, Scope{UserID: 1}, e.EntryCode, &ArchiveInput{
		Reason: "限位开关型号已停产，本条处置步骤不再适用",
	})
	if err != nil {
		t.Fatalf("archive: %v", err)
	}
	if view.Status != mechops.KnowledgeStatusArchived {
		t.Fatalf("归档后 status = %q", view.Status)
	}
	// 草稿不能归档（NotPublishedError）。
	draft := repo.put(&mechops.KnowledgeEntry{
		Title: "草稿", Symptom: "s", Cause: "c",
		ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]", CreatedBy: 1,
	})
	if _, err := s.ArchiveKnowledge(ctx, Scope{UserID: 1}, draft.EntryCode, &ArchiveInput{
		Reason: "随便一个够长的理由",
	}); !errors.Is(err, ErrKnowledgeNotPublished) {
		t.Fatalf("归档草稿 err = %v, want ErrKnowledgeNotPublished", err)
	}
}

// TestUpdateContentOnPublishedResetsReview 是"改正文 ⇒ 退回 draft"的用例侧形状。
//
// 响应必须**说清楚**（requires_review / review_reset），否则前端会把"保存成功
// 但状态变了"渲染成失败。
func TestUpdateContentOnPublishedResetsReview(t *testing.T) {
	repo := newFakeKnowledgeRepo()
	s := newKnowledgeService(repo)
	ctx := context.Background()
	sc := Scope{UserID: 1}
	e := repo.put(&mechops.KnowledgeEntry{
		Title: "已发布", Symptom: "s", Cause: "c",
		ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]",
		Status: mechops.KnowledgeStatusPublished, CreatedBy: 1, Version: 2,
	})
	newCause := "换了一个原因判断"
	view, err := s.UpdateKnowledge(ctx, sc, e.EntryCode, &KnowledgePatchInput{Cause: &newCause})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if view.Status != mechops.KnowledgeStatusDraft {
		t.Fatalf("改正文后 status = %q, want draft", view.Status)
	}
	if !view.RequiresReview || !view.ReviewReset {
		t.Fatalf("响应没标 requires_review/review_reset：前端会以为保存失败（%+v）", view)
	}
	if view.ReviewedBy != nil {
		t.Fatal("改正文后审核证据还在")
	}

	// 只改元数据：仍是 published 且不标 reset。
	e2 := repo.put(&mechops.KnowledgeEntry{
		Title: "已发布 2", Symptom: "s", Cause: "c",
		ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]",
		Status: mechops.KnowledgeStatusPublished, CreatedBy: 1,
	})
	// 用 fault_family 而不是 resource_type：后者要打设备类型目录（Types 端口），
	// 本用例只关心"元数据变更不退回 draft"，不该为了它装一个目录 fake。
	family := FaultFamilyUnreachable
	view2, err := s.UpdateKnowledge(ctx, sc, e2.EntryCode, &KnowledgePatchInput{FaultFamily: &family})
	if err != nil {
		t.Fatalf("update metadata: %v", err)
	}
	if view2.Status != mechops.KnowledgeStatusPublished || view2.ReviewReset {
		t.Fatalf("只改元数据却退回了 draft（%+v）", view2)
	}
}

// TestUpdateArchivedContentAsksForRestore 钉住"归档的条目改正文 → 409 + restore"。
func TestUpdateArchivedContentAsksForRestore(t *testing.T) {
	repo := newFakeKnowledgeRepo()
	s := newKnowledgeService(repo)
	ctx := context.Background()
	e := repo.put(&mechops.KnowledgeEntry{
		Title: "已归档", Symptom: "s", Cause: "c",
		ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]",
		Status: mechops.KnowledgeStatusArchived, CreatedBy: 1,
	})
	cause := "偷偷改正文"
	_, err := s.UpdateKnowledge(ctx, Scope{UserID: 1}, e.EntryCode, &KnowledgePatchInput{Cause: &cause})
	if !errors.Is(err, ErrKnowledgeNotDraft) {
		t.Fatalf("err = %v, want ErrKnowledgeNotDraft", err)
	}
	var detailed knowledgeDetailedError
	if !errors.As(err, &detailed) {
		t.Fatal("409 没有 ErrorDetail")
	}
	actions := detailed.ErrorDetail().(map[string]any)["actions"].([]KnowledgeAction)
	if len(actions) != 1 || actions[0].Action != "restore" {
		t.Fatalf("details.actions = %+v, want 一个 restore 动作", actions)
	}
}

// TestCreateValidatesBody 钉住四段正文的必填与上限。
func TestCreateValidatesBody(t *testing.T) {
	s := newKnowledgeService(newFakeKnowledgeRepo())
	ctx := context.Background()
	sc := Scope{UserID: 1}
	cases := []struct {
		name string
		in   KnowledgeInput
	}{
		{"空标题", KnowledgeInput{Symptom: "s", Cause: "c", Actions: []string{"a"}}},
		{"空症状", KnowledgeInput{Title: "t", Cause: "c", Actions: []string{"a"}}},
		{"空原因", KnowledgeInput{Title: "t", Symptom: "s", Actions: []string{"a"}}},
		{"零步骤", KnowledgeInput{Title: "t", Symptom: "s", Cause: "c"}},
		{"步骤为空串", KnowledgeInput{Title: "t", Symptom: "s", Cause: "c", Actions: []string{" "}}},
	}
	for _, c := range cases {
		if _, err := s.CreateKnowledge(ctx, sc, &c.in); !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("%s: err = %v, want ErrInvalid", c.name, err)
		}
	}
	// 标题过长（257 runes）。
	long := strings.Repeat("一", mechops.KnowledgeTitleMax+1)
	if _, err := s.CreateKnowledge(ctx, sc, &KnowledgeInput{
		Title: long, Symptom: "s", Cause: "c", Actions: []string{"a"},
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("超长标题 err = %v, want ErrInvalid", err)
	}
}

// TestCreateRejectOnCreateIsInvalid 钉住"新建时不能驳回"。
//
// "建一条然后驳回它"没有语义，而允许它会让审计里出现一条
// knowledge_publish(decision=reject) 却找不到对应条目的记录。
func TestCreateRejectOnCreateIsInvalid(t *testing.T) {
	s := newKnowledgeService(newFakeKnowledgeRepo())
	_, err := s.CreateKnowledge(context.Background(), Scope{UserID: 1}, &KnowledgeInput{
		Title: "t", Symptom: "s", Cause: "c", Actions: []string{"a"},
		Review: &KnowledgeReviewInput{Decision: KnowledgeDecisionReject, Note: "不要这条"},
	})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
}

// TestParseReviewKnowledgeCandidatesSkipsBroken 钉住解析的容错边界。
func TestParseReviewKnowledgeCandidatesSkipsBroken(t *testing.T) {
	if got := ParseReviewKnowledgeCandidates(""); got != nil {
		t.Fatalf("空 JSON 应返回 nil, got %v", got)
	}
	if got := ParseReviewKnowledgeCandidates("{not json"); got != nil {
		t.Fatalf("坏 JSON 应返回 nil（一条坏单不该让整个队列打不开），got %v", got)
	}
	items := ParseReviewKnowledgeCandidates(`{"knowledge_candidates":[` +
		`{"title":"保留","body":"b","tags":["t"],"submitted_by":9,"submitted_at":"2026-12-01T00:00:00Z"},` +
		`{"title":"   ","body":"空标题跳过"},` +
		`{"title":"第二条保留","body":"b2"}]}`)
	if len(items) != 2 {
		t.Fatalf("解析出 %d 条, want 2（空标题的被跳过）", len(items))
	}
	if items[0].Index != 0 || items[1].Index != 2 {
		t.Fatalf("index = %d/%d, want 0/2（index 是**原始位置**，采纳时按它定位）",
			items[0].Index, items[1].Index)
	}
	if items[0].SubmittedBy != 9 {
		t.Fatalf("submitted_by = %d, want 9", items[0].SubmittedBy)
	}
}

// TestListKnowledgeRejectsUnknownStatus 钉住"闭集自助校验"。
//
// 静默当"不过滤"会让一个拼错的 status 变成"给你看全部条目" —— 那是最容易被
// 忽略的一种越权（调用方以为自己看的是草稿箱）。
func TestListKnowledgeRejectsUnknownStatus(t *testing.T) {
	s := newKnowledgeService(newFakeKnowledgeRepo())
	if _, _, err := s.ListKnowledge(context.Background(), Scope{UserID: 1},
		KnowledgeQuery{Status: "publshed"}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
	if _, _, err := s.ListKnowledge(context.Background(), Scope{UserID: 1},
		KnowledgeQuery{Status: mechops.KnowledgeStatusDraft}); err != nil {
		t.Fatalf("合法 status 失败：%v", err)
	}
}

// TestKnowledgeNotWired 钉住 501 而不是空列表。
func TestKnowledgeNotWired(t *testing.T) {
	s := New(Options{Log: testLogger()})
	if _, _, err := s.ListKnowledge(context.Background(), Scope{UserID: 1}, KnowledgeQuery{}); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("err = %v, want ErrNotWiredYet（501，不是空列表）", err)
	}
}

// ---------------------------------------------------------------------------
// ③ 候选采纳：self_reviewed 必须按**最终的** created_by 算
// ---------------------------------------------------------------------------

// knowledgeOrders 只实现 GetOrder（候选采纳要查来源工单）。
type knowledgeOrders struct {
	OrderRepo
	orders map[uint64]*mechops.WorkOrder
}

func (o *knowledgeOrders) GetOrder(_ context.Context, id uint64) (*mechops.WorkOrder, error) {
	order, ok := o.orders[id]
	if !ok {
		return nil, fmt.Errorf("%w: work order", errs.ErrNotFound)
	}
	return order, nil
}

// TestCreateFromCandidateRecomputesSelfReviewAfterSubmitterOverride 钉住一处
// 顺序陷阱：投稿人来自 review_json.submitted_by，**不是当前调用者**。
//
// 先按"创建人 = 当前调用者"打上 self_reviewed 再覆盖 created_by，会留下
// `self_reviewed=true` 而 `created_by != reviewed_by` 的行 —— 那条知识看起来是
// "自己审的"，实际是别人提的（审计读起来就是错的），而且它会顺带要求一句
// 本来不需要的审核意见。
func TestCreateFromCandidateRecomputesSelfReviewAfterSubmitterOverride(t *testing.T) {
	repo := newFakeKnowledgeRepo()
	reviewedAt := time.Now().Add(-time.Hour)
	orders := &knowledgeOrders{orders: map[uint64]*mechops.WorkOrder{
		501: {
			ID: 501, OrderNo: "MO-501", Title: "栏杆机不落杆", Status: "closed", Dom: "dom:G3",
			ReviewedAt: &reviewedAt,
			ReviewJSON: `{"knowledge_candidates":[{"title":"栏杆机限位开关失效",` +
				`"body":"断电复位后更换限位开关","tags":["栏杆机"],"submitted_by":4242,` +
				`"submitted_at":"2026-12-01T10:00:00Z"}]}`,
		},
	}}
	s := New(Options{KnowledgeRepo: repo, Orders: orders, Log: testLogger()})
	ctx := context.Background()
	// 审核人是 user 7；候选的投稿人是 4242 —— 两者不同，所以**不是**自审。
	// Domains 要给上：来源工单仍是有中心的，跨中心采纳属于越权读（requireDomain）。
	sc := Scope{UserID: 7, UserName: "李管理员", Domains: []string{"dom:G3"}}

	view, err := s.CreateKnowledge(ctx, sc, &KnowledgeInput{
		// 候选只带 title/body/tags（body 落 symptom），cause 由采纳人补
		// —— 没有原因的条目在根因候选里只会占位。
		Cause:   "栏杆机限位开关失效",
		Actions: []string{"断电复位", "更换限位开关"},
		Source:  &KnowledgeSourceRef{OrderID: 501, CandidateIndex: ptrInt(0)},
		// 不是自审，所以不需要 note（设计 §4.1 只对 created_by == sc.UserID 要求）。
		Review: &KnowledgeReviewInput{Decision: KnowledgeDecisionApprove},
	})
	if err != nil {
		t.Fatalf("采纳候选失败（不是自审，不该要求 note）：%v", err)
	}
	if view.Status != mechops.KnowledgeStatusPublished {
		t.Fatalf("status = %q, want published", view.Status)
	}
	if view.CreatedBy != 4242 {
		t.Fatalf("created_by = %d, want 4242（投稿人来自 review_json.submitted_by）", view.CreatedBy)
	}
	if view.SelfReviewed {
		t.Fatal("别人提、自己批却标了 self_reviewed：投稿人覆盖之后没有重算自审标记")
	}

	// 反向对照：投稿人恰好就是审核人（自己采纳自己的稿）⇒ 仍是自审，note 必填。
	repo2 := newFakeKnowledgeRepo()
	orders2 := &knowledgeOrders{orders: map[uint64]*mechops.WorkOrder{
		502: {
			ID: 502, OrderNo: "MO-502", Title: "自己提的", Status: "closed", Dom: "dom:G3",
			ReviewedAt: &reviewedAt,
			ReviewJSON: `{"knowledge_candidates":[{"title":"自己提的候选","body":"正文",` +
				`"submitted_by":7,"submitted_at":"2026-12-01T10:00:00Z"}]}`,
		},
	}}
	s2 := New(Options{KnowledgeRepo: repo2, Orders: orders2, Log: testLogger()})
	if _, err := s2.CreateKnowledge(ctx, sc, &KnowledgeInput{
		Cause:   "限位开关失效",
		Actions: []string{"断电复位"},
		Source:  &KnowledgeSourceRef{OrderID: 502, CandidateIndex: ptrInt(0)},
		Review:  &KnowledgeReviewInput{Decision: KnowledgeDecisionApprove},
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("自己提、自己批且没写 note 竟然成功（err=%v）：这条仍是自审", err)
	}
}

// TestSelfReviewNoteMinimumLengthIsFiveRunes 锁住 D2 的口径（设计 §4.1）。
//
// 只判"非空"会让 KnowledgeMinNoteLen 这个常量白定义，并且出现"驳回要 5 字、
// 发布只要 1 字"的不一致 —— 而 note 是单管理员部署里唯一留给审计的判断依据。
func TestSelfReviewNoteMinimumLengthIsFiveRunes(t *testing.T) {
	repo := newFakeKnowledgeRepo()
	s := newKnowledgeService(repo)
	ctx := context.Background()
	sc := Scope{UserID: 7, UserName: "李管理员"}
	e := repo.put(&mechops.KnowledgeEntry{
		Title: "自审", Symptom: "s", Cause: "c",
		ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]", CreatedBy: 7,
	})
	// 4 字（「已看过」是 3 字）都不够：按 rune 数，不是按 byte 数。
	for _, note := range []string{"", "ok", "行", "嗯", "已看过", "现场看"} {
		if _, err := s.PublishKnowledge(ctx, sc, e.EntryCode, &KnowledgeReviewInput{
			Decision: KnowledgeDecisionApprove, Note: note,
		}); !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("自审 note=%q（%d 字）竟然通过（err=%v），want ErrInvalid",
				note, len([]rune(note)), err)
		}
	}
	// 恰好 5 字可以通过 —— 边界必须能过，否则"≤5 字全拒"会假绿。
	if _, err := s.PublishKnowledge(ctx, sc, e.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove, Note: "现场核对过",
	}); err != nil {
		t.Fatalf("恰好 %d 字的自审 note 被拒：%v", mechops.KnowledgeMinNoteLen, err)
	}
}
