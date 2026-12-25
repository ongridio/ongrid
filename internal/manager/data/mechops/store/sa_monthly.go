package store

import (
	"context"
	"errors"
	"fmt"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// FR-703 月度关账（mechops_sa_monthly_closings，第 42 张表）。
//
// 只有两个方法：按 (month, scope_key) 点查 + 插入。没有 UPDATE / DELETE ——
// 关账快照一旦写入就不可改，这是「冻结」在端口形状上的兑现（同 performance
// 快照：没有 Update、没有 Delete）。
var _ biz.SAMonthlyRepo = (*Repo)(nil)

// GetSAMonthlyClosing 按 (month, scope_key) 点查一行关账快照。
//
// 不存在返回 errs.ErrNotFound（上层 → 404）。**不允许**只按 month 查：那样
// 非超管会读到别人的作用域快照，scope_key 必须参与点查键。
func (r *Repo) GetSAMonthlyClosing(ctx context.Context, month, scopeKey string) (*mechops.SAMonthlyClosing, error) {
	var row mechops.SAMonthlyClosing
	err := r.ctx(ctx).Where("month = ? AND scope_key = ?", month, scopeKey).Take(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("%w: sa monthly closing %s/%s", errs.ErrNotFound, month, scopeKey)
		}
		return nil, err
	}
	return &row, nil
}

// CreateSAMonthlyClosing 写入一行关账快照。
//
// 唯一键 (month, scope_key) 冲突时映射为 errs.ErrConflict（uniqueViolation），
// 并发关账由上层据此回读既有行并返回 already_closed=true。不在这里做
// ON CONFLICT DO NOTHING：那会让「谁赢了」无法区分，且不会把已插入行的 id /
// closed_at 回填给调用方。
func (r *Repo) CreateSAMonthlyClosing(ctx context.Context, c *mechops.SAMonthlyClosing) error {
	if c == nil {
		return errors.New("mechops store: nil sa monthly closing")
	}
	return uniqueViolation(r.ctx(ctx).Create(c).Error)
}
