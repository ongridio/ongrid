package store

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"gorm.io/gorm/clause"

	biz "github.com/ongridio/ongrid/internal/manager/biz/webshell"
	model "github.com/ongridio/ongrid/internal/manager/model/webshell"
	"github.com/ongridio/ongrid/internal/pkg/secretbox"
)

type Commands struct {
	repo      *Repo
	retention time.Duration
}

func NewCommands(repo *Repo, retention time.Duration) *Commands {
	return &Commands{repo: repo, retention: retention}
}
func (s *Commands) Append(ctx context.Context, id string, events []biz.CommandEvent) error {
	rows := make([]model.Command, 0, len(events))
	for _, e := range events {
		sealed, err := secretbox.Encrypt(e.Text)
		if err != nil {
			return err
		}
		row := model.Command{SessionID: id, OccurredAt: e.At, Ciphertext: sealed, Occurrences: max(1, e.Occurrences)}
		if e.EventKey != "" {
			row.EventKey = &e.EventKey
		}
		rows = append(rows, row)
	}
	return s.repo.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "event_key"}}, DoNothing: true,
	}).Create(&rows).Error
}
func (s *Commands) SetStatus(ctx context.Context, id, status string) error {
	return s.repo.db.WithContext(ctx).Model(&model.Session{}).Where("id = ?", id).Update("command_audit", status).Error
}

// Cap both DB work and decryption for a substring search. The continuation
// points at the last scanned row, including when a whole batch has no matches.
func (s *Commands) Search(ctx context.Context, session, query string, before uint64) (biz.CommandPage, error) {
	const scanLimit = 500
	const pageSize = 100
	type row struct {
		model.Command
		OngridUserID uint64 `gorm:"column:ongrid_user_id"`
		DeviceID     uint64
		SSHUser      string `gorm:"column:ssh_user"`
	}
	var rows []row
	q := s.repo.db.WithContext(ctx).Table("webshell_commands c").
		Select("c.*, s.ongrid_user_id, s.device_id, s.ssh_user").
		Joins("JOIN webshell_sessions s ON s.id = c.session_id").
		Where("c.occurred_at > ?", time.Now().UTC().Add(-s.retention))
	if session != "" {
		q = q.Where("c.session_id = ?", session)
	}
	if before != 0 {
		q = q.Where("c.id < ?", before)
	}
	page := biz.CommandPage{Items: []biz.CommandView{}}
	query = strings.ToLower(strings.TrimSpace(query))
	limit := scanLimit
	if query == "" {
		limit = pageSize
	}
	if err := q.Order("c.id DESC").Limit(limit + 1).Scan(&rows).Error; err != nil {
		return page, err
	}
	for i, item := range rows {
		if i == limit || len(page.Items) == pageSize {
			page.Next = rows[i-1].ID
			break
		}
		cmd, err := secretbox.Decrypt(item.Ciphertext)
		if err != nil {
			return biz.CommandPage{}, err
		}
		if !strings.Contains(strings.ToLower(cmd), query) {
			continue
		}
		page.Items = append(page.Items, biz.CommandView{ID: item.ID, SessionID: item.SessionID, UserID: item.OngridUserID, DeviceID: item.DeviceID, SSHUser: item.SSHUser, At: item.OccurredAt, Command: cmd, Occurrences: max(1, item.Occurrences)})
	}
	return page, nil
}
func (s *Commands) expire(ctx context.Context) error {
	if s.retention <= 0 {
		return nil
	}
	cutoff := time.Now().UTC().Add(-s.retention)
	db := s.repo.db.WithContext(ctx)
	for {
		var ids []uint64
		if err := db.Model(&model.Command{}).Where("occurred_at <= ?", cutoff).Limit(500).Pluck("id", &ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		if err := db.Delete(&model.Command{}, ids).Error; err != nil {
			return err
		}
		if len(ids) < 500 {
			return nil
		}
	}
}
func (s *Commands) RunCleanup(ctx context.Context, log *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		if err := s.expire(ctx); err != nil && ctx.Err() == nil {
			log.Warn("webshell: expire commands", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
