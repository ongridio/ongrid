package store

// ---------------------------------------------------------------------------
// T-48 AI 评测台 / 证据卡 / 一键回退的存储侧
//
// 三条纪律（与 store/ai_eval.go 的六条并存，不冲突）：
//
//  1. **结果表仍然只有 INSERT / SELECT**。本文件没有任何一行 Update / Delete
//     落到 `mechops_anomaly_results` 上 —— 金标行与证据卡行都走既有的
//     `InsertAnomalyResults`（`ON CONFLICT DO NOTHING`），幂等由唯一索引
//     `uk_anomaly_result(model_id, subject_type, subject_id)` 保证。
//     唯一被 UPDATE 的表是 **`mechops_anomaly_models`**（模型注册表的
//     stage / enabled / stage_entered_at），那正是 `governance:write` 的语义
//     （"批准上线/下线"），与"结果表 append-only"是两件事。
//  2. **零新表、零新列**：`SetAnomalyModelStage` 只写既有的三列 + updated_at。
//     审计要的 `reason` 进 `audit_logs` 的 payload，**不进模型表**（它没有那一
//     列，而本期冻结了"0 新列"）。
//  3. **跨方言三禁**：不在 SQL 里解析 JSON、不用方言日期函数、不用 CAST。
//     `payload_json` 的解析全在 biz（`payload` 是 Go 侧反序列化的）。
// ---------------------------------------------------------------------------

import (
	"context"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// SetAnomalyModelStage 是**唯一**写模型 stage / enabled 的地方（一条 UPDATE）。
//
// 一条 UPDATE 而不是"先查后写"：回退是止损按钮，它必须是一次原子的写。四个被
// 写的列：
//
//	stage            阶段闭集之一（调用方已判过合法性）
//	enabled          回退/退场置 false（worker 下一拍不跑 ⇒ 没有新的观测行）
//	stage_entered_at 进入本阶段的时刻（**UTC**）—— "影子 2 周"从这里重新算，
//	                 所以"退一下马上又上"必须重新攒两周（不许绕回）
//	updated_at       审计回溯只有这一列
//
// **不写 model_version / params_json / params_hash**：那三个是"参数变了"的
// 产物，与阶段无关（改参数 = model_version+1 是另一条路径，本期不做）。
//
// RowsAffected == 0 时调用方必须报 404（`model_code` 不存在），**不假装成功**：
// 一次"看起来成功但谁也没动"的回退，比一次 404 危险得多。
func (r *Repo) SetAnomalyModelStage(ctx context.Context, modelCode, stage string, enabled bool, reason string, now time.Time) (biz.ModelStageWrite, error) {
	_ = reason // 只进审计（模型表没有 reason 列，本期零新列）
	at := now.UTC()
	res := r.ctx(ctx).Model(&mechops.AnomalyModel{}).
		Where("model_code = ?", modelCode).
		Updates(map[string]any{
			"stage":            stage,
			"enabled":          enabled,
			"stage_entered_at": at,
			"updated_at":       at,
		})
	if res.Error != nil {
		return biz.ModelStageWrite{}, res.Error
	}
	return biz.ModelStageWrite{
		ModelCode:      modelCode,
		Stage:          stage,
		Enabled:        enabled,
		StageEnteredAt: at,
		RowsAffected:   res.RowsAffected,
	}, nil
}

// CountUnattributedEvalCases 数 `model_id = 0` 的金标行（300 条知识问答）。
//
// 为什么不用 `CountEvalCases`：它的 `JOIN mechops_anomaly_models m ON
// m.id = r.model_id` 是**故意**的 INNER JOIN —— `model_id=0` 匹配不到任何模型
// 行，所以问答金标天然不进任何 kind 的分母（这正是我们要的，见
// model/mechops/ai_eval_gate.go 的文件头第 3 条）。代价是问答面必须自己数。
func (r *Repo) CountUnattributedEvalCases(ctx context.Context, subjectType string) (int, error) {
	db := r.ctx(ctx).Table("mechops_anomaly_results").
		Where("model_id = ? AND subject_type = ?", 0, subjectType)
	var n int64
	if err := db.Count(&n).Error; err != nil {
		return 0, err
	}
	return int(n), nil
}

// ListAnomalyResultsByModel 读一个模型 + 一个 subject_type 的行（subject_id 升序）。
//
// 升序而不是"最新在前"：金标集是 1..N 的序号，卡是 1..M 的跑批号 —— 两个都
// 按序号读才有"同一序列"的语义（倒序读会让 `next_seq` 的推导多一次排序）。
//
// **不做 total 计数**：调用方（评测台）关心的是"这几行"，而不是"一共多少行"；
// 多一次 COUNT 只是多一次全表扫。limit <= 0 或超过硬上限时取硬上限。
func (r *Repo) ListAnomalyResultsByModel(ctx context.Context, modelID uint64, subjectType string, limit int) ([]mechops.AnomalyResult, error) {
	if limit <= 0 || limit > biz.AnomalyResultListLimit {
		limit = biz.AnomalyResultListLimit
	}
	out := []mechops.AnomalyResult{}
	if err := r.ctx(ctx).
		Where("model_id = ? AND subject_type = ?", modelID, subjectType).
		Order("subject_id ASC").
		Limit(limit).
		Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}
