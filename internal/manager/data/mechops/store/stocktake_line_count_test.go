package store

// DT-C-01 / FR-505 的存储层回归：盘点的 4 条写路径（Patch / CreateItem /
// Exclude / Reopen）共用 refreshHeaderCounts，而它的 `COUNT(*) AS lines`
// 撞上了 **MySQL 8 的保留字 LINES** → Error 1064，四条写路径在 47 上全部 500，
// FR-505 整条不可用（"任何通过 API 建立正库存"的路也一起断了）。
//
// SQLite 没有 LINES 保留字，所以本包既有单测（全 SQLite）在修复前**全绿**。
// 这条用例因此两个层次一起钉：
//   1. 行为：COUNT 与"未盘数"都算对并写回单头（SQLite 上行为）；
//   2. 形状：下发的 SQL 里别名必须是 line_count，**且不能再出现 `AS lines`**
//      —— 改回去 SQLite 依旧全绿，只有这一条会红。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// seedStocktakeWithItems 建一张盘点单 + 三行明细（2 已盘 / 1 未盘）。
func seedStocktakeWithItems(t *testing.T, repo *Repo) (*mechops.Stocktake, *mechops.StocktakeItem) {
	t.Helper()
	take := &mechops.Stocktake{
		TakeCode: "DTC01-TAKE-1", ScopeJSON: `{"all":true}`, ScopeAll: true,
		State: mechops.StocktakeStateDraft, CreatedBy: 1,
	}
	if err := repo.db.Create(take).Error; err != nil {
		t.Fatalf("seed stocktake: %v", err)
	}
	counted := 10
	first := &mechops.StocktakeItem{
		StocktakeID: take.ID, PartID: 101, LocationID: 201, BookQty: 10,
		ActualQty: &counted, State: mechops.StocktakeItemCounted,
	}
	items := []*mechops.StocktakeItem{
		first,
		{StocktakeID: take.ID, PartID: 102, LocationID: 201, BookQty: 5, ActualQty: &counted, State: mechops.StocktakeItemCounted},
		{StocktakeID: take.ID, PartID: 103, LocationID: 201, BookQty: 5, State: mechops.StocktakeItemUnentered},
	}
	for _, it := range items {
		if err := repo.db.Create(it).Error; err != nil {
			t.Fatalf("seed stocktake item: %v", err)
		}
	}
	return take, first
}

// TestRefreshHeaderCountsUsesNonReservedAlias 是 FR-505 的回归用例。
func TestRefreshHeaderCountsUsesNonReservedAlias(t *testing.T) {
	t.Parallel()
	db, cap := captureDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	_ = context.Background()
	take, _ := seedStocktakeWithItems(t, repo)

	cap.reset()
	if err := refreshHeaderCounts(db, take.ID, time.Now()); err != nil {
		t.Fatalf("refreshHeaderCounts: %v", err)
	}

	// 行为：3 行明细、1 行未盘，两列都写回单头。
	var got mechops.Stocktake
	if err := db.Where("id = ?", take.ID).Take(&got).Error; err != nil {
		t.Fatalf("read stocktake header: %v", err)
	}
	if got.LineCount != 3 || got.UnenteredCount != 1 {
		t.Fatalf("单头缓存 = line_count:%d unentered_count:%d, want 3/1", got.LineCount, got.UnenteredCount)
	}

	// 形状：别名必须是 line_count —— `lines` 是 MySQL 8 保留字，未加反引号
	// 就是 1064（DT-C-01 的全部内容）。
	sql := cap.mustFind(t, "COUNT(*)", "stocktake_id")
	if !strings.Contains(sql, "AS line_count") {
		t.Fatalf("COUNT 的别名不是 line_count（MySQL 8 的 LINES 保留字）：\n%s", sql)
	}
	if strings.Contains(strings.ToLower(sql), "as lines") {
		t.Fatalf("SQL 里又出现了 `AS lines`（MySQL 8 保留字，47 上四条写路径全 500）：\n%s", sql)
	}
}
