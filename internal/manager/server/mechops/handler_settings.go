package mechops

// T-52 / T-53 的 HTTP 适配层：系统设置（运行开关 + 数据保留）与通知可达性。
//
// 三条口径：
//
//  1. **审计在这里写，不在 biz 写**。配置变更审计走既有的 auditmw +
//     SetAuditEvent 通道（audit_logs 表，T-51 刚给它加了 center/deny_code 两列），
//     不新建审计表。写在这里的理由与其它写端点一致：审计属于"这次 HTTP 请求
//     做了什么"，而 biz 层的方法签名里没有 request。payload 里带**改前/改后两个
//     值** —— 只记"谁改了设置"而不记改成什么，等于没法追查。
//
//  2. **键名一个都不在 handler 里出现**。生效值/默认值/单位全由
//     biz.GetOpsSettings 给出，handler 只负责把 JSON 递出去。多一处键名字面量
//     就多一处漂移。
//
//  3. **权限键统一 mechops:settings:write**（四个端点共用）。理由见
//     permissions_uc.go 里 menuWriteKeyAsReadKey 的登记：settings 域没有读键
//     （键面冻结在 45），而这一页**整页**都是平台配置，A 之外不该看见 ——
//     连只读都不给（保留期与开关的现值本身就是运维内部信息）。

import (
	"net/http"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

// getOpsSettings 是 GET /settings。
func (h *Handler) getOpsSettings(w http.ResponseWriter, r *http.Request) {
	out, err := h.svc.Domain().GetOpsSettings(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// updateOpsSettings 是 PATCH /settings。
//
// 幂等：同一份 patch 连打两次，第二次写的是同样的值，审计里会出现两条
// （"改了什么"的记录本来就不该去重）。返回体是**改完之后**的完整视图，这样
// 前端不需要再发一次 GET。
func (h *Handler) updateOpsSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		NotificationsEnabled        *bool   `json:"notifications_enabled"`
		NotifyMinSeverity           *string `json:"notify_min_severity"`
		RetentionStatusHistoryDays  *int    `json:"retention_status_history_days"`
		RetentionFAStateHistoryDays *int    `json:"retention_fa_state_history_days"`
		RetentionAlertLabelsDays    *int    `json:"retention_alert_labels_days"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	patch := biz.OpsSettingsPatch{
		NotificationsEnabled:        in.NotificationsEnabled,
		NotifyMinSeverity:           in.NotifyMinSeverity,
		RetentionStatusHistoryDays:  in.RetentionStatusHistoryDays,
		RetentionFAStateHistoryDays: in.RetentionFAStateHistoryDays,
		RetentionAlertLabelsDays:    in.RetentionAlertLabelsDays,
	}
	changes, err := h.svc.Domain().UpdateOpsSettings(r.Context(), patch)
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsSettingsUpdate, "mechops_ops", err,
			map[string]any{"patch_keys": patchKeys(patch)})
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsSettingsUpdate, "mechops_ops", "mechops_ops",
		map[string]any{"changes": changePayload(changes)})
	out, err := h.svc.Domain().GetOpsSettings(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// testNotification 是 POST /notifications/test。
//
// ⚠️ 它**不**受 notifications_enabled 约束（见 biz.SendTestNotification 的注释）：
// 关着总开关还发不出测试消息，运维就永远没法在打开之前验证一次渠道。
func (h *Handler) testNotification(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ChannelIDs []uint64 `json:"channel_ids"`
		Severity   string   `json:"severity"`
		Subject    string   `json:"subject"`
		Body       string   `json:"body"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().SendTestNotification(r.Context(), biz.NotifyProbeInput{
		ChannelIDs: in.ChannelIDs,
		Severity:   in.Severity,
		Subject:    in.Subject,
		Body:       in.Body,
	})
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsNotificationTest, "notifications", err, nil)
		writeErr(w, r, err)
		return
	}
	// 审计里记 sent/failed 两个数：这是"谁在什么时候验证过通知链路、结果如何"
	// 的唯一留痕（测试消息本身不进 notification_deliveries —— 它不属于任何
	// incident，硬塞一行会让投递列表出现挂不上的孤儿）。
	auditSuccess(r, auditmodel.ActionMechopsNotificationTest, "notifications", "test_notification",
		map[string]any{"sent": out.Sent, "failed": out.Failed, "channels": len(out.Channels)})
	writeJSON(w, http.StatusOK, out)
}

// getRetentionStatus 是 GET /retention/status。
func (h *Handler) getRetentionStatus(w http.ResponseWriter, r *http.Request) {
	out, err := h.svc.Domain().GetRetentionStatus(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// listRetentionArchive 是 GET /retention/archive（FR-905 归档可查）。
//
// 参数：table（可选，三张被清理表之一）、from/to（RFC3339 或 unix 秒，可选，
// 按 archived_at）、page/page_size（默认 1/20，上限 100）。响应
// {items,total,page,page_size}，payload 原样以 JSON 透出。
func (h *Handler) listRetentionArchive(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	from, err := svc.Time(q.Get("from"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	to, err := svc.Time(q.Get("to"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().ListRetentionArchive(r.Context(), sc, biz.ArchiveQuery{
		SourceTable: q.Get("table"),
		From:        from,
		To:          to,
		Page:        svc.Page(q.Get("page"), q.Get("page_size")),
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// runRetention 是 POST /retention/run：手动触发一次保留期清理（FR-905）。
//
// 6h 定时清理之外给运维/验收一个可观测的触发点：清理幂等、分批（≤5000/批、
// ≥200ms 间隔），返回本次各表删除行数；过期行先归档再删除（归档失败不删）。
// 挂 settings:write（与 /retention/status、/retention/archive 同键）。
func (h *Handler) runRetention(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.Domain().CleanupOnce(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pruned_status_history":   res.PrunedHistory,
		"pruned_fa_state_history": res.PrunedFAStateHistory,
		"pruned_alert_labels":     res.PrunedAlertLabels,
		"pruned_scopes":           res.PrunedScopes,
		"batches":                 res.Batches,
		"per_batch":               res.PerBatch,
		"elapsed_ms":              res.Elapsed.Milliseconds(),
		"skipped":                 res.Skipped,
	})
}

// patchKeys lists the keys a patch touches, for the failure audit row.
func patchKeys(p biz.OpsSettingsPatch) []string {
	keys := make([]string, 0, 5)
	if p.NotificationsEnabled != nil {
		keys = append(keys, "notifications_enabled")
	}
	if p.NotifyMinSeverity != nil {
		keys = append(keys, "notify_min_severity")
	}
	if p.RetentionStatusHistoryDays != nil {
		keys = append(keys, "retention_status_history_days")
	}
	if p.RetentionFAStateHistoryDays != nil {
		keys = append(keys, "retention_fa_state_history_days")
	}
	if p.RetentionAlertLabelsDays != nil {
		keys = append(keys, "retention_alert_labels_days")
	}
	return keys
}

// changePayload flattens the change list into an audit-friendly []map.
//
// 用数组而不是 map：同一个请求里"改了哪几项"的顺序是有意义的（运维是按表单
// 顺序改的），而 map 会把它打乱。
func changePayload(changes []biz.OpsSettingChange) []map[string]any {
	out := make([]map[string]any, 0, len(changes))
	for _, c := range changes {
		out = append(out, map[string]any{"key": c.Key, "from": c.Previous, "to": c.Value})
	}
	return out
}
