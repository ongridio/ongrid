package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	biz "github.com/ongridio/ongrid/internal/manager/biz/topology"
	model "github.com/ongridio/ongrid/internal/manager/model/topology"
	"github.com/ongridio/ongrid/internal/pkg/dbx"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// NodeRepo is the GORM-backed biz/topology.NodeRepo implementation.
type NodeRepo struct{ db *gorm.DB }

// NewNodeRepo constructs the repo.
func NewNodeRepo(db *gorm.DB) *NodeRepo { return &NodeRepo{db: db} }

var _ biz.NodeRepo = (*NodeRepo)(nil)

func (r *NodeRepo) Transaction(ctx context.Context, fn func(context.Context) error) error {
	return dbx.Transaction(ctx, r.db, fn)
}

// SetServiceActivity publishes changed observations without touching updated_at
// or operator-owned properties. Keep batches below SQLite's bind variable limit.
func (r *NodeRepo) SetServiceActivity(ctx context.Context, active map[uint64]time.Time, inactive []uint64) error {
	const batchSize = 200
	db := dbx.WithContext(ctx, r.db).Model(&model.Node{}).Where("type = ?", model.NodeTypeService)
	for ids := range slices.Chunk(inactive, batchSize) {
		if err := db.Session(&gorm.Session{}).Where("id IN ?", ids).UpdateColumn("service_active", false).Error; err != nil {
			return err
		}
	}
	ids := make([]uint64, 0, len(active))
	for id := range active {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for batch := range slices.Chunk(ids, batchSize) {
		args := make([]any, 0, 2*len(batch))
		for _, id := range batch {
			var seen *time.Time
			if at := active[id]; !at.IsZero() {
				seen = &at
			}
			args = append(args, id, seen)
		}
		when := "CASE id " + strings.Repeat("WHEN ? THEN ? ", len(batch)) + "END"
		if err := db.Session(&gorm.Session{}).Where("id IN ?", batch).UpdateColumns(map[string]any{
			"service_active": true, "last_seen_at": gorm.Expr(when, args...),
		}).Error; err != nil {
			return err
		}
	}
	return nil
}

func (r *NodeRepo) Create(ctx context.Context, n *model.Node) error {
	return dbx.WithContext(ctx, r.db).Create(n).Error
}

func (r *NodeRepo) Update(ctx context.Context, id uint64, name, propsJSON string) error {
	res := dbx.WithContext(ctx, r.db).Model(&model.Node{}).Where("id = ?", id).Updates(map[string]any{
		"name":        name,
		"props_jsonb": propsJSON,
	})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errs.ErrNotFound
	}
	return nil
}

func (r *NodeRepo) Get(ctx context.Context, id uint64) (*model.Node, error) {
	var n model.Node
	if err := dbx.WithContext(ctx, r.db).Where("id = ?", id).First(&n).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrNotFound
		}
		return nil, err
	}
	return &n, nil
}

// MergeProps preserves operator-owned properties while inventory is reconciled.
// Lock the row so a simultaneous environment edit is not lost to reconciliation.
func (r *NodeRepo) MergeProps(ctx context.Context, id uint64, name *string, propsJSON string) error {
	var patch map[string]interface{}
	if err := json.Unmarshal([]byte(propsJSON), &patch); err != nil {
		return err
	}
	return dbx.WithContext(ctx, r.db).Transaction(func(tx *gorm.DB) error {
		var node model.Node
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&node, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errs.ErrNotFound
			}
			return err
		}
		props := map[string]interface{}{}
		if node.PropsJSON != "" && node.PropsJSON != "null" {
			if err := json.Unmarshal([]byte(node.PropsJSON), &props); err != nil {
				return err
			}
		}
		for key, value := range patch {
			props[key] = value
		}
		body, err := json.Marshal(props)
		if err != nil {
			return err
		}
		if string(body) == node.PropsJSON && (name == nil || *name == node.Name) {
			return nil
		}
		updates := map[string]interface{}{"props_jsonb": string(body)}
		if name != nil {
			updates["name"] = *name
		}
		return tx.Model(&node).Updates(updates).Error
	})
}

func (r *NodeRepo) GetMany(ctx context.Context, ids []uint64) (map[uint64]*model.Node, error) {
	out := make(map[uint64]*model.Node, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []*model.Node
	if err := dbx.WithContext(ctx, r.db).Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, n := range rows {
		out[n.ID] = n
	}
	return out, nil
}

func (r *NodeRepo) List(ctx context.Context, f biz.NodeListFilter) ([]*model.Node, error) {
	q := dbx.WithContext(ctx, r.db).Model(&model.Node{})
	q = applyNodeFilter(q, f)
	q = q.Order("id DESC")
	if f.Limit > 0 {
		q = q.Limit(f.Limit)
	}
	if f.Offset > 0 {
		q = q.Offset(f.Offset)
	}
	var out []*model.Node
	if err := q.Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

func (r *NodeRepo) Count(ctx context.Context, f biz.NodeListFilter) (int64, error) {
	q := dbx.WithContext(ctx, r.db).Model(&model.Node{})
	q = applyNodeFilter(q, f)
	var n int64
	if err := q.Count(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}

func (r *NodeRepo) Delete(ctx context.Context, id uint64) error {
	return dbx.WithContext(ctx, r.db).Transaction(func(tx *gorm.DB) error {
		var node model.Node
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).First(&node).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errs.ErrNotFound
			}
			return err
		}
		var references int64
		if err := tx.Model(&model.Relation{}).
			Where("src_id = ? OR dst_id = ?", id, id).
			Count(&references).Error; err != nil {
			return err
		}
		if references > 0 {
			return errs.ErrConflict
		}
		return tx.Delete(&node).Error
	})
}

func applyNodeFilter(q *gorm.DB, f biz.NodeListFilter) *gorm.DB {
	if f.RecentServices {
		q = q.Where("service_active IS NULL OR service_active = ?", true)
	}
	if f.Type != "" {
		q = q.Where("type = ?", f.Type)
	}
	if f.Q != "" {
		like := "%" + strings.ToLower(f.Q) + "%"
		q = q.Where("LOWER(name) LIKE ?", like)
	}
	return q
}

// EnsureForDevice 使用已有 devices.node_id 作为身份来源，不通过可变名称匹配。
// 与回填共用事务，避免并发注册或回填产生孤立节点、覆盖已有绑定。
func (r *NodeRepo) EnsureForDevice(ctx context.Context, deviceID uint64, name string) (*model.Node, error) {
	var node model.Node
	err := dbx.WithContext(ctx, r.db).Transaction(func(tx *gorm.DB) error {
		// 先获取写锁：MySQL 锁定设备行，SQLite 获取写事务锁，避免读后升级锁失败。
		// 不改变字段值，也不触发 GORM 的 updated_at 更新。
		if err := tx.Exec("UPDATE devices SET node_id = node_id WHERE id = ? AND deleted_at IS NULL", deviceID).Error; err != nil {
			return err
		}
		var device struct {
			ID     uint64
			NodeID *uint64
		}
		if err := tx.Table("devices").Select("id, node_id").Where("id = ? AND deleted_at IS NULL", deviceID).Take(&device).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errs.ErrNotFound
			}
			return err
		}
		if device.NodeID != nil {
			if err := tx.First(&node, *device.NodeID).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return errs.ErrNotFound
				}
				return err
			}
			if node.Type != string(model.NodeTypeDevice) {
				return errs.ErrConflict
			}
			return nil
		}
		node = model.Node{Type: string(model.NodeTypeDevice), Name: name}
		if err := tx.Create(&node).Error; err != nil {
			return err
		}
		return tx.Exec("UPDATE devices SET node_id = ? WHERE id = ?", node.ID, deviceID).Error
	})
	if err != nil {
		return nil, err
	}
	return &node, nil
}
