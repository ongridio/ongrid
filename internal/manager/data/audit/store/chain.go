package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/ongridio/ongrid/internal/pkg/dbx"

	model "github.com/ongridio/ongrid/internal/manager/model/audit"
)

// canonicalTime normalises a timestamp to millisecond precision UTC so the hash
// is stable across dialect storage precision (MySQL datetime(3) vs SQLite ns)
// and process time zones.
func canonicalTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Truncate(time.Millisecond).UTC().Format("2006-01-02T15:04:05.000Z")
}

func canonicalUserID(id *uint64) string {
	if id == nil {
		return ""
	}
	return strconv.FormatUint(*id, 10)
}

func writeField(h interface{ Write([]byte) (int, error) }, s string) {
	_, _ = h.Write([]byte(strconv.Itoa(len(s))))
	_, _ = h.Write([]byte(":"))
	_, _ = h.Write([]byte(s))
	_, _ = h.Write([]byte("\n"))
}

// ComputeChainHash is the canonical row digest:
//
//	sha256(prev_hash || id || occurred_at || user_id || user_email || role || ip ||
//	       user_agent || action || resource_type || resource_id || resource_name ||
//	       status || error_code || error_message || center || deny_code ||
//	       payload_json || request_id || created_at)
//
// Each field is length-prefixed to avoid concatenation ambiguity. Hash/PrevHash
// themselves are excluded. OccurredAt/CreatedAt are truncated to milliseconds UTC.
func ComputeChainHash(l *model.Log) string {
	h := sha256.New()
	writeField(h, l.PrevHash)
	writeField(h, strconv.FormatUint(l.ID, 10))
	writeField(h, canonicalTime(l.OccurredAt))
	writeField(h, canonicalUserID(l.UserID))
	writeField(h, l.UserEmail)
	writeField(h, l.Role)
	writeField(h, l.IP)
	writeField(h, l.UserAgent)
	writeField(h, l.Action)
	writeField(h, l.ResourceType)
	writeField(h, l.ResourceID)
	writeField(h, l.ResourceName)
	writeField(h, l.Status)
	writeField(h, l.ErrorCode)
	writeField(h, l.ErrorMessage)
	writeField(h, l.Center)
	writeField(h, l.DenyCode)
	writeField(h, l.PayloadJSON)
	writeField(h, l.RequestID)
	writeField(h, canonicalTime(l.CreatedAt))
	return hex.EncodeToString(h.Sum(nil))
}

// ensureChainReady makes sure the singleton head row exists and backfills any
// legacy rows that predate the hash-chain columns (hash = ”).
func ensureChainReady(tx *gorm.DB) error {
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.ChainHead{ID: 1}).Error; err != nil {
		return err
	}
	var legacy int64
	if err := tx.Model(&model.Log{}).Where("hash = ?", "").Count(&legacy).Error; err != nil {
		return err
	}
	if legacy == 0 {
		return nil
	}
	var head model.ChainHead
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", 1).First(&head).Error; err != nil {
		return err
	}
	var rows []model.Log
	if err := tx.Where("hash = ?", "").Order("id ASC").Find(&rows).Error; err != nil {
		return err
	}
	for i := range rows {
		r := &rows[i]
		r.PrevHash = head.Hash
		r.Hash = ComputeChainHash(r)
		if err := tx.Model(&model.Log{}).Where("id = ?", r.ID).
			UpdateColumns(map[string]any{"prev_hash": r.PrevHash, "hash": r.Hash}).Error; err != nil {
			return err
		}
		head.LastID = r.ID
		head.Hash = r.Hash
	}
	return tx.Model(&model.ChainHead{}).Where("id = ?", 1).
		Updates(map[string]any{"last_id": head.LastID, "hash": head.Hash}).Error
}

// VerifyChain recomputes the whole chain and reports the first broken row.
// Prefix pruning done by DeleteOlderThan is anchored in the head row, so both
// middle tampering (hash mismatch) and tail/head truncation (id mismatch) are
// detected.
func (r *Repo) VerifyChain(ctx context.Context) (*model.ChainVerification, error) {
	db := dbx.WithContext(ctx, r.db)
	if err := db.Transaction(func(tx *gorm.DB) error { return ensureChainReady(tx) }); err != nil {
		return nil, err
	}
	var head model.ChainHead
	if err := db.Where("id = ?", 1).First(&head).Error; err != nil {
		return nil, err
	}
	out := &model.ChainVerification{Valid: true, HeadID: head.LastID, HeadHash: head.Hash, PrunedLastID: head.PrunedLastID}
	prev := head.PrunedHash
	if head.PrunedLastID == 0 {
		prev = ""
	}
	last := head.PrunedLastID
	after := head.PrunedLastID
	const batch = 1000
	for {
		var rows []model.Log
		if err := db.Where("id > ?", after).Order("id ASC").Limit(batch).Find(&rows).Error; err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			break
		}
		for i := range rows {
			r := &rows[i]
			// 审计行 id 不保证连续（InnoDB auto-increment 在事务回滚/冲突时会跳号），
			// 因此不按连续 id 判缺行：删行/改行都会让下一条的 prev_hash 对不上后一条的
			// 实际前序（或末行/链头不一致），由下面的哈希比较与 head 比对统一发现。
			out.Checked++
			if strings.TrimSpace(r.Hash) == "" || r.PrevHash != prev {
				out.Valid = false
				out.BrokenID = r.ID
				out.Reason = "prev_hash_mismatch"
				return out, nil
			}
			if ComputeChainHash(r) != r.Hash {
				out.Valid = false
				out.BrokenID = r.ID
				out.Reason = "hash_mismatch"
				return out, nil
			}
			prev = r.Hash
			last = r.ID
			after = r.ID
		}
		if len(rows) < batch {
			break
		}
	}
	if last != head.LastID {
		out.Valid = false
		out.BrokenID = last
		out.Reason = "head_id_mismatch"
		return out, nil
	}
	if (head.LastID > 0 || head.PrunedLastID > 0) && prev != head.Hash {
		out.Valid = false
		out.Reason = "head_hash_mismatch"
		return out, nil
	}
	return out, nil
}
