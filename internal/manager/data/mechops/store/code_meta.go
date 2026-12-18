package store

// ---------------------------------------------------------------------------
// T-66c：存量设备 `equip_name_code` / `equip_position_code` 补码的**存储层**
//
// 与 T-66b 的 code_reassign.go 同一个形状：这一层只做"一条 SQL 一件事"，
// 规划在 biz（biz.PlanCodeMeta，纯逻辑），编排在 CLI。
//
// 四件事只有真库能回答：
//
//	ListResourcesForCodeMeta   存量行在哪（列白名单，不搬 props_json / labels_json）
//	CodeMetaSiteNames          site_id → 站点中文名（一次批量取，**不是**逐行 N+1）
//	UpdateResourceCodeMeta     这一行的两列还空着吗（CAS，**只填空值**）
//	RevertResourceCodeMeta     回滚：这一行现在挂的还是我补的那组值吗
//
// 三条纪律（与 T-66b 逐条对应，写在这里免得下一个改动顺手破坏）：
//
//  1. **只写三列**（equip_name_code / equip_position_code / equip_position），
//     `UpdateColumns` 传 map 而不是 `Updates`：不触发钩子、**不写 updated_at**
//     （补登记信息不是业务编辑，不该把台账"最近更新"列集体刷一遍）、
//     `resource_code` / `legacy_code` / `code_state` / `lifecycle_state` /
//     `labels_json` 一个字节都不动。**不写 asset_changes**（同 T-66b 的纪律：
//     这不是一次业务编辑）。
//  2. **只填空值**（CASE + OR 谓词）：存量里存在"半填"行（某张已审批的申请单
//     填了 equip_name_code 但 equip_position_code 空）。双空谓词
//     `WHERE equip_name_code='' AND equip_position_code=''` 会让这种行永远补不上
//     并被误记成 skippedExisting；`OR` 谓词 + `CASE WHEN … = '' THEN ? ELSE … END`
//     只填空的那一列，天然处理半填且仍然幂等（第二次跑两列都非空 → 谓词为假
//     → 0 行）。
//  3. **不套事务**：一行一个 autocommit CAS（理由同 code_reassign.go 第 2 条）。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"strings"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ListResourcesForCodeMeta 取待补码的存量行（live、按 id 升序）。
//
// 列白名单与 ListResourcesForRecode 同理由：这张表有 props_json / labels_json
// 两个 TEXT 大列，万级行全量读进来只为了看两列码 + 站点归属，没道理把大列也
// 搬进内存。
//
// dom 为空 = 不限中心；limit<=0 = 不限行数（`--limit` 是试跑用的）。与 T-66b
// **不同**的一点：这里的 `--limit` 在 apply 档也允许 —— 逐行独立、幂等，截断
// 不会让后面某一行的号算错（recode 的分批会重号，所以那边不许截断）。
func (r *Repo) ListResourcesForCodeMeta(ctx context.Context, dom string, limit int) ([]*mechops.Resource, error) {
	db := r.ctx(ctx).Model(&mechops.Resource{}).
		Select("id", "dom", "resource_type", "name", "site_id", "site_code",
			"equip_name_code", "equip_position_code", "equip_position").
		Where("delete_marker = 0")
	if d := strings.TrimSpace(dom); d != "" {
		db = db.Where("dom = ?", d)
	}
	if limit > 0 {
		db = db.Limit(limit)
	}
	var out []*mechops.Resource
	if err := db.Order("id asc").Find(&out).Error; err != nil {
		return nil, fmt.Errorf("mechops: list resources for code meta: %w", err)
	}
	return out, nil
}

// CodeMetaSiteNames 一次批量取 site_id → 站点 name_zh（空切片直接返回空 map）。
//
// 为什么不是每行查一次：150 行会变成 150 次查询，而 47 上的补码是维护窗口里
// 的长跑（这个域是万级行，N+1 会把窗口从分钟级拖到小时级）。
//
// 返回的 map **含值为空串的键**：站点存在但 name_zh 为空也要留在 map 里
// —— 调用方用"键在不在"判"站点行在不在"（no_site 分支），值空只影响位置名
// （biz.CodeMetaPosition 会回落成位置码）。只查出 id 与 name_zh 两列。
func (r *Repo) CodeMetaSiteNames(ctx context.Context, siteIDs []uint64) (map[uint64]string, error) {
	out := make(map[uint64]string, len(siteIDs))
	if len(siteIDs) == 0 {
		return out, nil
	}
	// 去重后再查：同一站点可能挂几百条设备，SQL 的 IN 里塞重复 id 只是白跑。
	uniq := make([]uint64, 0, len(siteIDs))
	seen := make(map[uint64]struct{}, len(siteIDs))
	for _, id := range siteIDs {
		if id == 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniq = append(uniq, id)
	}
	if len(uniq) == 0 {
		return out, nil
	}
	var rows []mechops.Site
	if err := r.ctx(ctx).Model(&mechops.Site{}).
		Select("id", "name_zh").
		Where("id IN ? AND delete_marker = 0", uniq).
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("mechops: code meta site names: %w", err)
	}
	for _, s := range rows {
		out[s.ID] = s.NameZh
	}
	return out, nil
}

// ListSitePositionEntries 从 mechops_sites **现读**可用于 `equ_position` 字典的条目
// （equip_position_code = site_code、名称 = name_zh，空则回落 site_code）。
//
// 为什么不把 12 个站点码硬编码进 biz：站点是**运营数据**，47 与将来的中心会
// 各自增减；字典条目必须与 `mechops_sites` 同源（否则补出来的位置码在字典里
// 查不到 → 提交/审批路径 `code_dict_missing`）。
//
// 只取 live（delete_marker = 0）且 site_code 非空、且过 `ValidDictCode`
// （超 16 字符 / 含非法字符的站点码不能进字典：字典条目本身必须是合法码）。
//
// ⚠️ **码统一 ToUpper**（QA-R4-01）：`biz.CodeMetaPosition` 写的
// `equip_position_code` 是 `ToUpper(site_code)`，字典条目若留着站点表里的原始
// 大小写，站点码存成 `acc-a-site-moc` 时补出来的码与字典条目对不上 →
// 提交/审批路径判 `code_dict_missing`（补了码却"字典不认"）。两处必须同口径。
func (r *Repo) ListSitePositionEntries(ctx context.Context) ([]biz.DictEntry, error) {
	var rows []mechops.Site
	if err := r.ctx(ctx).Model(&mechops.Site{}).
		Select("id", "site_code", "name_zh").
		Where("delete_marker = 0").
		Order("id asc").
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("mechops: list site position entries: %w", err)
	}
	out := make([]biz.DictEntry, 0, len(rows))
	for _, s := range rows {
		// 顺序同 biz.CodeMetaPosition：先 TrimSpace 再 ToUpper，再校验形状。
		code := strings.ToUpper(strings.TrimSpace(s.SiteCode))
		if code == "" || !biz.ValidDictCode(biz.DictTypeEquPosition, code) {
			continue
		}
		name := strings.TrimSpace(s.NameZh)
		if name == "" {
			name = code
		}
		out = append(out, biz.DictEntry{Code: code, Name: name})
	}
	return out, nil
}

// UpdateResourceCodeMeta 把一行的两码（**只填空的那几列**）写成给定值。
//
// SQL（两方言通用）：
//
//	UPDATE mechops_resources
//	   SET equip_name_code     = CASE WHEN equip_name_code = ''     THEN ? ELSE equip_name_code     END,
//	       equip_position_code = CASE WHEN equip_position_code = '' THEN ? ELSE equip_position_code END,
//	       equip_position      = CASE WHEN equip_position = ''      THEN ? ELSE equip_position      END
//	 WHERE id = ? AND delete_marker = 0 AND (equip_name_code = '' OR equip_position_code = '')
//
// 返回 (applied, err)：
//
//	applied=true                改了 1 行（至少填了一列）
//	applied=false, err=nil      0 行受影响 = 两列都已有值（skippedExisting，幂等）
//	err                         数据库错误（调用方必须停下来）
//
// `UpdateColumns(map)` 而不是 `Updates`：不触发钩子、**不写 updated_at**（补登记
// 信息不是业务编辑）、只写这三个列名（map 的键就是列白名单）。
//
// ⚠️ `equPos`（位置名）该不该写由**调用方**决定（biz.PlanCodeMeta 在"旧位置码
// 非空"时不传名字）—— 见 QA-R4 N-2。这里**不能**用
// `CASE WHEN equip_position_code = ” THEN ? ...` 自己判：MySQL 的单表 UPDATE
// 赋值是**从左到右**求值的，SET 里 `equip_position_code` 一旦排在
// `equip_position` 前面就会读到刚写进去的新值（条件恒假），而 GORM 的 map 赋值
// 顺序是按 key 字母序排的（`equip_name_code` → `equip_position` →
// `equip_position_code`）—— 靠字母序"恰好"对不是正确性。
func (r *Repo) UpdateResourceCodeMeta(ctx context.Context, id uint64,
	equNameCode, equPosCode, equPos string) (bool, error) {
	if id == 0 {
		return false, fmt.Errorf("%w: resource id is required", errs.ErrInvalid)
	}
	res := r.ctx(ctx).Model(&mechops.Resource{}).
		Where("id = ? AND delete_marker = 0 AND (equip_name_code = '' OR equip_position_code = '')", id).
		UpdateColumns(map[string]any{
			"equip_name_code":     gorm.Expr("CASE WHEN equip_name_code = '' THEN ? ELSE equip_name_code END", equNameCode),
			"equip_position_code": gorm.Expr("CASE WHEN equip_position_code = '' THEN ? ELSE equip_position_code END", equPosCode),
			"equip_position":      gorm.Expr("CASE WHEN equip_position = '' THEN ? ELSE equip_position END", equPos),
		})
	if res.Error != nil {
		if isDuplicateKey(res.Error) {
			// 这两列**没有**唯一索引（索引是 idx_res_equip，普通索引），所以
			// 撞键正常不会发生。真撞上说明 schema 被人改了 —— 上抛而不是静默。
			return false, fmt.Errorf("%w: code meta update for resource %d hit a duplicate key",
				errs.ErrConflict, id)
		}
		return false, fmt.Errorf("mechops: update code meta for resource %d: %w", id, res.Error)
	}
	return res.RowsAffected == 1, nil
}

// RevertResourceCodeMeta 是 UpdateResourceCodeMeta 的反向操作（`--rollback=<csv>`）：
// 谓词是"现在两列挂的还是 CSV 里那组 new 值"，把三列（两码 + 位置名）清回空串。
//
// 返回 (applied, err)；applied=false 表示期间被改过/被删 → CSV 记 cas_miss、
// CLI 退出 2（**不覆盖别人的改动**）。
//
// ⚠️ 两件事写清楚：
//
//   - `equip_position`（位置名）一起清：只清位置码会留下一句没有码的名字，
//     台账"位置"列会显示一个查不到位置码的字符串。
//   - 这**只对"两列原本都是空串"的行成立**。原本已有值（半填 / 已填）的行
//     不交给本方法 —— 那会把别人填的值清掉。CLI 侧按 CSV 的 old_* 列排除
//     （见 backfill_code_meta.go 的 rollbackTargets）。
//
// 字典版本**撤不掉**（mechops_code_dict_versions 是追加式、AddedCodesJSON 没有
// 停用开关）：回滚只清资源列。
func (r *Repo) RevertResourceCodeMeta(ctx context.Context, id uint64, curNameCode, curPosCode string) (bool, error) {
	if id == 0 {
		return false, fmt.Errorf("%w: resource id is required", errs.ErrInvalid)
	}
	if strings.TrimSpace(curNameCode) == "" || strings.TrimSpace(curPosCode) == "" {
		// 谓词两列都要比：空串没法当谓词（会把一群空行一起清掉）。
		return false, fmt.Errorf("%w: both current codes are required for revert", errs.ErrInvalid)
	}
	res := r.ctx(ctx).Model(&mechops.Resource{}).
		Where("id = ? AND delete_marker = 0 AND equip_name_code = ? AND equip_position_code = ?",
			id, curNameCode, curPosCode).
		UpdateColumns(map[string]any{
			"equip_name_code":     "",
			"equip_position_code": "",
			"equip_position":      "",
		})
	if res.Error != nil {
		return false, fmt.Errorf("mechops: revert code meta for resource %d: %w", id, res.Error)
	}
	return res.RowsAffected == 1, nil
}
