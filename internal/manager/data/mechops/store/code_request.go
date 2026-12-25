package store

// ---------------------------------------------------------------------------
// FR-108 / FR-109 的存储实现（T-61 / T-63）：mechops_code_requests（第 44 张）
// 与 mechops_code_dict_versions（第 45 张），加上赋码流程要写的两个资源动作
// （草稿对齐 / 赋码落库）与 legacy_code 回填。
//
// 三件事集中在这里，因为它们必须**在同一个事务里**才成立：
//
//	提交 → EnsureCodeDrafts        造/对齐 qty 条 pending 草稿
//	审批 → AssignCodesAndApprove   取号结果落库 + 草稿转 approved + 单转 approved
//	取消 → RemovePendingDrafts     清掉本单还没赋码的草稿
//
// 为什么这几件事不在 biz 里拼：biz 的端口是"一次调用一个事务边界"，而上面
// 每一步都要跨资源表与申请单表。断在中间的症状分别是"单提交了但没有草稿"、
// "单通过了但设备没有码"、"单取消了但台账里有一堆僵尸草稿" —— 三种都很难在
// 事后分辨"当时到底发生了什么"。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// 编译期保证：*Repo 同时实现编码申请端口与"旧码反查"可选能力。
// （bootstrap 把同一个 *Repo 交给所有消费方；少一个方法只会在打二进制时暴露，
// 而没有 cgo 的机器根本打不出 manager。）
// 编译期保证：*Repo 同时实现编码申请端口、"旧码反查"可选能力，以及
// "带状态谓词的写"可选能力（CodeRequestStatusWriter，QA-R3-03）。
//
// 第三条尤其要钉住：它在 biz 侧是**可选**能力（替身可以不实现 → 退回两步走），
// 所以少实现一个方法**不会**编译失败，而是默默走降级路径 —— 那是线上回归。
// 断言把它挪回打包期：没有 cgo 的机器打不出 manager，但 `go build ./internal/...`
// 就够了。
var (
	_ biz.CodeRequestRepo         = (*Repo)(nil)
	_ biz.LegacyResourceLookup    = (*Repo)(nil)
	_ biz.CodeRequestStatusWriter = (*Repo)(nil)
	// CodeRequestSubmitter 是 r4 的"提交一步做完"（T-66c 同批交付）。它同样是
	// **可选**能力（替身可以不实现 → biz 退回旧两步并记 warn），所以少实现一个
	// 方法不会编译失败而是默默降级 —— 断言把它挪回打包期。
	_ biz.CodeRequestSubmitter = (*Repo)(nil)
)

const (
	// legacyCodeBackfillBatch 是 legacy_code 回填的批大小。
	//
	// 1000 与设计 §6.1 一致：一批 1000 行的 UPDATE 在 MySQL 上是毫秒级、
	// 锁的是一小段主键区间，不会把主库的写入挤掉；同时 1000×几十批也能在
	// 一次启动窗口内跑完全部存量（本域台账是万级）。
	legacyCodeBackfillBatch = 1000

	// codeDraftNameFormat 是草稿资源的名称模板（与演示工程的
	// `${equName}（待赋码草稿 ${index}）` 逐字一致：审批人看到的就是这个）。
	codeDraftNameFormat = "%s（待赋码草稿 %d）"
)

// ---------------------------------------------------------------------------
// 一、启动迁移的两个幂等步骤（FR-108 / FR-109）
// ---------------------------------------------------------------------------

// ensureCodeDictV1 种下两个字典类型的 v1 基线（幂等）。
//
// 判据是"该 dict_type 有没有**任何**版本"（Unscoped：软删过的也算有历史）——
// 已经追加过 v2/v3 的库不会被塞回一个 v1 把版本序列打乱。
// 写入走 ON CONFLICT DO NOTHING（uniqueIndex 末列 delete_marker），所以两个
// 实例同时启动也不会撞 1062。
func ensureCodeDictV1(db *gorm.DB) error {
	now := time.Now()
	for _, dictType := range []string{biz.DictTypeEquName, biz.DictTypeEquPosition} {
		var n int64
		if err := db.Unscoped().Model(&mechops.CodeDictVersion{}).
			Where("dict_type = ?", dictType).Count(&n).Error; err != nil {
			return fmt.Errorf("count code dict versions: %w", err)
		}
		if n > 0 {
			continue
		}
		v := &mechops.CodeDictVersion{
			DictType:       dictType,
			Version:        "v1",
			AddedCodesJSON: biz.DictEntriesJSON(biz.SeededDict(dictType)),
			// 停用列写 "[]" 而不是 NULL（docs/22 §4.1 的写侧纪律）：基线版没有
			// 停用条目，NULL 只留给"加列之前写进去的旧行"。
			DeprecatedCodesJSON: codeDictEmptyDeprecatedJSON(),
			EffectiveAt:         now,
			OwnerID:             0,
			Owner:               "system",
			Remark:              "内置基线（Q17 建议稿；种子由启动迁移写入，未走变更流程）",
		}
		if err := db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "dict_type"}, {Name: "version"}, {Name: "delete_marker"}},
			DoNothing: true,
		}).Create(v).Error; err != nil {
			return fmt.Errorf("seed code dict v1 (%s): %w", dictType, err)
		}
	}
	return nil
}

// backfillResourceLegacyCode 把存量 resource_code 复制到 legacy_code（幂等分批）。
//
// 三个约束：
//
//  1. **只填空的**（`legacy_code = 空串`）：已经回过的行一个字节都不写，重复执行
//     的变更行数必须是 0（这个函数支持被反复调用/重启，没有"跑过了"的状态位）。
//  2. **只填非空的**（`resource_code <> 空串`）：空主码的脏行没有可复制的值。
//  3. **跳过待赋码草稿**（`resource_code NOT LIKE 'PENDING-%'`）：占位码是临时的，
//     把它抄进 legacy_code 会让一台设备的"旧码"永久指向一个过期占位符。
//
// 复制用 `legacy_code = resource_code`（SQL 表达式的列拷贝），而不是把值读回
// Go 再写一遍：两方言都支持 SET a = b，而读回再写会引入"读到写之间主码被改"
// 的窗口。`UpdateColumn` 刻意不碰 updated_at —— 回填不是一次业务编辑，
// 不该让台账的"最近更新"列集体跳一次。
func backfillResourceLegacyCode(db *gorm.DB, batch int) (int64, error) {
	if batch <= 0 {
		batch = legacyCodeBackfillBatch
	}
	total := int64(0)
	for {
		var ids []uint64
		if err := db.Model(&mechops.Resource{}).
			Where("legacy_code = '' AND resource_code <> '' AND resource_code NOT LIKE ? AND delete_marker = 0", biz.PendingCodePrefix+"%").
			Order("id asc").Limit(batch).Pluck("id", &ids).Error; err != nil {
			return total, fmt.Errorf("legacy_code backfill scan: %w", err)
		}
		if len(ids) == 0 {
			return total, nil
		}
		res := db.Model(&mechops.Resource{}).
			Where("id IN ? AND legacy_code = '' AND resource_code <> ''", ids).
			UpdateColumn("legacy_code", gorm.Expr("resource_code"))
		if res.Error != nil {
			return total, fmt.Errorf("legacy_code backfill update: %w", res.Error)
		}
		total += res.RowsAffected
		if res.RowsAffected == 0 {
			// 谓词与 UPDATE 的 WHERE 逐字相同，正常不会走到这里。走到说明并发改库
			// 把这一批都改掉了 —— 停下来而不是空转（否则 LIMIT 循环会一直返回
			// 同一批 id，把启动卡死）。
			return total, nil
		}
	}
}

// ---------------------------------------------------------------------------
// 二、申请单（mechops_code_requests）
// ---------------------------------------------------------------------------

// CreateCodeRequest 建一张申请单（单号唯一键撞了 → 409）。
func (r *Repo) CreateCodeRequest(ctx context.Context, req *mechops.CodeRequest) error {
	if req == nil {
		return fmt.Errorf("%w: code request is required", errs.ErrInvalid)
	}
	// 两个 JSON 列是 NOT NULL 且**没有 DB 默认值**（MySQL 8 的 TEXT 不接受字面量
	// DEFAULT），所以空值必须在写入侧归一成 "[]" —— 漏掉会让 INSERT 直接违反
	// NOT NULL，或者更糟：让下游的 Parse*List 在 "null" 与 "" 上给出不同答案。
	if strings.TrimSpace(req.AssignedCodesJSON) == "" {
		req.AssignedCodesJSON = "[]"
	}
	if strings.TrimSpace(req.AssignedResourceIDsJSON) == "" {
		req.AssignedResourceIDsJSON = "[]"
	}
	if err := r.ctx(ctx).Create(req).Error; err != nil {
		return uniqueViolation(err)
	}
	return nil
}

// UpdateCodeRequest 只更新**可变列**。
//
// 单号 / 申请人 / dom / sys_org 是不可变的：改它们等于换一张单（而审批人
// 批的是原来那张）。这里不检查 RowsAffected：MySQL 对"值没变"的 UPDATE 返回
// 0 行，据此判 404 会把"我能点、点了没反应"变成"点击报 404 单不存在"。
// 存在性由调用方（用例先 GetCodeRequest）保证。
func (r *Repo) UpdateCodeRequest(ctx context.Context, req *mechops.CodeRequest) error {
	if req == nil || req.ID == 0 {
		return fmt.Errorf("%w: code request id is required", errs.ErrInvalid)
	}
	if err := r.ctx(ctx).Model(&mechops.CodeRequest{}).
		Where("id = ? AND delete_marker = 0", req.ID).
		Select(codeRequestMutableColumns).
		Updates(req).Error; err != nil {
		return lockContention(uniqueViolation(err))
	}
	return nil
}

// codeRequestMutableColumns 是 UpdateCodeRequest / UpdateCodeRequestIfStatus 共同
// 写入的可变列白名单（单号 / 申请人 / dom / sys_org 是不可变的：改它们等于换一张
// 单，而审批人批的是原来那张）。
var codeRequestMutableColumns = []string{
	"system_code", "equ_code", "equ_name", "equ_position_code", "qty",
	"purpose", "status", "approver_id", "approver", "submitted_at",
	"approved_at", "reject_reason", "assigned_codes_json",
	"assigned_resource_ids_json", "updated_at",
}

// UpdateCodeRequestIfStatus 是"带状态谓词的可变列写入"（CAS，QA-R3-03）。
//
// 与 UpdateCodeRequest 的区别只有一条 `AND status IN (?)`：谓词不成立（RowsAffected
// == 0）时返回 `errs.ErrConflict`，调用方据此重读状态、回准确的 409 状态错。
//
// 为什么需要它：提交（draft/rejected → submitted）原来是盲写 —— 并发取消刚把单
// 改成 cancelled（并删掉草稿），失败方的盲写就把它**复活**成 submitted，而那张单
// 的草稿已经被删了。带谓词的写让"谁赢"由数据库裁决。
//
// ⚠️ `RowsAffected == 0` 在这里**只**表示谓词不成立：提交必然把 status 从
// draft/rejected 改成 submitted，值一定变（MySQL 未开 CLIENT_FOUND_ROWS 时"改成
// 同一个值"才会返回 0，而这里改不到同值）。
func (r *Repo) UpdateCodeRequestIfStatus(ctx context.Context, req *mechops.CodeRequest, allowedFrom []string) error {
	if req == nil || req.ID == 0 {
		return fmt.Errorf("%w: code request id is required", errs.ErrInvalid)
	}
	if len(allowedFrom) == 0 {
		return fmt.Errorf("%w: allowedFrom is required", errs.ErrInvalid)
	}
	res := r.ctx(ctx).Model(&mechops.CodeRequest{}).
		Where("id = ? AND delete_marker = 0 AND status IN ?", req.ID, allowedFrom).
		Select(codeRequestMutableColumns).
		Updates(req)
	if res.Error != nil {
		// 单条 UPDATE 也可能被 InnoDB 判死锁/锁等待超时（1213/1205）→ 409 而不是 500。
		return lockContention(uniqueViolation(res.Error))
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("%w: code request %s is no longer in %v", errs.ErrConflict, req.RequestNo, allowedFrom)
	}
	return nil
}

// CancelCodeRequestAtomic 在**一个事务**里把申请单转 cancelled 并软删它的 pending
// 草稿（QA-R3-03）。
//
// 旧实现是两步（先 RemovePendingDrafts、再盲写 status）且不在同一事务里，中间那一
// 瞬「草稿已删、状态还没改」，于是：
//
//	形态 A：并发的 EnsureCodeDrafts 看到 status ∈ open → **补回一批草稿** →
//	        随后盲写成 cancelled → cancelled + pending 的孤儿；
//	形态 B：并发的审批把单批成 approved（草稿全 approved）→ 随后盲写把它
//	        **覆盖成 cancelled**（真正的数据丢失）。
//
// 现在：锁/读申请单行 → CAS 改状态（谓词 `status IN allowedFrom`）→ 同一事务内删
// pending 草稿。任一步失败整单回滚（状态不改、草稿不删）。
//
// 锁顺序与 EnsureCodeDrafts **一致**（先请求行、后草稿行），所以两者不会互相死锁。
// MySQL 用 `SELECT ... FOR UPDATE` 取得行锁；SQLite 没有 FOR UPDATE（GORM 的
// clause.Locking 会原样发出去直接语法错），按方言跳过 —— 那边的写事务本来就是
// 串行的，而且下面的 CAS 本身也是一道防线。
func (r *Repo) CancelCodeRequestAtomic(ctx context.Context, id uint64, allowedFrom []string) error {
	if id == 0 {
		return fmt.Errorf("%w: code request id is required", errs.ErrInvalid)
	}
	if len(allowedFrom) == 0 {
		return fmt.Errorf("%w: allowedFrom is required", errs.ErrInvalid)
	}
	now := time.Now()
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		// ① 锁（MySQL）/ 读（SQLite）这张单 —— 与 EnsureCodeDrafts 同顺序。
		var cur struct{ Status string }
		q := tx.Model(&mechops.CodeRequest{}).Select("status").
			Where("id = ? AND delete_marker = 0", id)
		if tx.Dialector.Name() == "mysql" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.Take(&cur).Error; err != nil {
			return notFoundOr(err, "code request")
		}
		if !stringInSlice(cur.Status, allowedFrom) {
			return fmt.Errorf("%w: code request %d is %s, not cancellable", errs.ErrConflict, id, cur.Status)
		}
		// ② CAS 改状态：谓词仍带 status IN —— 没有行锁的方言上它就是那道防线。
		upd := tx.Model(&mechops.CodeRequest{}).
			Where("id = ? AND delete_marker = 0 AND status IN ?", id, allowedFrom).
			Updates(map[string]any{"status": biz.CodeRequestCancelled, "updated_at": now})
		if upd.Error != nil {
			return uniqueViolation(upd.Error)
		}
		if upd.RowsAffected == 0 {
			return fmt.Errorf("%w: code request %d changed while cancelling", errs.ErrConflict, id)
		}
		// ③ 同一事务里软删 pending 草稿（与 ② 原子）。
		if err := tx.Where("code_request_id = ? AND code_state = ? AND delete_marker = 0",
			id, biz.CodeStatePending).Delete(&mechops.Resource{}).Error; err != nil {
			return fmt.Errorf("mechops: cancel code request drafts: %w", err)
		}
		return nil
	})
	// 锁竞争 → 409（不是 500）：并发审批同时跑时 InnoDB 可能判 1213。
	return lockContention(err)
}

// stringInSlice 是"在不在这个集合里"的小工具（本文件只用于状态白名单）。
func stringInSlice(s string, list []string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// GetCodeRequest 按 id 取一张活着的申请单。
func (r *Repo) GetCodeRequest(ctx context.Context, id uint64) (*mechops.CodeRequest, error) {
	var out mechops.CodeRequest
	if err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "code request")
	}
	return &out, nil
}

// ListCodeRequests 是 GET /code-requests 的分页读。
//
// 排序 id DESC（最新在前）：分页游标与列表顺序必须是同一个东西 —— 用
// updated_at 排序时，任何一次状态迁移都会让一页的行在两次刷新之间移位，
// 于是"第二页"漏行/重行（顺序号列表的既有教训，symptom_list 踩过）。
func (r *Repo) ListCodeRequests(ctx context.Context, q biz.CodeRequestQuery) ([]*mechops.CodeRequest, int64, error) {
	q.Page.Normalize()
	base := func() *gorm.DB {
		db := r.ctx(ctx).Model(&mechops.CodeRequest{}).Where("delete_marker = 0")
		if len(q.Domains) > 0 {
			db = db.Where("dom IN ?", q.Domains)
		}
		if q.Status != "" {
			db = db.Where("status = ?", q.Status)
		}
		if kw := strings.TrimSpace(q.Keyword); kw != "" {
			like := "%" + kw + "%"
			db = db.Where("(request_no LIKE ? OR equ_code LIKE ? OR equ_name LIKE ? OR purpose LIKE ? OR applicant LIKE ?)",
				like, like, like, like, like)
		}
		return db
	}
	var total int64
	if err := base().Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.CodeRequest
	if err := base().Order("id desc").Limit(q.PageSize).Offset(q.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// NextCodeRequestSeq 取当日单号的下一个序号（CR-YYYYMMDD-000N 的 N）。
//
// 用 MAX 而不是 COUNT，且**扫描含已软删的行**（Unscoped）：号必须单调、不回收。
// 回收的后果是审计里同一个单号指向两张不同的单（软删的与新建的），而"CR-…-0003
// 到底批的是哪批设备"会变成两个答案。
func (r *Repo) NextCodeRequestSeq(ctx context.Context, dayPrefix string) (int, error) {
	var maxNo string
	if err := r.ctx(ctx).Unscoped().Model(&mechops.CodeRequest{}).
		Where("request_no LIKE ?", dayPrefix+"%").
		Select("COALESCE(MAX(request_no), '')").Scan(&maxNo).Error; err != nil {
		return 0, fmt.Errorf("mechops: code request no lookup: %w", err)
	}
	seq := 1
	if strings.HasPrefix(maxNo, dayPrefix) {
		if n, err := strconv.Atoi(strings.TrimPrefix(maxNo, dayPrefix)); err == nil && n >= seq {
			seq = n + 1
		}
	}
	return seq, nil
}

// ---------------------------------------------------------------------------
// 三、字典版本（mechops_code_dict_versions）
// ---------------------------------------------------------------------------

// ListDictVersions 返回字典版本（dictType 空 = 全部）。
//
// 排序用 `id desc` 而不是 `version desc`：version 是 varchar（"v1"…"v10"），
// 字符串排序会把 v10 排在 v2 前面 —— 那个错误只会在第十个版本之后出现，
// 而那时没人会想到"是按字典序排的"。版本号由本仓库自己按 v{n+1} 追加，所以
// id 序就是版本序。
func (r *Repo) ListDictVersions(ctx context.Context, dictType string) ([]*mechops.CodeDictVersion, error) {
	db := r.ctx(ctx).Model(&mechops.CodeDictVersion{}).Where("delete_marker = 0")
	if dictType != "" {
		db = db.Where("dict_type = ?", dictType)
	}
	var out []*mechops.CodeDictVersion
	if err := db.Order("dict_type asc").Order("id desc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// CreateDictVersion 追加一版（唯一键撞了 → uniqueViolation → 用例翻成版本冲突）。
func (r *Repo) CreateDictVersion(ctx context.Context, v *mechops.CodeDictVersion) error {
	if v == nil {
		return fmt.Errorf("%w: code dict version is required", errs.ErrInvalid)
	}
	if err := r.ctx(ctx).Create(v).Error; err != nil {
		return uniqueViolation(err)
	}
	return nil
}

// MaxDictVersion 返回该 dict_type 的最新版本号（"" = 还没有任何版本）。
//
// 取 id 最大的那一行（理由同 ListDictVersions），**含已软删**（Unscoped）：
// 撤掉 v3 之后不该再发一次 v3 —— 版本号是"历史上出现过的一版"，复用会让
// "当时按哪一版批的"重新变成两个答案。
func (r *Repo) MaxDictVersion(ctx context.Context, dictType string) (string, error) {
	var out []mechops.CodeDictVersion
	if err := r.ctx(ctx).Unscoped().Model(&mechops.CodeDictVersion{}).
		Where("dict_type = ?", dictType).Order("id desc").Limit(1).
		Find(&out).Error; err != nil {
		return "", err
	}
	if len(out) == 0 {
		return "", nil
	}
	return out[0].Version, nil
}

// ---------------------------------------------------------------------------
// 四、资源的两个 FR-108 写动作（窄更新）
// ---------------------------------------------------------------------------

// SetResourceProvinceFields 只写省标元数据的五列。
//
// 窄更新而不是整行 UpdateResource：省标元数据是页面 PATCH 的一小块，而整行
// 覆盖会把并发编辑的 ip / owner_team 用调用方手上的旧值写回去（"看不见的
// 覆盖"，联调不会复现）。code_state / code_request_id / legacy_code 不在这个
// 白名单里 —— 它们是赋码流程与迁移的写面。
//
// ⚠️ 无生产调用方（全仓 grep 只有 ports 声明与测试夹具）。docs/22 §4.9 的台账
// 停用码拦截（biz.Service.assertDictCodeUsable）落在 CreateResource /
// UpdateResourceWithClear 上，**这条路绕过了它** —— 因此本函数当下不拦。
// 将来若给它接上生产路径（例如让页面窄更新省标元数据），**必须先复用
// biz.Service.assertDictCodeUsable**，否则等于开了一条能写停用码的旁路。
func (r *Repo) SetResourceProvinceFields(ctx context.Context, id uint64, f biz.ProvinceFields) error {
	updates := map[string]any{
		"equip_name_code":     f.EquipNameCode,
		"equip_position_code": f.EquipPositionCode,
		"equip_position":      f.EquipPosition,
		"longitude":           f.Longitude,
		"latitude":            f.Latitude,
	}
	res := r.ctx(ctx).Model(&mechops.Resource{}).
		Where("id = ? AND delete_marker = 0", id).Updates(updates)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return notFoundOr(gorm.ErrRecordNotFound, "resource")
	}
	return nil
}

// AssignCodesAndApprove 是审批通过的**唯一**落库路径（单事务）。
//
// 四步全在一个事务里，任一步失败整单回滚：
//
//	⓪ **先锁申请单行**（`SELECT … FOR UPDATE`，MySQL；SQLite 按方言跳过）并在持锁
//	   状态下校验 `status = submitted` —— 这是全仓库的**统一加锁顺序**
//	   「申请单行 → 草稿行」的起点（见下面的详细说明）
//	① 每条草稿：写主码 + code_state=approved + 回填 equip_*（谓词带
//	   `code_request_id = ? AND code_state = 'pending'` —— 这是一次 CAS，
//	   草稿若已被别的路径改过就整单失败，而不是把别人的改动覆盖掉）
//	② 申请单：转 approved + approver + approved_at + assigned_codes_json，
//	   同样在 `status = 'submitted'` 上做 CAS（两个并发审批只有一个能落）
//
// 为什么 CAS 失败要报 409 而不是"再试一次"：失败意味着这张单已经被别人处理了，
// 重试只会重复赋码 —— 而主码一旦印到标签上就不能改。
func (r *Repo) AssignCodesAndApprove(ctx context.Context, req *mechops.CodeRequest, assignments []biz.CodeAssignment) error {
	if req == nil || req.ID == 0 {
		return fmt.Errorf("%w: code request id is required", errs.ErrInvalid)
	}
	if len(assignments) == 0 {
		return fmt.Errorf("%w: no code assignment supplied", errs.ErrInvalid)
	}
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		// ⓪ **先锁申请单行**，把全仓库的加锁顺序统一成「申请单行 → 草稿行」。
		//
		// 为什么必须在任何资源 UPDATE 之前（r54 在 47 上的 500，Error 1213 死锁）：
		//   · `CancelCodeRequestAtomic` 与 `EnsureCodeDrafts` 都是**先**锁/改申请单
		//     行、**后**动 resources 草稿行；
		//   · 本事务原先的顺序**正好相反**：先逐条 UPDATE mechops_resources（草稿行），
		//     最后才 UPDATE mechops_code_requests（申请单行）。
		// 于是"同一张单的 approve 与 cancel 同时跑"就是一对反向持锁 → InnoDB 判死锁
		// （1213），冒到 HTTP 层是 500 mechops.internal。锁序一致之后两者在同一行上
		// 排队，死锁前提消失。
		//
		// MySQL 用 `SELECT … FOR UPDATE` 取行锁；**SQLite 没有这个语法**（GORM 的
		// clause.Locking 会把 `FOR UPDATE` 原样发出去直接语法错），按方言跳过锁 ——
		// 那边的写事务本来就是串行的，而且下面的两道 CAS 谓词照样是防线。
		//
		// 顺手把"这张单现在还是不是 submitted"在**持锁**状态下判掉：不是就直接
		// 409 语义（biz 收敛成 `code_request_state_invalid`），不必等到下面 CAS
		// 才落空，也绝不会往 resources 上写任何一个字节。
		var cur struct{ Status string }
		q := tx.Model(&mechops.CodeRequest{}).Select("status").
			Where("id = ? AND delete_marker = 0", req.ID)
		if tx.Dialector.Name() == "mysql" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.Take(&cur).Error; err != nil {
			return notFoundOr(err, "code request")
		}
		if cur.Status != biz.CodeRequestSubmitted {
			return fmt.Errorf("%w: code request %s is %s, not submitted (nothing was assigned)",
				errs.ErrConflict, req.RequestNo, cur.Status)
		}
		for _, a := range assignments {
			res := tx.Model(&mechops.Resource{}).
				Where("id = ? AND delete_marker = 0 AND code_request_id = ? AND code_state = ?",
					a.ResourceID, req.ID, biz.CodeStatePending).
				Updates(map[string]any{
					"resource_code":       a.Code,
					"code_state":          biz.CodeStateApproved,
					"equip_name_code":     a.EquipNameCode,
					"equip_position_code": a.EquipPositionCode,
					"equip_position":      a.EquipPosition,
					// 草稿没有旧码：显式写空串（而不是留 NULL/旧占位符）。legacy_code
					// 是"这台设备换码之前的编码"，一条新设备本来就没有。
					"legacy_code": "",
				})
			if res.Error != nil {
				// 撞 `uk_res_code`：同前缀的号被并发的另一张单先落了库。事务已经
				// 整单回滚，调用方（biz）**重取号再来一次**才有意义 —— 所以这里
				// 给的是一个可识别的哨兵，而不是笼统的 errs.ErrConflict。
				//
				// 判据只用 isDuplicateKey（驱动原文），不用 errors.Is(err,
				// errs.ErrConflict)：那个分支在 uniqueViolation 里已经早退了，
				// 它区分不出"撞键"与"撞键以外的冲突"。
				if isDuplicateKey(res.Error) {
					return fmt.Errorf("%w: resource code already taken (request %s)",
						biz.ErrCodeSeqConflict, req.RequestNo)
				}
				return uniqueViolation(res.Error)
			}
			if res.RowsAffected == 0 {
				return fmt.Errorf("%w: draft resource %d is no longer pending (code request %s)",
					errs.ErrConflict, a.ResourceID, req.RequestNo)
			}
		}
		upd := tx.Model(&mechops.CodeRequest{}).
			Where("id = ? AND delete_marker = 0 AND status = ?", req.ID, biz.CodeRequestSubmitted).
			Select("status", "approver_id", "approver", "approved_at",
				"assigned_codes_json", "assigned_resource_ids_json", "updated_at").
			Updates(req)
		if upd.Error != nil {
			return uniqueViolation(upd.Error)
		}
		if upd.RowsAffected == 0 {
			return fmt.Errorf("%w: code request %s is no longer submitted", errs.ErrConflict, req.RequestNo)
		}
		return nil
	})
	// 锁竞争（与 cancel 并发时 InnoDB 的 1213 / SQLite 的 database is locked）→ 409。
	//
	// 顺序上这一步在事务**之外**：里面的撞键（ErrCodeSeqConflict）与两道 CAS 落空
	// （errs.ErrConflict）都已经是业务哨兵，lockContention 对它们原样返回（不会把
	// 撞键吃成普通冲突 —— 撞键要继续走 biz 的"重取号重试"）。只有驱动原文才是
	// 锁竞争时才会被包一层。
	return lockContention(err)
}

// EnsureCodeDrafts 幂等对齐本单的 qty 条 pending 草稿，返回草稿 id 与占位码。
//
// 对齐规则（与演示工程 domain/codeRequest.ts 的 ensureDrafts 逐条一致）：
//
//	少 → 补（占位码 PENDING-{requestNo}-{NN}，NN 从 1 起按序）
//	多 → 从末尾删（软删：create 新草稿时占位码会撞唯一键，而软删过的行
//	       的 (resource_code, delete_marker) 不冲突）
//	等 → 一个字节都不写
//
// **认领不看 lifecycle_state**（演示工程 DEF-r2-01 的修复）：草稿在审批前可能已经
// 被推进到 purchased/installed，它仍属于本单。按 lifecycle 过滤会让审批时误判
// "草稿不足"而重建一批，把既有 pending 行留成孤儿（而那张单已 approved、又不能
// 取消）。
//
// 站点归属按位置码解析（见 siteForPosition）：位置码在本仓库就是站点编码。
//
// ⚠️ **已结束的单（approved / cancelled）不造、也不删草稿** —— 事务里先读一次
// 申请单状态，`approved`/`cancelled` 直接返回 `errs.ErrConflict`。
//
// 为什么（r52 压测查库查出来的孤儿）：
//
//	失败方某轮 ① GetCodeRequest 读到 submitted
//	  ↓ 胜者在这一瞬 AssignCodesAndApprove 提交（草稿全部 approved、单 approved）
//	③ 失败方 EnsureCodeDrafts：只查 pending → 找到 0 条 → **按 qty 又造了一批**
//	  ↓ 随后申请单的 CAS 失败 → 失败方拿 409 走人，但草稿已经在它自己那个
//	    已提交的事务里落了库 → 孤儿 pending（r50 的 #12 单名下多出 2 条）
//
// 这条守卫在**事务内**读状态：MySQL 上带 `FOR UPDATE`（**先锁申请单行**，与
// `AssignCodesAndApprove` / `CancelCodeRequestAtomic` 的加锁顺序一致 —— 三者都是
// 「申请单行 → 草稿行」，顺序反过来就成了一对反向持锁，InnoDB 会判 1213 死锁，
// r54 在 47 上正是这么踩的）；SQLite 没有 `SELECT ... FOR UPDATE`（GORM 的
// clause.Locking 会原样发出去直接语法错），那边只能靠事务串行 —— 也够，因为
// SQLite 的写事务本来就是串行的。
//
// 为什么只拦 `{approved, cancelled}` 而不是"必须 ∈ {draft, rejected, submitted}"：
// 状态列是 varchar，历史/脏数据里可能有没见过的取值；把未知值判成"已结束"会让
// 整张台账的草稿对齐静默失败（那可是提交/审批的必经路径）。已结束的两个值是
// 确定的、也是唯一会产出孤儿的两个。
//
// 调用方语义：`SubmitCodeRequest` 的 Ensure 发生在它把状态改成 submitted **之前**
// （那时库里还是 draft/rejected），所以 Submit 不受影响；`ApproveCodeRequest`
// 撞上这条守卫就是"竞争中方已经批完了" —— biz 那边会重读状态收敛成 409
// `code_request_state_invalid`。
func (r *Repo) EnsureCodeDrafts(ctx context.Context, req *mechops.CodeRequest) ([]uint64, []string, error) {
	if req == nil || req.ID == 0 {
		return nil, nil, fmt.Errorf("%w: code request id is required", errs.ErrInvalid)
	}
	qty := req.Qty
	if qty < 0 {
		qty = 0
	}
	ids := make([]uint64, 0, qty)
	codes := make([]string, 0, qty)
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		return ensureCodeDraftsTx(tx, req, &ids, &codes)
	})
	if err != nil {
		// 锁竞争（InnoDB 1213/1205、SQLite database is locked）→ 409 而不是 500；
		// 撞键 / 已结束守卫的 ErrConflict 原样透传（lockContention 只包"驱动原文
		// 是锁竞争"的那一类）。
		return nil, nil, lockContention(err)
	}
	return ids, codes, nil
}

// ensureCodeDraftsTx 是"对齐 qty 条 pending 草稿"的**唯一实现**（事务体内那一半）。
//
// ⚠️ 抽出来的理由（r4 / Submit 原子化）：`EnsureCodeDrafts`（公共，供
// `ApproveCodeRequest` 与替身/回归用例用）和 `SubmitCodeRequestAtomic`（提交
// 一步做完）**必须调同一份对齐逻辑** —— 两份实现迟早在"qty 变小删哪几条 /
// 认不认 lifecycle / 站点怎么解析"上漂开，而漂开的症状是"同一张单提交时 2 条、
// 审批时 3 条"。
//
// 锁序：本函数**先读/锁申请单行，再动草稿行**，与
// `AssignCodesAndApprove` / `CancelCodeRequestAtomic` 一致 —— 三者都是
// 「申请单行 → 草稿行」，顺序反过来就成了一对反向持锁，InnoDB 会判 1213 死锁
// （r54 在 47 上正是这么踩的）。调用方（Submit 的事务）已经先锁过同一行，
// 这里再读一次是幂等的（同一事务内的行锁可重入）。
//
// 参数 ids/codes 是出参：按草稿 id 升序追加（赋码顺序 = 草稿顺序）。
func ensureCodeDraftsTx(tx *gorm.DB, req *mechops.CodeRequest, ids *[]uint64, codes *[]string) error {
	qty := req.Qty
	if qty < 0 {
		qty = 0
	}
	// ① 先看这张单现在是什么状态（事务内读，MySQL 上加行锁）。
	var cur struct{ Status string }
	q := tx.Model(&mechops.CodeRequest{}).Select("status").
		Where("id = ? AND delete_marker = 0", req.ID)
	if tx.Dialector.Name() == "mysql" {
		q = q.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := q.Take(&cur).Error; err != nil {
		// 单不存在（被硬删/传了个没落库的 req）：不替它造草稿，上抛 404 语义。
		return notFoundOr(err, "code request")
	}
	if cur.Status == biz.CodeRequestApproved || cur.Status == biz.CodeRequestCancelled {
		return fmt.Errorf("%w: code request %s is already %s (no draft is created or removed)",
			errs.ErrConflict, req.RequestNo, cur.Status)
	}
	var existing []*mechops.Resource
	if err := tx.Where("code_request_id = ? AND code_state = ? AND delete_marker = 0",
		req.ID, biz.CodeStatePending).Order("id asc").Find(&existing).Error; err != nil {
		return err
	}
	if len(existing) > qty {
		drop := make([]uint64, 0, len(existing)-qty)
		for _, d := range existing[qty:] {
			drop = append(drop, d.ID)
		}
		if err := tx.Where("id IN ? AND delete_marker = 0", drop).
			Delete(&mechops.Resource{}).Error; err != nil {
			return fmt.Errorf("mechops: prune code drafts: %w", err)
		}
		existing = existing[:qty]
	}
	for _, d := range existing {
		*ids = append(*ids, d.ID)
		*codes = append(*codes, d.ResourceCode)
	}
	if len(existing) >= qty {
		return nil
	}
	site, err := siteForPosition(tx, req.Dom, req.EquPositionCode)
	if err != nil {
		return err
	}
	posName := biz.SeededDictName(biz.DictTypeEquPosition, req.EquPositionCode)
	baseName := strings.TrimSpace(req.EquName)
	if baseName == "" {
		// 名称为空时用名称码兜底：草稿要能在台账列表里被认出来（一行没有名字的
		// 资源在列表里显示成空白，审批人会以为它不存在）。
		baseName = req.EquCode
	}
	for i := len(existing); i < qty; i++ {
		index := i + 1
		code := biz.PendingCodeOf(req.RequestNo, index)
		reqID := req.ID
		d := &mechops.Resource{
			ResourceCode:      code,
			Name:              fmt.Sprintf(codeDraftNameFormat, baseName, index),
			ResourceType:      req.EquCode,
			SiteID:            site.ID,
			SiteCode:          site.SiteCode,
			SectionCode:       site.SectionCode,
			StakeNumber:       site.StakeNumber,
			Dom:               req.Dom,
			Status:            mechops.StatusUnknown,
			Reachability:      mechops.ReachabilityUnknown,
			Health:            mechops.HealthUnknown,
			Availability:      mechops.AvailabilityUnknown,
			LifecycleState:    mechops.LifecyclePlanning,
			CodeState:         biz.CodeStatePending,
			CodeRequestID:     &reqID,
			EquipNameCode:     req.EquCode,
			EquipPositionCode: req.EquPositionCode,
			EquipPosition:     posName,
			LabelsJSON:        "{}",
			PropsJSON:         "{}",
			Enabled:           true,
		}
		if err := tx.Create(d).Error; err != nil {
			return uniqueViolation(err)
		}
		*ids = append(*ids, d.ID)
		*codes = append(*codes, d.ResourceCode)
	}
	return nil
}

// SubmitCodeRequestAtomic 在**一个事务**里把申请单从 draft/rejected 转 submitted
// 并原子地建/对齐它的 qty 条 pending 草稿（r4 / Submit 原子化）。
//
// 为什么需要它（docs/17 §B）：提交原来是两步、两个事务 ——
//
//	① EnsureCodeDrafts（自己一个事务：造/对齐草稿）
//	② UpdateCodeRequestIfStatus（另一个事务：CAS 改状态）
//
// 两步之间那一瞬「草稿已建、状态还是 draft/rejected」是可被观察的：
//
//	形态 A：并发取消在这一瞬把单改成 cancelled 并删掉草稿 → 失败方的 CAS 落空
//	        拿 409 走人，但它自己那个已提交的事务里**已经把草稿落库** →
//	        cancelled + pending 的孤儿（r52 查库查出来的那种行）；
//	形态 B：qty 在两次读之间被改过 → 草稿按旧 qty 建，与状态一起提交后
//	        "单说 3 个号、台账只有 2 条草稿"（现状用的是 biz 读到的旧 qty）。
//
// 现在四步同一个事务：
//
//	① 锁/读申请单整行（MySQL `SELECT … FOR UPDATE`；SQLite 按方言跳过）
//	② `status ∈ allowedFrom`（由 biz 用状态机算出来传进来，store 不写第二份）
//	③ 用**事务内读到的行**（含最新的 Qty）调 ensureCodeDraftsTx
//	④ CAS：`UPDATE … SET status='submitted', submitted_at=now, updated_at=now
//	   WHERE id=? AND delete_marker=0 AND status IN ?`（0 行 → ErrConflict）
//
// 任一步失败整单回滚：状态未改、草稿不残留。
//
// 锁序与 `CancelCodeRequestAtomic` / `AssignCodesAndApprove` / `EnsureCodeDrafts`
// 一致：**申请单行 → 草稿行**（反过来就是一对反向持锁，InnoDB 判 1213）。
//
// `submitted_at` 只写一次（与状态同一语句）：已 submitted 的单再提交 → ② 直接
// 409，不会二次写时间。`rejected` 重提会覆盖 `submitted_at` 为本次时间（与现状
// 一致，不引入新语义）。
func (r *Repo) SubmitCodeRequestAtomic(ctx context.Context, id uint64, allowedFrom []string) (*mechops.CodeRequest, error) {
	if id == 0 {
		return nil, fmt.Errorf("%w: code request id is required", errs.ErrInvalid)
	}
	if len(allowedFrom) == 0 {
		return nil, fmt.Errorf("%w: allowedFrom is required", errs.ErrInvalid)
	}
	now := time.Now()
	var cur mechops.CodeRequest
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		// ① 锁（MySQL）/ 读（SQLite）**整行** —— 后面的草稿对齐要用它自己的
		//    Qty / RequestNo / Dom / EquCode / EquPositionCode（不是 biz 的旧快照）。
		q := tx.Model(&mechops.CodeRequest{}).Where("id = ? AND delete_marker = 0", id)
		if tx.Dialector.Name() == "mysql" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.First(&cur).Error; err != nil {
			return notFoundOr(err, "code request")
		}
		// ② 状态校验：不符 → 409，**一个字段都不写**（连草稿都不对齐）。
		if !stringInSlice(cur.Status, allowedFrom) {
			return fmt.Errorf("%w: code request %d is %s, not submittable", errs.ErrConflict, id, cur.Status)
		}
		// ③ 草稿对齐（与 EnsureCodeDrafts 同一份实现）。
		var ids []uint64
		var codes []string
		if err := ensureCodeDraftsTx(tx, &cur, &ids, &codes); err != nil {
			return err
		}
		// ④ CAS 改状态：谓词仍带 `status IN ?` —— 没有行锁的方言上它就是那道防线。
		upd := tx.Model(&mechops.CodeRequest{}).
			Where("id = ? AND delete_marker = 0 AND status IN ?", id, allowedFrom).
			Updates(map[string]any{
				"status":       biz.CodeRequestSubmitted,
				"submitted_at": now,
				"updated_at":   now,
			})
		if upd.Error != nil {
			return uniqueViolation(upd.Error)
		}
		if upd.RowsAffected == 0 {
			return fmt.Errorf("%w: code request %d changed while submitting", errs.ErrConflict, id)
		}
		cur.Status = biz.CodeRequestSubmitted
		cur.SubmittedAt = &now
		cur.UpdatedAt = now
		return nil
	})
	// 锁竞争（与 cancel/approve 并发时 InnoDB 的 1213/1205、SQLite 的
	// `database is locked`）→ 409 而不是 500；业务哨兵原样透传。
	if err != nil {
		return nil, lockContention(err)
	}
	out := cur
	return &out, nil
}

// siteForPosition 按位置码解析草稿的站点归属（FR-108 §3.4 步骤 3）。
//
// 三条回落，与演示工程 siteOfPosition 同序：
//
//	① `site_code = 位置码`（附录 B 的位置码就是站点编码）—— 且必须同中心，
//	   否则"位置码是别的中心的站点"会把草稿挂到别人的中心去；
//	② 该 dom 的**管理处**站点（site_type=management_office，本仓库的"中心"）；
//	③ 该 dom 的任一点位（id 最小，确定性）；
//	④ 一个都没有 → 零值（site_id=0、site_code 为空串）。**不是错误**：空库上第一次
//	   提交申请单完全可能还没录点位，此时草稿仍然要能建出来（dom 已经给了，
//	   归属中心不变），点位等人补。
func siteForPosition(tx *gorm.DB, dom, posCode string) (*mechops.Site, error) {
	pick := func(where string, args ...any) (*mechops.Site, error) {
		var sites []mechops.Site
		if err := tx.Where("delete_marker = 0").Where(where, args...).
			Order("id asc").Limit(1).Find(&sites).Error; err != nil {
			return nil, err
		}
		if len(sites) == 0 {
			return nil, nil
		}
		out := sites[0]
		return &out, nil
	}
	if code := strings.TrimSpace(posCode); code != "" {
		site, err := pick("site_code = ?", code)
		if err != nil {
			return nil, err
		}
		if site != nil && (dom == "" || site.Dom == dom) {
			return site, nil
		}
	}
	site, err := pick("dom = ? AND site_type = ?", dom, mechops.SiteTypeManagementOffice)
	if err != nil {
		return nil, err
	}
	if site != nil {
		return site, nil
	}
	site, err = pick("dom = ?", dom)
	if err != nil {
		return nil, err
	}
	if site != nil {
		return site, nil
	}
	return &mechops.Site{}, nil
}

// ListCodeDrafts 返回本单的 pending 草稿（id 升序 = 赋码顺序）。
func (r *Repo) ListCodeDrafts(ctx context.Context, reqID uint64) ([]*mechops.Resource, error) {
	var out []*mechops.Resource
	if err := r.ctx(ctx).
		Where("code_request_id = ? AND code_state = ? AND delete_marker = 0", reqID, biz.CodeStatePending).
		Order("id asc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// RemovePendingDrafts 移除本单的 pending 草稿（取消时用），返回删除条数。
//
// 软删而不是硬删：台账的软删语义要求"删了还能查得到曾经有过"（归档/审计），
// 而占位码的 (resource_code, delete_marker) 唯一键也不会因为软删而挡住建新草稿。
// **只删 pending**：已赋码的草稿（code_state=approved）不是草稿，删它等于删设备。
func (r *Repo) RemovePendingDrafts(ctx context.Context, reqID uint64) (int, error) {
	if reqID == 0 {
		return 0, nil
	}
	res := r.ctx(ctx).
		Where("code_request_id = ? AND code_state = ? AND delete_marker = 0", reqID, biz.CodeStatePending).
		Delete(&mechops.Resource{})
	if res.Error != nil {
		return 0, res.Error
	}
	return int(res.RowsAffected), nil
}

// MaxResourceCodeSeq 扫描同前缀既有主码，返回最大 seq4（无命中返回 0）。
//
// 三条：
//
//  1. **含已软删的行**（Unscoped）：主码一旦印到标签上就不能复用，即使那行后来
//     被软删了 —— 现场那张标签还贴着。
//  2. **只认四位数字尾部**（biz.CodeSeqOf）：`…-0001A` 这类脏数据不能被解析成 1
//     把序号判小（判小的后果是两个设备拿到同一个码，而唯一索引只会在 insert 时
//     报 1062，那时已经晚了）。
//  3. `LIKE prefix%` 只取自己那一段（前缀含 system/equ/position 三段），所以
//     扫描范围由号段决定，不会全表扫。
func (r *Repo) MaxResourceCodeSeq(ctx context.Context, prefix string) (int, error) {
	if strings.TrimSpace(prefix) == "" {
		return 0, fmt.Errorf("%w: code prefix is required", errs.ErrInvalid)
	}
	var codes []string
	if err := r.ctx(ctx).Unscoped().Model(&mechops.Resource{}).
		Where("resource_code LIKE ?", prefix+"%").
		Pluck("resource_code", &codes).Error; err != nil {
		return 0, fmt.Errorf("mechops: resource code seq scan: %w", err)
	}
	max := 0
	for _, code := range codes {
		if n, ok := biz.CodeSeqOf(prefix, code); ok && n > max {
			max = n
		}
	}
	return max, nil
}

// QueryResourcesByCode 是编码查询的取数面（GET /code-query[/export]）。
//
// 匹配面是**主码 / 名称 / 位置码**，includeLegacy 时再加 legacy_code（旧码）。
// 用 LIKE '%kw%' 而不是前缀匹配：现场手里可能是主码的一段（"SB010"）、设备名
// 的一半（"蜀山"）或位置码（"ST-T01"），前缀匹配会让中间那两种全部落空。
// limit 由用例传（200）：一条宽泛查询不该把整张台账读进内存。
func (r *Repo) QueryResourcesByCode(ctx context.Context, domains []string, keyword string, includeLegacy bool, limit int) ([]*mechops.Resource, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 200
	}
	db := r.ctx(ctx).Model(&mechops.Resource{}).Where("delete_marker = 0")
	if len(domains) > 0 {
		db = db.Where("dom IN ?", domains)
	}
	like := "%" + keyword + "%"
	if includeLegacy {
		db = db.Where("(resource_code LIKE ? OR name LIKE ? OR equip_position_code LIKE ? OR legacy_code LIKE ?)",
			like, like, like, like)
	} else {
		db = db.Where("(resource_code LIKE ? OR name LIKE ? OR equip_position_code LIKE ?)",
			like, like, like)
	}
	var out []*mechops.Resource
	if err := db.Order("resource_code asc").Limit(limit).Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// GetResourceByLegacyCode 按旧码（legacy_code）反查一台设备（FR-108 §3.4）。
//
// 它只在主码未命中时被调用（调用顺序在 biz），且是**过渡期**的读路径：
// legacy_code 是普通索引（不是唯一）—— 存量里空串多条，而且理论上两台设备
// 可能带着同一个旧码（历史脏数据）。取 id 最小的那一行 = 确定性答案，
// 而不是"每次扫出来可能是不同设备"。
func (r *Repo) GetResourceByLegacyCode(ctx context.Context, code string) (*mechops.Resource, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, fmt.Errorf("%w: legacy code is required", errs.ErrInvalid)
	}
	var out []mechops.Resource
	if err := r.ctx(ctx).Where("legacy_code = ? AND delete_marker = 0", code).
		Order("id asc").Limit(1).Find(&out).Error; err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, notFoundOr(gorm.ErrRecordNotFound, "resource legacy code "+code)
	}
	return &out[0], nil
}
