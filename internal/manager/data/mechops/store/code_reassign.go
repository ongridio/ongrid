package store

// ---------------------------------------------------------------------------
// T-66b：主码全量重赋的**存储层**三件事（取数 / 已占号 / 单行 CAS）
//
// 这一层刻意只做"一条 SQL 一件事"：规划（哪些行拿哪个号）是 biz 的纯逻辑
// （biz.PlanProvinceCodeAssignments），编排（分批 / 审计 / CSV / 回滚）是 CLI。
// 放在 store 的东西只有三条，而它们都必须是**只有真库能回答**的问题：
//
//	ListResourcesForRecode  live 行在哪、按什么顺序
//	ListReservedCodes       哪些主码已经被占（含软删行 —— 标签还贴在现场）
//	ApplyResourceRecode     这一行现在是不是还挂着 oldCode（CAS），别人动过就
//	                        RowsAffected=0，绝不覆盖
//
// 三条纪律（写在这里免得下一个改动顺手破坏）：
//
//  1. **只碰 resource_code**（`UpdateColumn`，不是 `Updates`）：`updated_at`
//     不动（重赋不是"业务编辑"，不该把台账的 modified 时间全部刷一遍）、
//     `legacy_code` 不动（它就是旧码，扫码旧码反查靠它）、`labels_json` /
//     `status` / `name` 一个字都不动。
//  2. **不套事务**：一行一个 autocommit CAS。整批套事务会把锁持到批尾，而
//     重赋是维护窗口里的长跑；行级 CAS 已经保证"不覆盖别人的改动"。
//  3. **不做映射猜测**：撞 `uk_res_code` 上抛（`errs.ErrConflict`），由调用方
//     记成 conflict 而不是静默重试 —— 静默改号会让 CSV 与库里对不上。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"strings"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ListResourcesForRecode 取待重赋的存量行（live、按 id 升序）。
//
// 列白名单（design §6.4 步骤 1）：规划只需要 id / dom / resource_type / name /
// resource_code / equip_name_code / equip_position_code。不 `SELECT *` 是
// 因为这张表有 props_json / labels_json 两个 TEXT 大列 —— 万级行全量读进来
// 只是为了让规划看三段码，没有理由把大列也搬进内存。
//
// dom 为空 = 不限中心；limit<=0 = 不限行数（`--limit` 是试跑用的，默认不限）。
// 只取 `delete_marker = 0`：软删行不参与重赋（它们的号仍在 ListReservedCodes 里，
// 那是"不许被回收"的另一件事）。
func (r *Repo) ListResourcesForRecode(ctx context.Context, dom string, limit int) ([]*mechops.Resource, error) {
	db := r.ctx(ctx).Model(&mechops.Resource{}).
		Select("id", "dom", "resource_type", "name", "resource_code",
			"equip_name_code", "equip_position_code").
		Where("delete_marker = 0")
	if d := strings.TrimSpace(dom); d != "" {
		db = db.Where("dom = ?", d)
	}
	if limit > 0 {
		db = db.Limit(limit)
	}
	var out []*mechops.Resource
	if err := db.Order("id asc").Find(&out).Error; err != nil {
		return nil, fmt.Errorf("mechops: list resources for recode: %w", err)
	}
	return out, nil
}

// ListReservedCodes 返回已被占用的主码集合（**含软删行**，`Unscoped()`）。
//
// 为什么含软删行：软删行不占 `uk_res_code`（索引带 `delete_marker`），所以从
// 唯一键的角度那些号是"空"的。但"回收一个已删资产的号码"是对现场旧标签的隐患
// —— 那张标签还贴在设备上，扫出来会命中一台新设备。所以规划阶段把落在
// reserved 里的新码一律剔出计划（reason `reserved_by_soft_deleted`）。
//
// 返回集合（map）而不是切片：调用方要按行做 O(1) 判重，而这张台账是万级的。
// 空串不入集（历史上未赋码的行 resource_code 可能是空串，它不是"被占用的号"）。
func (r *Repo) ListReservedCodes(ctx context.Context) (map[string]struct{}, error) {
	var codes []string
	if err := r.ctx(ctx).Unscoped().Model(&mechops.Resource{}).
		Pluck("resource_code", &codes).Error; err != nil {
		return nil, fmt.Errorf("mechops: list reserved resource codes: %w", err)
	}
	out := make(map[string]struct{}, len(codes))
	for _, c := range codes {
		if c = strings.TrimSpace(c); c != "" {
			out[c] = struct{}{}
		}
	}
	return out, nil
}

// ApplyResourceRecode 把一行的主码从 oldCode 改到 newCode（单行 CAS，autocommit）。
//
// SQL 语义：
//
//	UPDATE mechops_resources SET resource_code = ?
//	 WHERE id = ? AND resource_code = ? AND delete_marker = 0
//
// 返回 (applied, error)：
//
//	applied=true               改了 1 行（成功）
//	applied=false, err=nil     0 行受影响 —— 这一行已被别人改过/删掉（cas_miss）
//	err 命中的是 errs.ErrConflict  撞 `uk_res_code`：newCode 已被另一个活行占用
//	其它 err                   数据库错误，调用方必须停下来
//
// `UpdateColumn`（而不是 `Update`/`Updates`）是三件事的保证：不触发钩子、
// 不写 `updated_at`、只写这一列。
func (r *Repo) ApplyResourceRecode(ctx context.Context, id uint64, oldCode, newCode string) (bool, error) {
	return r.casResourceCode(ctx, id, oldCode, newCode)
}

// RollbackResourceRecode 是 ApplyResourceRecode 的反向操作：CAS 的谓词是
// "现在挂的是 newCode"，把 oldCode 写回去（`--rollback=<csv>` 用）。
//
// 参数顺序刻意与 Apply 一致（id, 现在的码, 要写回的码），调用点不必去想
// "谁是 old 谁是 new"—— 回滚时它们只是反过来了。
func (r *Repo) RollbackResourceRecode(ctx context.Context, id uint64, newCode, oldCode string) (bool, error) {
	return r.casResourceCode(ctx, id, newCode, oldCode)
}

// casResourceCode 是上面两个方法的共同实现。
func (r *Repo) casResourceCode(ctx context.Context, id uint64, fromCode, toCode string) (bool, error) {
	if id == 0 {
		return false, fmt.Errorf("%w: resource id is required", errs.ErrInvalid)
	}
	res := r.ctx(ctx).Model(&mechops.Resource{}).
		Where("id = ? AND resource_code = ? AND delete_marker = 0", id, fromCode).
		UpdateColumn("resource_code", toCode)
	if res.Error != nil {
		if isDuplicateKey(res.Error) {
			// 撞唯一键：目标码已被另一个活行占用。上抛（调用方记 conflict /
			// duplicate），绝不静默换一个号 —— 那会让 CSV 与库里对不上。
			return false, fmt.Errorf("%w: resource %d new code %q is already taken",
				errs.ErrConflict, id, toCode)
		}
		return false, fmt.Errorf("mechops: recode resource %d: %w", id, res.Error)
	}
	return res.RowsAffected == 1, nil
}
