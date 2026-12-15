package store

import (
	"context"
	"testing"
	"time"

	model "github.com/ongridio/ongrid/internal/manager/model/audit"
)

func openChain(t *testing.T) *Repo {
	t.Helper()
	db := newAuditDB(t)
	if err := Migrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return New(db)
}

func mkLog(i int, at time.Time) *model.Log {
	return &model.Log{
		OccurredAt: at, UserEmail: "u@example.com", Role: "admin", IP: "127.0.0.1",
		UserAgent: "test", Action: "mechops_test", ResourceType: "mechops",
		ResourceID: string(rune('0' + i)), Status: "success", PayloadJSON: `{"i":` + string(rune('0'+i)) + `}`,
		RequestID: "req",
	}
}

// TestAuditChainBackfillVerifyAndTamper 覆盖 FR-903：存量行回填 + 新写入串链 +
// 全链校验 + 篡改可发现（并验证恢复原值后再次自洽）。
func TestAuditChainBackfillVerifyAndTamper(t *testing.T) {
	ctx := context.Background()
	r := openChain(t)
	base := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	// 模拟升级前的存量行（hash 为空），随后走新写入链路触发回填。
	legacy := mkLog(1, base)
	if err := r.db.Create(legacy).Error; err != nil {
		t.Fatalf("create legacy: %v", err)
	}
	for i := 2; i <= 4; i++ {
		if err := r.Insert(ctx, mkLog(i, base.Add(time.Duration(i)*time.Second))); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	v, err := r.VerifyChain(ctx)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !v.Valid || v.Checked != 4 || v.HeadID != 4 {
		t.Fatalf("verify = %+v, want valid/4 rows/head 4", v)
	}
	// 篡改中间行 → 必须被发现
	if err := r.db.Model(&model.Log{}).Where("id = ?", 2).Update("action", "mechops_tampered").Error; err != nil {
		t.Fatalf("tamper: %v", err)
	}
	v, err = r.VerifyChain(ctx)
	if err != nil || v.Valid || v.BrokenID != 2 || v.Reason != "hash_mismatch" {
		t.Fatalf("tamper verify = %+v err=%v, want invalid at id 2 hash_mismatch", v, err)
	}
	// 恢复原值后链再次自洽（证明判定来自哈希而非白名单）。
	_ = r.db.Model(&model.Log{}).Where("id = ?", 2).Update("action", "mechops_test").Error
	v, _ = r.VerifyChain(ctx)
	if !v.Valid {
		t.Fatalf("restored row should verify valid: %+v", v)
	}
}

func TestAuditDeleteOlderThanKeepsChainVerifiable(t *testing.T) {
	ctx := context.Background()
	r := openChain(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 1; i <= 5; i++ {
		if err := r.Insert(ctx, mkLog(i, base.Add(time.Duration(i)*time.Hour))); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	n, err := r.DeleteOlderThan(ctx, base.Add(3*time.Hour)) // 删除 +1h、+2h 两行
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n != 2 {
		t.Fatalf("deleted = %d, want 2", n)
	}
	v, err := r.VerifyChain(ctx)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !v.Valid || v.Checked != 3 || v.PrunedLastID != 2 {
		t.Fatalf("after prune verify = %+v, want valid checked=3 pruned=2", v)
	}
	// 删掉前缀之后的第一行（id=3）→ 断链必须被发现：第 4 行的 prev_hash 指向
	// 已删除的 3，与当前链头（2）对不上。
	if err := r.db.Where("id = ?", 3).Delete(&model.Log{}).Error; err != nil {
		t.Fatalf("delete middle: %v", err)
	}
	v, _ = r.VerifyChain(ctx)
	if v.Valid || v.Reason != "prev_hash_mismatch" || v.BrokenID != 4 {
		t.Fatalf("gap verify = %+v, want invalid prev_hash_mismatch at id 4", v)
	}
}
