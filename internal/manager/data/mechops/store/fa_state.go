package store

import (
	"context"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// 功能体状态流水与实时取数（FR-105 / T-13）
//
// 这里同时实现 biz.FAStateHistoryRepo（落流水、清理）与 biz.FAStateFeed
// （循环读数据）。两者都只做读写，不含任何判定 —— 判定在
// biz.DeriveFAState / biz.EvaluateFAState 里，那是纯函数，好在测试里钉死。
// ---------------------------------------------------------------------------

// AppendFAStateHistory writes one row. 只追加：没有 update/delete 路径
// （保留期清理走 PruneFAStateHistory，那是唯一的删除入口）。
func (r *Repo) AppendFAStateHistory(ctx context.Context, h *mechops.FaStateHistory) error {
	return r.ctx(ctx).Create(h).Error
}

// ListFAStateHistory returns the newest rows of one functional asset.
func (r *Repo) ListFAStateHistory(ctx context.Context, faID uint64, limit int) ([]*mechops.FaStateHistory, error) {
	if limit <= 0 {
		limit = 200
	}
	var out []*mechops.FaStateHistory
	if err := r.ctx(ctx).Where("functional_asset_id = ?", faID).
		Order("occurred_at desc, id desc").Limit(limit).Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// ListFAStateHistoryWindow returns the window replay input for T-14's SA:
// the last transition at or before `from`, plus everything in (from, to].
//
// 两次查询而不是一次 UNION：SQLite 与 MySQL 8 都能写窗口函数，但这个库同时
// 支持两者（见 migrate.go 的分支），用 ROW_NUMBER 会让"同一份代码两个引擎"
// 的边界变复杂。代价是**每台功能体两次查询**，所以上层把批量上限钳在 500。
func (r *Repo) ListFAStateHistoryWindow(ctx context.Context, faID uint64, from, to time.Time) ([]*mechops.FaStateHistory, error) {
	out := make([]*mechops.FaStateHistory, 0, 64)
	// Find 而不是 First：没有记录时 First 会返回 ErrRecordNotFound，把"窗口前
	// 没有任何流水"（首次观测的功能体）当成错误。
	var prev mechops.FaStateHistory
	if err := r.ctx(ctx).Where("functional_asset_id = ? AND occurred_at <= ?", faID, from).
		Order("occurred_at desc, id desc").Limit(1).Find(&prev).Error; err != nil {
		return nil, err
	}
	if prev.ID != 0 {
		out = append(out, &prev)
	}
	var rows []*mechops.FaStateHistory
	if err := r.ctx(ctx).Where("functional_asset_id = ? AND occurred_at > ? AND occurred_at <= ?", faID, from, to).
		Order("occurred_at asc, id asc").Find(&rows).Error; err != nil {
		return nil, err
	}
	return append(out, rows...), nil
}

// PruneFAStateHistory deletes rows older than `before`, at most `limit` per call.
//
// 与 PruneHistory 同一形状（先取出这一批再按 id 删）：一条 DELETE 扫掉
// 180 天的量会把库锁住，分批 + 批间让出是既有约定。返回删除行数，调用方拿它
// 决定是否还有下一批。
//
// FR-905：同一事务里先把本批整行 JSON 写进 mechops_archive_rows，再删原行。
// 归档插入失败则事务回滚、一行不删并返回错误 —— 绝不静默丢数据。
func (r *Repo) PruneFAStateHistory(ctx context.Context, before time.Time, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	var deleted int64
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []mechops.FaStateHistory
		if err := tx.Where("occurred_at < ?", before).
			Order("id asc").Limit(limit).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		ids := make([]uint64, len(rows))
		archived := make([]*mechops.ArchiveRow, len(rows))
		now := time.Now()
		for i := range rows {
			ids[i] = rows[i].ID
			payload, err := marshalArchivePayload(&rows[i])
			if err != nil {
				return err
			}
			archived[i] = newArchiveRow(mechops.ArchiveSourceFAStateHistory, rows[i].ID, payload, now)
		}
		if err := insertArchiveRows(tx, archived); err != nil {
			return err
		}
		res := tx.Where("id IN ?", ids).Delete(&mechops.FaStateHistory{})
		if res.Error != nil {
			return res.Error
		}
		deleted = res.RowsAffected
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// ListFAsForState walks the functional assets by id cursor.
//
// 游标而不是 offset：循环每分钟跑，9.5 万台的 offset 分页会在深页上越来越慢，
// 而且删行会让 offset 跳页（漏算一条就是一条功能体的状态永远不更新）。
func (r *Repo) ListFAsForState(ctx context.Context, afterID uint64, limit int) ([]*mechops.FunctionalAsset, error) {
	if limit <= 0 {
		limit = 200
	}
	var out []*mechops.FunctionalAsset
	if err := r.ctx(ctx).Where("id > ?", afterID).
		Order("id asc").Limit(limit).Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// LoadLiveState reads one FA's members and children together with the instant
// each of them was last observed.
//
// 成员的"最后一次看到"取自 mechops_status_current.observed_at（资源级采集的
// 产物），子功能体取自己的 updated_at（它由同一个循环回写）。拿不到就是零值，
// 由评估层按 unknown 超时处理 —— 这里不做任何默认值的猜测。
func (r *Repo) LoadLiveState(ctx context.Context, faID uint64) (*biz.FALiveState, error) {
	var members []struct {
		ResourceID      uint64
		MemberRole      string
		RedundancyGroup string
		Weight          float64
		State           string
		ObservedAt      *time.Time
	}
	if err := r.ctx(ctx).Raw(`
		SELECT m.resource_id AS resource_id, m.member_role AS member_role,
		       m.redundancy_group AS redundancy_group, m.weight AS weight,
		       COALESCE(sc.status, '') AS state, sc.observed_at AS observed_at
		FROM mechops_fa_members m
		LEFT JOIN mechops_status_current sc ON sc.resource_id = m.resource_id
		WHERE m.fa_id = ? AND m.delete_marker = 0
		ORDER BY m.resource_id ASC`, faID).Scan(&members).Error; err != nil {
		return nil, err
	}

	var children []struct {
		ID         uint64
		State      string
		UpdatedAt  time.Time
		ComputedAt *time.Time
	}
	if err := r.ctx(ctx).
		Table("mechops_functional_assets").
		Select("id, state, updated_at, computed_at").
		Where("parent_fa_id = ? AND delete_marker = 0", faID).
		Order("id asc").Scan(&children).Error; err != nil {
		return nil, err
	}

	live := &biz.FALiveState{
		Members:  make([]biz.FAMemberSnapshot, 0, len(members)),
		Children: make([]biz.FAChildSnapshot, 0, len(children)),
	}
	for _, m := range members {
		snap := biz.FAMemberSnapshot{
			ResourceID: m.ResourceID, Role: m.MemberRole, RedundancyGroup: m.RedundancyGroup,
			State: m.State, Weight: m.Weight,
		}
		if m.ObservedAt != nil {
			snap.ObservedAt = *m.ObservedAt
		}
		live.Members = append(live.Members, snap)
	}
	for _, c := range children {
		// 子功能体的"上次观测"取 computed_at，而不是 updated_at。
		//
		// computed_at 的语义是**上次评估时刻**：T-13 的循环每一拍都会写它
		// （ApplyFAStateTransition，即使状态没变化也刷新），所以它天然是
		// unknown 超时需要的那个量 —— "这条子件还在被算吗"。
		//
		// 不取 updated_at：那一列只在人编辑建模表单时变，一条稳定运行三周的
		// 子 FA 会是三周前的时间戳，父节点会把它当"没数据"判 unknown → 隧道恒 down。
		//
		// 也不能取"父本次评估的时间"：那等于把所有子件都当成永远新鲜，一个根本
		// 没被评估过（被跳过、被删、循环挂了）的子件就永远不会变成 unknown ——
		// 把埋点掐掉比误判更糟。
		observed := c.UpdatedAt
		if c.ComputedAt != nil {
			observed = *c.ComputedAt
		}
		live.Children = append(live.Children, biz.FAChildSnapshot{
			FaID: c.ID, State: c.State, Weight: 1, ObservedAt: observed,
		})
	}
	return live, nil
}

// compile-time proof that Repo serves both ports.
var (
	_ biz.FAStateHistoryRepo = (*Repo)(nil)
	_ biz.FAStateFeed        = (*Repo)(nil)
	_                        = gorm.ErrRecordNotFound
)

// CountFAStateHistoryBefore 数还有多少行过期的功能体状态流水（T-53）。
//
// 与 CountAlertLabelsBefore 同理：验收原文是"清理后过期数据为 0"，那必须是一次
// 实测，而不是"上一轮删了 N 行"的推断 —— 删了 N 行之后还剩多少，只有数一遍才知道。
func (r *Repo) CountFAStateHistoryBefore(ctx context.Context, before time.Time) (int64, error) {
	var n int64
	err := r.ctx(ctx).Model(&mechops.FaStateHistory{}).
		Where("occurred_at < ?", before).Count(&n).Error
	return n, err
}
