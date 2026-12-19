package store

// T-23 独立验证（QA 自建，不采信工程师自证）。
//
// 这份文件对 `ListSymptoms`（GET /symptoms 的读取面）做**对抗性**验证，
// 覆盖工程师在三条口径里最容易写错、而且错了也不会报错的地方：
//
//	① evidence_count 必须是**常数条 SQL**（COUNT + SELECT + 1 条 GROUP BY = 3），
//	   不是 N+1 —— 用 gorm 的 Logger.Trace 真数一遍语句数，20 行和 5 行都数。
//	② status 是**两态投影**：open = status <> 'resolved'，**必须**包含 ack。
//	   这条是整个任务里最容易被写成 `status = 'open'` 的地方 —— 一旦等值，
//	   "我已确认但还没好"的症状会从下钻里消失（还用一条 mutan 用例钉死它）。
//	③ 空结果 = ([], 0, nil)：200 + items:[] + total:0，不是 nil 切片、不是错误。
//	④ 证据行（parent_id != NULL）不得混进症状列表。
//	⑤ 域过滤 fail-closed：不属于自己 dom 的 FA 症状不返回（store 直接给 Domains）。
//
// 断言全部走真 SQLite + 真 store（newLedgerDB），不用 fake —— fake 证明不了
// "SQL 到底发了几条"。

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
)

// ---------------------------------------------------------------------------
// 查数器：把 gorm 真正发给数据库的每一条语句记下来。
//
// 为什么数 Logger.Trace 而不是拦 database/sql：Repo 通过 gorm 走 (db.WithContext)，
// Logger 会随 Config 拷贝进每个 Session，Trace 对每条 Query/Exec 恰好触发一次 ——
// 这是最贴近"实际 round-trip"的计数点，且无需改生产代码、无需 cgo 驱动钩子。
// ---------------------------------------------------------------------------

type verifyCountingLogger struct {
	logger.Interface
	mu    sync.Mutex
	stmts []string
}

func (l *verifyCountingLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	l.mu.Lock()
	l.stmts = append(l.stmts, sql)
	l.mu.Unlock()
}

func (l *verifyCountingLogger) reset() {
	l.mu.Lock()
	l.stmts = nil
	l.mu.Unlock()
}

// selectStmts 返回记到的 SELECT 语句（本方法只读，不应有 INSERT/UPDATE）。
func (l *verifyCountingLogger) selectStmts() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.stmts))
	for _, s := range l.stmts {
		if strings.HasPrefix(strings.TrimSpace(strings.ToUpper(s)), "SELECT") {
			out = append(out, s)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// 造数（本文件独立的一套，避免依赖既有测试 helper 的隐含约定）
// ---------------------------------------------------------------------------

// vsInsertSymptom 建一行症状（scope_type='fa'，parent_id=nil）+ 对应投影行。
func vsInsertSymptom(t *testing.T, db *gorm.DB, id, faID uint64, status, level, dom string, lastFired time.Time) {
	t.Helper()
	row := &alertmodel.Incident{
		ID: id, Rule: biz.SymptomRuleKey, RuleName: biz.SymptomRuleName,
		Scope: "mechops", ScopeType: biz.SymptomScopeTypeFA,
		Severity: "critical", Status: status,
		Title:      fmt.Sprintf("功能体症状 · fa%d", faID),
		DedupeKey:  fmt.Sprintf("mechops:symptom:verify:fa%d:%d", faID, id),
		LabelsJSON: `{"resource_id":"3101"}`,
		EventCount: 1, FirstFiredAt: lastFired.Add(-time.Minute), LastFiredAt: lastFired,
		FaID: ptrU64(faID), FaultFamily: biz.FaultFamilyUnreachable, ParentID: nil,
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("insert symptom %d: %v", id, err)
	}
	insertShadowScope(t, db, id, 3101, "S01", dom, level)
}

// vsInsertEvidence 建一条指向上面的症状的证据行。scopeType 一般传 "resource"
// （设备级证据），"fa" 只用于探测"病态形状会不会泄漏"。
func vsInsertEvidence(t *testing.T, db *gorm.DB, id, parentID, faID uint64, scopeType string, at time.Time) {
	t.Helper()
	row := &alertmodel.Incident{
		ID: id, Rule: "mechops_server_unreachable", RuleName: "服务器不可达",
		Scope: "mechops", ScopeType: scopeType,
		Severity: "critical", Status: alertmodel.StatusOpen, Title: "服务器不可达",
		DedupeKey:  fmt.Sprintf("mechops:evidence:verify:%d", id),
		LabelsJSON: `{"resource_id":"3101"}`,
		EventCount: 1, FirstFiredAt: at, LastFiredAt: at,
		FaID: ptrU64(faID), FaultFamily: biz.FaultFamilyUnreachable, ParentID: ptrU64(parentID),
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("insert evidence %d: %v", id, err)
	}
}

func vsList(t *testing.T, repo *Repo, q biz.SymptomQuery) ([]biz.SymptomListRow, int64) {
	t.Helper()
	rows, total, err := repo.ListSymptoms(context.Background(), q)
	if err != nil {
		t.Fatalf("ListSymptoms: %v", err)
	}
	if rows == nil {
		t.Fatalf("rows 是 nil，必须返回空切片（前端拿 null 会崩）")
	}
	return rows, total
}

func vsIDs(rows []biz.SymptomListRow) []uint64 {
	out := make([]uint64, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

func vsHasID(rows []biz.SymptomListRow, id uint64) bool {
	for _, r := range rows {
		if r.ID == id {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// ① evidence_count：语句数是常数，不是 N+1
// ---------------------------------------------------------------------------

// TestVerifySymptomEvidenceCountIsConstantQueries 是本次最关键的一条证伪。
//
// 工程师声称"一条 GROUP BY 批量补 evidence_count"。本用例数**真实 SQL 条数**：
//   - 20 条症状（各带证据）→ 选中 20 行，期望 3 条 SELECT（COUNT / 列表 / 证据聚合）
//   - 5 条症状 → 仍是 3 条 SELECT（不能随行数增长）
//
// 如果是 N+1，20 行会变成 ~21 条（列表 1 + 每条一次 COUNT），本用例必红。
func TestVerifySymptomEvidenceCountIsConstantQueries(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	// 同一个 DB 里造两批（不同 FA、不同 id 段），避免"两次 newLedgerDB 同名共享库"
	// 的坑（newIsolatedDB 以 t.Name() 命名 in-memory 库）。
	db := newLedgerDB(t)
	repo := New(db)
	cl := &verifyCountingLogger{Interface: logger.Default.LogMode(logger.Silent)}

	// seedBatch 造 n 条症状（归属 faID，id 从 idBase 起），每条挂 2 条证据。
	seedBatch := func(faID, idBase uint64, n int) {
		for i := 0; i < n; i++ {
			sid := idBase + uint64(i)
			vsInsertSymptom(t, db, sid, faID, alertmodel.StatusOpen, "P2", "dom:1",
				base.Add(time.Duration(i)*time.Second))
			vsInsertEvidence(t, db, sid*10+1, sid, faID, "resource", base)
			vsInsertEvidence(t, db, sid*10+2, sid, faID, "resource", base)
		}
	}

	// measure 只数 ListSymptoms 自己发出的语句。
	measure := func(faID uint64, n int) int {
		cl.reset()
		db.Logger = cl
		out, total := vsList(t, repo, biz.SymptomQuery{
			FaID: faID, Status: biz.SymptomStatusOpen, Page: biz.Page{Page: 1, PageSize: 100},
		})
		if int(total) != n || len(out) != n {
			t.Fatalf("fa=%d: total/len = %d/%d, want %d/%d（先把行数搞对）", faID, total, len(out), n, n)
		}
		for _, r := range out {
			if r.EvidenceCount != 2 {
				t.Fatalf("fa=%d: 症状 %d evidence_count = %d, want 2（聚合必须真的执行）", faID, r.ID, r.EvidenceCount)
			}
		}
		return len(cl.selectStmts())
	}

	seedBatch(12, 1000, 20)
	s20 := measure(12, 20)
	seedBatch(13, 2000, 5)
	s5 := measure(13, 5)

	// 期望恰好 3 条：COUNT(*) + 列表 SELECT + 证据 GROUP BY。
	if s20 != 3 {
		t.Fatalf("20 条症状发了 %d 条 SELECT，want 3（COUNT + SELECT + 1 条 GROUP BY）。"+
			"若是 ~21 条，说明 evidence_count 退化成了 N+1", s20)
	}
	if s5 != 3 {
		t.Fatalf("5 条症状发了 %d 条 SELECT，want 3（语句数必须与行数无关）", s5)
	}
	if s20 >= 20 {
		t.Fatalf("20 行发了 %d 条 SQL：这就是 N+1", s20)
	}

	// 空结果短路：total==0 时应在 COUNT 后直接返回，只发 1 条 SELECT。
	// 判断：这是**合理早退**（没有行就没有可聚合的证据），不是漏清理。
	cl.reset()
	db.Logger = cl
	empty, etotal := vsList(t, repo, biz.SymptomQuery{
		FaID: 9999, Status: biz.SymptomStatusOpen, Page: biz.Page{Page: 1, PageSize: 20},
	})
	if etotal != 0 || len(empty) != 0 {
		t.Fatalf("空结果 → total/len = %d/%d, want 0/0", etotal, len(empty))
	}
	if got := len(cl.selectStmts()); got != 1 {
		t.Fatalf("空结果发了 %d 条 SELECT，want 1（COUNT 后直接 return，不扫页不聚合）", got)
	}
}

// ---------------------------------------------------------------------------
// ② status 语义：open 必须含 ack（两态投影，不是字面量等值）
// ---------------------------------------------------------------------------

// TestVerifySymptomStatusOpenIncludesAcknowledged 是本任务最容易被写成
// `status = 'open'` 的地方。造 open / ack / resolved 三条，然后：
//   - store 直接传 Status=open  → 必须含 open + ack，不含 resolved
//   - store 直接传 Status=resolved → 只含 resolved
//
// 一旦实现把 open 写成字面量等值（`status = 'open'`），第 1 段就会丢掉 ack → 红。
func TestVerifySymptomStatusOpenIncludesAcknowledged(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	vsInsertSymptom(t, db, 100, 12, alertmodel.StatusOpen, "P1", "dom:1", base)
	vsInsertSymptom(t, db, 101, 12, alertmodel.StatusAcknowledged, "P2", "dom:1", base.Add(time.Minute))
	vsInsertSymptom(t, db, 102, 12, alertmodel.StatusResolved, "P3", "dom:1", base.Add(2*time.Minute))

	open, total := vsList(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusOpen, Page: biz.Page{Page: 1, PageSize: 20},
	})
	if total != 2 || len(open) != 2 {
		t.Fatalf("status=open → total/len = %d/%d, want 2/2（open + acknowledged）。"+
			"实际 ids=%v。若只有 1 条，说明 open 被写成了 status='open' 的等值过滤",
			total, len(open), vsIDs(open))
	}
	if !vsHasID(open, 100) || !vsHasID(open, 101) {
		t.Fatalf("status=open 返回 ids=%v，缺 acknowledged（101）或 open（100）", vsIDs(open))
	}
	if vsHasID(open, 102) {
		t.Fatalf("status=open 里出现了已恢复的症状（102）：ids=%v", vsIDs(open))
	}

	resolved, total := vsList(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusResolved, Page: biz.Page{Page: 1, PageSize: 20},
	})
	if total != 1 || len(resolved) != 1 || resolved[0].ID != 102 {
		t.Fatalf("status=resolved → total/len=%d/%d ids=%v, want 1/1 [102]", total, len(resolved), vsIDs(resolved))
	}
}

// TestVerifySymptomStatusDefaultIsOpen 覆盖"不传 status"的语义：走 biz 层，
// 空串应被规范化成 open，于是返回 open + ack（不是只返回 open，也不是全返回）。
func TestVerifySymptomStatusDefaultIsOpen(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.Local)
	vsInsertSymptom(t, db, 110, 21, alertmodel.StatusOpen, "P1", "dom:1", base)
	vsInsertSymptom(t, db, 111, 21, alertmodel.StatusAcknowledged, "P2", "dom:1", base.Add(time.Minute))
	vsInsertSymptom(t, db, 112, 21, alertmodel.StatusResolved, "P3", "dom:1", base.Add(2*time.Minute))

	svc := biz.New(biz.Options{Symptoms: repo})
	items, total, err := svc.ListSymptoms(context.Background(), biz.Scope{IsSuperuser: true},
		biz.SymptomQuery{FaID: 21}) // Status 留空 = 不传
	if err != nil {
		t.Fatalf("ListSymptoms: %v", err)
	}
	if total != 2 || len(items) != 2 {
		t.Fatalf("不传 status → total/len = %d/%d, want 2/2（默认 open，含 ack）。实际返回：%+v",
			total, len(items), items)
	}
	for _, it := range items {
		if it.ID == 112 {
			t.Fatalf("不传 status 时返回了已恢复的症状 112")
		}
	}
}

// ---------------------------------------------------------------------------
// ③ fa_id 过滤 + 空结果形状
// ---------------------------------------------------------------------------

// TestVerifySymptomFaIDFilterAndEmptyShape 段 1：按 fa_id 只回该 FA 的；
// 段 2：空结果必须是 ([],0,nil)（非 nil 切片）。
func TestVerifySymptomFaIDFilterAndEmptyShape(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	vsInsertSymptom(t, db, 200, 12, alertmodel.StatusOpen, "P1", "dom:1", base)
	vsInsertSymptom(t, db, 201, 13, alertmodel.StatusOpen, "P2", "dom:1", base.Add(time.Minute))

	rows, total := vsList(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusOpen, Page: biz.Page{Page: 1, PageSize: 20},
	})
	if total != 1 || len(rows) != 1 || rows[0].ID != 200 || rows[0].FaID != 12 {
		t.Fatalf("fa_id=12 → total=%d rows=%+v, want 只有 200（fa 12）", total, vsIDs(rows))
	}

	empty, etotal := vsList(t, repo, biz.SymptomQuery{
		FaID: 999, Status: biz.SymptomStatusOpen, Page: biz.Page{Page: 1, PageSize: 20},
	})
	if etotal != 0 || len(empty) != 0 {
		t.Fatalf("空结果 → total/len = %d/%d, want 0/0", etotal, len(empty))
	}
	if empty == nil {
		t.Fatal("空结果返回了 nil 切片，必须是 []（前端拿 null 会崩）")
	}
}

// ---------------------------------------------------------------------------
// ④ 证据行不得混进症状列表
// ---------------------------------------------------------------------------

// TestVerifySymptomListExcludesEvidenceParentRows 造一条症状 + 两条指回它的
// 证据行（scope_type='resource'，parent_id 非 NULL）。证据行不得出现。
func TestVerifySymptomListExcludesEvidenceParentRows(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	vsInsertSymptom(t, db, 300, 12, alertmodel.StatusOpen, "P1", "dom:1", base)
	vsInsertEvidence(t, db, 3001, 300, 12, "resource", base)
	vsInsertEvidence(t, db, 3002, 300, 12, "resource", base.Add(time.Second))

	rows, total := vsList(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusOpen, Page: biz.Page{Page: 1, PageSize: 20},
	})
	if total != 1 || len(rows) != 1 || rows[0].ID != 300 {
		t.Fatalf("total=%d rows=%v, want 只有症状 300；证据行（parent_id 非 NULL）不得进列表",
			total, vsIDs(rows))
	}
	if vsHasID(rows, 3001) || vsHasID(rows, 3002) {
		t.Fatalf("证据行混进了症状列表：%v", vsIDs(rows))
	}
}

// TestVerifySymptomListExcludesFaScopeEvidence 是 ④ 的**病态形状**回归守卫。
//
// 真实数据里证据行恒为 scope_type<>'fa'（见 ports 的 `COALESCE(scope_type,'')<>'fa'`
// 谓词），"scope_type='fa' 且 parent_id 非 NULL"是违反契约的合成行。但实现现在
// 在 filter() 里加了 `parent_id IS NULL`（第二道隔离，COUNT 与 SELECT 共用），
// 所以哪怕是这种矛盾行也必须被挡在症状列表外 —— 本用例把这条兜底钉死，防止
// 未来有人删掉那行 parent_id 谓词。
func TestVerifySymptomListExcludesFaScopeEvidence(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	vsInsertSymptom(t, db, 400, 12, alertmodel.StatusOpen, "P1", "dom:1", base)
	// 矛盾行：自报 scope_type='fa'，但 parent_id 指向 400（本质是证据）。
	vsInsertEvidence(t, db, 4001, 400, 12, biz.SymptomScopeTypeFA, base)

	rows, total := vsList(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusOpen, Page: biz.Page{Page: 1, PageSize: 20},
	})
	if total != 1 || len(rows) != 1 || rows[0].ID != 400 {
		t.Fatalf("total=%d ids=%v, want 只有真症状 400；parent_id 非 NULL 的行"+
			"（即使自报 scope_type='fa'）必须被 parent_id IS NULL 兜底挡下", total, vsIDs(rows))
	}
}

// ---------------------------------------------------------------------------
// ⑤ 域过滤 fail-closed（边界）
// ---------------------------------------------------------------------------

// TestVerifySymptomDomainFailClosed 覆盖三条：
//   - FA 在 dom:1，查询 Domains=["dom:2"] → 0（跨域不可见）
//   - 查询 Domains=["dom:1"] → 1（域内可见）
//   - biz 层非超级用户 + 空域 → 传下 [""]，store 一条都不返回（fail-closed）
func TestVerifySymptomDomainFailClosed(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	vsInsertSymptom(t, db, 500, 12, alertmodel.StatusOpen, "P1", "dom:1", base)

	other, ototal := vsList(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusOpen, Domains: []string{"dom:2"},
		Page: biz.Page{Page: 1, PageSize: 20},
	})
	if ototal != 0 || len(other) != 0 {
		t.Fatalf("域外查询 → total/len = %d/%d, want 0/0（fail-closed）", ototal, len(other))
	}

	own, ownTotal := vsList(t, repo, biz.SymptomQuery{
		FaID: 12, Status: biz.SymptomStatusOpen, Domains: []string{"dom:1"},
		Page: biz.Page{Page: 1, PageSize: 20},
	})
	if ownTotal != 1 || len(own) != 1 {
		t.Fatalf("域内查询 → total/len = %d/%d, want 1/1", ownTotal, len(own))
	}

	// biz 层：非超级用户、无域 → [""]，什么都不返回。
	svc := biz.New(biz.Options{Symptoms: repo})
	items, btotal, err := svc.ListSymptoms(context.Background(),
		biz.Scope{UserID: 7, Role: "operator"}, biz.SymptomQuery{FaID: 12})
	if err != nil {
		t.Fatalf("biz ListSymptoms: %v", err)
	}
	if btotal != 0 || len(items) != 0 {
		t.Fatalf("biz 空域 fail-closed → total/len = %d/%d, want 0/0", btotal, len(items))
	}
}
