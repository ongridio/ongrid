package mechops

// T-53：数据保留与归档（FR-905）。
//
// # 本文件负责什么
//
// 三张流水/证据表的**按保留期硬删**：mechops_status_history（T-01 起就在删）、
// mechops_fa_state_history（T-13 建的流水）、mechops_alert_labels（T-21 的标注）。
//
// # 本文件**不**负责什么（重要）
//
// 分批与批间节奏的骨架住在 workers.go 的 CleanupOnce 里，那是 S2 已经验收过的
// 行为（≤historyBatchSize 行/语句、≥cleanupPace 批间停顿、删到 0 行才退出）。
// 本文件只提供"每一批怎么删"和"保留期是多少"，**不重写那个循环**：重写会把
// S2 的清理行为打坏，而 S2 的验收证据是 CleanupResult.PerBatch 里那串行数。
//
// # 调度的选择（6h ticker vs 每日 03:00 墙钟）
//
// biz/audit 的 RunRetention 用的是"每日 03:00"墙钟。**这里刻意不对齐**，理由：
//
//  1. 一次清理是**幂等**的：删掉的行不会再回来，重跑没有副作用。审计表的
//     DeleteOlderThan 是一次性单语句，跑两次也无害；而本域的清理是循环分批的，
//     一天只跑一次会让"积压很大"的那天在 03:00 独占 DB 很久。
//  2. 6h × 四次分摊同样的量，单次停顿更短。运维看到的是"磁盘慢慢降"，
//     而不是"凌晨三点 IO 打满"。
//  3. 本域的清理**没有报表依赖**（审计也没有，但审计的量小得多）。既然没有
//     "当日报告要在清理前跑完"的时序要求，就没有理由把所有人挤到同一个墙钟点。
//  4. 6h 是既有行为（RunCleanupLoop），改调度属于"顺手改动已验证的东西"——
//     本任务明确不这么做。
//
// 结论：**保持 6h ticker**，与 biz/audit 的差异是刻意的，理由在 1~3。

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	setting "github.com/ongridio/ongrid/internal/manager/model/setting"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

const (
	// retentionBatchCeiling 是 T-53 两张表**单条语句**的行数上限（验收原文
	// "每批 ≤5,000"）。
	//
	// 为什么状态流水这条既有路径仍是 1000（workers.go 的 historyBatchSize）：
	// 那是 S2 验过的值，改它没有收益（1000 比 5000 更保守，验收只给了上限）。
	// 新扩的两张表按 5000 走 —— 它们的行更稀疏（状态流水只在变化时写，
	// 标注一天几十行），5000 一删仍是毫秒级。
	retentionBatchCeiling = 5000
	// retentionPace 是**批与批之间**的最小停顿（验收原文 "批间隔 ≥200ms"）。
	//
	// 250ms > 200ms 的余量是给"语句本身耗时"留的：验收口径是"批间隔"，
	// 而一条 DELETE 5000 行 + 一次 SELECT ids 的往返通常 20~80ms，若把停顿
	// 卡在 200ms 整，实测的间隔会贴着下限抖。250ms 让"实际间隔 ≥200ms"
	// 在任何一次调度抖动下都成立。
	//
	// 代价：5000 行/250ms = 2 万行/秒，一天能删 17 亿行 —— 远高于任何真实
	// 积压，所以这个余量买得起。
	retentionPace = 250 * time.Millisecond
)

// StatusHistoryRetentionDefaultDays 是 mechops_status_history 的默认保留期
// （90 天，与 ONGRID_MECHOPS_HISTORY_RETENTION_DAYS 的历史默认一致）。
//
// 它在这里而不是在 newService 里写死 90：T-53 之后"默认保留期"有四个读点
// （Config 默认、Settings 未配置时、RetentionStatus 的展示、测试断言），
// 四处各写一个 90 是下一次"抄数字漂移"的入口。
const StatusHistoryRetentionDefaultDays = 90

// RetentionPolicy 是三个保留期的**生效值**（天）。
//
// `0` = **完全禁用**该表的清理（对齐 biz/audit.RunRetention 的既有语义：
// `retentionDays <= 0` 直接不跑）。运维可能用外部归档/冷库代替平台内清理，
// 此时平台必须真的什么都不删 —— 把 0 当成"用默认值"会让那批数据被静默删掉。
type RetentionPolicy struct {
	StatusHistoryDays  int `json:"status_history_days"`
	FAStateHistoryDays int `json:"fa_state_history_days"`
	AlertLabelsDays    int `json:"alert_labels_days"`
}

// DefaultRetentionPolicy is the "nothing configured" policy.
//
// FAStateHistoryDays 直接取 model 层那个常量 —— **不新写一个 180**。
// 那个数字是 PRD 定的，已经有三处读它（fa_state_loop 的流水清理、sa_uc 的
// 366 天窗口说明、store 的清理测试）；再造一个别名常量只会让"两个 180 中
// 有一个被人改成 90"这件事迟早发生（本次任务书已经因为"抄数字"漂过三次）。
func DefaultRetentionPolicy() RetentionPolicy {
	return RetentionPolicy{
		StatusHistoryDays:  StatusHistoryRetentionDefaultDays,
		FAStateHistoryDays: mechops.FaStateHistoryRetentionDays,
		AlertLabelsDays:    mechops.AlertLabelRetentionDays,
	}
}

// Disabled reports whether every table is opted out of the platform cleanup.
func (p RetentionPolicy) Disabled() bool {
	return p.StatusHistoryDays <= 0 && p.FAStateHistoryDays <= 0 && p.AlertLabelsDays <= 0
}

// RetentionTable is one table's retention status row.
type RetentionTable struct {
	// Table is the physical table name — the Settings page shows it verbatim so
	// an operator can correlate with the DB.
	Table string `json:"table"`
	// RetentionDays is the effective period. 0 (or negative) = disabled.
	RetentionDays int `json:"retention_days"`
	// Enabled is the UI-friendly mirror of RetentionDays > 0.
	Enabled bool `json:"enabled"`
	// Wired is false when the repo behind this table was not assembled. It is
	// NOT the same as "nothing is overdue": an unwired table reports
	// OverdueKnown=false instead of Overdue=0, because "not measured" and
	// "measured zero" must never look the same (T-53 acceptance is literally
	// "过期数据为 0" — it has to be a measurement).
	Wired bool `json:"wired"`
	// Overdue is the number of rows still older than the cutoff, measured at
	// the moment of the call. OverdueKnown=false means "not measured".
	Overdue      int64 `json:"overdue"`
	OverdueKnown bool  `json:"overdue_known"`
	// LastPruned is how many rows the previous cleanup pass removed from this
	// table, and LastRunAt when that pass finished.
	LastPruned int64      `json:"last_pruned"`
	LastRunAt  *time.Time `json:"last_run_at,omitempty"`
}

// RetentionStatus is the GET /retention/status payload.
//
// 它存在的唯一理由是让"清理后过期数据为 0"**可验证**：三个表的 Overdue 全部
// 为 0 且 OverdueKnown 全部为 true，才是验收通过；任何一个 OverdueKnown=false
// 都说明那张表的端口没装配、这个结论不成立。
type RetentionStatus struct {
	Tables       []RetentionTable `json:"tables"`
	BatchCeiling int              `json:"batch_ceiling"`
	PaceMillis   int64            `json:"pace_millis"`
	// Degraded is true when the runtime switches could not be read (the policy
	// shown is then the last known one, not what is in the store).
	Degraded  bool       `json:"degraded"`
	SweepAt   *time.Time `json:"sweep_at,omitempty"`
	PolicySrc string     `json:"policy_source,omitempty"`
}

// retentionState is the process-local bookkeeping of the last sweep. It is
// process-local on purpose: the cleanup loop runs on the single instance that
// holds the advisory lock (S-8), and "when did this process last prune" is the
// honest answer — a shared table would claim a sweep that this process never
// performed after a failover.
type retentionState struct {
	at         time.Time
	rows       map[string]int64
	policyCopy RetentionPolicy
}

// recordRetention stores the result of one pass for RetentionStatus.
func (s *Service) recordRetention(at time.Time, rows map[string]int64, policy RetentionPolicy) {
	s.retMu.Lock()
	s.ret = &retentionState{at: at, rows: rows, policyCopy: policy}
	s.retMu.Unlock()
}

// lastRetention returns a copy of the bookkeeping (nil = never ran).
func (s *Service) lastRetention() *retentionState {
	s.retMu.Lock()
	defer s.retMu.Unlock()
	if s.ret == nil {
		return nil
	}
	cp := &retentionState{at: s.ret.at, rows: make(map[string]int64, len(s.ret.rows)), policyCopy: s.ret.policyCopy}
	for k, v := range s.ret.rows {
		cp.rows[k] = v
	}
	return cp
}

// RetentionPolicyNow resolves the three effective periods: the runtime switches
// first, the code defaults second, the startup config last.
//
// Order matters. `cfg.HistoryRetentionDays` is the value ONGRID_MECHOPS_HISTORY_
// RETENTION_DAYS produced at boot (default 90). An **absent** settings row must
// fall through to it, otherwise a deployment that tuned the env var would see its
// tuning silently replaced by the code default after this change lands.
func (s *Service) RetentionPolicyNow(ctx context.Context) RetentionPolicy {
	ops := s.OpsSettings(ctx)
	policy := ops.Retention
	if src, ok := ops.Sources[setting.KeyMechopsRetentionStatusHistoryDays]; !ok || src == opsSourceDefault {
		// The settings read fell through to the default: honour the startup
		// config, which is the value the operator actually set.
		if s.cfg.HistoryRetentionDays > 0 {
			policy.StatusHistoryDays = s.cfg.HistoryRetentionDays
		}
	}
	return policy
}

// RetentionPassResult is one retention sweep over the two T-53 tables.
type RetentionPassResult struct {
	PrunedFAStateHistory int64
	PrunedAlertLabels    int64
	Batches              int
	// Skipped names the tables this pass did not touch, with the reason:
	// "disabled"（保留期 0 / 负数）or "not_wired"（端口未装配）。
	Skipped      map[string]string
	Elapsed      time.Duration
	LastPerBatch []int64
}

// RunRetentionPass runs the two T-53 tables to exhaustion.
//
// Batched exactly like the status-history loop it sits next to: at most
// retentionBatchCeiling rows per statement, at least retentionPace between
// statements, stopping when a batch comes back empty or the context is done.
// Returning on the first error (rather than "continue with the next table") is
// deliberate: a failing DELETE usually means the connection or a lock is gone,
// and hammering the next table with the same broken connection just doubles the
// log noise.
func (s *Service) RunRetentionPass(ctx context.Context) (RetentionPassResult, error) {
	started := time.Now()
	policy := s.RetentionPolicyNow(ctx)
	out, err := s.runRetentionPass(ctx, started, policy)
	// 记账放在这里（而不是调用方）：CleanupOnce 与 GET /retention/status 的
	// 测试都直接调这个方法，两处都要看到"上一次扫了什么、每张表删了几行"。
	// 失败也记 —— "上一次清理报错"本身就是要给运维看的信息。
	s.recordRetention(started, map[string]int64{
		retentionTableFAStateHistory: out.PrunedFAStateHistory,
		retentionTableAlertLabels:    out.PrunedAlertLabels,
	}, policy)
	return out, err
}

// runRetentionPass is the body of RunRetentionPass (kept separate so the
// bookkeeping above cannot be skipped by an early return).
func (s *Service) runRetentionPass(ctx context.Context, started time.Time, policy RetentionPolicy) (RetentionPassResult, error) {
	out := RetentionPassResult{Skipped: map[string]string{}, LastPerBatch: []int64{}}

	// ① mechops_fa_state_history
	if policy.FAStateHistoryDays <= 0 {
		out.Skipped[retentionTableFAStateHistory] = "disabled"
	} else if s.dep.Retention == nil {
		out.Skipped[retentionTableFAStateHistory] = "not_wired"
	} else {
		before := started.AddDate(0, 0, -policy.FAStateHistoryDays)
		loopOK, n, err := s.drainRetention(ctx, before, s.dep.Retention.PruneFAStateHistory, &out)
		out.PrunedFAStateHistory += n
		if err != nil {
			out.Elapsed = time.Since(started)
			return out, err
		}
		if !loopOK {
			out.Elapsed = time.Since(started)
			return out, nil
		}
	}

	// ② mechops_alert_labels
	if policy.AlertLabelsDays <= 0 {
		out.Skipped[retentionTableAlertLabels] = "disabled"
	} else if s.dep.Retention == nil {
		out.Skipped[retentionTableAlertLabels] = "not_wired"
	} else {
		before := started.AddDate(0, 0, -policy.AlertLabelsDays)
		_, n, err := s.drainRetention(ctx, before, s.dep.Retention.PruneAlertLabels, &out)
		out.PrunedAlertLabels += n
		if err != nil {
			out.Elapsed = time.Since(started)
			return out, err
		}
	}

	out.Elapsed = time.Since(started)
	return out, nil
}

// drainRetention removes one table's overdue rows batch by batch.
//
// `prune` is the repo's bounded delete. `out` collects the batch sizes so the
// ≤5000 rows / ≥200ms pacing is observable in a test instead of being an
// implementation detail (same discipline as CleanupResult.PerBatch).
//
// Returns (ctxAlive, rowsRemoved, err). ctxAlive=false means the caller must
// stop the whole sweep: a cancelled context is not a failure, but continuing
// with the next table would burn statements nobody is waiting for.
func (s *Service) drainRetention(
	ctx context.Context,
	before time.Time,
	prune func(context.Context, time.Time, int) (int64, error),
	out *RetentionPassResult,
) (bool, int64, error) {
	var total int64
	for {
		n, err := prune(ctx, before, retentionBatchCeiling)
		if err != nil {
			return true, total, err
		}
		if n == 0 {
			return true, total, nil
		}
		total += n
		out.Batches++
		out.LastPerBatch = append(out.LastPerBatch, n)
		if !sleepOrDone(ctx, retentionPace) {
			return false, total, nil
		}
	}
}

// Retention table names (also the keys of RetentionStatus.Tables).
const (
	retentionTableStatusHistory  = "mechops_status_history"
	retentionTableFAStateHistory = "mechops_fa_state_history"
	retentionTableAlertLabels    = "mechops_alert_labels"
)

// GetRetentionStatus measures how much overdue data is still there.
//
// 这是"清理后过期数据为 0"的**唯一**可验证口径：不看日志、不看"删了几行"，
// 而是回头数一遍还剩多少行过期。数出来 0 才算 0。
//
// P2-9 修复：三张表都给出 wired=true 与实测 overdue（当端口装配、保留期启用时）。
// mechops_status_history 的清理仍走 StatusRepo.PruneHistory（6h CleanupOnce），
// 不走 RunRetentionPass，因此 last_pruned 保持 0（recordRetention 的 rows 里没有
// 这一项）；但计数走 RetentionRepo.CountStatusHistoryBefore（切 observed_at，与
// 删除谓词逐字一致），不再假装"没测"。保留期 0（禁用）时 measureRetentionTable
// 已把 Overdue=0/OverdueKnown=true 填好。
func (s *Service) GetRetentionStatus(ctx context.Context) (*RetentionStatus, error) {
	policy := s.RetentionPolicyNow(ctx)
	ops := s.OpsSettings(ctx)
	now := time.Now()
	out := &RetentionStatus{
		BatchCeiling: retentionBatchCeiling,
		PaceMillis:   retentionPace.Milliseconds(),
		Degraded:     ops.Degraded,
		Tables:       make([]RetentionTable, 0, 3),
	}
	if src, ok := ops.Sources[setting.KeyMechopsRetentionFAStateHistoryDays]; ok {
		out.PolicySrc = src
	}
	last := s.lastRetention()
	if last != nil {
		at := last.at
		out.SweepAt = &at
	}

	// status_history 的 wired 同时要求 Status（清理循环的端口）与 Retention
	// （过期计数端口）都已装配：只装一个时"能清不能数"或"能数不能清"，如实报
	// wired=false 而不是给一个无法兑现的 true。
	statusWired := s.dep.Status != nil && s.dep.Retention != nil
	out.Tables = append(out.Tables,
		measureRetentionTable(retentionTableStatusHistory, policy.StatusHistoryDays, statusWired, last),
		measureRetentionTable(retentionTableFAStateHistory, policy.FAStateHistoryDays, s.dep.Retention != nil, last),
		measureRetentionTable(retentionTableAlertLabels, policy.AlertLabelsDays, s.dep.Retention != nil, last),
	)
	if s.dep.Retention != nil {
		if row := out.Tables[0]; row.Enabled && row.Wired {
			n, err := s.dep.Retention.CountStatusHistoryBefore(ctx, now.AddDate(0, 0, -row.RetentionDays))
			if err != nil {
				return nil, err
			}
			out.Tables[0].Overdue = n
			out.Tables[0].OverdueKnown = true
		}
		if row := out.Tables[1]; row.Enabled {
			n, err := s.dep.Retention.CountFAStateHistoryBefore(ctx, now.AddDate(0, 0, -row.RetentionDays))
			if err != nil {
				return nil, err
			}
			out.Tables[1].Overdue = n
			out.Tables[1].OverdueKnown = true
		}
		if row := out.Tables[2]; row.Enabled {
			n, err := s.dep.Retention.CountAlertLabelsBefore(ctx, now.AddDate(0, 0, -row.RetentionDays))
			if err != nil {
				return nil, err
			}
			out.Tables[2].Overdue = n
			out.Tables[2].OverdueKnown = true
		}
	}
	return out, nil
}

// measureRetentionTable builds one row without doing I/O.
func measureRetentionTable(
	table string,
	days int,
	wired bool,
	last *retentionState,
) RetentionTable {
	row := RetentionTable{
		Table:         table,
		RetentionDays: days,
		Enabled:       days > 0,
		Wired:         wired,
	}
	if last != nil {
		at := last.at
		row.LastRunAt = &at
		row.LastPruned = last.rows[table]
	}
	// A disabled table is "0 overdue" by definition: nothing is ever removed, so
	// nothing is ever late. Reporting "not measured" there would make the
	// acceptance check unreadable for an operator who deliberately turned
	// cleanup off.
	if !row.Enabled {
		row.OverdueKnown = true
		row.Overdue = 0
	}
	return row
}

// requireRetention is the assembly assertion of the retention endpoints.
//
// 与其它 require* 同一口径：端口没接上就报 not-wired（→ 501），而不是返回
// 一张"过期数据为 0"的空报表 —— 后者会让装配缺陷看起来像"数据很干净"。
func (s *Service) requireRetention() error {
	if s.dep.Retention == nil {
		return fmt.Errorf("%w: mechops.retention_not_wired", errs.ErrNotWiredYet)
	}
	return nil
}

// ---------------------------------------------------------------------------
// FR-905 归档查询（GET /retention/archive）
// ---------------------------------------------------------------------------

// RetentionArchiveItem 是一条归档行（Payload 以 JSON 原样透出，使调用方能
// 直接读回原行业务列，而不是拿到一个被转义的字符串）。
type RetentionArchiveItem struct {
	ID          uint64          `json:"id"`
	SourceTable string          `json:"source_table"`
	SourceID    uint64          `json:"source_id"`
	Payload     json.RawMessage `json:"payload"`
	ArchivedAt  time.Time       `json:"archived_at"`
}

// RetentionArchivePage 是 GET /retention/archive 的响应体。
type RetentionArchivePage struct {
	Items    []RetentionArchiveItem `json:"items"`
	Total    int64                  `json:"total"`
	Page     int                    `json:"page"`
	PageSize int                    `json:"page_size"`
}

// normalizeArchiveQuery 校验并钳制归档查询：
//   - source_table 非空时必须是三张被清理表之一（拼错 → 400，不返回空列表）；
//   - from/to 同时给出时 to 不能早于 from；
//   - page 默认 1，page_size 默认 20、上限 100。
func normalizeArchiveQuery(q ArchiveQuery) (ArchiveQuery, error) {
	if q.SourceTable != "" && !mechops.IsArchiveSourceTable(q.SourceTable) {
		return q, invalid("invalid archive table %q", q.SourceTable)
	}
	if q.From != nil && q.To != nil && !q.From.IsZero() && !q.To.IsZero() && q.To.Before(*q.From) {
		return q, invalid("to must not be before from")
	}
	if q.Page.Page <= 0 {
		q.Page.Page = 1
	}
	if q.Page.PageSize <= 0 {
		q.Page.PageSize = 20
	}
	if q.Page.PageSize > 100 {
		q.Page.PageSize = 100
	}
	return q, nil
}

// ListRetentionArchive 查询超出保留期后归档的行（FR-905「归档可查」）。
//
// 权限与域：归档行没有 dom 列，沿用 GET /retention/status 的权限键
// （mechops:settings:write，由路由守卫执行）；这里不做域过滤，与 retention
// status 一致。sc 保留在签名里以便与其它用例统一，且不改变既有 require 语义。
func (s *Service) ListRetentionArchive(ctx context.Context, sc Scope, q ArchiveQuery) (*RetentionArchivePage, error) {
	if err := s.requireRetention(); err != nil {
		return nil, err
	}
	_ = sc // 归档行无 dom：见函数注释，与 retention status 一致不做域过滤
	q, err := normalizeArchiveQuery(q)
	if err != nil {
		return nil, err
	}
	rows, total, err := s.dep.Retention.ListArchiveRows(ctx, q)
	if err != nil {
		return nil, err
	}
	items := make([]RetentionArchiveItem, 0, len(rows))
	for _, row := range rows {
		if row == nil {
			continue
		}
		raw := json.RawMessage(row.Payload)
		if len(raw) == 0 || !json.Valid(raw) {
			// 写入侧永远 json.Marshal；若遇到手工写入的坏 payload，不让整页
			// 序列化失败（500），退化成一个空对象并在归档行上保留 source_id。
			raw = json.RawMessage("{}")
		}
		items = append(items, RetentionArchiveItem{
			ID:          row.ID,
			SourceTable: row.SourceTable,
			SourceID:    row.SourceID,
			Payload:     raw,
			ArchivedAt:  row.ArchivedAt,
		})
	}
	return &RetentionArchivePage{
		Items:    items,
		Total:    total,
		Page:     q.Page.Page,
		PageSize: q.Page.PageSize,
	}, nil
}
