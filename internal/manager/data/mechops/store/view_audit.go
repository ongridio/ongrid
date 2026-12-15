package store

import (
	"context"
	"errors"
	"slices"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
)

func (r *Repo) CreateView(ctx context.Context, v *mechops.ViewTemplate) error {
	return r.createHonoringEnabled(ctx, v, v.Enabled)
}

func (r *Repo) UpdateView(ctx context.Context, v *mechops.ViewTemplate) error {
	return r.ctx(ctx).Model(&mechops.ViewTemplate{}).Where("id = ? AND delete_marker = 0", v.ID).
		Select("name_zh", "name_en", "layout_json", "panel_defs_json", "filter_schema_json",
			"refresh_interval_seconds", "icon_key", "enabled", "version", "updated_at").
		Updates(v).Error
}

func (r *Repo) GetView(ctx context.Context, id uint64) (*mechops.ViewTemplate, error) {
	var out mechops.ViewTemplate
	if err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "view template")
	}
	return &out, nil
}

func (r *Repo) GetViewByCode(ctx context.Context, code string) (*mechops.ViewTemplate, error) {
	var out mechops.ViewTemplate
	if err := r.ctx(ctx).Where("template_code = ? AND delete_marker = 0", code).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "view template "+code)
	}
	return &out, nil
}

func (r *Repo) ListViews(ctx context.Context, scope, resourceType string) ([]*mechops.ViewTemplate, int64, error) {
	q := r.ctx(ctx).Model(&mechops.ViewTemplate{}).Where("delete_marker = 0")
	if scope != "" {
		q = q.Where("scope = ?", scope)
	}
	if resourceType != "" {
		q = q.Where("(resource_type = ? OR resource_type = '')", resourceType)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.ViewTemplate
	if err := q.Order("scope asc").Order("id asc").Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// ---------------------------------------------------------------------------
// Audit (read-only, mechops-owned query; the audit module is untouched)
// ---------------------------------------------------------------------------

// auditResourceType is the resource_type every mechops audit row carries. It is
// read from the writer's own constant instead of a local literal: the two used
// to be spelled differently ("mechops_resource" here, "mechops" in
// internal/pkg/auditctx/event.go), so this query matched nothing and
// /mechops/audit plus /audit/resource/{id} returned 0 rows for every write the
// API had ever recorded (D-7).
const auditResourceType = auditctx.ResourceMechops

// auditResourceActions 是"audit_logs.resource_id 里装的是 mechops_resources
// 的主键（或它的 resource_code）"的 action 白名单（D-07 / DT-C-04 附带问题）。
//
// 为什么需要白名单：audit_logs.resource_id 是**跨命名空间复用**的一列 ——
// 设备 id、备件 id、FA id、库位 id、工单 id、知识编码都写在同一列里，而
// resource_type 只有一个取值 'mechops'（server/mechops 的 auditSuccess 全部盖
// 这个戳），所以单靠 resource_type 分不出"这是设备 8 的审计"还是"这是库位 8
// 的审计"。47 实测 /audit/resource/8 带回 8 行，其中 5 行其实是点位/库位/门店
// 对象的（验收记录 §11.3 第 2 条）。
//
// 名单里每一项都能在写入侧对上号（server/mechops）：
//
//	mechops_resource_create / _update / _delete / _qr_print  handler_resource.go
//	mechops_status_manual                                    handler_collect_status.go
//	mechops_resource_lifecycle_update                        handler_contract.go
//
// 前四个与 status_manual 的 resource_id 是**十进制 id**，lifecycle 的是
// resource_code —— 两者都要匹配，见 ListByResource。
//
// ⚠️ 新增一个"以设备为对象"的 action 时必须同步加到这里，否则那条留痕在
// /audit/resource/{id} 上会看不见（写得出、读不到 —— 正是 D-07 的另一半）。
// 这正是把"串号"和"漏行"之间的取舍摆明：宁可显式维护一张短名单，也不要回到
// "按数字 id 一律匹配"那种把别人对象的历史混进来的读面。
var auditResourceActions = []string{
	auditctx.ActionMechopsResourceCreate,
	auditctx.ActionMechopsResourceUpdate,
	auditctx.ActionMechopsResourceDelete,
	auditctx.ActionMechopsResourceQrPrint,
	auditctx.ActionMechopsResourceLifecycle,
	auditctx.ActionMechopsStatusManual,
}

// visibleAuditResourceKeys 返回调用方可见（未软删、且在 domains 内）的资源在
// audit_logs.resource_id 里可能出现的**全部键值**，外加一份 键 → dom 的映射
// （投影里的 dom 列要用）。
//
// 两类键都要，因为写入侧就是两种形态：
//   - **十进制 id**：resource_create / _update / _delete / _qr_print /
//     status_manual（handler_resource.go、handler_collect_status.go）；
//   - **resource_code**：resource_lifecycle_update（handler_contract.go:148）。
//
// 只取 id 会让"谁把这台设备改成 retired 的"从 /audit 上消失（写得出、读不到）。
// 这与旧 JOIN 行为一致 —— `a.resource_id = CAST(res.id AS CHAR)` 也匹配不到
// 编码形态的行 —— 但既然这里已经要扫一次资源表，把编码一起带上零成本。
//
// 为什么不在 SQL 里 JOIN（原来的形状）：`JOIN mechops_resources res ON
// a.resource_id = CAST(res.id AS CHAR)` 的等值比较两边 collation 不同 ——
// audit_logs.resource_id 继承库默认 utf8mb4_unicode_ci，而 CAST(... AS CHAR)
// 取的是**连接** collation（应用 DSN 带 charset=utf8mb4，MySQL 8 下是
// utf8mb4_0900_ai_ci）→ `Error 1267 Illegal mix of collations`。两个读接口因此
// 在 47 上恒空，且被 Count 的兜底分支吞成 200 + 空集（见 ListInDomain 的注释）。
//
// 换成本函数 + 参数化的 `resource_id IN (?)`：比较的两边变成"列 vs 常量"，
// MySQL 按列的 collation 走，与连接 collation 无关（同一段 SQL 里的
// `a.resource_type = ?` 一直是这么工作的）；SQLite 侧逐字同形。资源表在本域
// 是千级（十公里级路网也是这个量级），分页与 total 仍然由一条 SQL 算出来。
func (r *Repo) visibleAuditResourceKeys(ctx context.Context, domains []string) ([]string, map[string]string, error) {
	q := r.ctx(ctx).Table("mechops_resources").Where("delete_marker = 0")
	if len(domains) > 0 {
		q = q.Where("dom IN ?", domains)
	}
	var rows []struct {
		ID           uint64 `gorm:"column:id"`
		ResourceCode string `gorm:"column:resource_code"`
		Dom          string `gorm:"column:dom"`
	}
	if err := q.Select("id, resource_code, dom").Order("id asc").Scan(&rows).Error; err != nil {
		return nil, nil, err
	}
	keys := make([]string, 0, len(rows)*2)
	domByKey := make(map[string]string, len(rows)*2)
	for _, row := range rows {
		id := uitoa(row.ID)
		keys = append(keys, id)
		domByKey[id] = row.Dom
		if row.ResourceCode != "" && row.ResourceCode != id {
			keys = append(keys, row.ResourceCode)
			domByKey[row.ResourceCode] = row.Dom
		}
	}
	return keys, domByKey, nil
}

// auditSelect 是两条读面共用的投影。dom 列不再由 SQL 取（它来自资源表，见
// visibleAuditResourceIDs），取回来后在 Go 侧按 id 填。
const auditSelect = "a.id, a.occurred_at, a.user_email, a.action, a.resource_type, a.resource_id, a.status, a.request_id AS trace"

func (r *Repo) ListInDomain(ctx context.Context, q biz.AuditQuery) ([]*biz.AuditRow, int64, error) {
	// allDomains（q.Domains 为空）= 调用方不限中心（超管；audit:list 在 T-51 矩阵里
	// 也只有 A 持有）。这条路径**不按"设备键"收窄**：audit_logs.resource_id 是
	// 跨命名空间复用的列，用设备 id/编码做 IN 会把 FA / 规则模板 / 契约 / 知识 /
	// 采集配置 / 导出自身等对象的留痕全部漏掉 —— 47 复验实测 mechops 审计 527 行
	// 只列得出 338 行，189 行（35.9%）永不出现（DT-C2-01）。
	// 非超管（q.Domains 非空）仍按可见设备键过滤：那些对象的行没有中心列可判，
	// 不能为了补齐就跨中心放出去。
	var keys []string
	var domByKey map[string]string
	allDomains := len(q.Domains) == 0
	if !allDomains {
		var err error
		keys, domByKey, err = r.visibleAuditResourceKeys(ctx, q.Domains)
		if err != nil {
			return nil, 0, err
		}
		if len(keys) == 0 {
			return []*biz.AuditRow{}, 0, nil
		}
	}
	db := r.ctx(ctx).Table("audit_logs a").
		Where("a.resource_type = ?", auditResourceType)
	if !allDomains {
		db = db.Where("a.resource_id IN ?", keys)
	}
	if q.ActorID != nil {
		db = db.Where("a.user_id = ?", *q.ActorID)
	}
	if q.Obj != "" {
		db = db.Where("a.action LIKE ?", q.Obj+"%")
	}
	if q.From != nil {
		db = db.Where("a.occurred_at >= ?", *q.From)
	}
	if q.To != nil {
		db = db.Where("a.occurred_at <= ?", *q.To)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		// D-07：这里原来是 `return []*biz.AuditRow{}, 0, nil`（注释写着
		// "没有 audit_logs 表的部署不该把页面拖垮"）。那一句把 1267 的 collation
		// 错误吞成了 **200 + 空集** —— 读面在 47 上坏了整整两轮验收，接口一声
		// 不响，前端也分不出"没有审计"和"查询坏了"。吞错误的代价（留痕查不出来
		// 而没人知道）比"少一个页面"高得多，所以现在上抛，让 handler 回 500。
		return nil, 0, err
	}
	if total == 0 {
		return []*biz.AuditRow{}, 0, nil
	}
	var rows []*biz.AuditRow
	if err := db.Select(auditSelect).
		Order("a.occurred_at desc").Limit(q.PageSize).Offset(q.Offset()).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	if allDomains {
		// 超管路径没收窄行集合，但投影的 dom 列仍要按"设备对象"回填：
		// audit_logs.resource_id 跨命名空间复用（备件/工单/库位 id 与设备 id
		// 同号），只有 auditResourceActions 里的行才真的是设备行；其余行按
		// action 白名单过滤后 dom 留空，避免把同号设备的中心错标到别的对象上
		// （47 r22 复测：全空也错，错标也错 —— 正确做法是只给设备行填）。
		_, m, derr := r.visibleAuditResourceKeys(ctx, nil)
		if derr != nil {
			return nil, 0, derr
		}
		domByKey = m
	}
	for _, row := range rows {
		if domByKey == nil {
			continue
		}
		if allDomains && !slices.Contains(auditResourceActions, row.Action) {
			continue
		}
		row.Dom = domByKey[row.ResourceID]
	}
	return rows, total, nil
}

// ListByResource 返回"这一台设备"的全部审计（FR-903 的设备维度读面）。
//
// 与 ListInDomain 一样不再 JOIN（collation 1267），并且按 auditResourceActions
// 把 resource_id 的命名空间收窄到"设备"：命中的是
//   1. resource_id = 十进制 id  —— resource_create/update/delete/qr_print/status_manual；
//   2. resource_id = resource_code —— resource_lifecycle_update（写的是编码）。
// 两条都在白名单内，所以既不会漏掉设备的生命周期留痕，也不会把同号备件/库位/
// 功能体的审计混进来。
//
// 资源不存在或已软删 → 返回空集（不是 404）：旧实现是 JOIN，查不到资源时
// JOIN 自然为空；handler 侧早已做过资源存在性与域校验（biz.AuditByResource）。
func (r *Repo) ListByResource(ctx context.Context, resourceID uint64, domains []string, from, to *time.Time) ([]*biz.AuditRow, int64, error) {
	var res struct {
		ID           uint64 `gorm:"column:id"`
		ResourceCode string `gorm:"column:resource_code"`
		Dom          string `gorm:"column:dom"`
	}
	err := r.ctx(ctx).Table("mechops_resources").Select("id, resource_code, dom").
		Where("id = ? AND delete_marker = 0", resourceID).Take(&res).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return []*biz.AuditRow{}, 0, nil
		}
		return nil, 0, err
	}
	if len(domains) > 0 && !slices.Contains(domains, res.Dom) {
		return []*biz.AuditRow{}, 0, nil
	}
	keys := []string{uitoa(resourceID)}
	if res.ResourceCode != "" && res.ResourceCode != keys[0] {
		keys = append(keys, res.ResourceCode)
	}
	db := r.ctx(ctx).Table("audit_logs a").
		Where("a.resource_type = ? AND a.action IN ? AND a.resource_id IN ?",
			auditResourceType, auditResourceActions, keys)
	if from != nil {
		db = db.Where("a.occurred_at >= ?", *from)
	}
	if to != nil {
		db = db.Where("a.occurred_at <= ?", *to)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if total == 0 {
		return []*biz.AuditRow{}, 0, nil
	}
	var rows []*biz.AuditRow
	if err := db.Select(auditSelect).
		Order("a.occurred_at desc").Limit(200).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	for _, row := range rows {
		row.Dom = res.Dom
	}
	return rows, total, nil
}

func uitoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	buf := [20]byte{}
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
