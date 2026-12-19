package mechops

import (
	"context"
	"fmt"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 规则治理的自动化（PRD FR-302 / FR-304，验收缺陷 P1-4 / P1-5）
//
// 两个洞，一个循环补齐：
//
//	① 「每个启用模板有唯一影子规则」——种子/新建的模板 generated_rule_id 是
//	   NULL，从来没人调 instantiate。于是"影子期跑两周"这件事根本没有数据。
//	② 「连续 7 天超预算 → 自动回 shadow」——EvaluateRuleStage 只被 HTTP
//	   handler 调，没有人点 action=evaluate 就永远不评估。
//
// 为什么放在 worker 而不是启动期一次性：两条都是**持续**的契约。模板会被
// 人建（PATCH 有自动实例化、POST 没有），阶段要靠每天重新算的统计量推进。
// 启动期补一次只解决"老库升级"，不解决"上线之后"。
//
// 单实例理由（与 workers.go 里其余有状态 worker 同一条）：两条路径都写库
// （upsert alert_rules / UPDATE lifecycle_stage），并发跑会产生重复的
// alert_rules 行与互相覆盖的 stage_reason。
// ---------------------------------------------------------------------------

// DefaultRuleGovernanceTick 是规则治理循环的周期。
//
// 15 分钟：判定里最短的时间粒度是"天"（14 天影子 / 7 天超预算），15 分钟
// 相对它是 0.1%；而每一拍的成本是"列出启用模板 × (一次标注聚合 + 一次噪声
// 统计 + 每中心一次索引扫描)"，模板数量是十级（种子 14 条 + 运营新增），
// 15 分钟足够便宜。更密没有收益，更疏会让"刚过 14 天"的规则多等几小时。
const DefaultRuleGovernanceTick = 15 * time.Minute

// InstantiateMissingRuleTemplates 给"启用但还没有影子规则"的模板补一条。
//
// 幂等的两层：本函数只挑 `generated_rule_id IS NULL` 的行；InstantiateRuleTemplate
// 自己也是幂等的（同一个 rule_key 走 UpsertMirrorRule，不会建第二行）。
// 所以这个函数可以被启动、每个 tick、任何实例重复调用。
//
// 单个模板失败不打断整轮（记 Warn 继续）：一条模板的表达式坏了（比如运营
// 手工改库改出的非法 PromQL），不该让其余 13 条影子规则补不上。
func (s *Service) InstantiateMissingRuleTemplates(ctx context.Context) (int, error) {
	if s.dep.Alerts == nil {
		return 0, fmt.Errorf("%w: alerts are not wired", errs.ErrNotWiredYet)
	}
	templates, err := s.dep.Alerts.EnabledRuleTemplates(ctx)
	if err != nil {
		return 0, err
	}
	created := 0
	for _, tpl := range templates {
		if tpl == nil || tpl.GeneratedRuleID != nil {
			continue
		}
		res, err := s.InstantiateRuleTemplate(ctx, tpl.ID)
		if err != nil {
			s.log.Warn("mechops: auto instantiate failed",
				"template", tpl.TemplateCode, "err", err)
			continue
		}
		if res != nil && res.Created {
			created++
			s.log.Info("mechops: shadow rule created for template",
				"template", tpl.TemplateCode, "rule_id", res.RuleID, "rule_key", res.RuleKey)
		}
	}
	return created, nil
}

// RunRuleGovernanceTick 跑一轮治理：先补齐影子规则，再评估每个启用模板的阶段。
//
// 返回本轮**真的动了阶段**的那些迁移（留痕用）。now 由调用方给，测试可注入。
//
// 顺序（先实例化再评估）不是随意的：一条刚补出影子规则的模板，它的
// stage_entered_at 是 NULL（或 candidate）→ NextStage 第一条就是"等人工确认"，
// 所以评估它不会产生任何迁移。先评估后实例化会让同一拍里两条路径都写同一行。
func (s *Service) RunRuleGovernanceTick(ctx context.Context, now time.Time) ([]*RuleStageTransition, error) {
	if s.dep.Alerts == nil || s.dep.RuleStages == nil {
		return nil, fmt.Errorf("%w: rule governance is not wired", errs.ErrNotWiredYet)
	}
	if created, err := s.InstantiateMissingRuleTemplates(ctx); err != nil {
		// 实例化失败不挡阶段评估：两件事各自独立（评估只读现有阶段与统计量）。
		s.log.Warn("mechops: rule template instantiate pass failed", "err", err)
	} else if created > 0 {
		s.log.Info("mechops: instantiated missing shadow rules", "created", created)
	}
	templates, err := s.dep.Alerts.EnabledRuleTemplates(ctx)
	if err != nil {
		return nil, err
	}
	moved := make([]*RuleStageTransition, 0)
	for _, tpl := range templates {
		if tpl == nil || tpl.TemplateCode == "" {
			continue
		}
		tr, err := s.EvaluateRuleStage(ctx, tpl.TemplateCode, now)
		if err != nil {
			s.log.Warn("mechops: rule stage evaluation failed",
				"template", tpl.TemplateCode, "err", err)
			continue
		}
		if tr == nil || tr.From == tr.To {
			continue
		}
		moved = append(moved, tr)
		// 系统推进的阶段变化只记 slog，不写 audit_logs —— AuditPort 是只读端口
		// （permissions_uc.go 的审计查询），biz 没有写审计行的通道；而"谁把
		// 规则推上线"这个问题属于人的动作（HTTP 上的 action=promote），自动
		// 降级行的缺失不影响它。偏差已登记在交付说明里。
		s.log.Info("mechops: rule stage moved",
			"rule", tr.RuleKey, "from", tr.From, "to", tr.To,
			"reason", tr.Reason, "detail", tr.Detail)
	}
	return moved, nil
}

// RunRuleGovernanceLoop 周期性执行 RunRuleGovernanceTick。
//
// 第一件事是**立刻跑一拍**（不等第一个 tick）：启动期补实例化就是靠它 ——
// 老库升级后重启，本该在启动这一刻把 13 条模板的影子规则补齐，而不是让运维
// 先等 15 分钟。这同时回答了"为什么自动实例化不在 bootstrap 里另写一段"：
// 那是同一件事的第二个入口，两个入口迟早会对不齐。
func (s *Service) RunRuleGovernanceLoop(ctx context.Context) error {
	if s.dep.Alerts == nil || s.dep.RuleStages == nil {
		return fmt.Errorf("%w: rule governance is not wired", errs.ErrNotWiredYet)
	}
	run := func() {
		if _, err := s.RunRuleGovernanceTick(ctx, time.Now().UTC()); err != nil {
			s.log.Warn("mechops: rule governance tick failed", "err", err)
		}
	}
	run()
	ticker := time.NewTicker(DefaultRuleGovernanceTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// 退出条件：取消不是错误。
			return nil
		case <-ticker.C:
			run()
		}
	}
}
