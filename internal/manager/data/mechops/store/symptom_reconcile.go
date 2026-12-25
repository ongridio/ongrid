package store

// T-18 正式版：症状行的状态收敛（Pass B 空症状收敛 + Pass C 证据增量重开）。
//
// 两个 pass 都是**幂等**的、**无内存状态**的：输入只有 alert_incidents 一张表，
// 所以进程重启、重放、多实例都不会改变结果（设计 §5.2）。
//
// ⚠️ **MySQL 1093 陷阱（本文件最重要的一条）**：MySQL **不允许**
//
//	UPDATE alert_incidents SET ... WHERE id IN (SELECT ... FROM alert_incidents)
//
// ——错误 1093 "You can't specify target table for update in FROM clause"。SQLite
// 完全允许，所以这类 bug 在 SQLite 测试里**永远跑不出来**（设计 §12-7 / R-13）。
// 因此两个 pass 一律"先 SELECT 出一批 id，再 `WHERE id IN (...)`"；重开那条甚至
// 不需要子查询（先 SELECT 出 (症状 id, 新证据最早时间) 再逐行 UPDATE）。
//
// 谁来计算：**独立 worker（RunSymptomLoop，30s），不放 evaluator**。三条理由：
//  1. 收敛条件只依赖 alert_incidents 自身 → 天然可重入、可重放，不需要在
//     evaluator 里维护第三套内存态（它已有 lastFired / stormSeen）；
//  2. 用户处置（POST /alerts/{id}/resolve）与 sample_uc 也会让子告警恢复，只有
//     "扫库"能覆盖全部路径；
//  3. evaluator 在 Metrics == nil 时整个不跑（RunEvaluatorLoop 的 early return），
//     把症状挂上去会让"没有 Prometheus 的部署完全没有症状"。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
)

// ReconcileSymptoms 跑一轮状态收敛，返回实际发生的行数。
//
// 执行顺序有意义：先 B（收敛空症状）再 C（重开）。反过来会让"上一拍刚被 B 收敛、
// 这一拍又有新证据补进来"的组在同一个 tick 里被 resolved 又立刻 reopen，写出两条
// 互相矛盾的事件。B 在前时，C 只在"确实存在晚于 resolved_at 的活跃证据"时动手。
func (r *Repo) ReconcileSymptoms(ctx context.Context, limit int) (biz.SymptomReconcile, error) {
	var out biz.SymptomReconcile
	if limit <= 0 {
		limit = biz.SymptomReconcileLimit
	}
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		resolved, truncated, err := resolveEmptySymptoms(tx, limit)
		if err != nil {
			return err
		}
		out.Resolved = resolved
		out.Truncated = truncated
		reopened, more, err := reopenWithNewEvidence(tx, limit)
		if err != nil {
			return err
		}
		out.Reopened = reopened
		if more {
			out.Truncated = true
		}
		return nil
	})
	if err != nil {
		return biz.SymptomReconcile{}, err
	}
	return out, nil
}

// resolveEmptySymptoms 是 Pass B：没有任何"活跃子行"的症状 → resolved。
//
// 第一步只取 id（`NOT EXISTS` 子查询在 SELECT 里是完全合法的，1093 只针对
// UPDATE/DELETE 的目标表）。第二步按 id 更新 —— 两步之间多出来的那一拍延迟是
// 可以接受的：症状是"已经没有任何活跃证据"的行，晚 30s 收敛不影响任何人。
//
// "活跃子行"的定义是 `status <> 'resolved'`，**不是** `parent_id IS NOT NULL`：
// 症状 resolved 之后证据行保留 parent_id（历史可追溯），如果把"有子行"当成
// "还活着"，症状永远收敛不了。
func resolveEmptySymptoms(tx *gorm.DB, limit int) (int, bool, error) {
	type idRow struct {
		ID uint64 `gorm:"column:id"`
	}
	var picked []idRow
	if err := tx.Table("alert_incidents s").
		Select("s.id AS id").
		Where("s.scope = ? AND s.deleted_at IS NULL", "mechops").
		Where("s.scope_type = ?", biz.SymptomScopeTypeFA).
		Where("s.status <> ?", alertmodel.StatusResolved).
		Where(`NOT EXISTS (
			SELECT 1 FROM alert_incidents c
			 WHERE c.parent_id = s.id AND c.deleted_at IS NULL AND c.status <> ?
		)`, alertmodel.StatusResolved).
		Order("s.id ASC").
		Limit(limit + 1).
		Scan(&picked).Error; err != nil {
		return 0, false, err
	}
	ids := make([]uint64, 0, limit)
	for i, row := range picked {
		if i >= limit {
			break
		}
		ids = append(ids, row.ID)
	}
	truncated := len(picked) > limit
	if len(ids) == 0 {
		return 0, truncated, nil
	}
	var rows []alertmodel.Incident
	if err := tx.Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return 0, truncated, err
	}
	now := time.Now()
	res := tx.Table("alert_incidents").
		Where("id IN ? AND status <> ?", ids, alertmodel.StatusResolved).
		Updates(map[string]any{
			"status":      alertmodel.StatusResolved,
			"resolved_at": now,
			// resolved_by 留 NULL：系统恢复不记人（与 evaluator 的
			// ResolveByDedupeKey 一致）。人工 resolve 走 alert_uc 的路径，
			// resolved_by 由那里写。
			"updated_at": now,
		})
	if res.Error != nil {
		return 0, truncated, res.Error
	}
	// 事件：一条 resolved。这里直接写库而不是回调 biz —— 事件与状态必须同一个
	// 事务（否则状态改了、事件没写上，事后无从解释"它为什么消失了"）。
	for i := range rows {
		if err := appendSymptomEvent(tx, &rows[i], alertmodel.EventTypeResolved,
			alertmodel.StatusResolved, "all evidence recovered", now); err != nil {
			return 0, truncated, err
		}
	}
	return int(res.RowsAffected), truncated, nil
}

// reopenWithNewEvidence 是 Pass C：已 resolved 的症状，如果存在
// **first_fired_at 晚于 resolved_at** 的活跃子行 → 重开。
//
// 判据为什么是"晚于 resolved_at"而不是"有活跃子行"：用户手动 resolve 症状时
// 子告警可能还开着（运维知道这是同一个已知问题，不想再被提醒），那些**旧证据**
// 的 first_fired_at 早于 resolved_at —— 用"有活跃子行"当判据会把人工处置每 30s
// 打回一次 open，等于人工 resolve 完全无效。
//
// 反过来，"设备重新坏"走的是 evaluator 的 reopen 分支（key 消失又出现），它会把
// 子行的 first_fired_at 重置成当下 → 天然满足"晚于 resolved_at"。
func reopenWithNewEvidence(tx *gorm.DB, limit int) (int, bool, error) {
	// FirstFiredAt 用 **string** 接：`MIN(时间列)` 在 SQLite 上回字符串
	// （列是 NUMERIC affinity，非数字文本原样存），在 MySQL 上回 DATETIME ——
	// 而 database/sql 会把 time.Time 转成 RFC3339Nano 交给 *string，于是两种
	// 方言在 Go 侧落到同一个解析入口（asDBTime）。比在 SQL 里 CAST 稳：CAST 的
	// 语法两个方言不一致。
	type reopenRow struct {
		SymptomID    uint64 `gorm:"column:symptom_id"`
		FirstFiredAt string `gorm:"column:first_fired_at"`
	}
	var rows []reopenRow
	if err := tx.Table("alert_incidents s").
		Select("s.id AS symptom_id, MIN(c.first_fired_at) AS first_fired_at").
		Joins("JOIN alert_incidents c ON c.parent_id = s.id AND c.deleted_at IS NULL AND c.status <> ?",
			alertmodel.StatusResolved).
		Where("s.scope = ? AND s.deleted_at IS NULL", "mechops").
		Where("s.scope_type = ?", biz.SymptomScopeTypeFA).
		Where("s.status = ?", alertmodel.StatusResolved).
		Where("s.resolved_at IS NOT NULL").
		// 判据核心：**新证据**才重开（见函数头注释）。
		Where("c.first_fired_at > s.resolved_at").
		Group("s.id").
		Order("s.id ASC").
		Limit(limit + 1).
		Scan(&rows).Error; err != nil {
		return 0, false, err
	}
	truncated := false
	if len(rows) > limit {
		rows = rows[:limit]
		truncated = true
	}
	if len(rows) == 0 {
		return 0, truncated, nil
	}
	now := time.Now()
	reopened := 0
	for _, row := range rows {
		firstFired, terr := asDBTime(row.FirstFiredAt)
		if terr != nil {
			// 解析不出来就跳过这一条（下一拍再试），不写一个零值时间 ——
			// 零值会让症状的 first_fired_at 掉到 0001 年，报表按它切窗就崩了。
			return reopened, truncated, terr
		}
		// 单表单行 UPDATE，**没有**对 alert_incidents 的子查询 → 不触 1093。
		res := tx.Table("alert_incidents").
			Where("id = ? AND status = ?", row.SymptomID, alertmodel.StatusResolved).
			Updates(map[string]any{
				"status":         alertmodel.StatusOpen,
				"first_fired_at": firstFired,
				"resolved_at":    nil,
				"resolved_by":    nil,
				// D-3 "one notification per incident" 是**按 episode** 的：
				// 重开开始了一个新 episode，上一轮的 last_notified_at 不能
				// 继续抑制通知（与 UpsertIncidents 的 reopen 分支同一处理）。
				"last_notified_at": nil,
				"updated_at":       now,
			})
		if res.Error != nil {
			return reopened, truncated, res.Error
		}
		if res.RowsAffected == 0 {
			continue // 这一拍里被别处改过了，跳过（幂等）
		}
		reopened++
		var symptom alertmodel.Incident
		if err := tx.Where("id = ?", row.SymptomID).First(&symptom).Error; err != nil {
			return reopened, truncated, err
		}
		if err := appendSymptomEvent(tx, &symptom, alertmodel.EventTypeReopened,
			alertmodel.StatusOpen, "new evidence after resolution", now); err != nil {
			return reopened, truncated, err
		}
	}
	return reopened, truncated, nil
}

// asDBTime 把 `MIN(时间列)` 的回值归一化成 time.Time。
//
// SQLite 回的是驱动自己写的文本（如 `2026-12-12T09:00:00+00:00`）；MySQL 回的
// DATETIME 已被 database/sql 转成 RFC3339Nano 字符串。两者都进同一个解析入口。
//
// 解析失败返回错误而不是零值：零值会让症状的 first_fired_at 掉到 0001 年，报表
// 按它切窗就崩了。
//
// ⚠️ SQLite 的 `MIN(文本时间列)` 是**字典序**最小，只有在同一进程写入的偏移写法
// 一致时才等于时间最小。全域时间基准不统一是已知问题（T-55 ISSUE-17 同根因），
// 另立任务治理；本函数不猜偏移。
func asDBTime(raw string) (time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		return time.Time{}, fmt.Errorf("symptom reconcile: null first_fired_at")
	}
	return parseDBTimeString(raw)
}

// dbTimeLayouts 是驱动可能落库的时间写法（按可能性排序）。
//
// 只认这几种而不是"任意格式猜测"：猜错会静默得到一个偏移错的时间，比报错更糟。
var dbTimeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02 15:04:05-07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
}

func parseDBTimeString(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	for _, layout := range dbTimeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("symptom reconcile: unparsable time %q", raw)
}

// appendSymptomEvent 写一条系统事件。
//
// 事件类型**只用既有的** firing / reopened / resolved（model/alert 的
// EventType* 是 S-3 的单一权威家）。**不为"证据绑定"新增事件类型**：证据链由
// parent_id 承担，往 alert 域的词汇表里塞值是一次跨域变更（设计 A8）。
func appendSymptomEvent(tx *gorm.DB, symptom *alertmodel.Incident, eventType, statusAfter, reason string, at time.Time) error {
	return tx.Create(&alertmodel.Event{
		IncidentID: symptom.ID, EventType: eventType, StatusAfter: statusAfter,
		Severity: symptom.Severity, Title: symptom.Title,
		ActorType: "system", Reason: reason, OccurredAt: at,
	}).Error
}
