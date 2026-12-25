package store

import (
	"context"
	"fmt"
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

// GetOrderByInspectionRun resolves the inspection idempotency key (T-35).
//
// 与 client_op_id 同一套读法：唯一索引在第一层挡住重复建单，这个方法让第二次
// 点击能拿到既有单号。`delete_marker = 0` 的条件不能省 —— 被软删的单仍然占着
// 那个唯一索引值，若不过滤，调用方会拿到一张自己看不见的单。
func (r *Repo) GetOrderByInspectionRun(ctx context.Context, runID uint64) (*mechops.WorkOrder, error) {
	var out mechops.WorkOrder
	if err := r.ctx(ctx).Where("inspection_run_id = ? AND delete_marker = 0", runID).First(&out).Error; err != nil {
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

// whereClause is one WHERE fragment plus its bind values.
//
// The predicate construction is kept PURE (a function of the query struct, no
// *gorm.DB, no repo state) because that is the only way to assert the generated
// SQL byte-for-byte. T-51 R-11 makes that assertion mandatory: with mixed roles
// the clause becomes `(dom IN (nonField) OR (dom IN (field) AND assignee_id = ?))`,
// and inverting the OR or swapping the two dom sets means either "everybody sees
// everything" or "everybody sees half a page" — neither is visible from a
// row-count test on a two-row fixture.
type whereClause struct {
	SQL  string
	Args []any
}

// applyOrderScope pushes the caller's centre set and (for an F) the assignee
// restriction down into one statement.
func applyOrderScope(q *gorm.DB, in biz.ListOrdersQuery) *gorm.DB {
	for _, c := range orderScopeClauses(in) {
		q = q.Where(c.SQL, c.Args...)
	}
	return q
}

// orderScopeClauses builds the centre + assignee predicates of the order list.
//
// Three shapes, and the first two MUST stay byte-for-byte what shipped before
// T-51 (that is what keeps the regression surface at zero):
//
//	no FieldDoms, or no AssigneeID  → dom IN ? [+ assignee_id = ?]     (today)
//	FieldDoms == Domains (pure F)   → dom IN ? AND assignee_id = ?     (today's F)
//	mixed                           → (dom IN (nonField) OR (dom IN (field) AND assignee_id = ?))
//
// nonField = Domains − FieldDoms. When Domains is empty (superuser / AllDomains)
// no dom predicate is pushed at all and FieldDoms is IGNORED: pushing
// `dom IN (field)` there would restrict the superuser to the centres in which he
// happens to be an F (design §十 9.3).
func orderScopeClauses(in biz.ListOrdersQuery) []whereClause {
	var out []whereClause
	if len(in.Domains) > 0 {
		if len(in.FieldDoms) == 0 || in.AssigneeID == 0 {
			out = append(out, whereClause{SQL: "dom IN ?", Args: []any{in.Domains}})
		} else {
			nonField := domsExcept(in.Domains, in.FieldDoms)
			if len(nonField) == 0 {
				// Every visible centre is an F centre: the pure-F shape.
				out = append(out, whereClause{SQL: "dom IN ?", Args: []any{in.Domains}})
			} else {
				return append(out, whereClause{
					SQL:  "(dom IN ? OR (dom IN ? AND assignee_id = ?))",
					Args: []any{nonField, in.FieldDoms, in.AssigneeID},
				})
			}
		}
	}
	// F 的行级隔离：单语句谓词。先查后过滤在分页下会少页（把别人的行取回来
	// 再丢掉，页大小就对不上），所以这里必须下推到 SQL。
	if in.AssigneeID > 0 {
		out = append(out, whereClause{SQL: "assignee_id = ?", Args: []any{in.AssigneeID}})
	}
	return out
}

// domsExcept returns the entries of all that are not in drop, preserving all's
// order (the golden SQL assertion compares strings, so the order has to be a
// function of the input and not of a map).
func domsExcept(all, drop []string) []string {
	if len(drop) == 0 {
		return all
	}
	skip := make(map[string]struct{}, len(drop))
	for _, d := range drop {
		skip[d] = struct{}{}
	}
	out := make([]string, 0, len(all))
	for _, d := range all {
		if _, ok := skip[d]; ok {
			continue
		}
		out = append(out, d)
	}
	return out
}

func (r *Repo) ListOrders(ctx context.Context, in biz.ListOrdersQuery) ([]*mechops.WorkOrder, int64, error) {
	q := r.ctx(ctx).Model(&mechops.WorkOrder{}).Where("delete_marker = 0")
	q = applyOrderScope(q, in)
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
	//	closed                                         永不占位（闭环即让位）
	//
	// ⚠️ 口径 = **2026-12-16 PRD-001 严格验收 S-01 修正后的**：已 closed 的单
	// **不再**自 closed_at 起冷却 24h（那是 S-01 之前的口径，被用户判定与 PRD
	// 「24 小时内未闭环 → 409」不符；47 上有复验记录：33/34 两张 closed 单存在时
	// POST /orders → 200）。Go 侧同口径见 biz 的 `orderOccupiesDedupeSlot`。
	//
	// 这里曾经写过 `(status <> closed OR closed_at > LiveSince)` —— 它让 SQL 与
	// Go 两侧占位口径不一致（预检说放行、提交 SQL 说占位），且 closed 候选会挤
	// 占 ≤20 行的候选窗。r4 按主裁定的 S-02b 收敛成"NOT IN (cancelled, closed)"。
	//
	// LiveSince 字段名保留（判重查询的既有契约），但结论已与时间点无关：
	// 它现在的语义是"只看仍未闭环且未作废的单"。保留 `!= nil` 判断是因为
	// LiveSince 是**可选**谓词（症状转单反查 / "这张 FA 有哪些单"不传它，
	// 那时不该做任何占位过滤）。
	if in.LiveSince != nil {
		q = q.Where("status NOT IN ?", []string{mechops.OrderCancelled, mechops.OrderClosed})
	}
	// T-33 复盘状态过滤（`GET /orders?review_state=overdue`）。
	//
	// 四条谓词与 biz.ReviewStateOf 的判定顺序**逐条对应**，这是刻意的：
	// 两处实现同一张状态表，一旦有一处多写/少写一个条件，`?review_state=X`
	// 与详情里的 review.state 就会对不上 —— 而那种不一致最难发现（列表里没有
	// 这张单，详情里却说它逾期）。用例里做了"每个状态都取列表、再逐行派生
	// 比对"的交叉断言。
	//
	// now 只取一次：pending 与 overdue 是 <= / < 的互补对，两个不同的 now 会让
	// 边界行同时落进两个查询或都不落（关单那一秒恰好是 due）。
	if in.ReviewState != "" {
		now := time.Now()
		switch in.ReviewState {
		case string(biz.ReviewStateDone):
			q = q.Where("reviewed_at IS NOT NULL")
		case string(biz.ReviewStateNotClosed):
			q = q.Where("reviewed_at IS NULL AND review_due_at IS NULL")
		case string(biz.ReviewStatePending):
			q = q.Where("reviewed_at IS NULL AND review_due_at IS NOT NULL AND review_due_at >= ?", now)
		case string(biz.ReviewStateOverdue):
			q = q.Where("reviewed_at IS NULL AND review_due_at IS NOT NULL AND review_due_at < ?", now)
		default:
			// 闭集校验在 biz.ListOrders 里（非法值 400，永远走不到这里）。
			// 走得到说明调用方绕过用例直接用了存储查询 —— 返回空集比忽略过滤
			// 安全（忽略会把"逾期单"变成"全部单"）。
			q = q.Where("1 = 0")
		}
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

// OrderReviewRate counts review coverage over the same scope/filters as
// ListOrders. The four buckets are disjoint and mirror the exact predicates of
// the review_state filter above (ReviewStateOf):
//
//	reviewed            : reviewed_at IS NOT NULL
//	overdue_unreviewed  : reviewed_at IS NULL AND review_due_at IS NOT NULL AND due < now
//	pending_review      : reviewed_at IS NULL AND review_due_at IS NOT NULL AND due >= now
//	not_closed          : reviewed_at IS NULL AND review_due_at IS NULL
func (r *Repo) OrderReviewRate(ctx context.Context, in biz.ListOrdersQuery, now time.Time) (biz.OrderReviewRateCounts, error) {
	var out biz.OrderReviewRateCounts
	base := func() *gorm.DB {
		q := r.ctx(ctx).Model(&mechops.WorkOrder{}).Where("delete_marker = 0")
		q = applyOrderScope(q, in)
		if in.Status != "" {
			q = q.Where("status = ?", in.Status)
		}
		if in.LevelCode != "" {
			q = q.Where("level_code = ?", in.LevelCode)
		}
		if in.SectionCode != "" {
			q = q.Where("section_code = ?", in.SectionCode)
		}
		if len(in.PrimaryResourceIDs) > 0 {
			q = q.Where("primary_resource_id IN ?", in.PrimaryResourceIDs)
		}
		if in.CreatedAfter != nil {
			q = q.Where("created_at > ?", *in.CreatedAfter)
		}
		if in.FaID > 0 {
			q = q.Where("fa_id = ?", in.FaID)
		}
		if in.FaultFamily != "" {
			q = q.Where("fault_family = ?", in.FaultFamily)
		}
		if in.IncidentID > 0 {
			q = q.Where("incident_id = ?", in.IncidentID)
		}
		// 占位谓词与 ListOrders 逐字同口径（S-01 / S-02b：closed 与 cancelled
		// 都永不占位）—— 两处必须一起改，否则统计里的在途数与判重结论会打架。
		if in.LiveSince != nil {
			q = q.Where("status NOT IN ?", []string{mechops.OrderCancelled, mechops.OrderClosed})
		}
		return q
	}
	count := func(q *gorm.DB) (int, error) {
		var n int64
		err := q.Count(&n).Error
		return int(n), err
	}
	var err error
	if out.Total, err = count(base()); err != nil {
		return out, err
	}
	if out.Reviewed, err = count(base().Where("reviewed_at IS NOT NULL")); err != nil {
		return out, err
	}
	if out.OverdueUnreviewed, err = count(base().Where("reviewed_at IS NULL AND review_due_at IS NOT NULL AND review_due_at < ?", now)); err != nil {
		return out, err
	}
	if out.PendingReview, err = count(base().Where("reviewed_at IS NULL AND review_due_at IS NOT NULL AND review_due_at >= ?", now)); err != nil {
		return out, err
	}
	if out.NotClosed, err = count(base().Where("reviewed_at IS NULL AND review_due_at IS NULL")); err != nil {
		return out, err
	}
	return out, nil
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
				"sla_minutes", "sla_due_at",
				// T-33 两列：review_due_at 由关单那一次写入（之后不再变），
				// reviewed_at 由 SubmitReview 写入且**只在首次**（biz 侧判 nil）。
				// 两列都进白名单，理由与 sla_minutes 相同：写回的是同一个值，
				// 不会覆盖别人的并发修改（真正可能被覆盖的是"别人刚写入的
				// reviewed_at"，而 UpdateOrder 是"读整行 → 改 → 写回"，这中间
				// 的窗口由 biz 的 write-once 判据兜住：进来时 nil 才写）。
				"review_due_at", "reviewed_at",
				"updated_at").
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

// ---------------------------------------------------------------------------
// T-33 复盘截止时刻的存量回填
// ---------------------------------------------------------------------------

// backfillReviewBatch 是每批回填的行数。
//
// 用"分批读 + 逐行写"而不是一条 SQL：`closed_at + 24h` 没法在 SQL 里表达成
// 方言无关的形式（SQLite 是 `datetime(closed_at, '+24 hours')`，MySQL 是
// `DATE_ADD(...)`）—— T-55 已经踩过"SQL 里写日期函数方言不通"这条。而回填
// 只在启动时跑一次、存量行是千级以内，分批的代价可以忽略。
//
// 每批一个事务：中途崩掉已经写好的批次不会回滚，而 `review_due_at IS NULL`
// 这个谓词让"重跑"天然幂等（写过的行不再入选）。
const backfillReviewBatch = 500

// BackfillReviewDueAt 给存量**已关单但没有截止时刻**的行补上 `closed_at + window`。
//
// 为什么必须回填（而不是让它自然为空）：派生顺序是
// `reviewed_at → review_due_at → now > due`，而 `review_due_at == nil` 命中
// 第二档 → 落到 `not_closed`。于是**一张已经关掉的单会显示"还没关单"** ——
// 一个肉眼可见的错误状态，而且它同时让"待复盘 / 逾期"两个列表都漏掉这些单。
//
// 出口条件（写进任务验收，也是测试断言）：跑完之后
// `status='closed' AND review_due_at IS NULL AND closed_at IS NOT NULL` 的行数
// 必须是 **0**。
//
// 幂等：谓词里带 `review_due_at IS NULL`，跑第二次时第一次的结果不再入选，
// 返回 0 行。**不要**把它改成"按 closed_at 重算全部" —— 那会把已经按旧政策
// 冻结的历史行改写成新政策（T-30 费率快照的同一条纪律：政策改了不追溯）。
func (r *Repo) BackfillReviewDueAt(ctx context.Context, window time.Duration) (int64, error) {
	if window <= 0 {
		return 0, fmt.Errorf("mechops store: review window must be positive, got %s", window)
	}
	var total int64
	for {
		var rows []struct {
			ID       uint64     `gorm:"column:id"`
			ClosedAt *time.Time `gorm:"column:closed_at"`
		}
		// delete_marker 不过滤：软删的单同样是"已经关掉的单"，留着 due 为空
		// 会让 T-49 的 SQL（它按 delete_marker = 0 过滤）之外的人看到矛盾数据。
		// 这一步是**数据修复**，不是业务查询。
		if err := r.ctx(ctx).Model(&mechops.WorkOrder{}).
			Select("id", "closed_at").
			Where("status = ? AND review_due_at IS NULL AND closed_at IS NOT NULL", mechops.OrderClosed).
			Order("id asc").Limit(backfillReviewBatch).
			Scan(&rows).Error; err != nil {
			return total, fmt.Errorf("mechops store: scan review backfill batch: %w", err)
		}
		if len(rows) == 0 {
			return total, nil
		}
		err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
			for _, row := range rows {
				if row.ClosedAt == nil {
					continue
				}
				due := row.ClosedAt.Add(window)
				if err := tx.Model(&mechops.WorkOrder{}).
					Where("id = ? AND review_due_at IS NULL", row.ID).
					UpdateColumn("review_due_at", due).Error; err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return total, fmt.Errorf("mechops store: backfill review_due_at: %w", err)
		}
		total += int64(len(rows))
	}
}

// CountClosedWithoutReviewDue 数"已关单但没有复盘截止时刻"的行（回填的出口条件）。
//
// 单独一个方法而不是让测试自己拼 SQL：这条断言要在两个地方成立（迁移出口、
// 用例层交叉验证），把 SQL 写两遍就有一遍会写错的可能。
func (r *Repo) CountClosedWithoutReviewDue(ctx context.Context) (int64, error) {
	var n int64
	err := r.ctx(ctx).Model(&mechops.WorkOrder{}).
		Where("status = ? AND review_due_at IS NULL AND closed_at IS NOT NULL AND delete_marker = 0",
			mechops.OrderClosed).
		Count(&n).Error
	return n, err
}
