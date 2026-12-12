package mechops

// T-18 正式版 worker：症状落库与状态收敛（30s）。
//
// 与已有的 RunSymptomShadowLoop（1 小时）分工必须分清，它们是两个不同的东西：
//
//	RunSymptomShadowLoop  **预测**口径：如果按 (fa_id, fault_family) 聚合会怎样
//	                      —— 只读、不落库、每小时一次、给收敛比攒样本
//	RunSymptomLoop（本文件）**事实**口径：真的建/更新/收敛症状行，30s 一次
//
// 为什么是独立 worker 而不是挂进 evaluator（设计 §7.1 的三条理由）：
//  1. 收敛条件只依赖 alert_incidents 自身 → 天然可重入、可重放，不需要在
//     evaluator 里维护第三套内存态（它已有 lastFired / stormSeen）；
//  2. 用户处置（POST /alerts/{id}/resolve）与 sample_uc 也会让子告警恢复，只有
//     "扫库"能覆盖全部路径；
//  3. evaluator 在 Metrics == nil 时整个不跑（RunEvaluatorLoop 的 early return），
//     把症状挂上去会让"没有 Prometheus 的部署完全没有症状"。
//
// ⚠️ 必须挂在 cmd/ongrid/workers.go 的 advisory-lock 组里（与 RunFAStateLoop /
// RunSymptomShadowLoop 同组）：Pass A 是"先算后写"，多实例同时跑会让同一
// (FA, 族) 撞唯一键（靠 uniqueViolation 重试能活，但白烧写带宽）；Pass B/C 会写
// alert_events，并发跑会产生重复的 resolved/reopened 事件。
//
// ⚠️ **开关只 gate Pass A**（Config.SymptomWrite）：Pass B/C 永远跑。停掉 B/C 之后
// 残留的 open 症状永远不收敛 —— 那会让"回滚"这件事本身制造一批挂死的行
// （设计 §12-9 / §15.2 的回滚配方依赖这一点）。

import (
	"context"
	"time"
)

// RunSymptomLoop drives Pass A/B/C. ctx.Done() 是唯一退出条件。
//
// 端口没接上时返回 not-wired 而不是挂一个空转的循环：后者会让"症状数一直是 0"
// 看起来像"没有需要聚合的告警"。
//
// 第一拍**立即**执行（不等 30s）：进程重启后症状状态越快对齐越好，而重启后的
// 第一拍正是"最需要知道当前真相"的时刻。
func (s *Service) RunSymptomLoop(ctx context.Context) error {
	if err := s.requireSymptomWrite(); err != nil {
		return err
	}
	tick := time.NewTicker(SymptomAggregateTick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			// 正常返回 nil：取消不是错误（与 RunFAStateLoop 同一立场）。
			return nil
		default:
		}
		s.runSymptomOnce(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// runSymptomOnce 是一拍：先 A（绑定/建行），再 B/C（收敛）。
//
// 顺序有意义：A 先跑会让"这一拍刚建的症状"有机会在同拍的 B 里被判空。
// 反过来（B 先跑）会让新建的症状多挂 30s，而且在"证据刚恢复、症状刚建"的
// 边界上产生一次无意义的 resolved 抖动。
//
// **单拍错误一律不走上去**：一次 DB 抖动不该让 worker 退出（退出等于症状永远
// 停止收敛，而 exit code 只会出现在一次重启的日志里）。错误进日志、下一拍重试，
// 幂等让重试永远安全。
func (s *Service) runSymptomOnce(ctx context.Context) {
	res, err := s.AggregateSymptomsOnce(ctx, time.Now())
	if err != nil {
		s.log.Warn("mechops: symptom aggregate failed", "err", err)
	} else if res.Groups > 0 || res.Created > 0 || res.Updated > 0 {
		s.log.Info("mechops: symptom aggregate",
			"evidence", res.EvidenceScanned, "groups", res.Groups,
			"ready", res.Ready, "deferred", res.Deferred,
			"created", res.Created, "updated", res.Updated, "bound", res.Bound,
			"skipped_no_anchor", res.SkippedNoAnchor, "truncated", res.Truncated)
	}
	if _, err := s.ReconcileSymptomsOnce(ctx); err != nil {
		s.log.Warn("mechops: symptom reconcile failed", "err", err)
	}
}
