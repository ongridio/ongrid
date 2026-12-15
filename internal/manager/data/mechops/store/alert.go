package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// Rule templates
// ---------------------------------------------------------------------------

func (r *Repo) CreateRuleTemplate(ctx context.Context, t *mechops.RuleTemplate) error {
	return r.createHonoringEnabled(ctx, t, t.Enabled)
}

// UpdateRuleTemplate writes back every column the editor can change.
//
// The Select list is the authoritative "what a PATCH may write" set, so it has
// to stay in step with biz.RuleTemplatePatch. join_mode and scope_type used to
// be missing here even after the biz layer started copying them, which would
// have turned a fixed bug into a silent no-op one layer lower.
//
// template_code, resource_type and created_by are intentionally absent: they are
// the rule's identity (see biz.UpdateRuleTemplate), and omitting them here means
// even a mistaken caller cannot move them.
//
// 生命周期三列（lifecycle_stage / stage_entered_at / stage_reason）同样不在
// Select 列表里：它们只由 store.SetRuleStage 写（见 store/rule_stage.go）。
// 加进来会让规则编辑器每保存一次就把阶段打回 candidate —— 改动一个阈值就要
// 重走两周影子期。加列时请把它当成不变量，而不是漏项。
func (r *Repo) UpdateRuleTemplate(ctx context.Context, t *mechops.RuleTemplate) error {
	return r.ctx(ctx).Model(&mechops.RuleTemplate{}).Where("id = ? AND delete_marker = 0", t.ID).
		Select("name_zh", "name_en", "level_code", "metric_name", "expr_template",
			"condition_json", "eval_window_seconds", "for_duration_seconds", "debounce_seconds",
			"join_mode", "suppress_key", "mapped_severity", "notify_channel_ids_json", "annotations_json",
			"runbook_ref", "default_actions_json", "scope_type", "generated_rule_id", "enabled",
			"version", "updated_at").
		Updates(t).Error
}

func (r *Repo) GetRuleTemplate(ctx context.Context, id uint64) (*mechops.RuleTemplate, error) {
	var out mechops.RuleTemplate
	if err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "rule template")
	}
	return &out, nil
}

func (r *Repo) ListRuleTemplates(ctx context.Context, p biz.Page, resourceType, levelCode string) ([]*mechops.RuleTemplate, int64, error) {
	q := r.ctx(ctx).Model(&mechops.RuleTemplate{}).Where("delete_marker = 0")
	if resourceType != "" {
		q = q.Where("resource_type = ?", resourceType)
	}
	if levelCode != "" {
		q = q.Where("level_code = ?", levelCode)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.RuleTemplate
	if err := q.Order("resource_type asc").Order("id asc").Limit(p.PageSize).Offset(p.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func (r *Repo) EnabledRuleTemplates(ctx context.Context) ([]*mechops.RuleTemplate, error) {
	var out []*mechops.RuleTemplate
	if err := r.ctx(ctx).Where("enabled = ? AND delete_marker = 0", true).
		Order("id asc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Repo) DeleteRuleTemplate(ctx context.Context, id uint64) error {
	return r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).Delete(&mechops.RuleTemplate{}).Error
}

// UpsertMirrorRule writes the enabled=false catalog mirror row.
func (r *Repo) UpsertMirrorRule(ctx context.Context, ruleKey string, c *mechops.CompiledRule) (uint64, error) {
	conds := c.ConditionsJSON
	labels := c.LabelsJSON
	annotations := c.AnnotationsJSON
	notify := c.NotifyChannelIDsJSON
	runbook := c.RunbookURL
	row := &alertmodel.Rule{
		RuleKey: ruleKey, Kind: "metric_raw", Name: c.Name, SourceType: "custom",
		ScopeType: "global", JoinMode: "all", Severity: c.Severity,
		Enabled: false, ConditionsJSON: conds,
		LabelsJSON: &labels, AnnotationsJSON: &annotations,
		NotifyChannelIDsJSON: &notify, NotifyWindowSeconds: c.NotifyWindowSeconds,
		NotifyMinFires: c.NotifyMinFires, RunbookURL: &runbook,
	}
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "rule_key"}},
			DoUpdates: clause.AssignmentColumns([]string{
				"kind", "name", "source_type", "scope_type", "join_mode", "severity",
				"conditions_json", "labels_json", "annotations_json",
				"notify_channel_ids_json", "notify_window_seconds", "notify_min_fires", "runbook_url",
			}),
		}).Create(row).Error; err != nil {
			return uniqueViolation(err)
		}
		// GORM omits a zero-valued bool that carries `default:true` from the
		// INSERT column list, so the row above landed with enabled=1 (and, on
		// the conflict path, `excluded.enabled` would have been that same DDL
		// default). The mirror MUST stay disabled — the alert ticker would
		// otherwise evaluate every mechops rule a second time (F-01). Pin it
		// explicitly with map semantics, which do write false.
		return tx.Model(&alertmodel.Rule{}).Where("rule_key = ?", ruleKey).
			Update("enabled", false).Error
	})
	if err != nil {
		return 0, err
	}
	var id uint64
	if err := r.ctx(ctx).Model(&alertmodel.Rule{}).Where("rule_key = ?", ruleKey).Pluck("id", &id).Error; err != nil {
		return 0, err
	}
	return id, nil
}

func (r *Repo) DisableMirrorRule(ctx context.Context, ruleID uint64) error {
	return r.ctx(ctx).Model(&alertmodel.Rule{}).Where("id = ?", ruleID).
		Updates(map[string]any{"enabled": false}).Error
}

// ---------------------------------------------------------------------------
// Incidents
// ---------------------------------------------------------------------------

// UpsertIncidents implements the batch write. It selects the existing rows
// first (one query), then applies INSERT / UPDATE inside a single
// transaction, so the Created / Reopened signal is exact. Row counts are
// bounded by the storm cap (default 50/tick) plus steady-state hits.
//
// Deviation from HLD 5.1.10.2, deliberate: the HLD sketches a single
// dialect-branched `INSERT ... ON DUPLICATE KEY UPDATE`, but that form cannot
// report per-row "created" / "reopened" transitions without a second read.
// This implementation keeps one round-trip read plus one transaction, which
// preserves the write amplification goal (no per-hit round trips) at the cost
// of one extra SELECT per batch.
func (r *Repo) UpsertIncidents(ctx context.Context, batch []*biz.IncidentUpsert) ([]*biz.IncidentWrite, error) {
	if len(batch) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(batch))
	for _, b := range batch {
		keys = append(keys, b.DedupeKey)
	}
	var existing []*alertmodel.Incident
	if err := r.ctx(ctx).Unscoped().Where("dedupe_key IN ?", keys).Find(&existing).Error; err != nil {
		return nil, err
	}
	byKey := make(map[string]*alertmodel.Incident, len(existing))
	for _, e := range existing {
		byKey[e.DedupeKey] = e
	}
	out := make([]*biz.IncidentWrite, 0, len(batch))
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		for _, b := range batch {
			cur := byKey[b.DedupeKey]
			if cur == nil {
				row := &alertmodel.Incident{
					Title: b.Title, Scope: "mechops", ScopeType: "resource",
					Rule: b.RuleKey, RuleName: b.RuleName, Severity: b.Severity,
					Status: alertmodel.StatusOpen, Summary: b.Summary, Description: b.Summary,
					DedupeKey: b.DedupeKey, LabelsJSON: b.LabelsJSON,
					AnnotationsJSON: b.Annotations, RunbookURL: b.RunbookURL,
					EventCount: 1, FirstFiredAt: b.FiredAt, LastFiredAt: b.FiredAt,
					SourceType: "custom",
				}
				// T-18：只有反查成功才写这两列。反查失败（Resolved=false）时
				// 两列落 DDL 默认值（NULL / ''），语义恰好是"未归类"。
				if b.FaScope.Resolved {
					row.FaID = copyFaID(b.FaScope.FaID)
					row.FaultFamily = faultFamilyOrOther(b.FaScope.Family)
				}
				if err := tx.Create(row).Error; err != nil {
					return err
				}
				out = append(out, &biz.IncidentWrite{Row: toIncidentRow(row), Created: true})
				continue
			}
			reopened := cur.Status == alertmodel.StatusResolved
			updates := map[string]any{
				"last_fired_at": b.FiredAt,
				"event_count":   gorm.Expr("event_count + 1"),
				"severity":      b.Severity,
				"title":         b.Title,
				"summary":       b.Summary,
				"labels_json":   b.LabelsJSON,
				"deleted_at":    nil,
			}
			if reopened {
				updates["status"] = alertmodel.StatusOpen
				updates["first_fired_at"] = b.FiredAt
				updates["resolved_at"] = nil
				updates["resolved_by"] = nil
				// D-3 "one notification per incident" is per *episode*: a
				// reopen starts a new one, so the previous episode's
				// last_notified_at must not mute the reopen notification (#52).
				updates["last_notified_at"] = nil
			}
			// T-18：两列只在反查成功时写。Resolved 且 FaID 为 nil 时**显式写
			// NULL** —— 这是「设备已移出所有 FA」的自愈路径；漏掉它，一台被移出
			// 功能体的设备会永远挂着旧 fa_id，报表把它算进那个 FA 的收敛比。
			if b.FaScope.Resolved {
				if b.FaScope.FaID != nil {
					updates["fa_id"] = *b.FaScope.FaID
				} else {
					updates["fa_id"] = nil
				}
				updates["fault_family"] = faultFamilyOrOther(b.FaScope.Family)
			}
			if err := tx.Model(&alertmodel.Incident{}).Where("id = ?", cur.ID).Updates(updates).Error; err != nil {
				return err
			}
			// Only a reopened row actually becomes open in the database; an
			// acknowledged / silenced row keeps its status (D-3). Forcing it to
			// open here made an acked incident look notifiable again.
			if reopened {
				cur.Status = alertmodel.StatusOpen
			}
			cur.LastFiredAt = b.FiredAt
			cur.EventCount++
			cur.Severity = b.Severity
			cur.Title = b.Title
			cur.Summary = b.Summary
			cur.LabelsJSON = b.LabelsJSON
			if reopened {
				cur.FirstFiredAt = b.FiredAt
				cur.ResolvedAt = nil
				cur.LastNotifiedAt = nil
			}
			// 让返回给调用方的投影跟上刚落库的两列（同一个事务里，读-写一致）。
			if b.FaScope.Resolved {
				cur.FaID = copyFaID(b.FaScope.FaID)
				cur.FaultFamily = faultFamilyOrOther(b.FaScope.Family)
			}
			out = append(out, &biz.IncidentWrite{Row: toIncidentRow(cur), Reopened: reopened})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func toIncidentRow(i *alertmodel.Incident) *biz.IncidentRow {
	row := &biz.IncidentRow{
		ID: i.ID, RuleID: i.RuleID, Title: i.Title, Rule: i.Rule, RuleName: i.RuleName,
		Severity: i.Severity, LevelCode: biz.IncidentLevelCode(i.LabelsJSON, i.Severity),
		Status: i.Status, Summary: i.Summary, Description: i.Description,
		DedupeKey: i.DedupeKey, LabelsJSON: i.LabelsJSON, AnnotationsJSON: i.AnnotationsJSON,
		RunbookURL: i.RunbookURL, EventCount: i.EventCount, FirstFiredAt: i.FirstFiredAt,
		LastFiredAt: i.LastFiredAt, LastNotifiedAt: i.LastNotifiedAt, SilencedUntil: i.SilencedUntil,
		AckAt: i.AcknowledgedAt, AckBy: i.AcknowledgedBy, ResolvedAt: i.ResolvedAt,
		ResolvedBy: i.ResolvedBy, CreatedAt: i.CreatedAt, UpdatedAt: i.UpdatedAt,
		FaID: copyFaID(i.FaID), FaultFamily: i.FaultFamily,
		ScopeType: i.ScopeType, ParentID: copyFaID(i.ParentID),
	}
	return row
}

// copyFaID 复制指针而不是共享：FaScope 里的 *uint64 可能被调用方复用（同一批
// 命中里多个 hit 共用一次反查结果），共享会让一次误改扩散到整批告警。
//
// 同一套复制语义也给 parent_id 用（toIncidentRow）：两个字段都是"可空的
// alert_incidents.id"，共享一个指针的后果一样（投影被下游改一次，整批跟着错）。
func copyFaID(id *uint64) *uint64 {
	if id == nil {
		return nil
	}
	v := *id
	return &v
}

// faultFamilyOrOther 保证**永不把空串写进 fault_family**（T-18 硬要求）。
//
// 空串的语义是「未归类」，只允许由 DDL DEFAULT ” 产生（存量行 / 回滚期间的旧
// 二进制）。新代码在映射未命中时必须写 other —— 否则一个季度的存量行和今天的
// 新行会在报表里归成同一类，而且窗口内所有未归类告警只要同属一个 FA 就会并成
// 一组，凭空造出收敛比。
func faultFamilyOrOther(family string) string {
	if family == "" {
		return biz.FaultFamilyOther
	}
	return family
}

// ActiveIncidentsByPrefix seeds the evaluator after a restart. The only
// permitted `rule LIKE` query in the domain (bounded active set).
//
// ⚠️ **T-18 正式版最严重的一处读侧隔离**（设计 R-1 / M1）。症状行
// rule='mechops_symptom' 也匹配 `mechops!_%`，而这条查询是 evaluator 重启后的
// 种子：种子把 `mechops_symptom → {症状 dedupe key}` 灌进 lastFired，下一拍的
// resolveMissing 发现 seen["mechops_symptom"] 为空（模板命中构造的 seen 里永远
// 没有这个 ruleKey），于是对每个症状 key 调 ResolveByDedupeKey
// —— **进程每重启一次，全场 open 症状被静默置 resolved**，日志里只有一条
// resolved 事件，两周内几乎不可能被发现。
//
// 所以 `COALESCE(scope_type,”) <> 'fa'` 不是可选项。去掉它之前请先读
// alert_scope_type_test.go 的 TestActiveIncidentsByPrefixSkipsSymptoms。
func (r *Repo) ActiveIncidentsByPrefix(ctx context.Context) ([]*biz.IncidentRow, error) {
	var rows []*alertmodel.Incident
	err := r.ctx(ctx).
		Where("rule LIKE ? ESCAPE '!' AND status IN ? AND COALESCE(scope_type, '') <> ?", "mechops!_%",
			[]string{alertmodel.StatusOpen, alertmodel.StatusAcknowledged, alertmodel.StatusSilenced},
			biz.SymptomScopeTypeFA).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	return mapIncidents(rows), nil
}

func mapIncidents(rows []*alertmodel.Incident) []*biz.IncidentRow {
	out := make([]*biz.IncidentRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, toIncidentRow(row))
	}
	return out
}

func (r *Repo) GetIncident(ctx context.Context, id uint64) (*biz.IncidentRow, error) {
	var row alertmodel.Incident
	if err := r.ctx(ctx).Where("id = ?", id).First(&row).Error; err != nil {
		return nil, notFoundOr(err, "incident")
	}
	if !strings.HasPrefix(row.Rule, "mechops_") {
		return nil, fmt.Errorf("%w: mechops.forbidden", errs.ErrForbidden)
	}
	return toIncidentRow(&row), nil
}

// ListIncidents joins mechops_alert_scope so an unprojected incident is
// invisible (fail-closed, HLD 11.2).
func (r *Repo) ListIncidents(ctx context.Context, q biz.IncidentQuery) ([]*biz.IncidentRow, int64, error) {
	db := r.ctx(ctx).Table("alert_incidents i").
		Joins("INNER JOIN mechops_alert_scope s ON s.incident_id = i.id")
	if len(q.Domains) > 0 {
		db = db.Where("s.dom IN ?", q.Domains)
	}
	if q.LevelCode != "" {
		db = db.Where("s.level_code = ?", q.LevelCode)
	}
	if q.Status != "" {
		db = db.Where("i.status = ?", q.Status)
	}
	if q.SectionCode != "" {
		db = db.Where("s.section_code = ?", q.SectionCode)
	}
	if q.ResourceType != "" {
		db = db.Where("s.resource_type = ?", q.ResourceType)
	}
	if q.From != nil {
		db = db.Where("i.first_fired_at >= ?", *q.From)
	}
	if q.To != nil {
		db = db.Where("i.first_fired_at <= ?", *q.To)
	}
	// T-18 正式版：可选的"只看某个症状的证据行"（T-23 的现成下钻接口）。
	// 0 = 不加谓词 —— 列表默认行集合与改动前完全一致（决策 D-2：默认隐藏证据行
	// 会让子告警在 UI 里彻底不可达，因为本期没有"展开证据"的入口）。
	if q.ParentID > 0 {
		db = db.Where("i.parent_id = ?", q.ParentID)
	}
	// T-31：按资源过滤（0 = 不加谓词）。走投影表 idx_scope_res，不碰
	// labels_json —— 那是 text 列，拿它做谓词等于全表扫 + 每行反序列化。
	if q.ResourceID > 0 {
		db = db.Where("s.primary_resource_id = ?", q.ResourceID)
	}
	// T-51 F 读面行级隔离（PRD-001 §2.2.5）：F 拿到 alerts:list 之后，告警列表
	// 必须与设备列表同一个可见集（我名下工单的设备 ∪ 我扫过的设备）。
	//
	// ⚠️ FieldUserID == "" 时**一个字都不拼**，非 F 的 SQL 与改动前逐字节相同
	// —— 这是"隔离只做加法"的反向保证（断言见 isolation_predicate_test.go）。
	if q.FieldUserID != "" {
		db = db.Where("s.primary_resource_id IN "+biz.FieldScopedResourceIDsSubquery,
			q.FieldUserID, q.FieldUserID)
	}
	db = db.Where("i.deleted_at IS NULL")
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []*alertmodel.Incident
	if err := db.Select("i.*").Order("i.last_fired_at desc").Order("i.id desc").
		Limit(q.PageSize).Offset(q.Offset()).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return mapIncidents(rows), total, nil
}

// ListUnackedIncidents feeds the FR-405 escalation scan: open, never
// acknowledged, fired at or before the cutoff. The cutoff is the smallest
// after_minutes in the level catalog, so the caller never sees an incident
// that cannot be due yet.
//
// ⚠️ **T-18 正式版读侧隔离 M2**：症状行必须排除。两重后果：
//  1. 症状会按 after_minutes 被自动升级 → 与子告警**重复升级、重复打扰**；
//  2. 更隐蔽：escalateIncident 会 UpdateIncidentLevel(..., labelsJSON) **整列
//     覆写 labels_json**，症状的 resource_id / symptom_* 键随之消失 → 下一拍
//     Pass A 再用 canonical labels 覆写回来 → **每拍一次 UPDATE 抖动**，且
//     event_count 语义漂移。
//
// 症状的级别由 Pass A 从子告警推导（只升不降），本来就不该自己再走一遍升级梯。
func (r *Repo) ListUnackedIncidents(ctx context.Context, firedBefore time.Time, limit int) ([]*biz.IncidentRow, error) {
	if limit <= 0 {
		limit = escalationScanLimit
	}
	var rows []*alertmodel.Incident
	if err := r.ctx(ctx).
		Where("rule LIKE ? AND status = ? AND acknowledged_at IS NULL AND first_fired_at <= ? AND deleted_at IS NULL AND COALESCE(scope_type, '') <> ?",
			"mechops%", alertmodel.StatusOpen, firedBefore, biz.SymptomScopeTypeFA).
		Order("first_fired_at asc").Order("id asc").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	// `LIKE 'mechops%'` is a cheap index-friendly prefilter; the authoritative
	// prefix test is the same one GetIncident applies, because `_` in a LIKE
	// pattern is a single-character wildcard.
	out := make([]*biz.IncidentRow, 0, len(rows))
	for _, row := range rows {
		if !strings.HasPrefix(row.Rule, "mechops_") {
			continue
		}
		out = append(out, toIncidentRow(row))
	}
	return out, nil
}

// escalationScanLimit bounds one escalation pass. The single-instance worker
// (S-8) runs every EscalationTick, so a backlog drains over successive ticks
// instead of holding the lock for one long transaction.
const escalationScanLimit = 200

func (r *Repo) ListEvents(ctx context.Context, p biz.Page, incidentID uint64) ([]*biz.AlertEventRow, int64, error) {
	q := r.ctx(ctx).Model(&alertmodel.Event{}).Where("incident_id = ?", incidentID)
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []*alertmodel.Event
	if err := q.Order("occurred_at asc").Order("id asc").Limit(p.PageSize).Offset(p.Offset()).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	out := make([]*biz.AlertEventRow, 0, len(rows))
	for _, e := range rows {
		msg := ""
		if e.Message != nil {
			msg = *e.Message
		}
		out = append(out, &biz.AlertEventRow{
			ID: e.ID, IncidentID: e.IncidentID, EventType: e.EventType, StatusAfter: e.StatusAfter,
			Severity: e.Severity, Title: e.Title, Message: msg, ActorType: e.ActorType,
			ActorID: e.ActorID, Reason: e.Reason, OccurredAt: e.OccurredAt, CreatedAt: e.CreatedAt,
		})
	}
	return out, total, nil
}

func (r *Repo) AppendEvent(ctx context.Context, e *biz.AlertEventRow) error {
	msg := e.Message
	row := &alertmodel.Event{
		IncidentID: e.IncidentID, EventType: e.EventType, StatusAfter: e.StatusAfter,
		Severity: e.Severity, Title: e.Title, Message: &msg, ActorType: e.ActorType,
		ActorID: e.ActorID, SnapshotJSON: "{}", Reason: e.Reason, OccurredAt: e.OccurredAt,
	}
	return r.ctx(ctx).Create(row).Error
}

func (r *Repo) UpdateIncidentState(ctx context.Context, id uint64, p biz.IncidentStatePatch) error {
	updates := map[string]any{}
	if p.Status != nil {
		updates["status"] = *p.Status
	}
	if p.AckAt != nil {
		updates["acknowledged_at"] = *p.AckAt
	}
	if p.AckBy != nil {
		updates["acknowledged_by"] = *p.AckBy
	}
	if p.ResolvedAt != nil {
		updates["resolved_at"] = *p.ResolvedAt
	}
	if p.ResolvedBy != nil {
		updates["resolved_by"] = *p.ResolvedBy
	}
	if p.SilencedUntil != nil {
		updates["silenced_until"] = *p.SilencedUntil
	}
	if p.LastNotified != nil {
		updates["last_notified_at"] = *p.LastNotified
	}
	if len(updates) == 0 {
		return nil
	}
	return r.ctx(ctx).Model(&alertmodel.Incident{}).Where("id = ?", id).Updates(updates).Error
}

func (r *Repo) UpdateIncidentLevel(ctx context.Context, id uint64, levelCode, severity, labelsJSON string) error {
	return r.ctx(ctx).Model(&alertmodel.Incident{}).Where("id = ?", id).
		Updates(map[string]any{"severity": severity, "labels_json": labelsJSON}).Error
}

// ResolveByDedupeKey closes one incident from the evaluator's diff set.
func (r *Repo) ResolveByDedupeKey(ctx context.Context, dedupeKey string, at time.Time) (*biz.IncidentRow, error) {
	var row alertmodel.Incident
	if err := r.ctx(ctx).Where("dedupe_key = ?", dedupeKey).First(&row).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	if row.Status == alertmodel.StatusResolved {
		return nil, nil
	}
	if err := r.ctx(ctx).Model(&alertmodel.Incident{}).Where("id = ?", row.ID).
		Updates(map[string]any{"status": alertmodel.StatusResolved, "resolved_at": at}).Error; err != nil {
		return nil, err
	}
	row.Status = alertmodel.StatusResolved
	row.ResolvedAt = &at
	return toIncidentRow(&row), nil
}

// ---------------------------------------------------------------------------
// Silences
// ---------------------------------------------------------------------------

func (r *Repo) CreateSilence(ctx context.Context, s *biz.SilenceRow) error {
	reason := s.Reason
	row := &alertmodel.Silence{
		Name: s.Name, Scope: "", ScopeType: "", DeviceID: nil, Rule: s.Rule,
		Status: "active", MatchersJSON: s.MatchersJSON, Reason: &reason,
		CreatedBy: s.CreatedBy, StartsAt: s.StartsAt, EndsAt: s.EndsAt,
	}
	if err := r.ctx(ctx).Create(row).Error; err != nil {
		return err
	}
	s.ID = row.ID
	return nil
}

func (r *Repo) ListActiveSilences(ctx context.Context) ([]*biz.SilenceRow, error) {
	now := time.Now()
	var rows []*alertmodel.Silence
	if err := r.ctx(ctx).
		Where("status = ? AND starts_at <= ? AND ends_at > ?", "active", now, now).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*biz.SilenceRow, 0, len(rows))
	for _, s := range rows {
		reason := ""
		if s.Reason != nil {
			reason = *s.Reason
		}
		out = append(out, &biz.SilenceRow{
			ID: s.ID, Name: s.Name, Rule: s.Rule, Status: s.Status,
			MatchersJSON: s.MatchersJSON, Reason: reason, CreatedBy: s.CreatedBy,
			StartsAt: s.StartsAt, EndsAt: s.EndsAt,
		})
	}
	return out, nil
}

func (r *Repo) ListDeliveries(ctx context.Context, p biz.Page, incidentID uint64) ([]*biz.DeliveryRow, int64, error) {
	q := r.ctx(ctx).Model(&alertmodel.Delivery{})
	if incidentID != 0 {
		q = q.Where("incident_id = ?", incidentID)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []*alertmodel.Delivery
	if err := q.Order("id desc").Limit(p.PageSize).Offset(p.Offset()).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	out := make([]*biz.DeliveryRow, 0, len(rows))
	for _, d := range rows {
		msg := ""
		if d.ErrorMessage != nil {
			msg = *d.ErrorMessage
		}
		out = append(out, &biz.DeliveryRow{
			ID: d.ID, IncidentID: d.IncidentID, ChannelID: d.ChannelID, Status: d.Status,
			AttemptCount: d.AttemptCount, ErrorMessage: msg, SentAt: d.SentAt,
			FinishedAt: d.FinishedAt, CreatedAt: d.CreatedAt,
		})
	}
	return out, total, nil
}

// ---------------------------------------------------------------------------
// Alert scope shadow table
// ---------------------------------------------------------------------------

func (r *Repo) UpsertScope(ctx context.Context, rows []*mechops.AlertScope) error {
	if len(rows) == 0 {
		return nil
	}
	return r.ctx(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "incident_id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"dom", "section_code", "site_code", "primary_resource_id", "resource_type",
			"subtype", "level_code", "priority", "status", "first_fired_at", "resolved_at",
		}),
	}).Create(&rows).Error
}

// ListUnprojectedIncidents is the incremental sweep: id > watermark, filtered
// in the application layer (never `rule LIKE` in the incremental SQL).
func (r *Repo) ListUnprojectedIncidents(ctx context.Context, afterID uint64, limit int) ([]*biz.IncidentRow, error) {
	var rows []*alertmodel.Incident
	if err := r.ctx(ctx).Where("id > ?", afterID).Order("id asc").Limit(limit * 4).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*biz.IncidentRow, 0, limit)
	for _, row := range rows {
		if afterID < row.ID && strings.HasPrefix(row.Rule, "mechops_") {
			out = append(out, toIncidentRow(row))
			if len(out) >= limit {
				break
			}
		}
		afterID = row.ID
	}
	return out, nil
}

func (r *Repo) ReconcileScopes(ctx context.Context) ([]*biz.IncidentRow, error) {
	var rows []*alertmodel.Incident
	err := r.ctx(ctx).
		Where("rule LIKE ? ESCAPE '!' AND status IN ?", "mechops!_%",
			[]string{alertmodel.StatusOpen, alertmodel.StatusAcknowledged, alertmodel.StatusSilenced}).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	return mapIncidents(rows), nil
}

func (r *Repo) DeleteOrphanScopes(ctx context.Context, limit int) (int64, error) {
	var ids []uint64
	err := r.ctx(ctx).Table("mechops_alert_scope s").
		Select("s.id").
		Joins("LEFT JOIN alert_incidents i ON i.id = s.incident_id").
		Where("i.id IS NULL").
		Limit(limit).Pluck("s.id", &ids).Error
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	res := r.ctx(ctx).Where("id IN ?", ids).Delete(&mechops.AlertScope{})
	return res.RowsAffected, res.Error
}

func (r *Repo) MaxProjectedIncidentID(ctx context.Context) (uint64, error) {
	var max *uint64
	if err := r.ctx(ctx).Model(&mechops.AlertScope{}).Select("MAX(incident_id)").Scan(&max).Error; err != nil {
		return 0, err
	}
	if max == nil {
		return 0, nil
	}
	return *max, nil
}

// ---------------------------------------------------------------------------
// T-20 噪声统计（FR-304）
// ---------------------------------------------------------------------------

// NoiseRows aggregates mechops incidents per (rule, resource_type, section).
//
// 三个口径写死在这里，改之前先看报表说明：
//   - 只数 scope='mechops'：alert 域自己的规则不参与机电的噪声治理；
//   - 时间轴用 first_fired_at：一条告警只归属它**首次**发生的那个窗口，
//     否则一条长挂的告警会在每个窗口里重复计入；
//   - 设备数用 COUNT(DISTINCT primary_resource_id)：没被投影到的行
//     COALESCE 成 0，算一台「未挂台账」的设备——不这么做，一条只命中
//     未投影资源的规则会得到 0 台设备、除零。
func (r *Repo) NoiseRows(ctx context.Context, from, to time.Time, domains []string) ([]biz.NoiseRow, error) {
	return r.noiseRows(ctx, "", from, to, domains)
}

// NoiseRowsByRule is the same aggregation narrowed to one rule.
func (r *Repo) NoiseRowsByRule(ctx context.Context, ruleKey string, from, to time.Time) ([]biz.NoiseRow, error) {
	return r.noiseRows(ctx, ruleKey, from, to, nil)
}

func (r *Repo) noiseRows(ctx context.Context, ruleKey string, from, to time.Time, domains []string) ([]biz.NoiseRow, error) {
	q := r.ctx(ctx).Table("alert_incidents i").
		Joins("LEFT JOIN mechops_alert_scope s ON s.incident_id = i.id").
		Select(`i.rule AS rule_key,
			COALESCE(MAX(i.rule_name), '') AS rule_name,
			COALESCE(s.resource_type, '') AS resource_type,
			COALESCE(s.section_code, '') AS section_code,
			COUNT(*) AS incidents,
			COUNT(DISTINCT COALESCE(s.primary_resource_id, 0)) AS devices`).
		Where("i.scope = ? AND i.deleted_at IS NULL", "mechops").
		// T-18 正式版读侧隔离 M3：症状行必须排除。不排除的话红黑榜会多出一个
		// **不存在的规则** `mechops_symptom`，条数还不小（PRD 量级 300 症状/日，
		// 在所有规则里排第一），噪声预算白算一份。噪声治理的对象是**原始告警**，
		// 不是聚合结果。
		Where("COALESCE(i.scope_type, '') <> ?", biz.SymptomScopeTypeFA).
		Where("i.first_fired_at >= ? AND i.first_fired_at < ?", from, to)
	if ruleKey != "" {
		q = q.Where("i.rule = ?", ruleKey)
	}
	if len(domains) > 0 {
		q = q.Where("s.dom IN ?", domains)
	}
	var out []biz.NoiseRow
	if err := q.Group("i.rule, s.resource_type, s.section_code").
		Order("incidents desc").
		Scan(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// DailyRuleHits counts incidents per UTC day for one rule.
//
// 用 UTC 日界线而不是本地时区：incident 的 first_fired_at 存的是 UTC，
// 按本地日切会让同一份数据在不同部署时区算出不同的「连续超预算天数」。
func (r *Repo) DailyRuleHits(ctx context.Context, ruleKey string, from, to time.Time) (map[string]int, error) {
	type dayRow struct {
		Day  string
		Hits int
	}
	var rows []dayRow
	if err := r.ctx(ctx).Table("alert_incidents").
		Select("DATE(first_fired_at) AS day, COUNT(*) AS hits").
		Where("scope = ? AND rule = ? AND deleted_at IS NULL", "mechops", ruleKey).
		Where("first_fired_at >= ? AND first_fired_at < ?", from, to).
		Group("DATE(first_fired_at)").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]int, len(rows))
	for _, row := range rows {
		out[row.Day] = row.Hits
	}
	return out, nil
}
