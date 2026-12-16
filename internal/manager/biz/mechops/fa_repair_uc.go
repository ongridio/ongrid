package mechops

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 一次性数据修复：退役设备仍然挂在功能体上（r44 / P1-03 / §六）
//
// 背景：r43 的 releaseResourceBindings 在**退役那一刻**就把设备移出功能体，
// 但存量数据里仍可能有"退役 ∧ 活成员"的行（47 上是 1 行：fa 7 / resource 13）。
// 它会让功能体的活成员数虚高、让 state/state_reason 由一台已经不存在的设备
// 决定 —— 而用户看到的是"成员 6、状态 down"，没人能解释。
//
// PRD 的裁定（D-3 / D-r44-4）是**打标保留 + 一次性修复**，而不是改
// DeriveFAState 的语义：算法里跳过退役成员，会让"6 个成员只算 5 个"变成新的
// 解释负担，而真正的闭环是"退役即移出"（r43 已有）+ "禁止退役设备入成员"
// （AddFAMember 的 400 守卫）+ 本文件的一次性修复。
//
// 三条硬约束：
//
//	① **永不对 state 写 SQL**：只走 DeleteMember + evaluateOneFA，让状态由
//	   DeriveFAState 重算（R-2）。
//	② 判据与 releaseResourceBindings 同一句话：`count-1 >= max(min_required,
//	   FaMemberMin)`，低于它**不移出**（进了 skipped 并发 warning）。
//	③ 天然幂等：删掉的那行 delete_marker != 0，第二次跑 candidates 为空、
//	   detached=0、HTTP 200。没有"按 id 记状态"的额外机制，也不需要。
//
// 这是运维动作（curl / 脚本），不提供前端入口：它写的是生产数据，而"该不该
// 移出"的判断已经由②的判据给出，人工核对 dry-run 即可。
// ---------------------------------------------------------------------------

// FaRetiredPurgeCandidate 是"一台退役设备 + 它挂着的那个功能体"的判定结果。
//
// state_before / state_reason_before 与 state_after / state_reason_after 成对给出：
// 前者是修复前的基线（PRD 断言 ④ 要的"修复前值"），后者只在 apply 且重算成功后
// 回填 —— dry-run 时它们是空串（**不是**填当前值），否则"dry-run 与 apply
// 的区别"就看不出来了。
type FaRetiredPurgeCandidate struct {
	FaID              uint64 `json:"fa_id"`
	FaCode            string `json:"fa_code"`
	ResourceID        uint64 `json:"resource_id"`
	ResourceCode      string `json:"resource_code"`
	ResourceName      string `json:"resource_name"`
	LifecycleState    string `json:"lifecycle_state"`
	MemberCount       int64  `json:"member_count"`
	MinRequired       int    `json:"min_required"`
	WillDetach        bool   `json:"will_detach"`
	StateBefore       string `json:"state_before"`
	StateReasonBefore string `json:"state_reason_before"`
	StateAfter        string `json:"state_after"`
	StateReasonAfter  string `json:"state_reason_after"`
}

// FaRetiredPurgeResult is GET/POST /fa/members/purge-retired 的回执（A6）。
//
//	scanned   参与扫描的**活成员行**数（47 上 89 台）
//	candidates 命中"退役 ∧ 活成员"的行（47 上 1 行）
//	detached  这次真的删掉的行数（dry-run 恒为 0）
//	skipped   命中但**不能安全移出**的行数（低于 min_required）或删除失败的行数
type FaRetiredPurgeResult struct {
	DryRun     bool                      `json:"dry_run"`
	Scanned    int                       `json:"scanned"`
	Detached   int                       `json:"detached"`
	Skipped    int                       `json:"skipped"`
	Candidates []FaRetiredPurgeCandidate `json:"candidates"`
	Warnings   []string                  `json:"warnings"`
}

// purgeFAScanPageSize 是扫描功能体时每页取多少台。
//
// 用 ListFAs 的分页而不是新开一个"列全部 FA"的端口方法：47 上 19 个功能体，
// 一次调用就够；这是一次性运维动作，不在热路径。Page.Normalize 的上限是 200，
// 所以这里写 200 并循环翻页（兼容将来 FA 变多）。
const purgeFAScanPageSize = 200

// purgeFAScanMaxPages 给翻页一个硬上限：端口实现若忽略分页（测试替身常见），
// 没有它就会无限循环 —— 一次性修复脚本卡死在死循环里比"少扫几张单"坏得多。
const purgeFAScanMaxPages = 100

// PurgeRetiredFAMembers 一次性移出"已退役却仍是活成员"的设备（r44 / P1-03 / A6）。
//
// dryRun=true 时**一行都不写**（不 DeleteMember、不重算状态），只回候选与判据；
// 调用方核对 candidates 与本文件头 ② 的判据之后再跑 dryRun=false。
//
// reason 必填（400）：这是一次写生产数据的动作，审计里必须留下"为什么"。
//
// 只碰 mechops_fa_members（软删）+ functional_assets 的状态重算 + 审计，
// **不碰**资源 / 采集目标 / 工单 / 告警 —— 那些是退役那一刻已经做过的副作用
// （releaseResourceBindings），重复做一遍会把别人改过的东西又改回去。
func (s *Service) PurgeRetiredFAMembers(ctx context.Context, sc Scope, dryRun bool, reason string) (*FaRetiredPurgeResult, error) {
	if err := s.requireFA(); err != nil {
		return nil, err
	}
	if s.dep.Resources == nil {
		return nil, fmt.Errorf("%w: resources are not wired", errs.ErrNotWiredYet)
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, invalid("reason is required: this endpoint writes production data")
	}
	// apply 需要重算状态；端口没装配时**先拒绝**，而不是删完成员再发现算不了
	// —— 那会留下一行"成员少了、状态还是旧的"的中间态，且没人知道该不该重跑。
	if !dryRun && s.dep.FAState == nil {
		return nil, fmt.Errorf("%w: fa state feed is not wired", errs.ErrNotWiredYet)
	}

	domains, _ := domFilter(sc)
	out := &FaRetiredPurgeResult{
		DryRun:     dryRun,
		Candidates: []FaRetiredPurgeCandidate{},
		Warnings:   []string{},
	}
	cfg := FAStateLoopDefaults()
	pending := make(map[uint64]FAStatePending)
	now := time.Now()

	for page := 1; page <= purgeFAScanMaxPages; page++ {
		fas, _, err := s.dep.FA.ListFAs(ctx, FaQuery{
			Page:    Page{Page: page, PageSize: purgeFAScanPageSize},
			Domains: domains,
		})
		if err != nil {
			return nil, err
		}
		if len(fas) == 0 {
			break
		}
		for _, fa := range fas {
			if fa == nil {
				continue
			}
			members, err := s.dep.FA.ListMembers(ctx, fa.ID)
			if err != nil {
				out.Warnings = append(out.Warnings, fmt.Sprintf("读取功能体 %s 的成员失败：%v", fa.FaCode, err))
				continue
			}
			for _, member := range members {
				if member == nil {
					continue
				}
				out.Scanned++
				cand, keep := s.purgeCandidateFor(ctx, fa, member, dryRun, out, &cfg, pending, now)
				if !keep {
					continue
				}
				out.Candidates = append(out.Candidates, cand)
			}
		}
		if len(fas) < purgeFAScanPageSize {
			break
		}
	}
	return out, nil
}

// purgeCandidateFor 判定并（apply 时）执行一条候选。
//
// 返回 keep=false 表示这一行不是候选（设备还在役，或设备读不到 —— 读不到时
// 只留一条 warning、不动数据：修复动作宁可漏也不猜）。
//
// 逐行而不是批量：`count` 必须在删掉前读（每删一台，同一功能体的计数器就变），
// 所以判据天然是串行读的。47 上扫描 89 行、命中 1 行，成本可以忽略。
func (s *Service) purgeCandidateFor(
	ctx context.Context,
	fa *mechops.FunctionalAsset,
	member *mechops.FaMember,
	dryRun bool,
	out *FaRetiredPurgeResult,
	cfg *FAStateLoopConfig,
	pending map[uint64]FAStatePending,
	now time.Time,
) (FaRetiredPurgeCandidate, bool) {
	res, err := s.dep.Resources.GetResource(ctx, member.ResourceID)
	if err != nil || res == nil {
		out.Warnings = append(out.Warnings, fmt.Sprintf(
			"功能体 %s 的成员 #%d 读取台账失败：%v", fa.FaCode, member.ResourceID, err))
		return FaRetiredPurgeCandidate{}, false
	}
	if res.LifecycleState != mechops.LifecycleRetired {
		return FaRetiredPurgeCandidate{}, false
	}

	count, cerr := s.dep.FA.CountMembers(ctx, fa.ID)
	if cerr != nil {
		out.Warnings = append(out.Warnings, fmt.Sprintf("读取功能体 %s 的成员数失败：%v", fa.FaCode, cerr))
		out.Skipped++
		return FaRetiredPurgeCandidate{
			FaID: fa.ID, FaCode: fa.FaCode,
			ResourceID: res.ID, ResourceCode: res.ResourceCode, ResourceName: res.Name,
			LifecycleState: res.LifecycleState,
			StateBefore:    fa.State, StateReasonBefore: fa.StateReason,
		}, true
	}
	// 与 releaseResourceBindings 同一判据（resource_context_uc.go）：下限取实例
	// 自己的 min_required 与全局 FaMemberMin 的较大者。
	floor := fa.MinRequired
	if floor < mechops.FaMemberMin {
		floor = mechops.FaMemberMin
	}
	cand := FaRetiredPurgeCandidate{
		FaID: fa.ID, FaCode: fa.FaCode,
		ResourceID: res.ID, ResourceCode: res.ResourceCode, ResourceName: res.Name,
		LifecycleState:    res.LifecycleState,
		MemberCount:       count,
		MinRequired:       floor,
		WillDetach:        count-1 >= int64(floor),
		StateBefore:       fa.State,
		StateReasonBefore: fa.StateReason,
	}
	if !cand.WillDetach {
		out.Skipped++
		out.Warnings = append(out.Warnings, fmt.Sprintf(
			"功能体 %s 至少保留 %d 台成员（现有 %d 台），未移出退役设备 %s",
			fa.FaCode, floor, count, res.ResourceCode))
		return cand, true
	}
	if dryRun {
		// dry-run 只回答"会做什么"：不删、不重算、state_after 留空。
		return cand, true
	}
	if err := s.dep.FA.DeleteMember(ctx, fa.ID, res.ID); err != nil {
		out.Skipped++
		out.Warnings = append(out.Warnings, fmt.Sprintf(
			"移出功能体 %s 的退役设备 %s 失败：%v", fa.FaCode, res.ResourceCode, err))
		return cand, true
	}
	out.Detached++
	// 状态只由 DeriveFAState 重算（R-2：永远不直写 state）。pending 由本次调用
	// 持有：一次性动作里每台 FA 只评估一次，没有抖动抑制的跨拍状态可继承。
	if err := s.evaluateOneFA(ctx, *cfg, pending, fa, now); err != nil {
		out.Warnings = append(out.Warnings, fmt.Sprintf(
			"功能体 %s 移出成员 %s 后状态重算失败：%v", fa.FaCode, res.ResourceCode, err))
		return cand, true
	}
	cand.StateAfter = fa.State
	cand.StateReasonAfter = fa.StateReason
	return cand, true
}
