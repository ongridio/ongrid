package mechops

// T-52：配置热更新与通知可达（FR-904）。
//
// # 三层结构
//
//	读（热）  service.go 的 OpsSettings / opsSettingsTTL —— 30s TTL 快照
//	写（这里）UpdateOpsSettings —— 校验 + 落 system_settings + 立即失效快照
//	证（这里）GetOpsSettings / SendTestNotification —— 让"生效了"和"发得出去"
//	          变成两个能被看见的事实
//
// # 为什么不新增环境变量（验收原文）
//
// 开关和保留期都住在 system_settings 的 mechops_ops 类目下。加一个
// ONGRID_MECHOPS_* 的代价不是"多一个变量"，而是"改它必须重启 manager" ——
// 而 FR-904 的验收就是"变更即时生效（无需重启）"。环境变量只能表示**启动时**
// 的决定，用它表达运行期开关，等于把这个任务的目标自己否掉。
//
// 唯一保留的环境变量是 ONGRID_MECHOPS_HISTORY_RETENTION_DAYS：它现在是"未配置
// 时的默认值"，老部署的行为一个字节没变（见 RetentionPolicyNow 的注释）。

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	setting "github.com/ongridio/ongrid/internal/manager/model/setting"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// DefaultNotificationsEnabled 是"未配置通知开关"时的取值 = 开。
//
// 为什么默认开：T-52 之前的行为就是"有渠道就投递"。把默认改成关，会让升级
// 完成的那个瞬间所有告警静默 —— 一次升级不该悄悄关掉告警。
const DefaultNotificationsEnabled = true

// opsSettingKind 是配置项的类型，决定 Settings 页画什么控件、后端怎么校验。
const (
	opsKindBool     = "bool"
	opsKindSeverity = "severity"
	opsKindDays     = "days"
)

// OpsSettingItem 是一项运行开关的**当前生效值**与它的来源。
type OpsSettingItem struct {
	Key  string `json:"key"`
	Kind string `json:"kind"`
	// Value is the effective value as a string ("" for an unset severity floor).
	Value string `json:"value"`
	// Default is the value used when no row exists. 它必须能被页面直接展示，
	// 所以是字符串而不是 any：前端不需要知道 bool/int 的差异也能画"默认 xx"。
	Default string `json:"default"`
	// Source is one of db / default / stale / invalid. **页面上必须显示它**：
	// "我改的值没生效"的第一个问题就是"库里的行到底在不在"。
	Source string `json:"source"`
	// Min / Max bound the days kind (both 0 for the other kinds).
	Min int `json:"min,omitempty"`
	Max int `json:"max,omitempty"`
	// Unit is the human-readable unit ("天" / ""), for the page's suffix.
	Unit string `json:"unit,omitempty"`
}

// OpsSettingsView is the GET /settings payload.
type OpsSettingsView struct {
	Category string           `json:"category"`
	Items    []OpsSettingItem `json:"items"`
	// RefreshWithinSeconds 是热更新的最大延迟（= opsSettingsTTL）。页面上写死
	// "30s" 会与实现漂移，所以由后端给出这个数。
	RefreshWithinSeconds int  `json:"refresh_within_seconds"`
	Degraded             bool `json:"degraded"`
	// Wired is false when the settings store is not assembled. 此时每一项都是
	// default，页面必须显示"未接配置库"而不是把默认值当成运维配的值。
	Wired bool `json:"wired"`
	// Notify is the reachability block (T-52 第二件事).
	Notify NotifyReachability `json:"notify"`
}

// NotifyReachability is what the Settings page needs to answer "通知能不能发出去".
type NotifyReachability struct {
	// ChannelsWired is false when the probe port is not assembled.
	ChannelsWired bool               `json:"channels_wired"`
	Channels      []NotifyChannelRow `json:"channels"`
	// Enabled mirrors the notifications_enabled switch so the page can say
	// "渠道配了 3 个，但总开关关着，所以一条都不会发" —— 这两个事实必须分开展示，
	// 合成一句"通知不可达"会让运维去改渠道配置。
	Enabled     bool   `json:"enabled"`
	MinSeverity string `json:"min_severity"`
}

// GetOpsSettings returns the effective values plus their provenance.
func (s *Service) GetOpsSettings(ctx context.Context) (*OpsSettingsView, error) {
	ops := s.OpsSettings(ctx)
	out := &OpsSettingsView{
		Category:             setting.CategoryMechopsOps,
		RefreshWithinSeconds: int(s.opsTTL / time.Second),
		Degraded:             ops.Degraded,
		Wired:                s.dep.Settings != nil,
		Items: []OpsSettingItem{
			{
				Key:     setting.KeyMechopsNotificationsEnabled,
				Kind:    opsKindBool,
				Value:   strconv.FormatBool(ops.NotificationsEnabled),
				Default: strconv.FormatBool(DefaultNotificationsEnabled),
			},
			{
				Key:     setting.KeyMechopsNotifyMinSeverity,
				Kind:    opsKindSeverity,
				Value:   ops.NotifyMinSeverity,
				Default: "",
			},
			{
				Key:   setting.KeyMechopsRetentionStatusHistoryDays,
				Kind:  opsKindDays,
				Value: strconv.Itoa(s.RetentionPolicyNow(ctx).StatusHistoryDays),
				// 这一项的"默认值"取**本进程的启动配置**（
				// ONGRID_MECHOPS_HISTORY_RETENTION_DAYS 化解出的
				// cfg.HistoryRetentionDays），而不是代码常量：未配置本键时它真的
				// 就是这个值，页面显示 90 而实际按 30 跑会让人以为配置坏了。
				Default: strconv.Itoa(s.cfg.HistoryRetentionDays),
				Max:     maxRetentionDays,
				Unit:    "days",
			},
			{
				Key:     setting.KeyMechopsRetentionFAStateHistoryDays,
				Kind:    opsKindDays,
				Value:   strconv.Itoa(s.RetentionPolicyNow(ctx).FAStateHistoryDays),
				Default: strconv.Itoa(DefaultRetentionPolicy().FAStateHistoryDays),
				Max:     maxRetentionDays,
				Unit:    "days",
			},
			{
				Key:     setting.KeyMechopsRetentionAlertLabelsDays,
				Kind:    opsKindDays,
				Value:   strconv.Itoa(s.RetentionPolicyNow(ctx).AlertLabelsDays),
				Default: strconv.Itoa(DefaultRetentionPolicy().AlertLabelsDays),
				Max:     maxRetentionDays,
				Unit:    "days",
			},
		},
		Notify: NotifyReachability{
			Enabled:     ops.NotificationsEnabled,
			MinSeverity: ops.NotifyMinSeverity,
			Channels:    []NotifyChannelRow{},
		},
	}
	for i := range out.Items {
		out.Items[i].Source = ops.Sources[out.Items[i].Key]
		if out.Items[i].Source == "" {
			out.Items[i].Source = opsSourceDefault
		}
	}
	if s.dep.NotifyProbe != nil {
		out.Notify.ChannelsWired = true
		channels, err := s.dep.NotifyProbe.ListEnabledNotifyChannels(ctx)
		if err != nil {
			// 渠道清单读不到不是"没有渠道"：如实报 []，并让 Degraded 带上这个
			// 事实，页面会显示"读不到"而不是"没配置"。
			s.log.Warn("mechops: list notify channels failed", "err", err)
			out.Degraded = true
		} else if channels != nil {
			out.Notify.Channels = channels
		}
	}
	return out, nil
}

// OpsSettingsPatch is the PATCH /settings body. Every field is a pointer so
// "not mentioned" and "set to zero" stay distinguishable — the difference
// matters for the retention days, where 0 is a real value (disabled).
type OpsSettingsPatch struct {
	NotificationsEnabled        *bool   `json:"notifications_enabled"`
	NotifyMinSeverity           *string `json:"notify_min_severity"`
	RetentionStatusHistoryDays  *int    `json:"retention_status_history_days"`
	RetentionFAStateHistoryDays *int    `json:"retention_fa_state_history_days"`
	RetentionAlertLabelsDays    *int    `json:"retention_alert_labels_days"`
}

// Empty reports whether the patch carries nothing (→ 400, not a no-op 200: an
// empty save usually means the UI lost the form, and answering 200 would hide it).
func (p OpsSettingsPatch) Empty() bool {
	return p.NotificationsEnabled == nil && p.NotifyMinSeverity == nil &&
		p.RetentionStatusHistoryDays == nil && p.RetentionFAStateHistoryDays == nil &&
		p.RetentionAlertLabelsDays == nil
}

// OpsSettingChange is one written (category, key, value) triple, returned so the
// handler can put it in the audit payload and the page can show "改了什么".
type OpsSettingChange struct {
	Key      string `json:"key"`
	Value    string `json:"value"`
	Previous string `json:"previous"`
}

// UpdateOpsSettings validates and persists a patch, then drops the hot-reload
// cache so the change is visible on the **next** decision instead of after the
// 30s TTL. The TTL is the ceiling for changes made by *another* process; a
// change made through this endpoint takes effect immediately.
func (s *Service) UpdateOpsSettings(ctx context.Context, in OpsSettingsPatch) ([]OpsSettingChange, error) {
	if s.dep.Settings == nil {
		return nil, fmt.Errorf("%w: mechops.settings_not_wired", errs.ErrNotWiredYet)
	}
	if in.Empty() {
		return nil, invalid("no setting in the patch")
	}
	current := s.OpsSettings(ctx)
	changes := make([]OpsSettingChange, 0, 5)

	write := func(key, value, previous string) error {
		if err := s.dep.Settings.Set(ctx, setting.CategoryMechopsOps, key, value, false); err != nil {
			return err
		}
		changes = append(changes, OpsSettingChange{Key: key, Value: value, Previous: previous})
		return nil
	}

	if in.NotificationsEnabled != nil {
		if err := write(setting.KeyMechopsNotificationsEnabled,
			strconv.FormatBool(*in.NotificationsEnabled),
			strconv.FormatBool(current.NotificationsEnabled)); err != nil {
			return changes, err
		}
	}
	if in.NotifyMinSeverity != nil {
		floor, valid := normalizeSeverityFloor(*in.NotifyMinSeverity)
		if !valid {
			return changes, invalid("notify_min_severity must be one of info, warning, critical or empty")
		}
		if err := write(setting.KeyMechopsNotifyMinSeverity, floor, current.NotifyMinSeverity); err != nil {
			return changes, err
		}
	}
	days := []struct {
		key      string
		value    *int
		previous int
	}{
		{setting.KeyMechopsRetentionStatusHistoryDays, in.RetentionStatusHistoryDays, current.Retention.StatusHistoryDays},
		{setting.KeyMechopsRetentionFAStateHistoryDays, in.RetentionFAStateHistoryDays, current.Retention.FAStateHistoryDays},
		{setting.KeyMechopsRetentionAlertLabelsDays, in.RetentionAlertLabelsDays, current.Retention.AlertLabelsDays},
	}
	for _, d := range days {
		if d.value == nil {
			continue
		}
		if err := validateRetentionDays(*d.value); err != nil {
			return changes, err
		}
		if err := write(d.key, strconv.Itoa(*d.value), strconv.Itoa(d.previous)); err != nil {
			return changes, err
		}
	}

	// 写成功之后立刻失效快照：这是"保存即生效"（而不是"30s 后生效"）的实现点。
	// 即便上面某一次 Set 成功、后面失败，也必须失效 —— 否则已写入的那一项要等
	// 30s 才被读到，而运维看到的是"保存失败了但这半项生效了"。
	s.InvalidateOpsSettings()
	return changes, nil
}

// validateRetentionDays bounds one retention period.
//
// 0 是合法的（完全禁用清理），负数不是：-1 天无法解释成任何东西，而"把负数
// 当成 0"会让一个手滑的负号变成"停止清理"。
func validateRetentionDays(days int) error {
	if days < 0 {
		return invalid("retention days must be >= 0 (0 disables the cleanup)")
	}
	if days > maxRetentionDays {
		return invalid("retention days must be <= %d", maxRetentionDays)
	}
	return nil
}

// severityFloorOrder ranks the three levels the platform uses.
//
// 只接受 info / warning / critical：这三档与 alert_incidents.severity 的取值
// 一致（见 mechops alert 模板）。"严重"/"SEV1" 这类别名一律拒绝 —— 接受它们
// 就意味着每个消费方都要再写一遍映射表。
var severityFloorOrder = map[string]int{
	"info":     1,
	"warning":  2,
	"critical": 3,
}

// normalizeSeverityFloor validates one floor value. "" is valid (= no floor).
func normalizeSeverityFloor(raw string) (string, bool) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return "", true
	}
	if _, ok := severityFloorOrder[v]; !ok {
		return "", false
	}
	return v, true
}

// severityAtLeast reports whether `severity` is at or above `floor`.
// An unknown severity is treated as "below the floor" (fail-closed): sending
// nothing on an unclassifiable incident is recoverable, waking people up at 3am
// for a value nobody recognises is not.
func severityAtLeast(severity, floor string) bool {
	if floor == "" {
		return true
	}
	got, ok := severityFloorOrder[strings.ToLower(strings.TrimSpace(severity))]
	if !ok {
		return false
	}
	return got >= severityFloorOrder[floor]
}

// TestNotificationResult is the POST /notifications/test payload.
type TestNotificationResult struct {
	Sent          int                `json:"sent"`
	Failed        int                `json:"failed"`
	Inhibited     bool               `json:"inhibited"`
	InhibitReason string             `json:"inhibit_reason,omitempty"`
	Channels      []NotifyChannelRow `json:"channels"`
	SentAt        time.Time          `json:"sent_at"`
	// NotificationsEnabled mirrors the switch at the moment of the send so the
	// operator learns "发是发出去了，但总开关是关的，生产告警照样不发".
	NotificationsEnabled bool `json:"notifications_enabled"`
}

// SendTestNotification delivers one probe message through the configured
// channels (T-52「通知可达」).
//
// **它不受 notifications_enabled 约束**：那个开关关的是"生产告警的投递"，
// 而运维点"发送测试消息"这件事本身就是在验证渠道 —— 开关关着还发不出去的话，
// 就永远没办法在真正打开之前先验证一次。返回里带上开关现状，让"开关是关的"
// 这件事显式可见（而不是被悄悄忽略）。
func (s *Service) SendTestNotification(ctx context.Context, in NotifyProbeInput) (*TestNotificationResult, error) {
	if s.dep.NotifyProbe == nil {
		return nil, fmt.Errorf("%w: mechops.notify_probe_not_wired", errs.ErrNotWiredYet)
	}
	severity := strings.ToLower(strings.TrimSpace(in.Severity))
	if severity == "" {
		severity = "warning"
	}
	if _, ok := severityFloorOrder[severity]; !ok {
		return nil, invalid("severity must be one of info, warning, critical")
	}
	subject := strings.TrimSpace(in.Subject)
	if subject == "" {
		subject = "【机电运维】通知渠道测试消息"
	}
	body := strings.TrimSpace(in.Body)
	if body == "" {
		body = "这是一条来自机电运维「系统设置」页的测试消息。收到即表示该渠道可达。"
	}
	res, err := s.dep.NotifyProbe.Probe(ctx, NotifyProbeInput{
		ChannelIDs: in.ChannelIDs,
		Severity:   severity,
		Subject:    subject,
		Body:       body,
	})
	if err != nil {
		return nil, err
	}
	out := &TestNotificationResult{
		Sent:                 res.Sent,
		Failed:               res.Failed,
		Inhibited:            res.Inhibited,
		InhibitReason:        res.InhibitReason,
		SentAt:               time.Now(),
		Channels:             []NotifyChannelRow{},
		NotificationsEnabled: s.OpsSettings(ctx).NotificationsEnabled,
	}
	if channels, listErr := s.dep.NotifyProbe.ListEnabledNotifyChannels(ctx); listErr == nil && channels != nil {
		out.Channels = channels
	}
	return out, nil
}
