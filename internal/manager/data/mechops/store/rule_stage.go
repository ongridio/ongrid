package store

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 告警规则生命周期三列（FR-403 治理 / T-19）
//
// 这三列（lifecycle_stage / stage_entered_at / stage_reason）与规则内容分开写：
// UpdateRuleTemplate 是"规则编辑器保存"那条路径，**不含**这三列；这里是一对窄
// 读/窄写。合并会把两件事搅在一起 —— 编辑器每保存一次阈值就把阶段打回
// candidate，等于每次调参都要重走两周影子期（比没有阶段还糟）。
//
// 分层：data → biz 是 .go-arch-lint.yml 里 manager_data 明确允许的方向
// （mayDependOn 含 manager_biz），所以这里直接返回 biz.RuleStageState，
// 不需要把类型挪进 model。
// ---------------------------------------------------------------------------

// GetRuleStage reads the three lifecycle columns of one rule template.
//
// 没有记录（或三列都是空/默认值）时返回 candidate + 零值 EnteredAt：
// "一条还没进过任何阶段的规则"就是候选态，这正是 biz.NextStage 期待的输入
// （零值 EnteredAt → 不推进 → 等人工确认）。
func (r *Repo) GetRuleStage(ctx context.Context, ruleKey string) (*biz.RuleStageState, error) {
	if ruleKey == "" {
		return nil, fmt.Errorf("%w: rule key is required", errs.ErrInvalid)
	}
	var row struct {
		TemplateCode   string
		LifecycleStage string
		StageEnteredAt *time.Time
		StageReason    string
		UpdatedAt      time.Time
	}
	err := r.ctx(ctx).Model(&mechops.RuleTemplate{}).
		Select("template_code, lifecycle_stage, stage_entered_at, stage_reason, updated_at").
		Where("template_code = ? AND delete_marker = 0", ruleKey).
		Take(&row).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			// 规则不存在 → 仍然返回 candidate，而不是报错。
			//
			// 这是刻意的：调用方（EvaluateRuleStage / PromoteToShadow）拿到的
			// 是一份"这条规则现在的阶段"，而"没有这条规则"与"还没进过任何阶段"
			// 在推进逻辑上是同一件事 —— 都由后面的写回/notFound 收口。对不存在的
			// 规则做人工动作时，SetRuleStage 的 RowsAffected=0 会给 404。
			return &biz.RuleStageState{RuleKey: ruleKey, Stage: biz.StageCandidate}, nil
		}
		return nil, err
	}
	st := &biz.RuleStageState{
		RuleKey: row.TemplateCode, Stage: row.LifecycleStage,
		Reason: row.StageReason, UpdatedAt: row.UpdatedAt,
	}
	if row.StageEnteredAt != nil {
		st.EnteredAt = *row.StageEnteredAt
	}
	return st, nil
}

// SetRuleStage updates ONLY the three lifecycle columns.
//
// 用 map 而不是 struct：Updates(struct) 会跳过零值字段，而"清空 stage_reason"
// 和"把 stage_entered_at 写成零值"都是合法操作 —— struct 形式会静默不写，
// 留下上一次的原因。map 表达的是"这三列就是要变成这样"，与操作者意图一致。
func (r *Repo) SetRuleStage(ctx context.Context, st *biz.RuleStageState) error {
	if st == nil || st.RuleKey == "" {
		return fmt.Errorf("%w: rule key is required", errs.ErrInvalid)
	}
	updates := map[string]any{
		"lifecycle_stage":  st.Stage,
		"stage_entered_at": st.EnteredAt,
		"stage_reason":     st.Reason,
	}
	res := r.ctx(ctx).Model(&mechops.RuleTemplate{}).
		Where("template_code = ? AND delete_marker = 0", st.RuleKey).
		Updates(updates)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return notFoundOr(gorm.ErrRecordNotFound, "rule template")
	}
	return nil
}
