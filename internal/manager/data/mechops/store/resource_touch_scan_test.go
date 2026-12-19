package store

// ---------------------------------------------------------------------------
// T-25 / FR-106 —— 扫码留痕的存储侧
//
// 这张表的 last_scanned_by 是 T-56 行级隔离「F 能看到自己扫过的设备」的**唯一
// 数据来源**。在补上写入口之前，读谓词是死的：只有读、没有写，测试用 db.Exec
// 直接 UPDATE 造数据，所以两边都绿，功能不通。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func TestTouchScanWritesBothColumns(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	res := seedResource(t, repo, "CAM-SCAN", "dom-a", mechops.LifecycleInService)

	at := time.Date(2026, 12, 12, 8, 30, 0, 0, time.UTC)
	if err := repo.TouchScan(context.Background(), res.ID, "42", at); err != nil {
		t.Fatalf("touch: %v", err)
	}

	got, err := repo.GetResource(context.Background(), res.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.LastScannedBy != "42" {
		t.Fatalf("last_scanned_by = %q, want \"42\"", got.LastScannedBy)
	}
	if got.LastScannedAt == nil || !got.LastScannedAt.Equal(at) {
		t.Fatalf("last_scanned_at = %v, want %v", got.LastScannedAt, at)
	}
}

// 留痕只动这两列。如果实现写成"读整行 → 改两列 → 整行写回"，那么并发改
// owner_team 的请求会被扫码覆盖掉 —— 这类覆盖在联调时不会复现。
func TestTouchScanDoesNotClobberOtherColumns(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	res := seedResource(t, repo, "CAM-KEEP", "dom-a", mechops.LifecycleInService)

	// 模拟另一个人刚刚改了管理班组。
	res.OwnerTeam = "合肥机电所"
	if err := repo.UpdateResource(context.Background(), res); err != nil {
		t.Fatalf("update: %v", err)
	}

	if err := repo.TouchScan(context.Background(), res.ID, "42", time.Now()); err != nil {
		t.Fatalf("touch: %v", err)
	}
	got, err := repo.GetResource(context.Background(), res.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.OwnerTeam != "合肥机电所" {
		t.Fatalf("owner_team = %q, want 合肥机电所（扫码不该覆盖其它列）", got.OwnerTeam)
	}
}

// 空标识必须拒：写进去会让 last_scanned_by=” 与"从没扫过"无法区分，
// 可见性判定也就失去意义。
func TestTouchScanRejectsEmptyUser(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	res := seedResource(t, repo, "CAM-EMPTY", "dom-a", mechops.LifecycleInService)

	if err := repo.TouchScan(context.Background(), res.ID, "  ", time.Now()); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
}

func TestTouchScanMissingResource(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)

	if err := repo.TouchScan(context.Background(), 999999, "42", time.Now()); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}
