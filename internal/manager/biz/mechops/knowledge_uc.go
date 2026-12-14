package mechops

// ---------------------------------------------------------------------------
// T-44 知识条目的用例与状态机 + T-45 检索编排（FR-601 / FR-602）
//
// 一个文件两个区块，因为它们是**同一个领域对象**的两面：
//
//	§一..§四  写侧（建 / 改 / 发布 / 归档 / 恢复 / 删 / 列表 / 审核队列）
//	§五..§七  读侧（检索 / 拒答 / 引用 / 根因端口）
//
// 六条纪律：
//
//  1. **事务只在 store 层**。本文件不 import gorm，也看不见 Transaction；
//     一个用例对应 store 的一个复合方法（AGENTS.md + .go-arch-lint.yml）。
//  2. **闭集要能自助校验**：每个枚举配 AllXxxs() + IsXxx(v)，handler 用 Is 挡成
//     400，**不静默当"不过滤"**（一个拼错的 status 变成"给你看全部条目"是
//     最容易被忽略的越权形状）。
//  3. **审核人只有 A**（`knowledge:write` 只出现在 RoleAdmin 的 nil 行里，键面
//     冻结 45）。于是"发布需审核"在单管理员部署里靠**自审留痕**落地：note 必填
//     + self_reviewed=1 + 审计带该标记（裁决 R-2）。**不做硬性四眼原则** ——
//     那会让单 A 部署的发布功能直接不可用。
//  4. **答案形态是抽取式**（裁决 R-1）：答案 = 可点击的原文段落 + 引用。
//     本期**不接 LLM**，也不为生成式留未使用的适配器骨架（留了就是死代码）。
//  5. **无证据拒答的判据是纯函数**（DecideRefusal），可表驱动测。`refused ⇒
//     answer == nil` 由 BuildAnswer 一处保证。
//  6. **引用与答案段落同源**（同一个 hits 切片派生），所以"引用准确率"在结构上
//     等于 100% —— 它不需要靠评测去逼近。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// §一、错误：专属哨兵 + 带 details 的结构
//
// ⚠️ 顺序陷阱：server 的 mapError 是顺序 switch，新 code 必须排在它 wrap 的
// 通用哨兵（errs.ErrConflict / errs.ErrInvalid）**之前**，否则前端永远只看到
// mechops.conflict，拿不到 details 里的下一步动作（T-21/T-29 各踩过一次）。
// ---------------------------------------------------------------------------

var (
	// ErrKnowledgeNotDraft 状态不是 draft（发布 / 重建索引时）。
	ErrKnowledgeNotDraft = errors.New("mechops.knowledge_not_draft")
	// ErrKnowledgeNotPublished 状态不是 published（归档时）。
	ErrKnowledgeNotPublished = errors.New("mechops.knowledge_not_published")
	// ErrKnowledgePublished 已发布条目不能直接删（要给 archive 动作）。
	ErrKnowledgePublished = errors.New("mechops.knowledge_published")
	// ErrKnowledgeOrderTaken 同一工单已有知识（details 给既有 entry_code）。
	ErrKnowledgeOrderTaken = errors.New("mechops.knowledge_order_taken")
	// ErrKnowledgeSourceNotReviewed 来源工单还没复盘。
	ErrKnowledgeSourceNotReviewed = errors.New("mechops.knowledge_source_not_reviewed")
	// ErrKnowledgeCandidateStale 复盘被修订过，候选 title 已变。
	ErrKnowledgeCandidateStale = errors.New("mechops.knowledge_candidate_stale")
)

// KnowledgeAction 是 409 details 里的"下一步做什么"。
//
// R-C-3 的既有裁定：报错必须给下一步。没有它，前端只能显示一句"操作非法"，
// 而人能做的动作（归档 / 恢复 / 去审核）都藏在文档里。
type KnowledgeAction struct {
	Action string `json:"action"`
	Method string `json:"method"`
	Path   string `json:"path"`
	Hint   string `json:"hint,omitempty"`
}

// knowledgeAction 构造一个动作项（路径统一走 /v1/mechops 前缀）。
func knowledgeAction(action, method, code, hint string) KnowledgeAction {
	return KnowledgeAction{
		Action: action,
		Method: method,
		Path:   "/v1/mechops/knowledge/entries/" + code + "/" + action,
		Hint:   hint,
	}
}

// NotDraftError 是"当前状态不允许这个动作"的 409。
//
// details 里带 `status`（现在是什么状态）与 `actions`（能做什么）：只说
// "not draft" 会让人去猜是 archived 还是 published，而这两个的下一步完全不同
// （archived→restore，published→已经是发布态）。
type NotDraftError struct {
	EntryCode string
	Status    string
	Actions   []KnowledgeAction
}

func (e *NotDraftError) Error() string {
	return fmt.Sprintf("%s: 知识条目 %s 当前状态是 %q，只能对 draft 执行该动作。可做的动作：%s",
		ErrKnowledgeNotDraft.Error(), e.EntryCode, e.Status, describeKnowledgeActions(e.Actions))
}

// Is 同时命中专属哨兵与 errs.ErrConflict（409 兜底）。
func (e *NotDraftError) Is(target error) bool {
	return target == ErrKnowledgeNotDraft || target == errs.ErrConflict
}

// ErrorDetail 返回 409 body 的 details 段。
func (e *NotDraftError) ErrorDetail() any {
	return map[string]any{"status": e.Status, "actions": e.Actions}
}

// NotPublishedError 是"归档时状态不是 published"的 409。
type NotPublishedError struct {
	EntryCode string
	Status    string
}

func (e *NotPublishedError) Error() string {
	return fmt.Sprintf("%s: 知识条目 %s 当前状态是 %q，只有已发布的条目能归档（草稿直接删掉即可）",
		ErrKnowledgeNotPublished.Error(), e.EntryCode, e.Status)
}

func (e *NotPublishedError) Is(target error) bool {
	return target == ErrKnowledgeNotPublished || target == errs.ErrConflict
}

func (e *NotPublishedError) ErrorDetail() any {
	return map[string]any{"status": e.Status}
}

// PublishedError 是"直接删已发布条目"的 409，details 给 archive 动作。
//
// 为什么不能直接删：已发布的知识可能正被别的工单的根因候选引用（引用带
// entry_code + version）。删掉之后那些引用指向空气，而"知识被谁用过"这条
// 追溯链断在一个没有痕迹的动作上。归档保留行，删只在草稿/归档上发生。
type PublishedError struct {
	EntryCode string
}

func (e *PublishedError) Error() string {
	return fmt.Sprintf("%s: 知识条目 %s 已发布，不能直接删除。先归档（POST .../archive，需填下架理由），"+
		"归档后可以删除", ErrKnowledgePublished.Error(), e.EntryCode)
}

func (e *PublishedError) Is(target error) bool {
	return target == ErrKnowledgePublished || target == errs.ErrConflict
}

func (e *PublishedError) ErrorDetail() any {
	return map[string]any{
		"actions": []KnowledgeAction{{
			Action: "archive",
			Method: "POST",
			Path:   "/v1/mechops/knowledge/entries/" + e.EntryCode + "/archive",
			Hint:   "下架一条知识必须能回答「为什么下架」，所以 reason 必填（≥5 字）",
		}},
	}
}

// OrderTakenError 是"同一工单最多 1 条"的 409。
//
// details 必须给既有的 entry_code：只说"这张单已经有知识了"会让人去翻列表，
// 而他要的动作是**去改那一条**。
type OrderTakenError struct {
	OrderID   uint64
	OrderNo   string
	EntryCode string
	Title     string
	Status    string
}

func (e *OrderTakenError) Error() string {
	return fmt.Sprintf("%s: 工单 %s 已产出知识 %s（%q，状态 %s）。同一工单最多 1 条，"+
		"请直接编辑那一条，或先在审核队列里驳回它", ErrKnowledgeOrderTaken.Error(),
		e.OrderNo, e.EntryCode, e.Title, e.Status)
}

func (e *OrderTakenError) Is(target error) bool {
	return target == ErrKnowledgeOrderTaken || target == errs.ErrConflict
}

func (e *OrderTakenError) ErrorDetail() any {
	return map[string]any{
		"entry_code": e.EntryCode,
		"title":      e.Title,
		"status":     e.Status,
		"actions": []KnowledgeAction{{
			Action: "edit",
			Method: "PATCH",
			Path:   "/v1/mechops/knowledge/entries/" + e.EntryCode,
			Hint:   "改那一条（正文变更会退回 draft 重新审核）",
		}},
	}
}

// SourceNotReviewedError 是"来源工单还没复盘"的 409。
//
// 为什么这是 409 而不是 400：请求内容没错，错的是**时序**（先复盘再投稿）。
// 400 会让人去改请求体，而他能做的只有"先去把复盘交掉"。
type SourceNotReviewedError struct {
	OrderID uint64
	OrderNo string
}

func (e *SourceNotReviewedError) Error() string {
	return fmt.Sprintf("%s: 工单 %s 还没有复盘，不能作为知识来源。"+
		"知识来自复盘结论 —— 先提交复盘（POST /v1/mechops/orders/%d/review），再从候选里采纳",
		ErrKnowledgeSourceNotReviewed.Error(), e.OrderNo, e.OrderID)
}

func (e *SourceNotReviewedError) Is(target error) bool {
	return target == ErrKnowledgeSourceNotReviewed || target == errs.ErrConflict
}

func (e *SourceNotReviewedError) ErrorDetail() any {
	return map[string]any{
		"order_id": e.OrderID,
		"order_no": e.OrderNo,
		"actions": []KnowledgeAction{{
			Action: "review",
			Method: "POST",
			Path:   fmt.Sprintf("/v1/mechops/orders/%d/review", e.OrderID),
			Hint:   "先交复盘，再从它的知识候选里采纳",
		}},
	}
}

// CandidateStaleError 是"复盘被修订过，候选已经不是那一条"的 409。
//
// 候选**没有 ID**（它们是 review_json 里的数组元素），位置就是它的身份。
// 所以"按 index 取候选"必须比对 title —— 否则修订过复盘之后，同一次点击会
// 采纳一条完全不同的候选，而系统认为一切正常。
//
// details 回带**当前**候选列表，让人当场重新选。
type CandidateStaleError struct {
	OrderID       uint64
	Index         int
	ExpectedTitle string
	Candidates    []CandidateItem
}

func (e *CandidateStaleError) Error() string {
	return fmt.Sprintf("%s: 工单 %d 的复盘已被修订，第 %d 条候选的标题不再是 %q。"+
		"请重新打开审核队列，按当前的候选列表采纳（共 %d 条候选）",
		ErrKnowledgeCandidateStale.Error(), e.OrderID, e.Index, e.ExpectedTitle, len(e.Candidates))
}

func (e *CandidateStaleError) Is(target error) bool {
	return target == ErrKnowledgeCandidateStale || target == errs.ErrConflict
}

func (e *CandidateStaleError) ErrorDetail() any {
	return map[string]any{
		"order_id":   e.OrderID,
		"index":      e.Index,
		"candidates": e.Candidates,
	}
}

// describeKnowledgeActions 把动作清单压成一句话（错误文案用）。
func describeKnowledgeActions(actions []KnowledgeAction) string {
	if len(actions) == 0 {
		return "无可用动作"
	}
	parts := make([]string, 0, len(actions))
	for _, a := range actions {
		parts = append(parts, a.Method+" "+a.Path)
	}
	return strings.Join(parts, "；")
}

// ---------------------------------------------------------------------------
// §二、入参 / 出参
// ---------------------------------------------------------------------------

// 审核决定闭集（两值）。
const (
	// KnowledgeDecisionApprove 通过。
	KnowledgeDecisionApprove = "approve"
	// KnowledgeDecisionReject 驳回（仅审计，不建/不改条目）。
	KnowledgeDecisionReject = "reject"
)

// IsKnowledgeDecision 判断 v 是否属于二值闭集。
func IsKnowledgeDecision(v string) bool {
	return v == KnowledgeDecisionApprove || v == KnowledgeDecisionReject
}

// KnowledgeInput 是 POST /knowledge/entries 的请求体。
type KnowledgeInput struct {
	Title        string   `json:"title"`
	Symptom      string   `json:"symptom"`
	Cause        string   `json:"cause"`
	Actions      []string `json:"actions"`
	Conditions   []string `json:"conditions"`
	Tags         []string `json:"tags"`
	FaultCode    string   `json:"fault_code"`
	ResourceType string   `json:"resource_type"`
	// Source 非空 = 这条知识来自某张工单的复盘候选。
	Source *KnowledgeSourceRef `json:"source"`
	// Review 非空 = 建完直接发布（同一个事务）。只接受 approve：
	// "建一条然后驳回它"没有语义，要拒绝请在发布端点上操作。
	Review *KnowledgeReviewInput `json:"review"`
}

// KnowledgeSourceRef 指向来源工单（可选候选位置）。
type KnowledgeSourceRef struct {
	OrderID uint64 `json:"order_id"`
	// CandidateIndex 为 nil = 手工从这张单摘录（不比对候选）；
	// 非 nil = 采纳该单 review_json 里的第 N 条候选（必须比对 title）。
	CandidateIndex *int `json:"candidate_index"`
}

// KnowledgeReviewInput 是审核动作的请求体。
type KnowledgeReviewInput struct {
	Decision string `json:"decision"`
	Note     string `json:"note"`
}

// KnowledgePatchInput 是 PATCH /knowledge/entries/{code} 的请求体。
//
// 全部指针：nil = 这次不改这一列。值语义会把"没提到"与"改成空"混成一件事，
// 于是一次只改标签的 PATCH 会顺手清空正文。
type KnowledgePatchInput struct {
	Title        *string   `json:"title"`
	Symptom      *string   `json:"symptom"`
	Cause        *string   `json:"cause"`
	Actions      *[]string `json:"actions"`
	Conditions   *[]string `json:"conditions"`
	Tags         *[]string `json:"tags"`
	FaultCode    *string   `json:"fault_code"`
	ResourceType *string   `json:"resource_type"`
	// FaultFamily 是元数据组的一员（设计 §4 的白名单），但当 fault_code 非空时
	// **以 fault_code 推导出的族为准** —— 两个来源同时可写必然漂，而检索过滤
	// 信任的是列里的值。
	FaultFamily *string `json:"fault_family"`
}

// ArchiveInput 是归档的请求体。
type ArchiveInput struct {
	Reason string `json:"reason"`
}

// KnowledgeSearchQuery 是检索入参。
type KnowledgeSearchQuery struct {
	Q            string
	FaultCode    string
	ResourceType string
	Limit        int
}

// KnowledgeIndexView 是响应里的 `index` 段（排障唯一可见面）。
type KnowledgeIndexView struct {
	State     string     `json:"state"`
	Attempts  int        `json:"attempts"`
	Error     string     `json:"error"`
	IndexedAt *time.Time `json:"indexed_at"`
}

// KnowledgeView 是条目的响应形状。
//
// `actions` / `conditions` / `tags` 是**解析后**的数组（不是 *_json）：前端
// 不该为了渲染四段正文去解一次 JSON，而"两处各自解析"必然产出两套容错规则。
type KnowledgeView struct {
	EntryCode    string   `json:"entry_code"`
	Title        string   `json:"title"`
	FaultCode    string   `json:"fault_code"`
	FaultFamily  string   `json:"fault_family"`
	ResourceType string   `json:"resource_type"`
	Symptom      string   `json:"symptom"`
	Cause        string   `json:"cause"`
	Actions      []string `json:"actions"`
	Conditions   []string `json:"conditions"`
	Tags         []string `json:"tags"`
	Status       string   `json:"status"`
	Version      int      `json:"version"`
	SelfReviewed bool     `json:"self_reviewed"`

	CreatedBy      uint64     `json:"created_by"`
	CreatedByName  string     `json:"created_by_name"`
	ReviewedBy     *uint64    `json:"reviewed_by,omitempty"`
	ReviewedByName string     `json:"reviewed_by_name"`
	ReviewedAt     *time.Time `json:"reviewed_at"`
	PublishedAt    *time.Time `json:"published_at"`
	ArchivedAt     *time.Time `json:"archived_at"`
	ArchiveReason  string     `json:"archive_reason"`

	SourceOrderID    *uint64    `json:"source_order_id,omitempty"`
	SourceReviewedAt *time.Time `json:"source_reviewed_at,omitempty"`

	HitCount   int `json:"hit_count"`
	AdoptCount int `json:"adopt_count"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	// Anchors 是正文的固定锚点清单（引用与详情页共用，永远四个、顺序固定）。
	Anchors []string           `json:"anchors"`
	Index   KnowledgeIndexView `json:"index"`

	// RequiresReview / ReviewReset 只在**正文变更导致退回 draft** 时为 true。
	// 这不是错误，是状态迁移 —— 响应必须说清楚，否则前端会以为保存失败。
	RequiresReview bool `json:"requires_review,omitempty"`
	ReviewReset    bool `json:"review_reset,omitempty"`
}

// buildKnowledgeView 是条目的唯一渲染点（五个出口共用）。
func buildKnowledgeView(e *mechops.KnowledgeEntry) *KnowledgeView {
	if e == nil {
		return nil
	}
	return &KnowledgeView{
		EntryCode:        e.EntryCode,
		Title:            e.Title,
		FaultCode:        e.FaultCode,
		FaultFamily:      e.FaultFamily,
		ResourceType:     e.ResourceType,
		Symptom:          e.Symptom,
		Cause:            e.Cause,
		Actions:          e.Actions(),
		Conditions:       e.Conditions(),
		Tags:             e.Tags(),
		Status:           e.Status,
		Version:          e.Version,
		SelfReviewed:     e.SelfReviewed,
		CreatedBy:        e.CreatedBy,
		CreatedByName:    e.CreatedByName,
		ReviewedBy:       e.ReviewedBy,
		ReviewedByName:   e.ReviewedByName,
		ReviewedAt:       e.ReviewedAt,
		PublishedAt:      e.PublishedAt,
		ArchivedAt:       e.ArchivedAt,
		ArchiveReason:    e.ArchiveReason,
		SourceOrderID:    e.SourceOrderID,
		SourceReviewedAt: e.SourceReviewedAt,
		HitCount:         e.HitCount,
		AdoptCount:       e.AdoptCount,
		CreatedAt:        e.CreatedAt,
		UpdatedAt:        e.UpdatedAt,
		Anchors:          mechops.AllKnowledgeAnchors(),
		Index: KnowledgeIndexView{
			State:     e.IndexState,
			Attempts:  e.IndexAttempts,
			Error:     e.IndexError,
			IndexedAt: e.IndexedAt,
		},
	}
}

// ---------------------------------------------------------------------------
// §三、写侧用例
// ---------------------------------------------------------------------------

// requireKnowledge 是知识端点的装配断言。
//
// 报 not-wired（501）而不是返回空列表：空列表长得像"还没录知识"，而真正的
// 装配缺陷会被当成"运维还没开始用"（同 T-36/T-37/T-38 的既有裁定）。
func (s *Service) requireKnowledge() error {
	if s.dep.KnowledgeRepo == nil {
		return fmt.Errorf("%w: mechops.knowledge_not_wired", errs.ErrNotWiredYet)
	}
	return nil
}

// CreateKnowledge 建一条知识（草稿，或带头 review 则同一事务发布）。
//
// 请求里带 `source.candidate_index` 时走候选采纳那条路（比对 title 防串行），
// 否则是手工录入（或"从复盘摘录"但不对齐某一条候选）。
func (s *Service) CreateKnowledge(ctx context.Context, sc Scope, in *KnowledgeInput) (*KnowledgeView, error) {
	if err := s.requireKnowledge(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, invalid("request body is required")
	}
	if in.Source != nil && in.Source.CandidateIndex != nil {
		return s.createFromCandidate(ctx, sc, in)
	}
	create, err := s.prepareKnowledgeCreate(ctx, sc, in)
	if err != nil {
		return nil, err
	}
	// 自审标记与 note 判据在这里落（created_by 已定）：建单即发布这条路径与
	// Publish 端点**同一判据**，少了它"建一条并自审发布"就是 R-2 的免检通道
	// （QA 的 D1）。候选采纳那条路的 created_by 还要被 submitted_by 覆盖，
	// 所以它的判据在 createFromCandidate 里、覆盖之后。
	if err := applySelfReview(create, sc, reviewNote(in.Review)); err != nil {
		return nil, err
	}
	entry, err := s.dep.KnowledgeRepo.CreateEntryTx(ctx, *create)
	if err != nil {
		return nil, s.translateKnowledgeWriteErr(ctx, err, in.Source)
	}
	return buildKnowledgeView(entry), nil
}

// CreateFromCandidate 采纳某张工单复盘里的第 index 条候选。
//
// 存在的理由有两条，都不是便利性：
//
//  1. **投稿人来自 review_json.submitted_by**，不是当前调用者（审核人）。
//     用 sc.UserID 会让"谁提的这条经验"永久错成"谁批的"。
//  2. **必须比对 title**：候选没有 ID，位置就是身份。复盘被修订过之后同一个
//     index 可能已经是另一条候选 —— 那是 409 candidate_stale，不是一个静默
//     采纳（后者会让知识库里出现一条谁也没写过的内容）。
func (s *Service) CreateFromCandidate(ctx context.Context, sc Scope, orderID uint64, candidateIndex int, in *KnowledgeInput) (*KnowledgeView, error) {
	if err := s.requireKnowledge(); err != nil {
		return nil, err
	}
	if in == nil {
		in = &KnowledgeInput{}
	}
	idx := candidateIndex
	if in.Source == nil {
		in.Source = &KnowledgeSourceRef{OrderID: orderID}
	}
	if in.Source.OrderID == 0 {
		in.Source.OrderID = orderID
	}
	in.Source.CandidateIndex = &idx
	return s.createFromCandidate(ctx, sc, in)
}

// createFromCandidate 是两条入口的共用实现。
func (s *Service) createFromCandidate(ctx context.Context, sc Scope, in *KnowledgeInput) (*KnowledgeView, error) {
	if in.Source == nil || in.Source.CandidateIndex == nil {
		return nil, invalid("source.candidate_index is required on this path")
	}
	order, err := s.loadKnowledgeSourceOrder(ctx, sc, in.Source.OrderID)
	if err != nil {
		return nil, err
	}
	candidates := ParseReviewKnowledgeCandidates(order.ReviewJSON)
	idx := *in.Source.CandidateIndex
	if idx < 0 || idx >= len(candidates) {
		return nil, fmt.Errorf("%w: 工单 %s 的复盘里没有第 %d 条知识候选（共 %d 条）",
			errs.ErrNotFound, order.OrderNo, idx, len(candidates))
	}
	candidate := candidates[idx]
	// title 比对：请求里给了就必须一致；没给则用候选的（"采纳"的默认语义）。
	if strings.TrimSpace(in.Title) != "" && strings.TrimSpace(in.Title) != candidate.Title {
		return nil, &CandidateStaleError{
			OrderID:       order.ID,
			Index:         idx,
			ExpectedTitle: candidate.Title,
			Candidates:    candidates,
		}
	}
	merged := *in
	merged.Title = candidate.Title
	if strings.TrimSpace(merged.Symptom) == "" {
		merged.Symptom = candidate.Body
	}
	if len(merged.Tags) == 0 {
		merged.Tags = candidate.Tags
	}
	create, err := s.prepareKnowledgeCreate(ctx, sc, &merged)
	if err != nil {
		return nil, err
	}
	// 投稿人是**候选的提交者**，不是当前调用者（否则"谁提的"永久错成"谁批的"）。
	if candidate.SubmittedBy != 0 {
		create.CreatedBy = candidate.SubmittedBy
		create.CreatedByName = ""
	}
	// created_by 变了就要**重算**自审标记（不是"只置 true"）：否则"别人提、
	// 自己批"的条目会带着 self_reviewed=true 落库，而且会顺带要求一句本来
	// 不需要的 note。applySelfReview 是幂等的，重算一次即可。
	if err := applySelfReview(create, sc, reviewNote(in.Review)); err != nil {
		return nil, err
	}
	entry, err := s.dep.KnowledgeRepo.CreateEntryTx(ctx, *create)
	if err != nil {
		return nil, s.translateKnowledgeWriteErr(ctx, err, in.Source)
	}
	return buildKnowledgeView(entry), nil
}

// prepareKnowledgeCreate 做全部校验 + 组装落库入参（两条建路径共用）。
func (s *Service) prepareKnowledgeCreate(ctx context.Context, sc Scope, in *KnowledgeInput) (*KnowledgeCreate, error) {
	title, symptom, cause, actions, conditions, tags, err := normalizeKnowledgeBody(
		in.Title, in.Symptom, in.Cause, in.Actions, in.Conditions, in.Tags)
	if err != nil {
		return nil, err
	}
	faultCode, family, resourceType, err := s.validateKnowledgeTarget(ctx, in.FaultCode, in.ResourceType)
	if err != nil {
		return nil, err
	}
	create := &KnowledgeCreate{
		Title:          title,
		FaultCode:      faultCode,
		FaultFamily:    family,
		ResourceType:   resourceType,
		Symptom:        symptom,
		Cause:          cause,
		ActionsJSON:    mechops.MarshalStringList(actions),
		ConditionsJSON: mechops.MarshalStringList(conditions),
		TagsJSON:       mechops.MarshalStringList(tags),
		CreatedBy:      sc.UserID,
		CreatedByName:  sc.UserName,
	}
	if in.Source != nil && in.Source.OrderID != 0 {
		order, err := s.loadKnowledgeSourceOrder(ctx, sc, in.Source.OrderID)
		if err != nil {
			return nil, err
		}
		id := order.ID
		create.SourceOrderID = &id
		create.SourceReviewedAt = order.ReviewedAt
	}
	if in.Review != nil {
		if err := validateReviewDecision(in.Review); err != nil {
			return nil, err
		}
		if in.Review.Decision == KnowledgeDecisionReject {
			return nil, invalid("新建时只能 approve：要拒绝一条知识，请在发布端点（POST .../publish）上驳回，" +
				"那条路径会给「审过但没通过」留下一行审计")
		}
		create.Published = true
		create.ReviewedBy = sc.UserID
		create.ReviewedByName = sc.UserName
	}
	return create, nil
}

// loadKnowledgeSourceOrder 取来源工单并做两道校验（存在 + 已复盘 + 中心可见）。
func (s *Service) loadKnowledgeSourceOrder(ctx context.Context, sc Scope, orderID uint64) (*mechops.WorkOrder, error) {
	if orderID == 0 {
		return nil, invalid("source.order_id is required")
	}
	if s.dep.Orders == nil {
		return nil, fmt.Errorf("%w: mechops.orders_not_wired", errs.ErrNotWiredYet)
	}
	order, err := s.dep.Orders.GetOrder(ctx, orderID)
	if err != nil {
		return nil, err
	}
	// 工单本身仍是**有中心**的（知识没有）。跨中心采纳别人的复盘结论属于
	// 越权读，所以这里走既有 requireDomain。
	if err := requireDomain(sc, order.Dom); err != nil {
		return nil, withTarget(err, TargetWorkOrder, uitoa(order.ID))
	}
	if order.ReviewedAt == nil {
		return nil, &SourceNotReviewedError{OrderID: order.ID, OrderNo: order.OrderNo}
	}
	return order, nil
}

// translateKnowledgeWriteErr 把 store 的唯一冲突翻成带 details 的 409。
//
// 两条唯一索引对应两个完全不同的用户动作：
//
//	uk_kb_source  这张工单已经有知识了 → 去改那一条（details 给 entry_code）
//	uk_kb_code    编码撞了（取号并发）→ 让调用方重试，不需要人理解
//
// 不区分的话，前端只能显示"重复"，而"重复"听起来像"这条知识已经存在"，
// 会让人放弃录入（实际是号撞了，重试即可）。
func (s *Service) translateKnowledgeWriteErr(ctx context.Context, err error, source *KnowledgeSourceRef) error {
	if err == nil {
		return nil
	}
	if !errors.Is(err, errs.ErrConflict) {
		return err
	}
	if source == nil || source.OrderID == 0 {
		return err
	}
	// 回查"这张单产出过的那一条"：冲突是不是它引起的，只有查了才知道。
	groups, _, qErr := s.dep.KnowledgeRepo.ListReviewCandidates(ctx, CandidateQuery{
		Since: time.Now().Add(-10 * 365 * 24 * time.Hour),
		Limit: mechops.KnowledgeCandidateOrderLimit,
	})
	if qErr != nil {
		return err
	}
	for _, g := range groups {
		if g.OrderID == source.OrderID && g.PromotedEntryCode != "" {
			return &OrderTakenError{
				OrderID:   g.OrderID,
				OrderNo:   g.OrderNo,
				EntryCode: g.PromotedEntryCode,
				Title:     g.PromotedEntryTitle,
				Status:    "",
			}
		}
	}
	return err
}

// UpdateKnowledge 改白名单列。
//
// 三条规则：
//
//   - **archived 不能改正文**（409 + restore 动作）：归档是"下架一条不用的
//     处置办法"，改内容等于偷偷让它复活。元数据仍可改（归档理由 / 设备类型）。
//   - **published 改正文 ⇒ 退回 draft 并清空审核证据**，响应带
//     `requires_review` / `review_reset`。这不是错误，是状态迁移 —— 响应必须
//     说清楚，否则前端会把"保存成功但状态变了"渲染成失败。
//   - **fault_family 以 fault_code 推导为准**：两个来源同时可写必然漂。
func (s *Service) UpdateKnowledge(ctx context.Context, sc Scope, code string, in *KnowledgePatchInput) (*KnowledgeView, error) {
	if err := s.requireKnowledge(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, invalid("request body is required")
	}
	cur, err := s.dep.KnowledgeRepo.GetEntryByCode(ctx, code)
	if err != nil {
		return nil, err
	}
	patch, contentChanged, err := s.buildKnowledgePatch(ctx, cur, in)
	if err != nil {
		return nil, err
	}
	if contentChanged && cur.Status == mechops.KnowledgeStatusArchived {
		return nil, &NotDraftError{
			EntryCode: cur.EntryCode,
			Status:    cur.Status,
			Actions: []KnowledgeAction{{
				Action: "restore",
				Method: "POST",
				Path:   "/v1/mechops/knowledge/entries/" + cur.EntryCode + "/restore",
				Hint:   "归档的条目改正文前先恢复成草稿（否则等于让一条已下架的知识悄悄复活）",
			}},
		}
	}
	patch.ContentChanged = contentChanged
	// **先把"改之前是已发布"记下来**：UpdateEntryTx 之后 cur 的状态已经可能是
	// draft（真实 store 返回的是新对象，但依赖"调用后 cur 没变"是隐式契约，
	// 一旦有实现改成原地改写，这两个标记就会静默消失 —— 而它们正是前端唯一
	// 的"状态变了"提示）。
	wasPublished := cur.Status == mechops.KnowledgeStatusPublished
	updated, err := s.dep.KnowledgeRepo.UpdateEntryTx(ctx, code, *patch)
	if err != nil {
		return nil, err
	}
	view := buildKnowledgeView(updated)
	if contentChanged && wasPublished {
		view.RequiresReview = true
		view.ReviewReset = true
	}
	return view, nil
}

// buildKnowledgePatch 组装落库补丁并判"是否动了正文"。
//
// 白名单只有两处定义：这里（API 字段名）与 model 的 IsContentField（正文集合）。
// 两边一旦不一致，就会出现"改了某个字段却没有退回 draft"—— 而那种缺陷在
// 审核视角下是隐形的（行看起来仍然审过）。
func (s *Service) buildKnowledgePatch(ctx context.Context, cur *mechops.KnowledgeEntry, in *KnowledgePatchInput) (*KnowledgePatch, bool, error) {
	patch := &KnowledgePatch{}
	content := false
	touched := false

	if in.Title != nil {
		title := strings.TrimSpace(*in.Title)
		if title == "" {
			return nil, false, invalid("title 不能为空")
		}
		if utf8.RuneCountInString(title) > mechops.KnowledgeTitleMax {
			return nil, false, invalid("title 超过 %d 个字符", mechops.KnowledgeTitleMax)
		}
		patch.Title = &title
		touched = true
		if mechops.IsContentField("title") {
			content = true
		}
	}
	if in.Symptom != nil {
		v := strings.TrimSpace(*in.Symptom)
		if v == "" {
			return nil, false, invalid("symptom（典型症状）不能为空")
		}
		patch.Symptom = &v
		touched, content = true, true
	}
	if in.Cause != nil {
		v := strings.TrimSpace(*in.Cause)
		if v == "" {
			return nil, false, invalid("cause（原因判断）不能为空")
		}
		patch.Cause = &v
		touched, content = true, true
	}
	if in.Actions != nil {
		list, err := normalizeKnowledgeList(*in.Actions, 1, mechops.KnowledgeMaxActions, "actions")
		if err != nil {
			return nil, false, err
		}
		js := mechops.MarshalStringList(list)
		patch.ActionsJSON = &js
		touched, content = true, true
	}
	if in.Conditions != nil {
		list, err := normalizeKnowledgeList(*in.Conditions, 0, mechops.KnowledgeMaxActions, "conditions")
		if err != nil {
			return nil, false, err
		}
		js := mechops.MarshalStringList(list)
		patch.ConditionsJSON = &js
		touched, content = true, true
	}
	if in.Tags != nil {
		list := normalizeKnowledgeTags(*in.Tags)
		js := mechops.MarshalStringList(list)
		patch.TagsJSON = &js
		touched = true
	}
	if in.ResourceType != nil {
		rt := strings.TrimSpace(*in.ResourceType)
		if rt != "" {
			if err := s.validateKnowledgeResourceType(ctx, rt); err != nil {
				return nil, false, err
			}
		}
		patch.ResourceType = &rt
		touched = true
	}
	family := ""
	familySet := false
	if in.FaultCode != nil {
		fc, fam, _, err := s.validateKnowledgeTarget(ctx, *in.FaultCode, "")
		if err != nil {
			return nil, false, err
		}
		patch.FaultCode = &fc
		family, familySet = fam, true
		touched, content = true, true
	} else if in.FaultFamily != nil {
		family, familySet = strings.TrimSpace(*in.FaultFamily), true
		touched = true
	}
	if familySet {
		// fault_code 非空时以它推导出的族为准（两个来源同时可写必然漂）。
		if fc := effectiveString(patch.FaultCode, cur.FaultCode); fc != "" {
			family = FaultFamilyOfTemplate(fc)
		} else if family != "" && !IsFaultFamily(family) {
			return nil, false, invalid("fault_family %q 不在 6 值闭集里（%s）",
				family, strings.Join(AllFaultFamilies(), " / "))
		}
		patch.FaultFamily = &family
	}
	if !touched {
		return nil, false, invalid("没有要改的字段（可改：title / symptom / cause / actions / conditions / tags / " +
			"fault_code / resource_type / fault_family）")
	}
	return patch, content, nil
}

// effectiveString 返回补丁值（非 nil）或现值 —— "这一列最终会是什么"。
func effectiveString(patch *string, current string) string {
	if patch != nil {
		return *patch
	}
	return current
}

// PublishKnowledge 审核并发布（或驳回）。
//
// 裁决 R-2（自审留痕）：`approve` 且 `created_by == 审核人` 时 **note 必填**
// （≥5 字）+ `self_reviewed=1` + 审计带该标记。
//
// 为什么不做硬性四眼原则：`knowledge:write` 只给 A（键面冻结 45），单管理员
// 部署里"发布"会变成一个不可用的功能 —— 而本项目已反复否决"只加门禁没有写入
// 路径"的形状（review_state.go:277-279）。
//
// 驳回**不写库**：`review_json` 不能回写候选标记（它每次覆写），所以"审过但
// 没通过"的唯一证据是审计行 —— 而那一行由 handler 在事务外写。
func (s *Service) PublishKnowledge(ctx context.Context, sc Scope, code string, in *KnowledgeReviewInput) (*KnowledgeView, error) {
	if err := s.requireKnowledge(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, invalid("request body is required")
	}
	if err := validateReviewDecision(in); err != nil {
		return nil, err
	}
	cur, err := s.dep.KnowledgeRepo.GetEntryByCode(ctx, code)
	if err != nil {
		return nil, err
	}
	if cur.Status != mechops.KnowledgeStatusDraft {
		return nil, &NotDraftError{
			EntryCode: cur.EntryCode,
			Status:    cur.Status,
			Actions:   knowledgeActionsForStatus(cur),
		}
	}
	selfReview := cur.CreatedBy == sc.UserID
	if selfReview {
		// 与建单即发布那条路同一个判据（见 validateSelfReviewNote）。
		if err := validateSelfReviewNote(in.Note); err != nil {
			return nil, err
		}
	}
	if in.Decision == KnowledgeDecisionReject {
		// 驳回只留审计（handler 写），条目原样返回 —— 状态仍是 draft。
		return buildKnowledgeView(cur), nil
	}
	entry, err := s.dep.KnowledgeRepo.PublishEntryTx(ctx, code, KnowledgePublish{
		ReviewedBy:     sc.UserID,
		ReviewedByName: sc.UserName,
		SelfReviewed:   selfReview,
	})
	if err != nil {
		return nil, err
	}
	return buildKnowledgeView(entry), nil
}

// knowledgeActionsForStatus 给"当前状态能做什么"一份清单（409 的 details）。
func knowledgeActionsForStatus(e *mechops.KnowledgeEntry) []KnowledgeAction {
	base := "/v1/mechops/knowledge/entries/" + e.EntryCode
	switch e.Status {
	case mechops.KnowledgeStatusPublished:
		return []KnowledgeAction{
			{Action: "archive", Method: "POST", Path: base + "/archive", Hint: "已发布：下架用 archive（reason 必填）"},
			{Action: "reindex", Method: "POST", Path: base + "/reindex", Hint: "索引没跟上时手动重试"},
		}
	case mechops.KnowledgeStatusArchived:
		return []KnowledgeAction{
			{Action: "restore", Method: "POST", Path: base + "/restore", Hint: "恢复成草稿（不会直接回到已发布）"},
			{Action: "delete", Method: "DELETE", Path: base, Hint: "归档的条目可以直接删"},
		}
	default:
		return []KnowledgeAction{
			{Action: "publish", Method: "POST", Path: base + "/publish", Hint: "草稿：审核通过后发布"},
			{Action: "delete", Method: "DELETE", Path: base, Hint: "草稿可以直接删"},
		}
	}
}

// ArchiveKnowledge 归档（下架）一条已发布的知识。
//
// reason 必填 ≥5 字：下架一条知识必须能回答"为什么下架"。一个空理由让半年后
// 的复盘无法判断"是内容错了还是设备退网了"，而这两种情况的处置完全相反。
func (s *Service) ArchiveKnowledge(ctx context.Context, sc Scope, code string, in *ArchiveInput) (*KnowledgeView, error) {
	if err := s.requireKnowledge(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, invalid("request body is required")
	}
	reason := strings.TrimSpace(in.Reason)
	if utf8.RuneCountInString(reason) < mechops.KnowledgeMinNoteLen {
		return nil, invalid("归档必须填写下架理由（≥%d 字）：半年后要能回答「这条为什么不能用」",
			mechops.KnowledgeMinNoteLen)
	}
	cur, err := s.dep.KnowledgeRepo.GetEntryByCode(ctx, code)
	if err != nil {
		return nil, err
	}
	if cur.Status != mechops.KnowledgeStatusPublished {
		return nil, &NotPublishedError{EntryCode: cur.EntryCode, Status: cur.Status}
	}
	entry, err := s.dep.KnowledgeRepo.ArchiveEntryTx(ctx, code, KnowledgeArchive{
		ArchivedBy:    sc.UserID,
		ArchiveReason: reason,
	})
	if err != nil {
		return nil, err
	}
	return buildKnowledgeView(entry), nil
}

// RestoreKnowledge 把一个归档条目恢复成**草稿**。
//
// 绝不直接回 published：那样"归档再恢复"就是一条免审核上线通道，而归档理由
// 里完全可能写着"这条写错了"。
func (s *Service) RestoreKnowledge(ctx context.Context, sc Scope, code string) (*KnowledgeView, error) {
	if err := s.requireKnowledge(); err != nil {
		return nil, err
	}
	cur, err := s.dep.KnowledgeRepo.GetEntryByCode(ctx, code)
	if err != nil {
		return nil, err
	}
	if cur.Status != mechops.KnowledgeStatusArchived {
		return nil, &NotDraftError{
			EntryCode: cur.EntryCode,
			Status:    cur.Status,
			Actions:   knowledgeActionsForStatus(cur),
		}
	}
	entry, err := s.dep.KnowledgeRepo.RestoreEntryTx(ctx, code)
	if err != nil {
		return nil, err
	}
	return buildKnowledgeView(entry), nil
}

// DeleteKnowledge 软删（只允许 draft / archived）。
func (s *Service) DeleteKnowledge(ctx context.Context, sc Scope, code string) error {
	if err := s.requireKnowledge(); err != nil {
		return err
	}
	cur, err := s.dep.KnowledgeRepo.GetEntryByCode(ctx, code)
	if err != nil {
		return err
	}
	switch cur.Status {
	case mechops.KnowledgeStatusPublished:
		return &PublishedError{EntryCode: cur.EntryCode}
	case mechops.KnowledgeStatusDraft, mechops.KnowledgeStatusArchived:
		return s.dep.KnowledgeRepo.SoftDeleteEntry(ctx, code)
	default:
		// 闭集外的状态只可能来自手改库：拒绝而不是猜一个动作。
		return invalid("知识条目 %s 的状态 %q 不在三值闭集里（%s）",
			cur.EntryCode, cur.Status, strings.Join(mechops.AllKnowledgeStatuses(), " / "))
	}
}

// ListKnowledge 分页列表。
//
// status 越界 → 400（**不静默当"不过滤"**）：一个拼错的 status 变成"给你看
// 全部条目"是越权里最容易被忽略的一种。
func (s *Service) ListKnowledge(ctx context.Context, sc Scope, q KnowledgeQuery) ([]*KnowledgeView, int64, error) {
	if err := s.requireKnowledge(); err != nil {
		return nil, 0, err
	}
	if q.Status != "" && !mechops.IsKnowledgeStatus(q.Status) {
		return nil, 0, invalid("status %q 不在闭集里（%s）", q.Status, strings.Join(mechops.AllKnowledgeStatuses(), " / "))
	}
	q.Page.Normalize()
	rows, total, err := s.dep.KnowledgeRepo.ListEntries(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	out := make([]*KnowledgeView, 0, len(rows))
	for _, row := range rows {
		out = append(out, buildKnowledgeView(row))
	}
	return out, total, nil
}

// GetKnowledge 单条详情。
func (s *Service) GetKnowledge(ctx context.Context, sc Scope, code string) (*KnowledgeView, error) {
	if err := s.requireKnowledge(); err != nil {
		return nil, err
	}
	entry, err := s.dep.KnowledgeRepo.GetEntryByCode(ctx, code)
	if err != nil {
		return nil, err
	}
	return buildKnowledgeView(entry), nil
}

// ListCandidates 是审核队列（读工单的 review_json）。
//
// 裁决 R-3：**候选不落库**，按 review 时刻的时间窗（默认 30 天）自动出队。
// 不建第二张 dismissals 表 —— 那张表能表达的只有"这一单的 5 条候选里哪 3 条
// 被拒了"，而那些拒绝事实已经落在审计里。
func (s *Service) ListKnowledgeCandidates(ctx context.Context, sc Scope, q CandidateQuery) ([]*CandidateGroup, int64, error) {
	if err := s.requireKnowledge(); err != nil {
		return nil, 0, err
	}
	if q.Since.IsZero() {
		q.Since = time.Now().Add(-mechops.KnowledgeCandidateWindow)
	}
	if q.Limit <= 0 || q.Limit > mechops.KnowledgeCandidateOrderLimit {
		q.Limit = mechops.KnowledgeCandidateOrderLimit
	}
	// 只看自己中心的复盘：知识本身不分中心，但**队列**是路段管理员的工作台，
	// 让他看见别路段的候选只会制造越权读。
	if q.Dom == "" && !sc.AllDomains() && len(sc.Domains) == 1 {
		q.Dom = sc.Domains[0]
	}
	return s.dep.KnowledgeRepo.ListReviewCandidates(ctx, q)
}

// ReindexKnowledge 手动重建索引（"我马上要"的逃生门）。
//
// 只有 published 能重建：草稿没有可索引的内容，让它进 pending 只会让 worker
// 白跑一趟并把 index_state 从 pending 改成 pending。
func (s *Service) ReindexKnowledge(ctx context.Context, sc Scope, code string) (*KnowledgeView, error) {
	if err := s.requireKnowledge(); err != nil {
		return nil, err
	}
	cur, err := s.dep.KnowledgeRepo.GetEntryByCode(ctx, code)
	if err != nil {
		return nil, err
	}
	if cur.Status != mechops.KnowledgeStatusPublished {
		return nil, &NotDraftError{
			EntryCode: cur.EntryCode,
			Status:    cur.Status,
			Actions:   knowledgeActionsForStatus(cur),
		}
	}
	entry, err := s.dep.KnowledgeRepo.MarkIndexPending(ctx, code)
	if err != nil {
		return nil, err
	}
	return buildKnowledgeView(entry), nil
}

// IncKnowledgeHit 累加"被点开"次数（POST .../hits，用 list 权限）。
//
// 用 list 而不是 write：它的语义是"我读了这条"，任何能读的人都能触发；
// 用 write 会把它变成"只有管理员能承认自己读过"，无意义。
func (s *Service) IncKnowledgeHit(ctx context.Context, sc Scope, code string) (int, error) {
	if err := s.requireKnowledge(); err != nil {
		return 0, err
	}
	return s.dep.KnowledgeRepo.IncHitCount(ctx, code)
}

// ---------------------------------------------------------------------------
// §四、校验小工具
// ---------------------------------------------------------------------------

// normalizeKnowledgeBody 校验并规整四段正文 + 标签。
//
// 每一条错误文案都指名**字段中文名**：前端只有一个通用错误提示位，
// "symptom is required" 与 "典型症状不能为空" 的可用性差一个数量级。
func normalizeKnowledgeBody(title, symptom, cause string, actions, conditions, tags []string) (
	string, string, string, []string, []string, []string, error) {
	t := strings.TrimSpace(title)
	if t == "" {
		return "", "", "", nil, nil, nil, invalid("title（标题）不能为空")
	}
	if utf8.RuneCountInString(t) > mechops.KnowledgeTitleMax {
		return "", "", "", nil, nil, nil,
			invalid("title 超过 %d 个字符（当前 %d）", mechops.KnowledgeTitleMax, utf8.RuneCountInString(t))
	}
	sp := strings.TrimSpace(symptom)
	if sp == "" {
		return "", "", "", nil, nil, nil,
			invalid("symptom（典型症状）不能为空：检索靠它匹配现场的故障描述")
	}
	ca := strings.TrimSpace(cause)
	if ca == "" {
		return "", "", "", nil, nil, nil,
			invalid("cause（原因判断）不能为空：没有原因的条目在根因候选里只会占位")
	}
	acts, err := normalizeKnowledgeList(actions, 1, mechops.KnowledgeMaxActions, "actions（处置步骤）")
	if err != nil {
		return "", "", "", nil, nil, nil, err
	}
	conds, err := normalizeKnowledgeList(conditions, 0, mechops.KnowledgeMaxActions, "conditions（适用条件）")
	if err != nil {
		return "", "", "", nil, nil, nil, err
	}
	return t, sp, ca, acts, conds, normalizeKnowledgeTags(tags), nil
}

// normalizeKnowledgeList 规整一个字符串数组（去空、限条数）。
func normalizeKnowledgeList(list []string, min, max int, label string) ([]string, error) {
	out := make([]string, 0, len(list))
	for _, item := range list {
		if v := strings.TrimSpace(item); v != "" {
			out = append(out, v)
		}
	}
	if len(out) < min {
		return nil, invalid("%s 至少 %d 条（当前 %d）", label, min, len(out))
	}
	if len(out) > max {
		return nil, invalid("%s 最多 %d 条（当前 %d）", label, max, len(out))
	}
	return out, nil
}

// normalizeKnowledgeTags 规整标签（去空、去重、保序）。
func normalizeKnowledgeTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	seen := make(map[string]struct{}, len(tags))
	for _, t := range tags {
		v := strings.TrimSpace(t)
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// validateKnowledgeTarget 校验故障码与设备类型两处目录，并推导故障族。
//
// **不新建字典表**：本仓的故障字典就是规则模板 code（root_cause.go:45 的既有
// 裁定），设备类型就是 mechops_resource_types.name。新建一张与规则模板 90%
// 重复的字典，第一个后果就是两边不同步而没人发现。
func (s *Service) validateKnowledgeTarget(ctx context.Context, faultCode, resourceType string) (string, string, string, error) {
	fc := strings.TrimSpace(faultCode)
	family := ""
	if fc != "" {
		if err := s.validateFaultCode(ctx, fc); err != nil {
			return "", "", "", err
		}
		family = FaultFamilyOfTemplate(fc)
	}
	rt := strings.TrimSpace(resourceType)
	if rt != "" {
		if err := s.validateKnowledgeResourceType(ctx, rt); err != nil {
			return "", "", "", err
		}
	}
	return fc, family, rt, nil
}

// validateKnowledgeResourceType 校验设备类型在本域目录里（空串由调用方跳过）。
func (s *Service) validateKnowledgeResourceType(ctx context.Context, resourceType string) error {
	if s.dep.Types == nil {
		// 类型目录没装配 = 装配缺陷（501），**不是**"这个类型不存在"（400）。
		// 报 400 会让调用方去改一个本来正确的值。
		return fmt.Errorf("%w: mechops.types_not_wired", errs.ErrNotWiredYet)
	}
	if _, err := s.dep.Types.GetType(ctx, resourceType); err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return invalid("resource_type %q 不在设备类型目录里（GET /v1/mechops/resource-types）。"+
				"留空表示「适用所有设备类型」", resourceType)
		}
		return err
	}
	return nil
}

// validateSelfReviewNote 是「自审必须留痕」的**唯一**判据（裁决 R-2）。
//
// 为什么必须抽成一个函数：这条判据有**两条**入口 —— `POST /knowledge/entries`
// 带 review（建单即发布）与 `POST .../publish` —— 而它们曾经只有后者做了校验，
// 前者是一条免检通道（QA 的 D1：同一份内容走建单路径 201 直接发布、
// self_reviewed=true、一句意见都没有）。同一规则写在两处的下一件事就是一边改了
// 另一边没改 —— D2 正是这么产生的（一处判 5 字，另一处判"非空"）。
//
// 判据按设计 §4.1 执行：**≥5 字**（mechops.KnowledgeMinNoteLen，与驳回理由、
// 归档理由同一个下限）。用 RuneCountInString 而不是 len()：中文按字算，
// 「已看过」是 3 字而不是 9 字。
func validateSelfReviewNote(note string) error {
	n := utf8.RuneCountInString(strings.TrimSpace(note))
	if n < mechops.KnowledgeMinNoteLen {
		return invalid("自审必须填写审核意见（≥%d 字，当前 %d 字）：单管理员部署下这条知识没有第二个人看过，"+
			"「为什么可以发布」是唯一能留给审计的判断依据", mechops.KnowledgeMinNoteLen, n)
	}
	return nil
}

// reviewNote 从可能为 nil 的审核入参里取 note（nil → 空串）。
//
// 候选采纳那条路可能**不带** review（建草稿），此时没有任何 note 可校验，
// 而 applySelfReview 在 !Published 时会先返回 —— 这个取值器只是让调用点
// 不必写三行 nil 判断。
func reviewNote(in *KnowledgeReviewInput) string {
	if in == nil {
		return ""
	}
	return in.Note
}

// applySelfReview 打自审标记并在需要时校验 note。
//
// **必须在 created_by 定下来之后调用**，这是它的调用点为什么有两个、而
// prepareKnowledgeCreate 里为什么**没有**它：
//
//	CreateKnowledge      created_by = 当前调用者（prepare 之后就定了）
//	createFromCandidate  created_by = review_json.submitted_by（覆盖之后才定）
//
// 在 prepare 里先判一次的后果，正好被 TestCreateFromCandidate... 钉住：
// 「别人提、自己批」的条目会因为"先按当前调用者打标"而被要求一句本来不需要的
// note（400），而如果只置 true 不置 false，它又会带着 self_reviewed=true 落库
// —— 那条知识看起来是"自己审的"，实际是别人提的。
//
// 它不是"发布"这件事的实现（那条在 PublishEntryTx），只是"published +
// self_reviewed 必须带一句意见"这个不变量在**写路径入口**上的落点。
func applySelfReview(create *KnowledgeCreate, sc Scope, note string) error {
	if !create.Published {
		return nil
	}
	create.SelfReviewed = create.CreatedBy == sc.UserID
	if !create.SelfReviewed {
		return nil
	}
	return validateSelfReviewNote(note)
}

// validateReviewDecision 校验 decision 与 note 的基础形状。
func validateReviewDecision(in *KnowledgeReviewInput) error {
	if !IsKnowledgeDecision(in.Decision) {
		return invalid("decision 必须是 %q 或 %q（当前 %q）",
			KnowledgeDecisionApprove, KnowledgeDecisionReject, in.Decision)
	}
	if in.Decision == KnowledgeDecisionReject &&
		utf8.RuneCountInString(strings.TrimSpace(in.Note)) < mechops.KnowledgeMinNoteLen {
		return invalid("驳回必须填写理由（≥%d 字）：它是「审过但没通过」的唯一证据 —— "+
			"候选的审核标记不能写回 review_json（那里每次覆写），所以只有审计记得住",
			mechops.KnowledgeMinNoteLen)
	}
	return nil
}

// ParseReviewKnowledgeCandidates 把 review_json 的 knowledge_candidates[] 解成条目。
//
// **一处解析、两处使用**（store 的审核队列 + biz 的候选采纳校验）：抄两份必然
// 漂，而漂了之后"队列里看到的那条"与"采纳时比对的那条"是两套字段名。
//
// 坏 JSON / 坏元素一律跳过而不是报错：审核队列是"读一堆历史工单"，其中一条
// 的 JSON 被手改坏不该让整个队列打不开 —— 而跳过会如实地表现为"这单没候选"。
func ParseReviewKnowledgeCandidates(reviewJSON string) []CandidateItem {
	if strings.TrimSpace(reviewJSON) == "" {
		return nil
	}
	var review struct {
		Candidates []struct {
			Title       string   `json:"title"`
			Body        string   `json:"body"`
			Tags        []string `json:"tags"`
			SubmittedBy uint64   `json:"submitted_by"`
			SubmittedAt string   `json:"submitted_at"`
		} `json:"knowledge_candidates"`
	}
	if err := json.Unmarshal([]byte(reviewJSON), &review); err != nil {
		return nil
	}
	out := make([]CandidateItem, 0, len(review.Candidates))
	for i, c := range review.Candidates {
		if strings.TrimSpace(c.Title) == "" {
			continue // 空标题的候选在队列里就是一行看不见的空白
		}
		out = append(out, CandidateItem{
			Index:       i,
			Title:       c.Title,
			Body:        c.Body,
			Tags:        c.Tags,
			SubmittedBy: c.SubmittedBy,
			SubmittedAt: c.SubmittedAt,
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// §五、检索编排（T-45）
// ---------------------------------------------------------------------------

// knowledgeHit 是一条命中的段落（引用与答案段落的共同来源）。
//
// **text 取自 DB 行，不是取自向量库 payload**：引用必须与"库里那一条"逐字节
// 相同，而 payload 是索引时刻的快照（可能落后一版）。这也是"引用准确率结构上
// = 100%"的一半（另一半是抽取式答案：不合成就没有幻觉）。
type knowledgeHit struct {
	entry  *mechops.KnowledgeEntry
	anchor string
	score  float64
}

// SearchKnowledge 是 GET /knowledge/search 的编排入口。
//
// 一次检索 = 一次 retrieve（向量优先，降级到关键词）+ DecideRefusal +
// BuildAnswer。三个纯函数分开，是为了让"拒答判据"能表驱动测，而不是靠
// 端到端用例间接覆盖。
func (s *Service) SearchKnowledge(ctx context.Context, sc Scope, q KnowledgeSearchQuery) (*KnowledgeSearchResult, error) {
	if err := s.requireKnowledge(); err != nil {
		return nil, err
	}
	started := time.Now()
	limit := q.Limit
	if limit <= 0 || limit > mechops.KnowledgeAnswerLimit {
		limit = mechops.KnowledgeAnswerLimit
	}
	outcome, err := s.retrieve(ctx, q)
	if err != nil {
		return nil, err
	}
	IncKnowledgeRetrieval(outcome.mode, outcome.degraded)
	hits := outcome.hits
	if len(hits) > limit {
		hits = hits[:limit]
	}
	refusal := DecideRefusal(outcome.mode, hits)
	answer, citations := BuildAnswer(outcome.mode, hits, refusal)
	return &KnowledgeSearchResult{
		RetrievalMode: outcome.mode,
		Degraded:      outcome.degraded,
		MinScore:      mechops.KnowledgeMinScore,
		Refusal:       refusal,
		Answer:        answer,
		Citations:     citations,
		TookMS:        int(time.Since(started) / time.Millisecond),
		Total:         len(hits),
	}, nil
}

// retrieveOutcome 是编排的中间结果。
type retrieveOutcome struct {
	mode     string
	degraded string
	hits     []knowledgeHit
}

// retrieve 是检索的唯一编排点（端点和根因端口共用）。
//
// 降级判据的完整表（设计 §6.4）：
//
//	embedder 未装配（端口 nil）           → keyword + embedder_unconfigured
//	熔断窗口内                            → keyword + qdrant_unavailable
//	超时 / 连不上 / 非 2xx / 解析失败      → keyword + qdrant_unavailable（并打开熔断）
//	向量 0 命中且存在未索引的已发布条目    → keyword + index_lagging
//	向量命中但回查 DB 全非 published       → keyword（重试一次） + index_stale
//	向量命中且 top1 ≥ 阈值                → vector + ""（不拒答）
//	向量命中且 top1 < 阈值                → vector + ""（below_threshold 拒答）
//
// 返回 error 只表示"**两种检索都查不了**"（DB 读失败）：查不了 ≠ 没命中，
// 两者必须可区分 —— 否则根因算法会把"知识库挂了"记成"没有相关知识"。
func (s *Service) retrieve(ctx context.Context, q KnowledgeSearchQuery) (retrieveOutcome, error) {
	terms := knowledgeSearchTerms(q.Q)
	filter := KnowledgeQuery{FaultCode: strings.TrimSpace(q.FaultCode), ResourceType: strings.TrimSpace(q.ResourceType)}

	if s.dep.KnowledgeIndex == nil {
		// 没配 embedding 密钥：这不是故障，是部署形态。固定走关键词。
		return s.keywordOutcome(ctx, terms, filter, mechops.DegradedEmbedderUnconfigured)
	}
	if s.knowledgeBreakerTripped() {
		// 熔断窗口内直接走关键词：否则 Qdrant 挂掉的每一次检索都要等满 3s，
		// 一个页面上 5 个请求 = 15s，用户会以为整个系统挂了。
		return s.keywordOutcome(ctx, terms, filter, mechops.DegradedQdrantUnavailable)
	}

	vec, err := s.embedQuery(ctx, q.Q)
	if err != nil {
		s.tripKnowledgeBreaker(err)
		return s.keywordOutcome(ctx, terms, filter, mechops.DegradedQdrantUnavailable)
	}
	indexHits, err := s.searchIndex(ctx, vec, filter)
	if err != nil {
		s.tripKnowledgeBreaker(err)
		return s.keywordOutcome(ctx, terms, filter, mechops.DegradedQdrantUnavailable)
	}
	if len(indexHits) == 0 {
		// 向量 0 命中：是"库里没有"还是"索引还没跟上"？后者是发布后 30s 内的
		// 常态，而验收现场的第一件事就是发一条再去搜 —— 没有这一条判定，
		// "刚发的知识搜不到"会被当成功能坏了。
		if n, cErr := s.dep.KnowledgeRepo.CountUnindexedPublished(ctx); cErr == nil && n > 0 {
			return s.keywordOutcome(ctx, terms, filter, mechops.DegradedIndexLagging)
		}
		return retrieveOutcome{mode: mechops.RetrievalModeVector, hits: nil}, nil
	}

	codes := make([]string, 0, len(indexHits))
	for _, h := range indexHits {
		codes = append(codes, h.EntryCode)
	}
	rows, err := s.dep.KnowledgeRepo.GetPublishedByCodes(ctx, codes)
	if err != nil {
		return retrieveOutcome{}, err
	}
	if len(rows) == 0 {
		// 向量命中的每一条都已经不是 published（归档后 30s 内的必现窗口）。
		// 只靠 worker 清理会给出一个已下架的答案，那比不回答危险 —— 所以重试
		// 一次关键词并显式标 index_stale。
		return s.keywordOutcome(ctx, terms, filter, mechops.DegradedIndexStale)
	}
	byCode := make(map[string]*mechops.KnowledgeEntry, len(rows))
	for _, r := range rows {
		byCode[r.EntryCode] = r
	}
	hits := make([]knowledgeHit, 0, len(indexHits))
	for _, h := range indexHits {
		entry, ok := byCode[h.EntryCode]
		if !ok {
			continue // 回查没回来 = 已下架，丢弃
		}
		anchor := h.Anchor
		if !mechops.IsKnowledgeAnchor(anchor) {
			anchor = mechops.KnowledgeAnchorSymptom
		}
		if strings.TrimSpace(entry.AnchorText(anchor)) == "" {
			continue // 空段不作为证据
		}
		hits = append(hits, knowledgeHit{entry: entry, anchor: anchor, score: h.Score})
	}
	hits = dedupeAndSortKnowledgeHits(hits)
	return retrieveOutcome{mode: mechops.RetrievalModeVector, hits: hits}, nil
}

// keywordOutcome 是"关键词档"的统一出口（降级与显式选择共用一条实现）。
func (s *Service) keywordOutcome(ctx context.Context, terms []string, filter KnowledgeQuery, degraded string) (retrieveOutcome, error) {
	rows, err := s.dep.KnowledgeRepo.SearchPublishedKeyword(ctx, terms, filter, mechops.KeywordScanLimit)
	if err != nil {
		return retrieveOutcome{}, err
	}
	return retrieveOutcome{
		mode:     mechops.RetrievalModeKeyword,
		degraded: degraded,
		hits:     scoreKeywordHits(rows, terms),
	}, nil
}

// embedQuery 把查询串转成向量（3s 超时）。
func (s *Service) embedQuery(ctx context.Context, text string) ([]float32, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: 检索词不能为空", errs.ErrInvalid)
	}
	callCtx, cancel := context.WithTimeout(ctx, mechops.KnowledgeSearchTimeout)
	defer cancel()
	vecs, err := s.dep.KnowledgeIndex.Embed(callCtx, []string{trimmed})
	if err != nil {
		return nil, err
	}
	if len(vecs) != 1 {
		return nil, fmt.Errorf("knowledge index: embed returned %d vectors for 1 text", len(vecs))
	}
	return vecs[0], nil
}

// searchIndex 是向量检索（同样 3s 超时）。
func (s *Service) searchIndex(ctx context.Context, vec []float32, filter KnowledgeQuery) ([]KnowledgeIndexHit, error) {
	callCtx, cancel := context.WithTimeout(ctx, mechops.KnowledgeSearchTimeout)
	defer cancel()
	return s.dep.KnowledgeIndex.Search(callCtx, vec, KnowledgeIndexQuery{
		FaultCode:    filter.FaultCode,
		ResourceType: filter.ResourceType,
		Limit:        mechops.KnowledgeSearchLimit,
	})
}

// knowledgeBreakerTripped 报告熔断是否在窗口内。
func (s *Service) knowledgeBreakerTripped() bool {
	s.knMu.Lock()
	defer s.knMu.Unlock()
	return time.Now().Before(s.knOpenTill)
}

// tripKnowledgeBreaker 打开熔断 30s，并按 60s 限频记一条 warn。
//
// 限频的理由：Qdrant 挂掉的每一次检索都会失败，不限频的话日志里全是同一条
// warn，把真正的错误原文埋掉（而错误原文是排障唯一可见的线索）。
func (s *Service) tripKnowledgeBreaker(err error) {
	now := time.Now()
	s.knMu.Lock()
	s.knOpenTill = now.Add(mechops.KnowledgeBreakerWindow)
	logIt := now.Sub(s.knWarnAt) >= time.Minute
	if logIt {
		s.knWarnAt = now
	}
	s.knMu.Unlock()
	if logIt {
		s.log.Warn("mechops: knowledge vector search degraded to keyword",
			"degraded", mechops.DegradedQdrantUnavailable,
			"breaker_window", mechops.KnowledgeBreakerWindow.String(),
			"err", err)
	}
}

// knowledgeSearchTerms 是检索侧的切词（比 LIKE 侧多一步：**保留整串**）。
//
// 向量检索用整串（语义模型自己会处理），关键词检索用词。两者都需要，所以
// 这里返回词表，而调用 embed 的地方直接用原串。
func knowledgeSearchTerms(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	out := []string{}
	seen := make(map[string]struct{})
	for _, term := range strings.FieldsFunc(trimmed, func(r rune) bool {
		switch r {
		case ' ', '\t', '\n', '\r', ',', '，', '、', ';', '；', '/', '|', '(', ')', '（', '）', '?', '？', '!', '！':
			return true
		}
		return false
	}) {
		v := strings.TrimSpace(term)
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// scoreKeywordHits 是关键词档的"打分"与**证据判据**。
//
// 为什么关键词模式不套 0.62：LIKE 命中没有相似度可言，硬套一个数只是把
// "similarity 0.4 < 0.62" 翻译成"分数 40 < 62"，等于**降级之后永远拒答** ——
// 而"Qdrant 挂了就彻底不能用"正是这条降级要避免的事。
//
// 替换条件是语义化的：**至少 1 个查询词命中 title，或 ≥2 个查询词命中正文**。
// 这样"泵"这种单词查询不会因为命中一条无关条目就出答案（需要标题命中或正文里
// 至少两个词），而"栏杆机 不落杆"能命中（两个词都在正文里）。
func scoreKeywordHits(rows []*mechops.KnowledgeEntry, terms []string) []knowledgeHit {
	hits := make([]knowledgeHit, 0, len(rows))
	for _, row := range rows {
		if row == nil {
			continue
		}
		titleHits := 0
		for _, term := range terms {
			if strings.Contains(row.Title, term) {
				titleHits++
			}
		}
		bestAnchor := ""
		bestBody := 0
		for _, anchor := range mechops.AllKnowledgeAnchors() {
			text := row.AnchorText(anchor)
			if strings.TrimSpace(text) == "" {
				continue
			}
			body := 0
			for _, term := range terms {
				if strings.Contains(text, term) {
					body++
				}
			}
			if body > bestBody {
				bestBody, bestAnchor = body, anchor
			}
		}
		if titleHits == 0 && bestBody < 2 {
			continue // 不足以作为处置依据
		}
		if bestAnchor == "" {
			bestAnchor = mechops.KnowledgeAnchorSymptom
		}
		// 分数只用于排序（关键词模式的拒答不看它）：标题命中权重更高，因为
		// 标题是"这条知识讲的是什么"的浓缩。
		score := float64(titleHits)*2 + float64(bestBody)
		hits = append(hits, knowledgeHit{entry: row, anchor: bestAnchor, score: score})
	}
	// 排序：分高者先；同分按 entry_code 稳定排序（否则同一查询两次顺序不同，
	// 引用编号会跳）。
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].entry.EntryCode < hits[j].entry.EntryCode
	})
	return hits
}

// dedupeAndSortKnowledgeHits 按 (entry_code, anchor) 去重并排序。
//
// 为什么不按 entry 去重：一条知识的"症状"与"处置步骤"是**两段独立可引用的
// 证据**（这正是本设计不复用平台 knowledge.Search 的理由之一 —— 它的
// SearchHit 连命中的是哪一段都不携带）。答案最多带 3 段，去重到条目会把
// "同一条知识的两段"折叠成一段，反而降低信息量。
func dedupeAndSortKnowledgeHits(hits []knowledgeHit) []knowledgeHit {
	best := make(map[string]knowledgeHit, len(hits))
	order := make([]string, 0, len(hits))
	for _, h := range hits {
		key := h.entry.EntryCode + "|" + h.anchor
		cur, ok := best[key]
		if !ok {
			order = append(order, key)
			best[key] = h
			continue
		}
		if h.score > cur.score {
			best[key] = h
		}
	}
	out := make([]knowledgeHit, 0, len(order))
	for _, key := range order {
		out = append(out, best[key])
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].score > out[j].score
	})
	return out
}

// ---------------------------------------------------------------------------
// §六、拒答与答案（纯函数，可表驱动测）
// ---------------------------------------------------------------------------

// DecideRefusal 是"无证据拒答"的**唯一**判据。
//
// vector：0 命中 → no_evidence；top1 < KnowledgeMinScore → below_threshold。
// keyword：0 命中 → no_evidence；**命中即算证据**（不套阈值，理由见
// scoreKeywordHits）。
//
// 它是纯函数（同样的输入永远同一个输出，不查库、不看时间），因为这条判据是
// 本期最容易被做成"看起来对"的一处：放进编排里就只能端到端测，而端到端测
// 需要真 Qdrant。
func DecideRefusal(mode string, hits []knowledgeHit) Refusal {
	if len(hits) == 0 {
		return Refusal{
			Refused: true,
			Reason:  mechops.RefusalNoEvidence,
			// 拒答必须给下一步（R-C-3）：只说"没有答案"会让人以为系统坏了。
			Message: "知识库中没有与该故障匹配的已发布条目，本次不作答。" +
				"若你刚处置完类似故障，可在工单复盘时提交一条知识候选。",
		}
	}
	if mode == mechops.RetrievalModeKeyword {
		return Refusal{Refused: false}
	}
	if hits[0].score < mechops.KnowledgeMinScore {
		return Refusal{
			Refused: true,
			Reason:  mechops.RefusalBelowThreshold,
			Message: fmt.Sprintf("有 %d 条相关度不足的条目（最高 %.2f < %.2f），已附在下方供参考，"+
				"但不足以作为处置依据。建议补充故障码或设备类型后重试。",
				len(hits), hits[0].score, mechops.KnowledgeMinScore),
		}
	}
	return Refusal{Refused: false}
}

// BuildAnswer 从命中生成答案与引用。
//
// 三条强约束：
//
//  1. **`answer.sections[k]` 与 `citations[k]` 一一对应**（同一个 hits 切片
//     派生）—— 这就是"引用准确率 100%"的结构性保证。
//  2. **拒答 ⇒ answer == nil**。拒答不等于隐瞒线索（below_threshold 仍返回
//     citations），但**绝不能**被当成答案：一个非 nil 的 answer 在前端就是
//     "有答案"。
//  3. **weak 只在 below_threshold 时置 true**：no_evidence 时 citations 是
//     空的（没有线索可给），而"有线索但不够"才是 weak 的语义。
func BuildAnswer(mode string, hits []knowledgeHit, refusal Refusal) (*KnowledgeAnswer, []KnowledgeCitation) {
	citations := make([]KnowledgeCitation, 0, len(hits))
	var answer *KnowledgeAnswer
	if !refusal.Refused {
		answer = &KnowledgeAnswer{Mode: mechops.AnswerModeExtractive,
			Sections: make([]KnowledgeSection, 0, len(hits))}
	}
	weak := refusal.Refused && refusal.Reason == mechops.RefusalBelowThreshold
	for _, h := range hits {
		text := h.entry.AnchorText(h.anchor)
		heading := mechops.KnowledgeAnchorHeading(h.anchor)
		if answer != nil {
			answer.Sections = append(answer.Sections, KnowledgeSection{
				EntryCode: h.entry.EntryCode,
				Anchor:    h.anchor,
				Heading:   heading,
				Text:      text,
			})
		}
		citations = append(citations, KnowledgeCitation{
			EntryCode: h.entry.EntryCode,
			Title:     h.entry.Title,
			Version:   h.entry.Version,
			Anchor:    h.anchor,
			Heading:   heading,
			Snippet:   snippet(text, 160),
			URL:       knowledgeCitationURL(h.entry.EntryCode, h.anchor),
			Weak:      weak,
		})
	}
	return answer, citations
}

// knowledgeCitationURL 是引用的深链接（带锚点，落到详情页对应段落）。
func knowledgeCitationURL(entryCode, anchor string) string {
	return "/mechops/knowledge?code=" + entryCode + "#" + anchor
}

// snippet 截断一段文本用于引用摘要（按 rune，不切断汉字）。
func snippet(text string, max int) string {
	trimmed := strings.TrimSpace(text)
	if utf8.RuneCountInString(trimmed) <= max {
		return trimmed
	}
	runes := []rune(trimmed)
	return string(runes[:max]) + "…"
}

// ---------------------------------------------------------------------------
// §七、根因端口（实现 T-31 冻结的契约，root_cause_uc.go 一个字符不改）
// ---------------------------------------------------------------------------

// SuggestRootCauses 实现 RootCauseKnowledgePort。
//
// 两条与端点出口**故意不同**的语义：
//
//  1. **不返回拒答段**：空切片就是"没命中"（端口注释：「空列表表示知识库没
//     命中，不是错误」）。把 below_threshold 也变成空切片是对的 —— 根因算法
//     的 Score 过滤（mergeKnowledge 丢弃 Score<=0）本来就会丢掉弱候选，而
//     "弱候选"在这里的等价物是低分，不是"拒答"。
//  2. **降级成功不返回 error**：只有"两种检索都查不了"才返回 error。这条不写
//     清楚，会把"向量库挂了但我们用关键词查到了"记成知识不可用，从而污染
//     根因算法的降级轴（DegradedKnowledgeUnavailable）。
func (s *Service) SuggestRootCauses(ctx context.Context, q RootCauseKnowledgeQuery) ([]KnowledgeCandidate, error) {
	if s.dep.KnowledgeRepo == nil {
		return nil, fmt.Errorf("%w: mechops.knowledge_not_wired", errs.ErrNotWiredYet)
	}
	limit := q.Limit
	if limit <= 0 || limit > RootCauseMaxN {
		limit = RootCauseMaxN
	}
	// 症状锚点的查询没有故障码：此时用 Keyword 走语义/关键词检索，靠
	// resource_type 收窄。FaultFamily 不参与检索过滤 —— 它是聚合键，用它当
	// 候选键会让 Top-5 退化成同一族里 5 条"分身排队"（T-31 的裁定 Q-1）。
	keyword := strings.TrimSpace(q.Keyword)
	if keyword == "" {
		keyword = strings.TrimSpace(q.FaultCode)
	}
	outcome, err := s.retrieve(ctx, KnowledgeSearchQuery{
		Q:            keyword,
		FaultCode:    q.FaultCode,
		ResourceType: q.ResourceType,
		Limit:        limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]KnowledgeCandidate, 0, len(outcome.hits))
	seen := make(map[string]struct{}, len(outcome.hits))
	for _, h := range outcome.hits {
		if _, dup := seen[h.entry.EntryCode]; dup {
			continue
		}
		seen[h.entry.EntryCode] = struct{}{}
		out = append(out, KnowledgeCandidate{
			EntryCode:    h.entry.EntryCode,
			Title:        h.entry.Title,
			FaultCode:    h.entry.FaultCode,
			FaultFamily:  h.entry.FaultFamily,
			ResourceType: h.entry.ResourceType,
			Score:        Score100(outcome.mode, h.score),
			Citation:     knowledgeCitationURL(h.entry.EntryCode, h.anchor),
			// ResourceID 恒 0：本设计里知识条目是**类型级**的，从不绑定具体
			// 设备。猜一个 resource_id 会让 mergeKnowledge 把一条类型级知识合并
			// 进某台设备的候选行，并伪造出"这台设备有历史"的假象。
			ResourceID: 0,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// Score100 把检索分数映射成端口的 **int 0..100**。
//
// 两条必须对齐的细节（设计 §6.6）：
//
//  1. `mergeKnowledge` 丢弃 `Score <= 0` 的候选，所以"真命中 ⇒ Score ≥ 1"。
//     向量档用 `max(1, round(score*100))`，关键词档用固定 55（它没有相似度
//     可言，55 表达"中等相关"）。
//  2. **整数**而不是浮点：贡献值必须严格可加（浮点累加不可能保证 Σ == score），
//     而 Top-5 的排序建在这个可加性上。
func Score100(mode string, score float64) int {
	if mode == mechops.RetrievalModeKeyword {
		return 55
	}
	v := int(math.Round(score * 100))
	if v < 1 {
		return 1
	}
	if v > 100 {
		return 100
	}
	return v
}
