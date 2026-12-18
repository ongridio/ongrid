package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// GORM bool-with-default write helper (v0.9 D-4 regression)
// ---------------------------------------------------------------------------
//
// Every "enabled" column in this domain is declared `gorm:"...;default:true"`.
// GORM deliberately OMITS a zero-valued field that carries a DDL default from
// the INSERT column list (callbacks.ConvertToCreateValues: default-value fields
// are only appended when they are non-zero). `false` is the zero value of bool,
// so:
//
//	Enabled: false → INSERT without an `enabled` column → DB DEFAULT 1
//
// i.e. asking for "disabled" silently produced "enabled". The alert-side
// consequence was severe: mechops mirror rules in alert_rules came out
// enabled=true, so the 5-minute alert ticker evaluated every mirrored rule a
// second time (F-01 double evaluation / event storm), and an operator could
// never actually disable a catalog row.
//
// The companion rule for UPDATE paths: struct-based Updates need the column in
// an explicit `Select(...)` list, because ConvertToAssignments only writes a
// zero value when the column was explicitly selected (`if ok || !isZero`).
// Those call sites select "enabled" directly.

// createHonoringEnabled inserts row and pins enabled=false when asked for.
// Callers pass the same value they put into the struct so the intent is
// explicit at the call site (no reflection).
func (r *Repo) createHonoringEnabled(ctx context.Context, row any, enabled bool) error {
	if err := r.ctx(ctx).Create(row).Error; err != nil {
		return uniqueViolation(err)
	}
	if enabled {
		return nil
	}
	// Model(row) carries the primary key GORM just filled in, so this is a
	// single-row UPDATE of exactly one column (map semantics → false written).
	return r.ctx(ctx).Model(row).Update("enabled", false).Error
}

// ---------------------------------------------------------------------------
// Unique-constraint → 409 (v0.9 D-1)
// ---------------------------------------------------------------------------

// uniqueViolation maps a driver-level duplicate-key failure onto
// errs.ErrConflict so the HTTP layer answers 409 mechops.conflict instead of
// 500 mechops.internal (HLD 6.5 already maps ErrConflict → 409; only the
// store-level detection was missing).
//
// Matches the sqlite ("UNIQUE constraint failed"), MySQL ("Duplicate entry ...
// for key", error 1062) and Postgres ("duplicate key value violates unique
// constraint") wordings. The wrapped message deliberately does NOT echo the
// driver text: MySQL's 1062 message contains table and index names
// ("for key 'mechops_resources.uk_res_code'"), and biz-level heuristics only
// need the word "duplicate" to recognise it — leaking schema names to HTTP
// clients is a defect (D-05), not diagnostic value (it stays in server logs).
func uniqueViolation(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errs.ErrConflict) {
		return err
	}
	if !isDuplicateKey(err) {
		return err
	}
	return fmt.Errorf("%w: duplicate key", errs.ErrConflict)
}

// isDuplicateKey 是"这个错误是不是唯一键冲突"的**唯一**判据（从
// uniqueViolation 里抽出来，行为一字不改）。
//
// 为什么要单独提出来：赋码撞 `uk_res_code` 是一个**可重试**的条件（同前缀的号
// 被别人先落了库），而其它任何数据库错误都不可重试。调用方要能分辨这两者 ——
// 只拿 `uniqueViolation` 的话，它把撞键与撞键以外的 ErrConflict 都映成同一个
// 哨兵，重试谓词就只能靠猜。
//
// 只认**驱动原文**：`errors.Is(err, errs.ErrConflict)` 不在此列 —— 那是"已经是
// 业务哨兵了"，不是"数据库刚报了一次唯一键"。
func isDuplicateKey(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errs.ErrConflict) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "duplicate entry") ||
		strings.Contains(msg, "duplicate key value") ||
		strings.Contains(msg, "duplicate") ||
		strings.Contains(msg, "err 1062")
}

// ---------------------------------------------------------------------------
// Lock contention → 409（r54 的 1213 兜底）
// ---------------------------------------------------------------------------

// isLockContention 判断 err 是不是"锁竞争失败"：InnoDB 1213（死锁）/ 1205（锁等待
// 超时）/ SQLite 的 `database is locked` / `database table is locked` / SQLite busy。
//
// 为什么要单独认这一类（r54 在 47 上的 500）：approve 与 cancel 并发时 InnoDB 判了
// 一次 1213，而它**不是** errs.ErrConflict，于是 biz 的收敛分支不认、`mapError` 落到
// `default: 500 mechops.internal`。可锁竞争的正确语义是 409（"撞上了，重试"），不是
// "服务端内部错误"。根因（加锁顺序反转）已在 d9f5f8ab 修掉；这个映射是**兜底**：
// 将来别处再出现锁序问题，客户端拿到的也是 409 而不是 500。
//
// 与 isDuplicateKey 的关系（判序很重要）：1213/1205/`database is locked` 的原文里
// **没有** "duplicate"，所以两者互斥；但调用方仍必须先判 isDuplicateKey —— 撞键是
// 可重试并重取号的条件（ErrCodeSeqConflict），锁竞争**不能**被它吃掉。
//
// 只看**驱动原文**：`errors.Is(err, errs.ErrConflict)` 不在此列（那已经是业务哨兵）。
func isLockContention(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errs.ErrConflict) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "error 1213") ||
		strings.Contains(msg, "error 1205") ||
		strings.Contains(msg, "err 1213") ||
		strings.Contains(msg, "err 1205") ||
		strings.Contains(msg, "deadlock") ||
		strings.Contains(msg, "lock wait timeout") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_busy")
}

// lockContention 把锁竞争失败映成 409 哨兵（`errs.ErrConflict`）；其它错误原样返回。
//
// 与 uniqueViolation 的两点不同，都是故意的：
//   - 它**保留驱动原文**（`… : %v`）。uniqueViolation 不回声是因为 MySQL 1062 的
//     消息里带表名/索引名（D-05）；1213/1205/SQLite 的那几句都是无 schema 的
//     通用文案，而"到底是锁竞争还是真冲突"是运维要区分的第一件事 —— 顺带也让
//     handler 的审计行（`ErrorMessage: err.Error()`）留住原始原因：4xx 不打服务端
//     日志，这是唯一能把驱动原文带回日志的通道。
//   - 它**不会**被 `ErrCodeSeqConflict` 的重试谓词命中（只包 errs.ErrConflict）：
//     锁竞争若也去重试，只会把争用放大。
func lockContention(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errs.ErrConflict) {
		return err
	}
	if !isLockContention(err) {
		return err
	}
	return fmt.Errorf("%w: lock contention（并发锁冲突，可重试）: %v", errs.ErrConflict, err)
}
