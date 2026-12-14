package store

// T-23 验收（store 侧）：GET /symptoms 的读取口径。
//
// 覆盖五件会真出错的事：
//
//	① fa_id 过滤：两个 FA 各自一条症状，过滤 12 号只回 12 号的
//	② evidence_count 准确：造 3 条证据 → 3（一条 GROUP BY，不是 N+1）
//	③ 空表 → ([], 0, nil)，不报错、不返回 nil 切片
//	④ 分页：page_size 生效、total 是过滤后的总数（不是本页条数）
//	⑤ 读侧隔离：设备级证据行（scope_type<>'fa'）**不得**出现在症状列表里
//	⑥ status 两态：ack（已确认未恢复）在 open 里、不在 resolved 里
//
// 全部走真 SQLite + 真 store（newLedgerDB），不用 fake。

import (
	"context"
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
)

// insertSymptomRecord 直接建一行症状行（scope_type='fa'），并补上投影行。
//
// 绕开 UpsertSymptoms 是刻意的：这些用例要造的是"列表读法"的输入形状
// （不同 fa_id / status / 时间），不是聚合正确性（那有 symptom_formal_e2e_test）。
func insertSymptomRecord(t *testing.T, db *gorm.DB, id, faID uint64, family, status, level string, lastFired time.Time) {
	t.Helper()
	labels := `{"resource_id":"3101"`
	if level != "" {
		labels += fmt.Sprintf(`,"mechops_level":"%s"`, level)
	}
	labels += "}"
	row := &alertmodel.Incident{
		ID: id, Rule: biz.SymptomRuleKey, RuleName: biz.SymptomRuleName,
		Scope: "mechops", ScopeType: biz.SymptomScopeTypeFA,
		Severity: "critical", Status: status,
		Title:      fmt.Sprintf("功能体症状 · %s", family),
		DedupeKey:  fmt.Sprintf("mechops:symptom:fa%d:%s", faID, family),
		LabelsJSON: labels,
		EventCount: 1, FirstFiredAt: lastFired.Add(-time.Minute), LastFiredAt: lastFired,
		FaID: ptrU64(faID), FaultFamily: family, ParentID: nil,
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("insert symptom %d: %v", id, err)
	}
	insertShadowScope(t, db, id, 3101, "S01", "dom:1", level)
}

// insertEvidenceOf 建一条指向上面的症状的证据行（parent_id = symptomID）。
func insertEvidenceOf(t *testing.T, db *gorm.DB, id, symptomID uint64, firedAt time.Time) {
	t.Helper()
	row := &alertmodel.Incident{
		ID: id, Rule: "mechops_server_unreachable", RuleName: "服务器不可达",
		Scope: "mechops", ScopeType: "resource",
		Severity: "critical", Status: alertmodel.StatusOpen, Title: "服务器不可达",
		DedupeKey: fmt.Sprintf("mechops:evidence:%d", id), LabelsJSON: `{"resource_id":"3101"}`,
		EventCount: 1, FirstFiredAt: firedAt, LastFiredAt: firedAt,
		FaID: ptrU64(12), FaultFamily: biz.FaultFamilyUnreachable,
		ParentID: ptrU64(symptomID),
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("insert evidence %d: %v", id, err)
	}
}

func listSymptoms(t *testing.T, repo *Repo, q biz.SymptomQuery) ([]biz.SymptomListRow, int64) {
	t.Helper()
	rows, total, err := repo.ListSymptoms(context.Background(), q)
	if err != nil {
		t.Fatalf("ListSymptoms: %v", err)
	}
	if rows == nil {
		t.Fatal("rows 是 nil，必须是空切片（前端拿 null 会崩）")
	}
	return rows, total
}

// TestListSymptomsFiltersByFaAndCountsEvidence 覆盖 ① ②。
func TestListSymptomsFiltersByFaAndCountsEvidence(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	insertSymptomRecord(t, db, 100, 12, biz.FaultFamilyUnreachable, alertmodel.StatusOpen, "P1", base)
	insertSymptomRecord(t, db, 200, 13, biz.FaultFamilyPerformance, alertmodel.StatusOpen, "P3", base)
	// 12 号症状聚了 3 条证据
	for i := uint64(1); i <= 3; i++ {
		insertEvidenceOf(t, db, 1000+i, 100, base.Add(time.Duration(i)*time.Second))
	}

	rows, total := listSymptoms(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusOpen, Page: biz.Page{Page: 1, PageSize: 20},
	})
	if total != 1 || len(rows) != 1 {
		t.Fatalf("total/len = %d/%d, want 1/1（fa_id 过滤必须生效）", total, len(rows))
	}
	if rows[0].ID != 100 || rows[0].FaID != 12 {
		t.Fatalf("row = id %d fa %d, want id 100 fa 12", rows[0].ID, rows[0].FaID)
	}
	if rows[0].EvidenceCount != 3 {
		t.Fatalf("evidence_count = %d, want 3（3 条 parent_id=100 的证据）", rows[0].EvidenceCount)
	}
	if rows[0].LevelCode != "P1" {
		t.Fatalf("level_code = %q, want P1（来自投影表）", rows[0].LevelCode)
	}
	if rows[0].FaultFamily != biz.FaultFamilyUnreachable {
		t.Fatalf("fault_family = %q", rows[0].FaultFamily)
	}

	// 13 号症状没有任何证据 → evidence_count 是 0，不是缺行。
	rows, total = listSymptoms(t, repo, biz.SymptomQuery{
		FaID: 13, Status: biz.SymptomStatusOpen, Page: biz.Page{Page: 1, PageSize: 20},
	})
	if total != 1 || len(rows) != 1 {
		t.Fatalf("total/len = %d/%d, want 1/1", total, len(rows))
	}
	if rows[0].EvidenceCount != 0 {
		t.Fatalf("evidence_count = %d, want 0", rows[0].EvidenceCount)
	}
}

// TestListSymptomsExcludesEvidenceRows 覆盖 ⑤：证据行不是症状。
func TestListSymptomsExcludesEvidenceRows(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	insertSymptomRecord(t, db, 100, 12, biz.FaultFamilyUnreachable, alertmodel.StatusOpen, "P1", base)
	insertEvidenceOf(t, db, 1001, 100, base)

	rows, total := listSymptoms(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusOpen, Page: biz.Page{Page: 1, PageSize: 20},
	})
	if total != 1 || len(rows) != 1 {
		t.Fatalf("total/len = %d/%d, want 1/1（证据行 scope_type<>'fa'，不得进列表）", total, len(rows))
	}
}

// TestListSymptomsEmptyIsNotAnError 覆盖 ③。
func TestListSymptomsEmptyIsNotAnError(t *testing.T) {
	t.Parallel()
	repo := New(newLedgerDB(t))
	rows, total := listSymptoms(t, repo, biz.SymptomQuery{
		FaID: 999, Status: biz.SymptomStatusOpen, Page: biz.Page{Page: 1, PageSize: 20},
	})
	if total != 0 || len(rows) != 0 {
		t.Fatalf("total/len = %d/%d, want 0/0", total, len(rows))
	}
}

// TestListSymptomsPaginatesAndKeepsTotal 覆盖 ④ + 排序。
func TestListSymptomsPaginatesAndKeepsTotal(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	// 三条症状，last_fired_at 递增：id 最小的最旧。
	insertSymptomRecord(t, db, 100, 12, biz.FaultFamilyUnreachable, alertmodel.StatusOpen, "P1", base)
	insertSymptomRecord(t, db, 101, 12, biz.FaultFamilyPerformance, alertmodel.StatusOpen, "P2", base.Add(time.Hour))
	insertSymptomRecord(t, db, 102, 12, biz.FaultFamilyServiceDown, alertmodel.StatusOpen, "P3", base.Add(2*time.Hour))

	rows, total := listSymptoms(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusOpen, Page: biz.Page{Page: 1, PageSize: 2},
	})
	if total != 3 {
		t.Fatalf("total = %d, want 3（total 是过滤后的总数，不是本页条数）", total)
	}
	if len(rows) != 2 {
		t.Fatalf("len = %d, want 2", len(rows))
	}
	// last_fired_at DESC：最新的 102 在最前。
	if rows[0].ID != 102 || rows[1].ID != 101 {
		t.Fatalf("第 1 页 = %d,%d, want 102,101（last_fired_at DESC）", rows[0].ID, rows[1].ID)
	}

	rows, total = listSymptoms(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusOpen, Page: biz.Page{Page: 2, PageSize: 2},
	})
	if total != 3 || len(rows) != 1 || rows[0].ID != 100 {
		t.Fatalf("第 2 页 = total %d / %+v, want 3 / [100]", total, rows)
	}

	// store 侧防御上限：PageSize 超过上限被夹到 100，不报错、不整页返回。
	rows, _ = listSymptoms(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusOpen, Page: biz.Page{Page: 1, PageSize: 5000},
	})
	if len(rows) != 3 {
		t.Fatalf("len = %d, want 3（上限夹紧后仍返回全部 3 条）", len(rows))
	}
}

// TestListSymptomsStatusIsTwoState 覆盖 ⑥：ack 属于 open，不属于 resolved。
func TestListSymptomsStatusIsTwoState(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	insertSymptomRecord(t, db, 100, 12, biz.FaultFamilyUnreachable, alertmodel.StatusAcknowledged, "P1", base)
	insertSymptomRecord(t, db, 101, 12, biz.FaultFamilyPerformance, alertmodel.StatusResolved, "P2", base.Add(time.Hour))

	rows, total := listSymptoms(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusOpen, Page: biz.Page{Page: 1, PageSize: 20},
	})
	if total != 1 || len(rows) != 1 || rows[0].ID != 100 {
		t.Fatalf("open = total %d / %+v, want 1 / [100]（ack 仍未恢复，必须算 open）", total, rows)
	}
	if rows[0].Status != alertmodel.StatusAcknowledged {
		t.Fatalf("status = %q, want ack（两态投影不回写原始 status）", rows[0].Status)
	}

	rows, total = listSymptoms(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusResolved, Page: biz.Page{Page: 1, PageSize: 20},
	})
	if total != 1 || len(rows) != 1 || rows[0].ID != 101 {
		t.Fatalf("resolved = total %d / %+v, want 1 / [101]", total, rows)
	}
}

// TestListSymptomsExcludesContradictoryFaChildRows 覆盖 ⑦（第二道隔离）：
// **scope_type='fa' 且 parent_id != NULL** 的矛盾行不得进列表、也不得计入 total。
//
// 这种行数据契约上不该存在（症状是父，parent_id 恒 NULL；证据行是
// scope_type='resource'），但一次写错的迁移/修复脚本就能造出来。后果不对称：
// 漏进来时前端下钻会把它显示成"一条症状"，人看不出它其实是证据行 —— 排查会先
// 怀疑聚合算法，两天后才发现是脏数据。所以这里同时钉住 items 和 total：
// 只挡 SELECT 不挡 COUNT 会得到"total 说 2 条、列表只有 1 条"的错位分页。
func TestListSymptomsExcludesContradictoryFaChildRows(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	// 正常症状：fa 12、open。
	insertSymptomRecord(t, db, 100, 12, biz.FaultFamilyUnreachable, alertmodel.StatusOpen, "P1", base)

	// 矛盾行：scope_type='fa'（自称症状）但 parent_id 指向 100（自称证据）。
	// 其余列与正常症状完全一样，确保"它被排除"只可能是因为 parent_id。
	symptomID := uint64(100)
	bad := &alertmodel.Incident{
		ID: 300, Rule: biz.SymptomRuleKey, RuleName: biz.SymptomRuleName,
		Scope: "mechops", ScopeType: biz.SymptomScopeTypeFA,
		Severity: "critical", Status: alertmodel.StatusOpen,
		Title:      "矛盾行（fa + parent_id）",
		DedupeKey:  "mechops:symptom:fa12:contradictory",
		LabelsJSON: `{"resource_id":"3101","mechops_level":"P1"}`,
		EventCount: 1, FirstFiredAt: base, LastFiredAt: base.Add(time.Hour),
		FaID: ptrU64(12), FaultFamily: biz.FaultFamilyUnreachable,
		ParentID: &symptomID,
	}
	if err := db.Create(bad).Error; err != nil {
		t.Fatalf("insert contradictory row: %v", err)
	}
	insertShadowScope(t, db, 300, 3101, "S01", "dom:1", "P1")

	rows, total := listSymptoms(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusOpen, Page: biz.Page{Page: 1, PageSize: 20},
	})
	if total != 1 {
		t.Fatalf("total = %d, want 1（矛盾行不得计入 total，否则分页会错位）", total)
	}
	if len(rows) != 1 || rows[0].ID != 100 {
		t.Fatalf("rows = %+v, want 只有 id=100（矛盾行不得出现在列表里）", rows)
	}
	for _, row := range rows {
		if row.ID == 300 {
			t.Fatal("矛盾行（scope_type='fa' 且 parent_id != NULL）被列成了一条症状")
		}
	}
}

// TestListSymptomsDomainFilterFailsClosed 确认非超级用户的空域集合看不见任何行
// （domFilter 用 [""] 表达 fail-closed）。
func TestListSymptomsDomainFilterFailsClosed(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	insertSymptomRecord(t, db, 100, 12, biz.FaultFamilyUnreachable, alertmodel.StatusOpen, "P1", base)

	rows, total := listSymptoms(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusOpen, Domains: []string{"dom:other"},
		Page: biz.Page{Page: 1, PageSize: 20},
	})
	if total != 0 || len(rows) != 0 {
		t.Fatalf("total/len = %d/%d, want 0/0（域外症状不可见）", total, len(rows))
	}
	rows, total = listSymptoms(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusOpen, Domains: []string{"dom:1"},
		Page: biz.Page{Page: 1, PageSize: 20},
	})
	if total != 1 || len(rows) != 1 {
		t.Fatalf("total/len = %d/%d, want 1/1（域内可见）", total, len(rows))
	}
}

// TestListSymptomsSiteCodeFilter 确认站点过滤走投影表（症状自身没有站点列）。
func TestListSymptomsSiteCodeFilter(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	insertSymptomRecord(t, db, 100, 12, biz.FaultFamilyUnreachable, alertmodel.StatusOpen, "P1", base)

	rows, total := listSymptoms(t, repo, biz.SymptomQuery{
		FaID: 12, SiteCode: "SITE-1", Status: biz.SymptomStatusOpen,
		Page: biz.Page{Page: 1, PageSize: 20},
	})
	if total != 1 || len(rows) != 1 {
		t.Fatalf("total/len = %d/%d, want 1/1", total, len(rows))
	}
	_, total = listSymptoms(t, repo, biz.SymptomQuery{
		FaID: 12, SiteCode: "SITE-9", Status: biz.SymptomStatusOpen,
		Page: biz.Page{Page: 1, PageSize: 20},
	})
	if total != 0 {
		t.Fatalf("total = %d, want 0（SITE-9 上没有症状）", total)
	}
}
