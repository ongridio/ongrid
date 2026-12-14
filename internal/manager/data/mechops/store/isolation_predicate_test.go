package store

// ---------------------------------------------------------------------------
// T-51 / D-4：多中心角色的两条复合谓词（R-11 的 golden SQL 断言）
//
// 这是本增量风险最高的一段代码：混合角色的 SQL 是
//   (dom IN (非F) OR (dom IN (F) AND <隔离谓词>))
// 把 OR 写成 AND、或把两个 dom 集合弄反，后果是"所有人裸奔"或"每个人只看得到
// 半页"—— 两种都很难靠 2 行 fixture 的行数断言发现。
//
// 所以这里不测行数，测**生成的谓词本身**：
//  1. golden：非 F / 纯 F / 混合 三种输入各钉一条子句快照，
//     前两种必须与 T-56 时代逐字节相同（回归面 = 0 的唯一证据）；
//  2. DryRun：让 GORM 真的把复合子句渲染成 SQL，证明 `IN ?` 在 OR 分支里
//     也会被正确展开（展开失败会退化成 `dom IN (?)` 的错误绑定）。
// ---------------------------------------------------------------------------

import (
	"strings"
	"testing"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

func clausesToString(clauses []whereClause) string {
	parts := make([]string, 0, len(clauses))
	for _, c := range clauses {
		parts = append(parts, c.SQL)
	}
	return strings.Join(parts, " AND ")
}

// TestOrderScopeClauseGoldenIsByteIdentical is the regression guarantee: the
// non-F and pure-F shapes are exactly what shipped before T-51.
func TestOrderScopeClauseGoldenIsByteIdentical(t *testing.T) {
	t.Parallel()
	page := biz.Page{Page: 1, PageSize: 20}

	cases := []struct {
		name     string
		sc       biz.Scope
		wantSQL  string
		wantArgs []any
	}{
		{
			// 非 F（S 中心全部）：只有 dom 一条，一个字都没变。
			name:    "no_field_doms_is_todays_shape",
			sc:      biz.Scope{UserID: 7, Role: biz.RoleSection, Domains: []string{"dom:1", "dom:2"}},
			wantSQL: "dom IN ?",
		},
		{
			// 纯 F（单值回落）：dom + assignee 两条，等于今天的 F 形态。
			name:    "pure_field_is_todays_shape",
			sc:      biz.Scope{UserID: 42, Role: biz.RoleField, Domains: []string{"dom:1"}},
			wantSQL: "dom IN ? AND assignee_id = ?",
		},
		{
			// 全部中心都是 F（MechopsRoles 明写）：仍走纯 F 形态。
			name: "all_centres_field_is_todays_shape",
			sc: biz.Scope{
				UserID: 42, Domains: []string{"dom:1", "dom:2"},
				MechopsRoles: map[string]string{"dom:1": biz.RoleField, "dom:2": biz.RoleField},
			},
			wantSQL: "dom IN ? AND assignee_id = ?",
		},
		{
			// 混合（A 中心 S + B 中心 F）：复合谓词，单条 WHERE。
			name: "mixed_roles_is_one_composite_clause",
			sc: biz.Scope{
				UserID: 42, Domains: []string{"dom:1", "dom:2"},
				MechopsRoles: map[string]string{"dom:1": biz.RoleSection, "dom:2": biz.RoleField},
			},
			wantSQL: "(dom IN ? OR (dom IN ? AND assignee_id = ?))",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := biz.OrderListQuery(tc.sc, page, biz.OrderListFilter{})
			got := clausesToString(orderScopeClauses(q))
			if got != tc.wantSQL {
				t.Fatalf("SQL = %q, want %q", got, tc.wantSQL)
			}
			if tc.name == "mixed_roles_is_one_composite_clause" {
				// 参数顺序即语义：先非 F 中心，再 F 中心，最后才是 user id。
				clauses := orderScopeClauses(q)
				want := []any{[]string{"dom:1"}, []string{"dom:2"}, uint64(42)}
				if len(clauses) != 1 {
					t.Fatalf("clauses = %d, want 1 (single statement)", len(clauses))
				}
				if len(clauses[0].Args) != len(want) {
					t.Fatalf("args = %v, want %v", clauses[0].Args, want)
				}
				for i := range want {
					if !argEqual(clauses[0].Args[i], want[i]) {
						t.Fatalf("arg[%d] = %v, want %v", i, clauses[0].Args[i], want[i])
					}
				}
			}
		})
	}
}

// TestResourceScopeClauseGoldenIsByteIdentical is the same guarantee for the
// device ledger.
func TestResourceScopeClauseGoldenIsByteIdentical(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		sc      biz.Scope
		wantSQL string
	}{
		{
			name:    "no_field_doms_is_todays_shape",
			sc:      biz.Scope{UserID: 7, Role: biz.RoleSection, Domains: []string{"dom:1"}},
			wantSQL: "dom IN ?",
		},
		{
			name:    "pure_field_is_todays_shape",
			sc:      biz.Scope{UserID: 42, Role: biz.RoleField, Domains: []string{"dom:1"}},
			wantSQL: "dom IN ? AND " + biz.FieldVisibleResourceIDsClause,
		},
		{
			name: "mixed_roles_is_one_composite_clause",
			sc: biz.Scope{
				UserID: 42, Domains: []string{"dom:1", "dom:2"},
				MechopsRoles: map[string]string{"dom:1": biz.RoleSection, "dom:2": biz.RoleField},
			},
			wantSQL: "(dom IN ? OR (dom IN ? AND " + biz.FieldVisibleResourceIDsClause + "))",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Domains is filled by the use case (domFilter); the field helper only
			// adds the visibility dimension, so the fixture has to carry both.
			q := biz.ResourceQueryForField(tc.sc, biz.ResourceQuery{
				Page: biz.Page{Page: 1, PageSize: 20}, Domains: tc.sc.Domains,
			})
			got := clausesToString(resourceScopeClauses(q))
			if got != tc.wantSQL {
				t.Fatalf("SQL = %q, want %q", got, tc.wantSQL)
			}
		})
	}
}

// TestResourceScopeIgnoresFieldDomsWithoutDomains guards design §十 9.3: with no
// dom predicate (superuser / AllDomains) the FieldDoms dimension must be
// dropped, otherwise the superuser would be restricted to the centres where he
// happens to be an F.
func TestResourceScopeIgnoresFieldDomsWithoutDomains(t *testing.T) {
	t.Parallel()
	q := biz.ResourceQuery{Page: biz.Page{Page: 1, PageSize: 20}, FieldDoms: []string{"dom:2"}, FieldUserID: "42"}
	clauses := resourceScopeClauses(q)
	if len(clauses) != 1 {
		t.Fatalf("clauses = %d, want only the visibility clause", len(clauses))
	}
	if clauses[0].SQL != biz.FieldVisibleResourceIDsClause {
		t.Fatalf("SQL = %q, want the bare visibility clause", clauses[0].SQL)
	}
}

// TestCompositeClauseRendersUnderGorm proves the clause survives GORM's builder:
// the `IN ?` placeholders inside the OR branches must expand to one placeholder
// per element, not to a single badly-bound value.
func TestCompositeClauseRendersUnderGorm(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)

	q := biz.OrderListQuery(biz.Scope{
		UserID: 42, Domains: []string{"dom:1", "dom:2"},
		MechopsRoles: map[string]string{"dom:1": biz.RoleSection, "dom:2": biz.RoleField},
	}, biz.Page{Page: 1, PageSize: 20}, biz.OrderListFilter{})

	sql := dryRunSQL(t, db, func(tx *gorm.DB) *gorm.DB {
		return applyOrderScope(tx.Model(&mechops.WorkOrder{}).Where("delete_marker = 0"), q)
	})
	// The two `IN ?` slices and the scalar must survive as three placeholders
	// inside ONE clause: two dom lists + one user id.
	if !strings.Contains(sql, "(dom IN (?) OR (dom IN (?) AND assignee_id = ?))") {
		t.Fatalf("rendered SQL lost the composite shape: %s", sql)
	}
	if !strings.Contains(sql, " OR ") {
		t.Fatalf("rendered SQL has no OR branch: %s", sql)
	}

	// The pure-F shape still renders as two ANDed predicates (today's SQL).
	q = biz.OrderListQuery(biz.Scope{UserID: 42, Role: biz.RoleField, Domains: []string{"dom:1"}},
		biz.Page{Page: 1, PageSize: 20}, biz.OrderListFilter{})
	sql = dryRunSQL(t, db, func(tx *gorm.DB) *gorm.DB {
		return applyOrderScope(tx.Model(&mechops.WorkOrder{}).Where("delete_marker = 0"), q)
	})
	if strings.Contains(sql, " OR ") {
		t.Fatalf("pure-F SQL must not have an OR branch: %s", sql)
	}
	if !strings.Contains(sql, "dom IN (?)") || !strings.Contains(sql, "assignee_id = ?") {
		t.Fatalf("pure-F SQL lost a predicate: %s", sql)
	}
}

// TestMixedRoleOrderListIsCorrectOnRealData is R-11 ②: a real cross-centre
// fixture where the caller is S in centre A and F in centre B. He must see every
// order of A, and only his own in B — in one statement, with a correct total.
func TestMixedRoleOrderListIsCorrectOnRealData(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := t.Context()
	_ = ctx

	// seedOrderFor always writes dom-a; re-home the rows we need in centre B.
	mineA := seedOrderFor(t, repo, "WO-A-1", 42, 1)
	otherA := seedOrderFor(t, repo, "WO-A-2", 43, 2)
	mineB := seedOrderFor(t, repo, "WO-B-1", 42, 3)
	otherB := seedOrderFor(t, repo, "WO-B-2", 43, 4)
	for id, dom := range map[uint64]string{
		mineA.ID: "dom-a", otherA.ID: "dom-a", mineB.ID: "dom-b", otherB.ID: "dom-b",
	} {
		if err := db.Exec(`UPDATE mechops_work_orders SET dom = ? WHERE id = ?`, dom, id).Error; err != nil {
			t.Fatalf("re-home order %d: %v", id, err)
		}
	}

	sc := biz.Scope{
		UserID: 42, Domains: []string{"dom-a", "dom-b"},
		MechopsRoles: map[string]string{"dom-a": biz.RoleSection, "dom-b": biz.RoleField},
	}
	rows, total, err := repo.ListOrders(t.Context(), biz.OrderListQuery(sc,
		biz.Page{Page: 1, PageSize: 50}, biz.OrderListFilter{}))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	got := map[string]bool{}
	for _, r := range rows {
		got[r.OrderNo] = true
	}
	if total != 3 || len(rows) != 3 {
		t.Fatalf("mixed-role list = %d/%d, want 3/3（A 中心 2 张 + B 中心我名下 1 张）", len(rows), total)
	}
	if !got["WO-A-1"] || !got["WO-A-2"] || !got["WO-B-1"] {
		t.Fatalf("mixed-role set = %v, want A 中心两张 + B 中心自己那张", got)
	}
	if got["WO-B-2"] {
		t.Fatal("看到了 B 中心别人的单：F 中心的行级隔离失效")
	}

	// 反向：把他在 A 中心也降成 F，就只能看到自己的两张。
	sc.MechopsRoles = map[string]string{"dom-a": biz.RoleField, "dom-b": biz.RoleField}
	rows, total, err = repo.ListOrders(t.Context(), biz.OrderListQuery(sc,
		biz.Page{Page: 1, PageSize: 50}, biz.OrderListFilter{}))
	if err != nil {
		t.Fatalf("list all-field: %v", err)
	}
	if total != 2 {
		t.Fatalf("all-F list total = %d, want 2（只剩自己名下）", total)
	}
}

func dryRunSQL(t *testing.T, db *gorm.DB, build func(tx *gorm.DB) *gorm.DB) string {
	t.Helper()
	var out []mechops.WorkOrder
	tx := build(db.Session(&gorm.Session{DryRun: true})).Find(&out)
	if tx.Error != nil {
		t.Fatalf("dry run: %v", tx.Error)
	}
	return tx.Statement.SQL.String()
}

func argEqual(got, want any) bool {
	switch w := want.(type) {
	case []string:
		g, ok := got.([]string)
		if !ok || len(g) != len(w) {
			return false
		}
		for i := range w {
			if g[i] != w[i] {
				return false
			}
		}
		return true
	default:
		return got == want
	}
}
