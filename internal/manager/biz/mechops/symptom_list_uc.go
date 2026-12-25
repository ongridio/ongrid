package mechops

// T-23 下钻：**点一个功能体，看它聚合出了哪些症状**（GET /symptoms）。
//
// 审计缺口（本次补齐的东西）：症状行已经落库了，但大屏上点开一个功能体只看得到
// 成员设备，看不到它聚合出的症状。症状成了"只有报表里数得出来、现场看不见"的
// 数据，闭环在最后一米断掉。
//
// 三个口径写死在这里：
//
//  1. **级别：投影表优先、labels 兜底、最后给 P3**。症状行的级别不在
//     alert_incidents 的列上（本表没有 level 列），权威值在合并后的
//     mechops_alert_scope.level_code，退一步是 labels_json 的 mechops_level
//     （SymptomLevelOf 就是这两步）。两步都拿不到时给 P3 而**不是空串**：
//     这一版的前端是只读列表，空字符串会渲染出一个没有级别徽标的行，看起来
//     像"这条症状没有级别"，而真相是"投影还没追上"。P3 是中性值，且与
//     SymptomLevelFallback 一处定义。
//     为什么不在 biz 里"猜 P1"：把未知判成 P1 会让 P1 数虚高；判成 P3 只是
//     让人多看一眼，代价最小。
//  2. **status 是两态投影**（见 SymptomQuery.Status 的长注释）：`open` 包含
//     ack / silenced。用户确认过的症状仍然没恢复，隐藏它等于把"我正在处理"
//     的那几条从下钻里删掉。
//  3. **空结果不是错误**：没有症状（新功能体、或者还没坏过）是正常状态，
//     返回 ([], 0, nil)，HTTP 200 + `items: []`。404 会让前端的"还没有症状"
//     文案变成"加载失败"，把正常状态报成故障。

import (
	"context"
	"fmt"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

const (
	// SymptomListDefaultPageSize 是 GET /symptoms 的默认页大小。
	SymptomListDefaultPageSize = 20
	// SymptomListMaxPageSize 是页大小上限。100 而不是 Page.Normalize 的 200：
	// 这张列表是给人看的详情面（面板 380px 宽），200 行既滚不动也没有意义，
	// 而它每条都要一次 evidence_count 聚合。
	SymptomListMaxPageSize = 100
	// SymptomStatusOpen / SymptomStatusResolved 是**查询参数的取值**（不是
	// status 列的字面量集合 —— 那里还有 ack / silenced）。
	SymptomStatusOpen     = "open"
	SymptomStatusResolved = "resolved"
	// SymptomLevelFallback 是"级别取不到"时的展示兜底（见文件头第 1 条）。
	SymptomLevelFallback = mechops.LevelP3
)

// SymptomListItem 是 GET /symptoms 的一行。
//
// 字段名与 JSON 对齐前端类型（web/src/api/mechops.ts 的 SymptomListItem）：
// 前端只做展示，不做二次推导 —— 级别已经在服务端定好，别在两边各算一遍。
type SymptomListItem struct {
	ID           uint64 `json:"id"`
	FaID         uint64 `json:"fa_id"`
	FaultFamily  string `json:"fault_family"`
	Level        string `json:"level"`
	Title        string `json:"title"`
	Status       string `json:"status"`
	FirstFiredAt string `json:"first_fired_at"`
	LastFiredAt  string `json:"last_fired_at"`
	EventCount   uint64 `json:"event_count"`
	// EvidenceCount 是这一条症状聚了多少条证据 —— 下钻最有信息量的数：
	// "1 条症状 ← 6 条告警"里的那个 6。
	EvidenceCount int `json:"evidence_count"`
	// ResolvedAt 为 null 表示还没恢复（前端据此决定是否显示恢复时间）。
	ResolvedAt *string `json:"resolved_at"`
}

// ListSymptoms 按功能体分页列症状行。
//
// 校验按"400 要早于任何查询"的顺序做：分页、status 闭集。fa_id 非必填（不传
// 就是"可见域内的全部症状"，排障时会这么用），但它是大屏下钻的唯一入口。
func (s *Service) ListSymptoms(ctx context.Context, sc Scope, q SymptomQuery) ([]SymptomListItem, int64, error) {
	if s.dep.Symptoms == nil {
		return nil, 0, fmt.Errorf("%w: mechops.symptom_not_wired", errs.ErrNotWiredYet)
	}
	q, err := normalizeSymptomQuery(q)
	if err != nil {
		return nil, 0, err
	}
	// fail-closed：非超级用户且域集合为空时用 [""] 表达"什么都看不见"
	// （与 NoiseRows / SymptomShadowReport 同口径）。
	if domains, filtered := domFilter(sc); filtered {
		q.Domains = domains
	}
	// T-51 F 读面行级隔离（PRD-001 §2.2.5）：症状挂在功能体上，F 拿到
	// alerts:list 之后"哪些 FA 的症状算我的"由 FA 成员里有我的设备决定。
	// 非 F 恒为 ""，SQL 一个字不变。
	q.FieldUserID = fieldUserIDForRows(sc)

	rows, total, err := s.dep.Symptoms.ListSymptoms(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	items := make([]SymptomListItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, SymptomListItem{
			ID:            row.ID,
			FaID:          row.FaID,
			FaultFamily:   row.FaultFamily,
			Level:         symptomListLevel(row),
			Title:         row.Title,
			Status:        row.Status,
			FirstFiredAt:  formatSymptomTime(row.FirstFiredAt),
			LastFiredAt:   formatSymptomTime(row.LastFiredAt),
			EventCount:    row.EventCount,
			EvidenceCount: row.EvidenceCount,
			ResolvedAt:    formatSymptomTimePtr(row.ResolvedAt),
		})
	}
	return items, total, nil
}

// normalizeSymptomQuery 校验并补默认值。handler 也校验一次（400 要早于查询），
// 这里是第二道 —— biz 是唯一能被程序直接调用的入口。
func normalizeSymptomQuery(q SymptomQuery) (SymptomQuery, error) {
	switch q.Status {
	case "":
		// 默认只看未恢复的：下钻的第一问永远是"现在有什么问题"。
		q.Status = SymptomStatusOpen
	case SymptomStatusOpen, SymptomStatusResolved:
	default:
		return q, invalid("status must be one of open|resolved")
	}
	if q.Page.Page <= 0 {
		q.Page.Page = 1
	}
	if q.Page.PageSize <= 0 {
		q.Page.PageSize = SymptomListDefaultPageSize
	}
	if q.Page.PageSize > SymptomListMaxPageSize {
		return q, invalid("page_size must be within 1..%d", SymptomListMaxPageSize)
	}
	return q, nil
}

// symptomListLevel 取一行的展示级别：投影 → labels → P3。
func symptomListLevel(row SymptomListRow) string {
	if level, ok := SymptomLevelOf(row.LevelCode, row.LabelsJSON); ok {
		return level
	}
	return SymptomLevelFallback
}

// formatSymptomTime 输出 RFC3339（带偏移）。
//
// **不做 UTC 归一化**：first_fired_at 是进程本地时区写入的（见
// SymptomShadowReport 的长注释），原样带偏移输出，前端 new Date() 会按浏览器
// 时区显示。强行转 UTC 会把读数的人和告警列表里的同一个时间看成两个时间。
func formatSymptomTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

// formatSymptomTimePtr 保留"没有值"这个状态（JSON null），不要补成零值时间：
// resolved_at 为 null 与 "0001-01-01T00:00:00Z" 在语义上是两件事。
func formatSymptomTimePtr(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	v := t.Format(time.RFC3339)
	return &v
}
