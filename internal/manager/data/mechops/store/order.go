package store

import (
	"context"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

func (r *Repo) CreateOrder(ctx context.Context, o *mechops.WorkOrder, ev *mechops.WorkOrderEvent) error {
	return r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(o).Error; err != nil {
			return err
		}
		ev.OrderID = o.ID
		ev.CreatedAt = time.Now()
		return tx.Create(ev).Error
	})
}

// GetOrderByClientOpID resolves the field-side idempotency key (T-27).
func (r *Repo) GetOrderByClientOpID(ctx context.Context, opID string) (*mechops.WorkOrder, error) {
	var out mechops.WorkOrder
	if err := r.ctx(ctx).Where("client_op_id = ? AND delete_marker = 0", opID).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "order")
	}
	return &out, nil
}

// AppendOrderEvent appends one event without touching the order row (T-27).
func (r *Repo) AppendOrderEvent(ctx context.Context, ev *mechops.WorkOrderEvent) error {
	ev.CreatedAt = time.Now()
	return r.ctx(ctx).Create(ev).Error
}

func (r *Repo) GetOrder(ctx context.Context, id uint64) (*mechops.WorkOrder, error) {
	var out mechops.WorkOrder
	if err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "work order")
	}
	return &out, nil
}

func (r *Repo) ListOrders(ctx context.Context, in biz.ListOrdersQuery) ([]*mechops.WorkOrder, int64, error) {
	q := r.ctx(ctx).Model(&mechops.WorkOrder{}).Where("delete_marker = 0")
	if len(in.Domains) > 0 {
		q = q.Where("dom IN ?", in.Domains)
	}
	// F 的行级隔离：单语句谓词。先查后过滤在分页下会少页（把别人的行取回来
	// 再丢掉，页大小就对不上），所以这里必须下推到 SQL。
	if in.AssigneeID > 0 {
		q = q.Where("assignee_id = ?", in.AssigneeID)
	}
	p, status, levelCode, sectionCode := in.Page, in.Status, in.LevelCode, in.SectionCode
	if status != "" {
		q = q.Where("status = ?", status)
	}
	if levelCode != "" {
		q = q.Where("level_code = ?", levelCode)
	}
	if sectionCode != "" {
		q = q.Where("section_code = ?", sectionCode)
	}
	// T-26：同设备组 24h 内的在途单提示。两条都是可选过滤，不改变既有调用。
	if len(in.PrimaryResourceIDs) > 0 {
		q = q.Where("primary_resource_id IN ?", in.PrimaryResourceIDs)
	}
	if in.CreatedAfter != nil {
		q = q.Where("created_at > ?", *in.CreatedAfter)
	}
	// T-29 判重键：`fa_id = ? AND fault_family = ?`，走复合索引 idx_order_fa
	// (fa_id, fault_family) —— 列序即谓词顺序，改顺序会退化成大范围扫。
	if in.FaID > 0 {
		q = q.Where("fa_id = ?", in.FaID)
	}
	if in.FaultFamily != "" {
		q = q.Where("fault_family = ?", in.FaultFamily)
	}
	if in.IncidentID > 0 {
		q = q.Where("incident_id = ?", in.IncidentID)
	}
	// T-29 占位谓词。**这是"哪些单还占着判重位"的唯一 SQL 落点**
	// （T-29 设计 §3.2）：
	//
	//	pending/assigned/processing/escalated/resolved  永占位（不看时间）
	//	cancelled                                      永不占位
	//	closed                                         自 closed_at 起冷却 24h
	//
	// 用 NOT IN (...) 的等价写法而不是把五个状态列出来：状态集合会增删，
	// 而"取消的作废单不该拦住真单"是一条稳定的业务判断。
	if in.LiveSince != nil {
		q = q.Where("status <> ?", mechops.OrderCancelled).
			Where("(status <> ? OR closed_at > ?)", mechops.OrderClosed, *in.LiveSince)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.WorkOrder
	if err := q.Order("id desc").Limit(p.PageSize).Offset(p.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// UpdateOrder writes the order row and appends its transition event in one
// transaction so the event chain can never diverge from the status column.
//
// ⚠️ **成本列不在这个白名单里，永远不要加**（T-30）。成本走独立的
// UpdateOrderCost：状态流转是"读整行 → 改状态 → 写回"，把成本列放进白名单
// 会让一次并发的流转用内存里的旧值覆盖刚补录的成本，而且不报错。这与 T-18
// §2.3 拒绝"把症状关联写进 labels_json"是同一个理由。
//
// SLA 三列在这里的处理**故意不同**：
//   - sla_minutes / sla_due_at 进白名单：它们建单后不可变，写回的是同一个值；
//   - sla_escalated_at **不进**白名单，走下面那条 `WHERE sla_escalated_at IS NULL`
//     的单独语句：它是 write-once 的幂等主闸。若把它放进 Select，一次"在升级
//     之前读出来的旧行"的流转（内存里是 nil）会把已经落库的升级时间清成 NULL，
//     于是同一张单会被自动升级第二次。语句是两条，事务是一个。
func (r *Repo) UpdateOrder(ctx context.Context, o *mechops.WorkOrder, ev *mechops.WorkOrderEvent) error {
	return r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&mechops.WorkOrder{}).Where("id = ? AND delete_marker = 0", o.ID).
			Select("status", "assignee_id", "assignee_team", "acknowledged_at", "resolved_at",
				"closed_at", "downtime_minutes", "root_cause", "resolution", "review_json",
				"impact_scope_json", "attachments_json", "props_json",
				"sla_minutes", "sla_due_at", "updated_at").
			Updates(o).Error; err != nil {
			return err
		}
		// write-once 的升级时间戳：只在还没写过时落库。COALESCE 语义用
		// `WHERE ... IS NULL` 表达（与 UpdateOrderCost 的 COALESCE 同一手法，
		// 都是把"是不是第一个写入者"交给数据库，而不是先读再判断）。
		if o.SLAEscalatedAt != nil {
			if err := tx.Model(&mechops.WorkOrder{}).
				Where("id = ? AND sla_escalated_at IS NULL", o.ID).
				UpdateColumn("sla_escalated_at", *o.SLAEscalatedAt).Error; err != nil {
				return err
			}
		}
		ev.OrderID = o.ID
		ev.CreatedAt = time.Now()
		return tx.Create(ev).Error
	})
}

func (r *Repo) ListOrderEvents(ctx context.Context, orderID uint64) ([]*mechops.WorkOrderEvent, error) {
	var out []*mechops.WorkOrderEvent
	if err := r.ctx(ctx).Where("order_id = ?", orderID).
		Order("created_at asc").Order("id asc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}
