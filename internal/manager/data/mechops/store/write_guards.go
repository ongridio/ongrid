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
