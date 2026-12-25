package store

// ---------------------------------------------------------------------------
// C2（docs/21 §4.2）：存量主码"位置段二次重赋"的**存储层**两件事
//
// 为什么单独一个文件、而不是往 code_reassign.go 里加：
//
//	`recode-province-codes`（T-66b）与它的单测是本次改动的**回归面**（docs/21
//	R-7）。新增能力单独落一个文件，`code_reassign.go` 一行不改 —— 那边的方法
//	（ListResourcesForRecode / ListReservedCodes / ApplyResourceRecode /
//	RollbackResourceRecode）语义一个字不动。
//
// 放在 store 的东西只有两条，而它们都是**只有真库能回答**的问题：
//
//	ListResourcesForRestage      live 行在哪（**多带 site_code 一列**：C2 的
//	                             位置段来自站点映射，不读行上旧的位置码）
//	ReassignResourceCodeAndPosition  这一行现在是不是还挂着 (oldCode, oldPos)
//	                             —— 两列同谓词、两列同改（CAS）
//
// 三条纪律（与 code_reassign.go 同源）：
//
//  1. **只碰 resource_code 与 equip_position_code 两列**（`UpdateColumns`，
//     不是 `Updates`）：`updated_at` 不动（重赋不是"业务编辑"，不该把台账的
//     modified 时间全刷一遍）、`legacy_code` 不动（它是"迁移前的旧平台码"，
//     回滚也不还原它）、`equip_position`（**位置名称**列）不动（共码之后它是
//     站点可读性的唯一承载，docs/21 §3.4）、`labels_json` / `code_state` /
//     `status` / `asset_changes` 一个字都不动。
//  2. **不套事务**：一行一个 autocommit CAS（整批套事务会把锁持到批尾）。
//  3. **不做映射猜测**：撞 `uk_res_code` 上抛（`errs.ErrConflict`），由调用方
//     记成 conflict 而不是静默换一个号 —— 静默改号会让 CSV 与库里对不上。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"strings"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ListResourcesForRestage 取待"位置段重赋"的存量行（live、按 id 升序）。
//
// 与 ListResourcesForRecode 的差别只有一列：**多读 `site_code`**。C2 的位置段
// 由 `--site-az-map` 按站点查表得到（docs/21 §4.2「位置段来源」），所以站点码
// 是规划的必需输入，而 T-66b 那边不需要它。
//
// 列白名单（不 `SELECT *`）：这张表有 props_json / labels_json 两个 TEXT 大列，
// 万级行全量读进来只为了看 4 段码 + 站点，没道理把大列也搬进内存。
//
// dom 为空 = 不限中心；limit<=0 = 不限行数（`--limit` 是试跑用的）。只取
// `delete_marker = 0`：软删行不参与重赋（它们的号仍在 ListReservedCodes 里 ——
// 那是"不许被回收"的另一件事）。
func (r *Repo) ListResourcesForRestage(ctx context.Context, dom string, limit int) ([]*mechops.Resource, error) {
	db := r.ctx(ctx).Model(&mechops.Resource{}).
		Select("id", "dom", "resource_type", "name", "site_code", "resource_code",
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
		return nil, fmt.Errorf("mechops: list resources for restage: %w", err)
	}
	return out, nil
}

// ReassignResourceCodeAndPosition 把一行的主码与位置码**一起**从 (oldCode, oldPos)
// 改到 (newCode, newPos)（单行两列 CAS，autocommit）。
//
// SQL 语义：
//
//	UPDATE mechops_resources
//	   SET resource_code = ?, equip_position_code = ?
//	 WHERE id = ? AND resource_code = ? AND equip_position_code = ? AND delete_marker = 0
//
// 为什么两列一起改、且**两列都进谓词**（docs/21 §4.1 第 4 行）：只改主码会让
// `equip_position_code` 与主码互不自洽（主码位置段 `AZ0599`、列里还挂着
// `ACC-1216-TUN`）；而只把 `resource_code` 放进谓词，则"别人刚把位置码改成
// 另一个值"的行会被我们连主码带位置码一起覆盖 —— 那是覆盖别人的改动。
//
// 返回 (applied, error)：
//
//	applied=true                改了 1 行（成功）
//	applied=false, err=nil      0 行受影响 —— 这一行已被别人改过/删掉（cas_miss）
//	err 命中的是 errs.ErrConflict   撞 `uk_res_code`：newCode 已被另一个活行占用
//	err 命中的是 errs.ErrInvalid    入参不全（四个参数都必填，见下）
//	其它 err                    数据库错误，调用方必须停下来
//
// 参数顺序是"现在的值 → 要写的值"（与 `RollbackResourceRecode` 的调用习惯同）：
// 回滚就是把它反着调一遍（旧码/旧位置码填在 old*，新码/新位置码填在 new*）。
//
// 四个参数**都必填**：空串谓词（拿空串去比 resource_code）不是"匹配不到"，而是
// "把一批没有码的行一起改掉"的隐患（T-66c 的 RevertResourceCodeMeta 同款
// 守卫）。所以空串直接 ErrInvalid，不冒险。
//
// `UpdateColumns`（而不是 `Update`/`Updates`）是三件事的保证：不触发钩子、
// 不写 `updated_at`、只写 map 里那两个列名。
func (r *Repo) ReassignResourceCodeAndPosition(ctx context.Context, id uint64,
	oldCode, oldPos, newCode, newPos string) (bool, error) {
	if id == 0 {
		return false, fmt.Errorf("%w: resource id is required", errs.ErrInvalid)
	}
	if strings.TrimSpace(oldCode) == "" || strings.TrimSpace(oldPos) == "" ||
		strings.TrimSpace(newCode) == "" || strings.TrimSpace(newPos) == "" {
		return false, fmt.Errorf("%w: old/new code and position are all required", errs.ErrInvalid)
	}
	res := r.ctx(ctx).Model(&mechops.Resource{}).
		Where("id = ? AND resource_code = ? AND equip_position_code = ? AND delete_marker = 0",
			id, oldCode, oldPos).
		UpdateColumns(map[string]any{
			"resource_code":       newCode,
			"equip_position_code": newPos,
		})
	if res.Error != nil {
		if isDuplicateKey(res.Error) {
			// 撞唯一键：目标主码已被另一个活行占用。上抛（调用方记 conflict /
			// duplicate），绝不静默换一个号 —— 那会让 CSV 与库里对不上。
			return false, fmt.Errorf("%w: resource %d new code %q is already taken",
				errs.ErrConflict, id, newCode)
		}
		return false, fmt.Errorf("mechops: restage resource %d: %w", id, res.Error)
	}
	return res.RowsAffected == 1, nil
}
