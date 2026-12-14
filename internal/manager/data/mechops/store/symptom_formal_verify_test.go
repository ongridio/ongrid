package store

// QA 独立验证（严过关）：T-18 正式版 —— **症状真的落库**，不是影子。
//
// 与工程师的 symptom_formal_e2e_test.go 刻意不共用任何夹具与断言路径，理由：
// 同一个人写的夹具与断言会一起错（"缝从来没被同时穿过"）。本文件的差异：
//
//	① 证据行用 **raw insert**（insertShadowIncident）造，不走 UpsertIncidents ——
//	   夹具与生产的写入路径解耦，断言的是"给定库里这几行，聚合会怎样"；
//	② 关键断言全部走 **raw SQL**（SELECT COUNT(*) / PRAGMA），不经过任何 gorm
//	   结构体投影；
//	③ 时间基准全部 UTC、桶起点算在手边（不依赖 time.Now() 的落点）。
//
// 覆盖（对应 team-lead 点名要独立证伪的五件事）：
//
//	1 真落库：6 条同 (fa_id, fault_family) 证据 → alert_incidents 里**真有 1 行**
//	  scope_type='fa'，且 6 条证据的 parent_id 都指向它
//	2 持续一小时的故障仍然只有 1 行（dedupe_key 不含时间桶 —— 变异验证的靶子）
//	3 P1 立即建行（窗未关）+ 症状不进升级扫描
//	4 状态收敛三 pass：全恢复→resolved / 部分恢复→仍 open / 人工 resolve 后新
//	  证据→重开 / 人工 resolve 后旧证据仍开→**不**重开
//	5 结构：parent_id 列与 idx_alert_incidents_parent_id 真的在库里；既有
//	  symptom_schema_verify_test.go 的"列白名单"是假测试（它拦不住 parent_id）
//	边界：并发建症状只有 1 行；症状 key 与设备 key 不相交；DedupeKey 现值未变

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	mechopsmodel "github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// vfBase 返回一个**已经关闭**的 10 分钟窗的起点（UTC）。
//
// 往回退两窗（20 分钟）而不是固定日期：`SymptomReady` 要求
// `now >= bucket+600s`，用当前时钟倒退两窗能同时保证"窗已关"与"时间在
// 真实时钟的过去"（否则 resolved_at 用 time.Now() 写、证据在"未来"，
// reopen 判据会变成一条永远成立的假用例）。
func vfBase() time.Time {
	return time.Unix(time.Now().Unix()/600*600-1200, 0).UTC()
}

// vfService 造一个"只在 Pass A 打开"的真 biz.Service（Symptoms 端口接真 repo）。
func vfService(repo *Repo) *biz.Service {
	return biz.New(biz.Options{
		Config:   biz.Config{SymptomWrite: true},
		Symptoms: repo,
	})
}

// vfFixture 是"同 FA 同族 N 条未绑定证据 + 投影行"的库。
type vfFixture struct {
	db     *gorm.DB
	repo   *Repo
	svc    *biz.Service
	ctx    context.Context
	bucket time.Time // 组内最早证据所在的桶起点
	faID   uint64
	family string
	ids    []uint64
}

// vfNewFixture 造 n 条证据，first_fired_at = bucket + i 秒（i 从 1 开始）。
func vfNewFixture(t *testing.T, n int, level string) *vfFixture {
	t.Helper()
	db := newLedgerDB(t)
	repo := New(db)
	f := &vfFixture{
		db: db, repo: repo, svc: vfService(repo), ctx: context.Background(),
		bucket: vfBase(), faID: 12, family: biz.FaultFamilyUnreachable,
	}
	for i := uint64(1); i <= uint64(n); i++ {
		f.ids = append(f.ids, f.addEvidence(t, i, f.bucket.Add(time.Duration(i)*time.Second), level))
	}
	return f
}

// addEvidence 往库里加一条设备级证据（raw insert + 投影行），返回 incident id。
//
// 用自增 id 之外的显式 id 会让"哪条先坏"依赖 id；这里统一用
// 1000+n 的位段，让 id 与时间顺序一致（SymptomPickAnchor 的 tie-break 依赖它）。
func (f *vfFixture) addEvidence(t *testing.T, seq uint64, firedAt time.Time, level string) uint64 {
	t.Helper()
	id := uint64(1000) + seq
	insertShadowIncident(t, f.db, id, "mechops_server_unreachable", ptrU64(f.faID),
		f.family, firedAt)
	insertShadowScope(t, f.db, id, 3100+seq, "S01", "dom:1", level)
	return id
}

// symptomKeys 返回库里 scope_type='fa' 的全部 dedupe_key（按 id 升序）。
func (f *vfFixture) symptomKeys(t *testing.T) []string {
	t.Helper()
	var keys []string
	if err := f.db.Table("alert_incidents").
		Where("scope_type = ?", biz.SymptomScopeTypeFA).
		Order("id ASC").Pluck("dedupe_key", &keys).Error; err != nil {
		t.Fatalf("pluck symptom keys: %v", err)
	}
	return keys
}

// onlySymptomID 断言库里**恰好一行**症状，并返回它的 id。
//
// 这是"真落库"与"报表说有 1 组"的分界线：报表数字可以来自任何一层的内存
// 计算，只有这一行 COUNT(*) 能证明库里有一行。
func (f *vfFixture) onlySymptomID(t *testing.T) uint64 {
	t.Helper()
	var ids []uint64
	if err := f.db.Table("alert_incidents").
		Where("scope_type = ?", biz.SymptomScopeTypeFA).
		Order("id ASC").Pluck("id", &ids).Error; err != nil {
		t.Fatalf("pluck symptom ids: %v", err)
	}
	if len(ids) != 1 {
		t.Fatalf("库里 scope_type='fa' 的行 = %d 条, want 1（症状必须真的落库且只有一行）", len(ids))
	}
	return ids[0]
}

// boundCount 数有多少条证据的 parent_id 指向该症状（raw SQL）。
func (f *vfFixture) boundCount(t *testing.T, symptomID uint64) int64 {
	t.Helper()
	var n int64
	if err := f.db.Raw(`SELECT COUNT(*) FROM alert_incidents WHERE parent_id = ?`, symptomID).
		Scan(&n).Error; err != nil {
		t.Fatalf("count bound evidence: %v", err)
	}
	return n
}

// readSymptomRaw 用 raw SQL 读症状行，断言的是列里真实的值。
func (f *vfFixture) readSymptomRaw(t *testing.T, id uint64) *alertmodel.Incident {
	t.Helper()
	var row alertmodel.Incident
	res := f.db.Raw(`SELECT id, scope, scope_type, rule, rule_name, status, severity,
		dedupe_key, labels_json, fa_id, fault_family, event_count,
		parent_id, first_fired_at, last_fired_at, resolved_at
		FROM alert_incidents WHERE id = ?`, id).Scan(&row)
	if res.Error != nil {
		t.Fatalf("read symptom %d: %v", id, res.Error)
	}
	if res.RowsAffected == 0 {
		t.Fatalf("症状行 %d 不在库里", id)
	}
	return &row
}

// ---------------------------------------------------------------------------
// 1. 症状真的落库（不是影子）
// ---------------------------------------------------------------------------

// TestVerifyFormalSymptomReallyPersisted 是"五件事"的第 1 条。
//
// **注意断言的是什么**：不是 AggregateResult.Groups == 1（那只是本拍算出来的
// 组数，任何 fake 都能给），而是
//   - `SELECT COUNT(*) FROM alert_incidents WHERE scope_type='fa'` == 1
//   - 这一行的 scope/rule/status/fa_id/fault_family/parent_id 逐个对
//   - `SELECT COUNT(*) ... WHERE parent_id = <该行>` == 6
func TestVerifyFormalSymptomReallyPersisted(t *testing.T) {
	t.Parallel()
	f := vfNewFixture(t, 6, "P3")
	// 窗已关（SymptomReady 的非 P1 分支）
	res, err := f.svc.AggregateSymptomsOnce(f.ctx, f.bucket.Add(601*time.Second))
	if err != nil {
		t.Fatalf("AggregateSymptomsOnce: %v", err)
	}
	if res.Groups != 1 || res.Created != 1 || res.Bound != 6 {
		t.Fatalf("result = groups %d / created %d / bound %d, want 1/1/6",
			res.Groups, res.Created, res.Bound)
	}

	symptomID := f.onlySymptomID(t)
	row := f.readSymptomRaw(t, symptomID)
	if row.Scope != "mechops" {
		t.Fatalf("scope = %q, want mechops（否则报表看不见它）", row.Scope)
	}
	if row.ScopeType != biz.SymptomScopeTypeFA {
		t.Fatalf("scope_type = %q, want %q", row.ScopeType, biz.SymptomScopeTypeFA)
	}
	if row.Rule != biz.SymptomRuleKey {
		t.Fatalf("rule = %q, want %q", row.Rule, biz.SymptomRuleKey)
	}
	if row.RuleName == "" {
		t.Fatal("rule_name 是空串：/alerts 列表会多一列空白")
	}
	if row.Status != alertmodel.StatusOpen {
		t.Fatalf("status = %q, want open（一批未恢复的证据只能建 open 的症状）", row.Status)
	}
	if row.ParentID != nil {
		t.Fatalf("症状行自己的 parent_id = %v, want NULL（症状是父，不是证据）", *row.ParentID)
	}
	if row.FaID == nil || *row.FaID != f.faID {
		t.Fatalf("fa_id = %v, want %d", row.FaID, f.faID)
	}
	if row.FaultFamily != f.family {
		t.Fatalf("fault_family = %q, want %q", row.FaultFamily, f.family)
	}
	if want := biz.SymptomDedupeKey(f.faID, f.family); row.DedupeKey != want {
		t.Fatalf("dedupe_key = %q, want %q", row.DedupeKey, want)
	}
	// 证据侧：6 条，且一条不多一条不少。
	if got := f.boundCount(t, symptomID); got != 6 {
		t.Fatalf("parent_id 指向症状的证据 = %d 条, want 6", got)
	}
	// 下钻入口（设计 T04 ⑥ / T-23 的现成接口）：/alerts?parent_id=<症状> 必须
	// 正好返回这 6 条证据行。
	drill, total, err := f.repo.ListIncidents(f.ctx,
		biz.IncidentQuery{Page: biz.Page{PageSize: 100}, ParentID: symptomID})
	if err != nil {
		t.Fatalf("ListIncidents(parent_id): %v", err)
	}
	if total != 6 || len(drill) != 6 {
		t.Fatalf("下钻 = %d 行 (total %d), want 6", len(drill), total)
	}
	// 默认行集合（不带 parent_id）：此刻只有 6 条证据 —— 症状行还没被投影，
	// 而 ListIncidents 是 INNER JOIN mechops_alert_scope（fail-closed，既有设计）。
	noFilter, noFilterTotal, err := f.repo.ListIncidents(f.ctx,
		biz.IncidentQuery{Page: biz.Page{PageSize: 100}})
	if err != nil {
		t.Fatalf("ListIncidents(no filter): %v", err)
	}
	if noFilterTotal != 6 || len(noFilter) != 6 {
		t.Fatalf("未投影时无过滤列表 = %d 行 (total %d), want 6（症状尚未投影 → 不可见）",
			len(noFilter), noFilterTotal)
	}
	// 补上投影行（生产上由 projection loop 每 2s 做一次）→ 症状必须出现在列表里，
	// 且下钻仍然只有 6 条（症状是父，不是自己的证据）。
	insertShadowScope(t, f.db, symptomID, 3101, "S01", "dom:1", "P1")
	listed, listedTotal, err := f.repo.ListIncidents(f.ctx,
		biz.IncidentQuery{Page: biz.Page{PageSize: 100}})
	if err != nil {
		t.Fatalf("ListIncidents(after projection): %v", err)
	}
	if listedTotal != 7 || len(listed) != 7 {
		t.Fatalf("投影后无过滤列表 = %d 行 (total %d), want 7（6 证据 + 1 症状；"+
			"默认隐藏证据行会让子告警在 UI 里彻底不可达）", len(listed), listedTotal)
	}
	drill2, _, err := f.repo.ListIncidents(f.ctx,
		biz.IncidentQuery{Page: biz.Page{PageSize: 100}, ParentID: symptomID})
	if err != nil {
		t.Fatalf("ListIncidents(parent_id) after projection: %v", err)
	}
	if len(drill2) != 6 {
		t.Fatalf("投影后下钻 = %d 行, want 6（症状的 parent_id 是 NULL，不该把自己算成证据）",
			len(drill2))
	}
	// 证据行自己不能变成症状（scope_type 仍应是 resource）。
	var promoted int64
	if err := f.db.Raw(`SELECT COUNT(*) FROM alert_incidents
		WHERE id IN ? AND COALESCE(scope_type,'') = 'fa'`, f.ids).Scan(&promoted).Error; err != nil {
		t.Fatalf("count promoted evidence: %v", err)
	}
	if promoted != 0 {
		t.Fatalf("%d 条证据被误标成 scope_type='fa'", promoted)
	}
	// 再次聚合：不新建、不重绑（幂等）。
	if _, err := f.svc.AggregateSymptomsOnce(f.ctx, f.bucket.Add(700*time.Second)); err != nil {
		t.Fatalf("第二次 AggregateSymptomsOnce: %v", err)
	}
	if got := f.onlySymptomID(t); got != symptomID {
		t.Fatalf("第二次聚合建了新症状 id=%d（应为 %d）", got, symptomID)
	}
}

// ---------------------------------------------------------------------------
// 2. 持续一小时的故障仍然只有 1 行（dedupe_key 不含时间桶）
// ---------------------------------------------------------------------------

// TestVerifyFormalHourLongFaultStaysOneRow 是变异验证 (b) 的靶子：
// 把 SymptomDedupeKey 改成含时间桶，本用例必须变红（6 窗 × 6 条 = 6 行症状）。
//
// 造 6 个**连续 10 分钟窗**、每窗 6 条新证据，每窗关闭后跑一拍聚合。真实语义是
// "同一 FA 同一族的一次持续故障"：症状应当只有一行，event_count 累加，
// 所有 36 条证据都挂在它下面。
func TestVerifyFormalHourLongFaultStaysOneRow(t *testing.T) {
	t.Parallel()
	f := vfNewFixture(t, 6, "P3")
	firstID := f.onlySymptomIDAfterAggregate(t, 601)
	for w := 1; w <= 5; w++ {
		// 第 w 个后续窗：每条证据的 first_fired_at 落在 bucket+w*600 之后
		for i := uint64(1); i <= 6; i++ {
			f.addEvidence(t, uint64(w)*100+i, f.bucket.Add(time.Duration(w)*600*time.Second+time.Duration(i)*time.Second), "P3")
		}
		now := f.bucket.Add(time.Duration(w)*600*time.Second + 601*time.Second)
		if _, err := f.svc.AggregateSymptomsOnce(f.ctx, now); err != nil {
			t.Fatalf("第 %d 窗 AggregateSymptomsOnce: %v", w, err)
		}
	}
	keys := f.symptomKeys(t)
	if len(keys) != 1 {
		t.Fatalf("持续 1 小时的故障产生了 %d 条症状行（%v）：dedupe_key 里不许有时间桶",
			len(keys), keys)
	}
	if want := biz.SymptomDedupeKey(f.faID, f.family); keys[0] != want {
		t.Fatalf("dedupe_key = %q, want %q", keys[0], want)
	}
	symptomID := f.onlySymptomID(t)
	if symptomID != firstID {
		t.Fatalf("症状 id 从 %d 变成 %d：跨窗口必须是同一行", firstID, symptomID)
	}
	if got := f.boundCount(t, symptomID); got != 36 {
		t.Fatalf("绑定的证据 = %d 条, want 36（跨 6 窗累计）", got)
	}
	row := f.readSymptomRaw(t, symptomID)
	if row.EventCount != 36 {
		t.Fatalf("event_count = %d, want 36（累计绑定证据数）", row.EventCount)
	}
	// 首报时间必须是**最早**那条证据的（不能被后续窗口推后）。
	var firstFired time.Time
	if err := f.db.Raw(`SELECT first_fired_at FROM alert_incidents WHERE id = ?`, symptomID).
		Scan(&firstFired).Error; err != nil {
		t.Fatalf("read first_fired_at: %v", err)
	}
	if want := f.bucket.Add(time.Second); !firstFired.Equal(want) {
		t.Fatalf("症状 first_fired_at = %s, want %s（症状的开始时间不该被后来的证据推后）",
			firstFired, want)
	}
}

// onlySymptomIDAfterAggregate 跑一拍聚合（now = bucket+offset），返回症状 id。
func (f *vfFixture) onlySymptomIDAfterAggregate(t *testing.T, offsetSeconds int) uint64 {
	t.Helper()
	if _, err := f.svc.AggregateSymptomsOnce(f.ctx,
		f.bucket.Add(time.Duration(offsetSeconds)*time.Second)); err != nil {
		t.Fatalf("AggregateSymptomsOnce: %v", err)
	}
	return f.onlySymptomID(t)
}

// ---------------------------------------------------------------------------
// 3. P1 立即建行 + 不进升级扫描
// ---------------------------------------------------------------------------

// TestVerifyFormalP1CreatesRowBeforeWindowCloses 是"五件事"的第 4 条。
//
// now 落在**尚未关闭**的窗内（bucket+60s < bucket+600s）：非 P1 组此时必须
// Deferred，含 P1 的组必须立刻建行。同一条用例再验证症状不会进升级扫描
// （ListUnackedIncidents）—— 否则症状会被重复升级、且 escalateIncident 会把
// labels_json 整列覆写掉。
func TestVerifyFormalP1CreatesRowBeforeWindowCloses(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	svc := vfService(repo)
	ctx := context.Background()
	bucket := vfBase()
	const faID = 21
	family := biz.FaultFamilyUnreachable

	// 1 条 P1 + 5 条 P3，全部落在同一个未关闭的窗里
	var ids []uint64
	levels := []string{"P1", "P3", "P3", "P3", "P3", "P3"}
	for i, level := range levels {
		id := uint64(2000) + uint64(i) + 1
		insertShadowIncident(t, db, id, "mechops_server_unreachable", ptrU64(faID),
			family, bucket.Add(time.Duration(i+1)*time.Second))
		insertShadowScope(t, db, id, 4100+uint64(i), "S01", "dom:1", level)
		ids = append(ids, id)
	}
	now := bucket.Add(60 * time.Second) // 窗还差 540s 才关

	res, err := svc.AggregateSymptomsOnce(ctx, now)
	if err != nil {
		t.Fatalf("AggregateSymptomsOnce: %v", err)
	}
	if res.Created != 1 {
		t.Fatalf("created = %d, want 1（含 P1 的组不等窗口关闭）", res.Created)
	}
	if res.Deferred != 0 {
		t.Fatalf("deferred = %d, want 0（P1 组不该被推迟）", res.Deferred)
	}

	// 立刻查库：症状行现在就在
	var symptomIDs []uint64
	if err := db.Raw(`SELECT id FROM alert_incidents WHERE scope_type = 'fa' ORDER BY id`).
		Scan(&symptomIDs).Error; err != nil {
		t.Fatalf("pluck symptom ids: %v", err)
	}
	if len(symptomIDs) != 1 {
		t.Fatalf("窗未关闭时症状行 = %d 条, want 1（P1 不延迟）", len(symptomIDs))
	}
	symptomID := symptomIDs[0]
	// 6 条证据全部挂上去：P1 的紧迫性不等于"一条设备一条症状"
	var bound int64
	if err := db.Raw(`SELECT COUNT(*) FROM alert_incidents WHERE parent_id = ?`, symptomID).
		Scan(&bound).Error; err != nil {
		t.Fatalf("count bound: %v", err)
	}
	if bound != 6 {
		t.Fatalf("P1 组的证据 = %d 条, want 6（P1 参与合并，只是不等窗口）", bound)
	}
	// 级别取组内最高（P1）
	var labels string
	if err := db.Raw(`SELECT labels_json FROM alert_incidents WHERE id = ?`, symptomID).
		Scan(&labels).Error; err != nil {
		t.Fatalf("read labels: %v", err)
	}
	var lm map[string]string
	if err := json.Unmarshal([]byte(labels), &lm); err != nil {
		t.Fatalf("labels_json 非法：%v", err)
	}
	if lm["mechops_level"] != "P1" {
		t.Fatalf("症状 mechops_level = %q, want P1（组内最高级别）", lm["mechops_level"])
	}

	// 不进升级扫描：症状 + 6 条证据里，只有 6 条设备行是候选。
	unacked, err := repo.ListUnackedIncidents(ctx, now.Add(24*time.Hour), 100)
	if err != nil {
		t.Fatalf("ListUnackedIncidents: %v", err)
	}
	for _, row := range unacked {
		if row.ID == symptomID {
			t.Fatal("症状行出现在升级扫描里：会被重复升级，且 escalateIncident 会整列覆写 labels_json")
		}
	}
	if len(unacked) != 6 {
		t.Fatalf("升级扫描 = %d 行, want 6（只应有设备级证据行）", len(unacked))
	}
}

// ---------------------------------------------------------------------------
// 4. 状态收敛三 pass
// ---------------------------------------------------------------------------

// TestVerifyFormalPartialRecoveryKeepsOpen：6 条里只恢复 3 条 → 症状必须仍 open。
//
// 这是"收敛"这件事的分母：部分恢复就把症状关掉，会让运维看到"已恢复"的设备
// 仍在报警（症状被关、证据还亮着），现场第一反应是数据错了。
func TestVerifyFormalPartialRecoveryKeepsOpen(t *testing.T) {
	t.Parallel()
	f := vfNewFixture(t, 6, "P3")
	symptomID := f.onlySymptomIDAfterAggregate(t, 601)
	for _, id := range f.ids[:3] {
		if err := f.db.Table("alert_incidents").Where("id = ?", id).
			Updates(map[string]any{"status": alertmodel.StatusResolved, "resolved_at": time.Now()}).Error; err != nil {
			t.Fatalf("resolve evidence %d: %v", id, err)
		}
	}
	res, err := f.svc.ReconcileSymptomsOnce(f.ctx)
	if err != nil {
		t.Fatalf("ReconcileSymptomsOnce: %v", err)
	}
	if res.Resolved != 0 {
		t.Fatalf("resolved = %d, want 0（部分恢复不该关症状）", res.Resolved)
	}
	row := f.readSymptomRaw(t, symptomID)
	if row.Status != alertmodel.StatusOpen || row.ResolvedAt != nil {
		t.Fatalf("症状 status/resolved_at = %q/%v, want open/NULL", row.Status, row.ResolvedAt)
	}
}

// TestVerifyFormalAllRecoveredResolves：6 条全部恢复 → 症状 resolved。
func TestVerifyFormalAllRecoveredResolves(t *testing.T) {
	t.Parallel()
	f := vfNewFixture(t, 6, "P3")
	symptomID := f.onlySymptomIDAfterAggregate(t, 601)
	// gauge 的来源（工程师自称的偏差 2：SymptomRepo.CountOpenSymptoms）：
	// 症状还 open 时必须是 1，收敛后必须是 0。
	if n, err := f.repo.CountOpenSymptoms(f.ctx); err != nil {
		t.Fatalf("CountOpenSymptoms: %v", err)
	} else if n != 1 {
		t.Fatalf("CountOpenSymptoms = %d, want 1（gauge 的唯一正确来源）", n)
	}
	for _, id := range f.ids {
		if err := f.db.Table("alert_incidents").Where("id = ?", id).
			Updates(map[string]any{"status": alertmodel.StatusResolved, "resolved_at": time.Now()}).Error; err != nil {
			t.Fatalf("resolve evidence %d: %v", id, err)
		}
	}
	res, err := f.svc.ReconcileSymptomsOnce(f.ctx)
	if err != nil {
		t.Fatalf("ReconcileSymptomsOnce: %v", err)
	}
	if res.Resolved != 1 {
		t.Fatalf("resolved = %d, want 1", res.Resolved)
	}
	row := f.readSymptomRaw(t, symptomID)
	if row.Status != alertmodel.StatusResolved {
		t.Fatalf("症状 status = %q, want resolved", row.Status)
	}
	if row.ResolvedAt == nil {
		t.Fatal("resolved_at 是 NULL：运维看不出它什么时候恢复的")
	}
	// gauge 的来源（工程师自称的偏差 2：SymptomRepo.CountOpenSymptoms）。
	// 收敛后必须是 0，否则 MechopsSymptomOpenCount 会一直挂着一个不存在的问题。
	if n, err := f.repo.CountOpenSymptoms(f.ctx); err != nil {
		t.Fatalf("CountOpenSymptoms: %v", err)
	} else if n != 0 {
		t.Fatalf("收敛后 CountOpenSymptoms = %d, want 0", n)
	}
	// 幂等：再跑一次不再 resolve、不产生第二条 resolved 事件。
	if res2, err := f.svc.ReconcileSymptomsOnce(f.ctx); err != nil {
		t.Fatalf("第二次 ReconcileSymptomsOnce: %v", err)
	} else if res2.Resolved != 0 {
		t.Fatalf("第二次 resolved = %d, want 0（幂等）", res2.Resolved)
	}
	var resolvedEvents int64
	if err := f.db.Raw(`SELECT COUNT(*) FROM alert_events
		WHERE incident_id = ? AND event_type = 'resolved'`, symptomID).Scan(&resolvedEvents).Error; err != nil {
		t.Fatalf("count events: %v", err)
	}
	if resolvedEvents != 1 {
		t.Fatalf("resolved 事件 = %d 条, want 1（证据与状态必须同一个事务）", resolvedEvents)
	}
}

// TestVerifyFormalManualResolveThenNewEvidence：人工 resolve → **新**证据
// （first_fired_at > resolved_at）→ 症状重开。
func TestVerifyFormalManualResolveThenNewEvidence(t *testing.T) {
	t.Parallel()
	f := vfNewFixture(t, 6, "P3")
	symptomID := f.onlySymptomIDAfterAggregate(t, 601)
	// 证据全部恢复（否则 Pass B 会先把症状「合理地」关掉，分不清是谁关的）
	for _, id := range f.ids {
		if err := f.db.Table("alert_incidents").Where("id = ?", id).
			Updates(map[string]any{"status": alertmodel.StatusResolved, "resolved_at": time.Now()}).Error; err != nil {
			t.Fatalf("resolve evidence: %v", err)
		}
	}
	// 人工 resolve（模拟 POST /alerts/{id}/resolve：resolved_at 由那里写）
	resolvedAt := f.bucket.Add(900 * time.Second)
	if err := f.db.Table("alert_incidents").Where("id = ?", symptomID).
		Updates(map[string]any{
			"status": alertmodel.StatusResolved, "resolved_at": resolvedAt,
			"resolved_by": "zhangsan",
		}).Error; err != nil {
		t.Fatalf("manual resolve: %v", err)
	}
	// 新证据：first_fired_at 严格晚于 resolved_at
	newID := f.addEvidence(t, 900, resolvedAt.Add(10*time.Minute), "P3")
	// 绑定到症状（生产上由 Pass A 完成；这里直接绑以隔离 Pass C 的判据）
	if err := f.db.Table("alert_incidents").Where("id = ?", newID).
		Update("parent_id", symptomID).Error; err != nil {
		t.Fatalf("bind new evidence: %v", err)
	}
	res, err := f.svc.ReconcileSymptomsOnce(f.ctx)
	if err != nil {
		t.Fatalf("ReconcileSymptomsOnce: %v", err)
	}
	if res.Reopened != 1 {
		t.Fatalf("reopened = %d, want 1", res.Reopened)
	}
	row := f.readSymptomRaw(t, symptomID)
	if row.Status != alertmodel.StatusOpen {
		t.Fatalf("症状 status = %q, want open（新证据必须重开）", row.Status)
	}
	if row.ResolvedAt != nil {
		t.Fatal("重开后 resolved_at 必须被清空")
	}
	// 重开的 first_fired_at 必须是**新证据**的时间（新 episode 的起点）
	var firstFired time.Time
	if err := f.db.Raw(`SELECT first_fired_at FROM alert_incidents WHERE id = ?`, symptomID).
		Scan(&firstFired).Error; err != nil {
		t.Fatalf("read first_fired_at: %v", err)
	}
	if !firstFired.Equal(resolvedAt.Add(10 * time.Minute)) {
		t.Fatalf("重开后 first_fired_at = %s, want %s（新 episode 的起点）",
			firstFired, resolvedAt.Add(10*time.Minute))
	}
	var reopenedEvents int64
	if err := f.db.Raw(`SELECT COUNT(*) FROM alert_events
		WHERE incident_id = ? AND event_type = 'reopened'`, symptomID).Scan(&reopenedEvents).Error; err != nil {
		t.Fatalf("count reopened events: %v", err)
	}
	if reopenedEvents != 1 {
		t.Fatalf("reopened 事件 = %d 条, want 1", reopenedEvents)
	}
}

// TestVerifyFormalManualResolveRespectsOldOpenEvidence：人工 resolve 后**旧的**
// 子告警还开着 → 症状不得被打回 open。
//
// 这是"人工 resolve 到底有没有效"的唯一判据。用"有活跃子行"当判据会让每 30s
// 一次的人工处置被无声撤销，且日志里写着 reopened（看起来像设备又坏了）。
func TestVerifyFormalManualResolveRespectsOldOpenEvidence(t *testing.T) {
	t.Parallel()
	f := vfNewFixture(t, 6, "P3")
	symptomID := f.onlySymptomIDAfterAggregate(t, 601)
	// 6 条证据**全部保持 open**（旧证据仍亮着），人工 resolve 症状
	resolvedAt := f.bucket.Add(900 * time.Second)
	if err := f.db.Table("alert_incidents").Where("id = ?", symptomID).
		Updates(map[string]any{
			"status": alertmodel.StatusResolved, "resolved_at": resolvedAt,
			"resolved_by": "zhangsan",
		}).Error; err != nil {
		t.Fatalf("manual resolve: %v", err)
	}
	res, err := f.svc.ReconcileSymptomsOnce(f.ctx)
	if err != nil {
		t.Fatalf("ReconcileSymptomsOnce: %v", err)
	}
	if res.Reopened != 0 {
		t.Fatalf("reopened = %d, want 0（旧证据的 first_fired_at 早于 resolved_at）", res.Reopened)
	}
	row := f.readSymptomRaw(t, symptomID)
	if row.Status != alertmodel.StatusResolved {
		t.Fatalf("症状 status = %q, want resolved（人工处置必须扛得住每一拍扫描）", row.Status)
	}
	if row.ResolvedAt == nil || !row.ResolvedAt.Equal(resolvedAt) {
		t.Fatalf("resolved_at = %v, want %s（不得被改写）", row.ResolvedAt, resolvedAt)
	}
	// 同时：Pass B 也不能把它改回 open（它本来就没有活跃子行之外的理由）
	res2, err := f.svc.ReconcileSymptomsOnce(f.ctx)
	if err != nil {
		t.Fatalf("第二次 ReconcileSymptomsOnce: %v", err)
	}
	if res2.Reopened != 0 {
		t.Fatalf("第二拍 reopened = %d, want 0（幂等）", res2.Reopened)
	}
}

// ---------------------------------------------------------------------------
// 5. 结构：parent_id 真的在库里 + 既有"列白名单"是假测试
// ---------------------------------------------------------------------------

// vfColumnNames 返回 PRAGMA table_info(alert_incidents) 的列名（升序）。
func vfColumnNames(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var cols []struct {
		Name string `gorm:"column:name"`
	}
	if err := db.Raw("PRAGMA table_info(alert_incidents)").Scan(&cols).Error; err != nil {
		t.Fatalf("PRAGMA table_info: %v", err)
	}
	out := make([]string, 0, len(cols))
	for _, c := range cols {
		out = append(out, c.Name)
	}
	return out
}

// TestVerifyParentIDColumnAndIndexExist 断言第 3 列与它的索引真的被建出来了。
func TestVerifyParentIDColumnAndIndexExist(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	cols := vfColumnNames(t, db)
	found := false
	for _, c := range cols {
		if c == "parent_id" {
			found = true
		}
	}
	if !found {
		t.Fatalf("alert_incidents 没有 parent_id 列（现有列：%v）", cols)
	}

	var idx []struct {
		Name   string `gorm:"column:name"`
		Unique int    `gorm:"column:unique"`
	}
	if err := db.Raw("PRAGMA index_list(alert_incidents)").Scan(&idx).Error; err != nil {
		t.Fatalf("PRAGMA index_list: %v", err)
	}
	names := make([]string, 0, len(idx))
	hit := false
	for _, i := range idx {
		names = append(names, i.Name)
		if i.Name == "idx_alert_incidents_parent_id" {
			hit = true
		}
	}
	if !hit {
		t.Fatalf("缺少索引 idx_alert_incidents_parent_id（现有索引：%v）："+
			"症状 → 证据的下钻会退化成全表扫", names)
	}
	// dedupe_key 的单列唯一索引也必须在（"一个 (FA,族) 至多一行"是数据库层保证）
	unique := false
	for _, i := range idx {
		if i.Unique == 1 && strings.Contains(strings.ToLower(i.Name), "dedupe") {
			unique = true
		}
	}
	if !unique {
		t.Fatalf("dedupe_key 没有唯一索引（现有索引：%v）：并发建症状会建出两行", names)
	}
}

// TestVerifySchemaWhitelistTestIsFake 复核工程师自曝的那处可疑点。
//
// 结论：`symptom_schema_verify_test.go` 的"列白名单"**不是白名单**。它的判定是
//
//	if strings.Contains(c, "symptom") || strings.HasPrefix(c, "fa_") && c != "fa_id" { 失败 }
//
// 这是一个**两模式黑名单**：`parent_id` 既不含 "symptom" 也不以 "fa_" 开头，于是
// 它从这层筛子里直接漏过去 —— T-18 正式版新增的第 3 列因此**永远不会**让那条
// 用例变红。这条断言把"它会漏"这件事钉死，避免下一个人以为那层筛子还在守着
// "列增量恰好两列"。
func TestVerifySchemaWhitelistTestIsFake(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	cols := vfColumnNames(t, db)

	// ① 复刻既有测试的筛子，证明它看不见 parent_id。
	caught := func(c string) bool {
		return strings.Contains(c, "symptom") || (strings.HasPrefix(c, "fa_") && c != "fa_id")
	}
	if caught("parent_id") {
		t.Fatal("既有筛子居然拦得住 parent_id：那条用例不是假测试，本结论作废")
	}
	// 反证：它对 T-18 的另外两列是有效的（说明它只漏第 3 列，不是完全没用）。
	if !caught("fa_id_extra") {
		t.Fatal("既有筛子连 fa_ 前缀都不拦：结论要改成「筛子整体失效」")
	}
	if !caught("symptom_x") {
		t.Fatal("既有筛子连 symptom 前缀都不拦")
	}
	// 更要紧的一面：它对**任何**不叫 symptom* / fa_* 的新列都放行。也就是说
	// 这条用例从来不是白名单，任何"顺手多加一列"的改动都拦不住。
	for _, bogus := range []string{"parent_id", "qa_probe_col", "origin_incident_id", "root_cause"} {
		if caught(bogus) {
			t.Fatalf("既有筛子拦住了 %q：与「黑名单」这一结论矛盾", bogus)
		}
	}
	// 注意：真正的守卫已经改成显式白名单（symptom_schema_verify_test.go 的
	// 边界 ③）。本函数只记录历史，不承担守卫职责 —— 上面的 caught() 是把旧
	// 实现抄了一遍，用于证明"它当初为什么守不住"。

	// ② 真正的白名单：T-18 的三列都在，且列总数被钉住（任何新增列都会红）。
	present := map[string]bool{}
	for _, c := range cols {
		present[c] = true
	}
	for _, want := range []string{"fa_id", "fault_family", "parent_id"} {
		if !present[want] {
			t.Fatalf("alert_incidents 缺 T-18 的列 %q（现有列：%v）", want, cols)
		}
	}
	// 钉住列总数：这是"只加了 3 列"的可执行断言（既有用例只是黑名单过滤）。
	//
	// 34 是 2026-12-12 的实测值（31 列存量 + T-18 的 3 列）。下一个任务再加列时
	// **必须**同步改这里 —— 那正是我们希望发生的（而不是像现在这样静默通过）。
	if len(cols) != 34 {
		t.Fatalf("alert_incidents 列数 = %d, want 34（T-18 之后钉住；列：%v）", len(cols), cols)
	}
	// 逐列比对（真正的白名单，而不是"不含 symptom/fa_ 前缀"的黑名单）。
	want := []string{
		"acknowledged_at", "acknowledged_by", "annotations_json", "created_at",
		"dedupe_key", "deleted_at", "description", "device_id", "event_count",
		"fa_id", "fault_family", "first_fired_at", "id", "labels_json",
		"last_fired_at", "last_notified_at", "parent_id", "resolved_at",
		"resolved_by", "rule", "rule_id", "rule_name", "runbook_url", "scope",
		"scope_type", "severity", "silenced_until", "source_type", "status",
		"summary", "threshold", "title", "updated_at", "value",
	}
	got := append([]string(nil), cols...)
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("alert_incidents 列集合变了：\n got = %v\nwant = %v\n"+
			"任何新增列都必须先更新这份白名单（既有用例拦不住，见本用例上半段）", got, want)
	}
}

// ---------------------------------------------------------------------------
// 边界：并发、key 不相交、DedupeKey 现值
// ---------------------------------------------------------------------------

// TestVerifyConcurrentAggregateKeepsOneRow：两个 worker 同拍处理同一 (fa, family)。
//
// 断言的是**可观察保证**：最终只有 1 行症状、6 条证据都绑上、没有 unique 约束
// 错误漏到调用方（store 内部必须捕获 uniqueViolation → 重读 → UPDATE）。
func TestVerifyConcurrentAggregateKeepsOneRow(t *testing.T) {
	t.Parallel()
	f := vfNewFixture(t, 6, "P3")
	now := f.bucket.Add(601 * time.Second)

	// 两个独立 Service（模拟两个实例各自的 worker），共享同一个库。
	svc2 := vfService(f.repo)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = f.svc.AggregateSymptomsOnce(f.ctx, now)
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = svc2.AggregateSymptomsOnce(f.ctx, now)
	}()
	wg.Wait()

	// 并发下 SQLite 可能返回 "database is locked"（方言/引擎限制，不是本设计
	// 的缺陷）；但**唯一约束错误**绝不能漏出来 —— 那才是"并发建了两行"的证据。
	for i, err := range errs {
		if err == nil {
			continue
		}
		if strings.Contains(strings.ToLower(err.Error()), "unique") ||
			strings.Contains(strings.ToLower(err.Error()), "constraint") {
			t.Fatalf("第 %d 个 worker 把唯一键冲突漏给了调用方：%v（store 必须捕获后重读）", i, err)
		}
		t.Logf("第 %d 个 worker 返回非唯一约束错误（引擎限制，记录不判失败）：%v", i, err)
	}
	// 无论两个 worker 是否都成功，库里必须是 1 行且在逻辑上只被建了一次。
	if got := len(f.symptomKeys(t)); got != 1 {
		t.Fatalf("并发后症状行 = %d 条, want 1（%v）", got, f.symptomKeys(t))
	}
	symptomID := f.onlySymptomID(t)
	if got := f.boundCount(t, symptomID); got != 6 {
		t.Fatalf("并发后绑定的证据 = %d 条, want 6", got)
	}
	var dup int64
	if err := f.db.Raw(`SELECT COUNT(*) FROM (
		SELECT dedupe_key FROM alert_incidents WHERE scope_type='fa'
		GROUP BY dedupe_key HAVING COUNT(*) > 1)`).Scan(&dup).Error; err != nil {
		t.Fatalf("count duplicate keys: %v", err)
	}
	if dup != 0 {
		t.Fatalf("存在 %d 个重复的 dedupe_key 组", dup)
	}
}

// TestVerifySymptomKeyDisjointFromDeviceKey：症状 key 与设备 key **结构上不可交**。
//
// 两个 key 是同一个唯一索引（dedupe_key）里的居民，撞车的后果不是"多一行"，
// 而是设备告警与症状互相顶掉对方（谁后写谁覆盖）。
func TestVerifySymptomKeyDisjointFromDeviceKey(t *testing.T) {
	t.Parallel()
	deviceKeys := map[string]string{}
	for _, rule := range []string{
		"mechops_server_unreachable", "mechops_camera_offline", "mechops_service_down",
		"mechops_perf_degraded", "mechops_alarm_input", "mechops_collect_health",
	} {
		for _, rid := range []uint64{0, 1, 12, 3101, 18446744073709551615} {
			key := biz.DedupeKey(rule, rid)
			// 设备 key 形态自证：mechops:<ruleKey>:<resourceID>
			want := "mechops:" + rule + ":" + strconv.FormatUint(rid, 10)
			if key != want {
				t.Fatalf("DedupeKey(%q,%d) = %q, want %q", rule, rid, key, want)
			}
			if _, dup := deviceKeys[key]; dup {
				t.Fatalf("设备 key 自身重复：%q", key)
			}
			deviceKeys[key] = rule
		}
	}
	for _, faID := range []uint64{0, 1, 12, 3101, 18446744073709551615} {
		for _, family := range []string{
			biz.FaultFamilyUnreachable, biz.FaultFamilyServiceDown, biz.FaultFamilyPerformance,
			biz.FaultFamilyAlarmInput, biz.FaultFamilyCollectHealth, biz.FaultFamilyOther,
		} {
			key := biz.SymptomDedupeKey(faID, family)
			if _, clash := deviceKeys[key]; clash {
				t.Fatalf("症状 key 与设备 key 撞车：%q", key)
			}
			// 结构判据：第二段恒为 symptom（设备 key 的第二段恒以 mechops_ 开头）
			parts := strings.SplitN(key, ":", 2)
			if len(parts) != 2 || parts[0] != "mechops" {
				t.Fatalf("症状 key %q 不是 mechops: 前缀", key)
			}
			rest := parts[1]
			if !strings.HasPrefix(rest, "symptom:fa") {
				t.Fatalf("症状 key %q 的第二段不是 symptom:fa…", key)
			}
			if strings.HasPrefix(rest, "mechops_") {
				t.Fatalf("症状 key %q 的第二段以 mechops_ 开头：与设备 key 同形，会撞车", key)
			}
			if len(key) > 191 {
				t.Fatalf("症状 key 长度 %d > 191：会被 normalizeAlertDedupeKey 换成 sha256", len(key))
			}
		}
	}
	// 同一 (fa, family) 必须稳定（不含时间桶 —— 变异 (b) 的靶子之一）
	a := biz.SymptomDedupeKey(12, biz.FaultFamilyUnreachable)
	b := biz.SymptomDedupeKey(12, biz.FaultFamilyUnreachable)
	if a != b {
		t.Fatalf("同一 (fa, family) 两次产出不同 key：%q / %q", a, b)
	}
	if strings.ContainsAny(a, "0123456789") && a != "mechops:symptom:fa12:unreachable" {
		t.Fatalf("症状 key 格式变了：%q，期望 mechops:symptom:fa12:unreachable", a)
	}
}

// TestVerifyDeviceDedupeKeyValueUnchanged 自己读实现算期望值（不依赖钉桩测试）。
func TestVerifyDeviceDedupeKeyValueUnchanged(t *testing.T) {
	t.Parallel()
	cases := []struct {
		rule string
		rid  uint64
	}{
		{"mechops_server_unreachable", 3101},
		{"mechops_camera_offline", 1},
		{"mechops_collect_health", 0},
		{"mechops_server_unreachable", 18446744073709551615},
		{"a", 7},
	}
	for _, tc := range cases {
		want := fmt.Sprintf("mechops:%s:%s", tc.rule, strconv.FormatUint(tc.rid, 10))
		if got := biz.DedupeKey(tc.rule, tc.rid); got != want {
			t.Errorf("DedupeKey(%q, %d) = %q, want %q（现值钉死，一字符都不许动）",
				tc.rule, tc.rid, got, want)
		}
	}
}

// TestVerifyFormalConvergenceRatioNullOnEmptyTable 裁定工程师自称的偏差 1
// （`FormalConvergence.Ratio` 用 `*float64`，空表返回 null 而非 0）。
//
// 设计 T05 验收原文就是"空表 → symptoms=0、ratio=null（不是 0，与
// fa_scoped_ratio 同口径）"，所以这不是偏差而是**照做**。这里独立验两态：
// 空表 null + 有数据 6。
func TestVerifyFormalConvergenceRatioNullOnEmptyTable(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	svc := vfService(repo)
	q := biz.ShadowQuery{From: vfBase().Add(-24 * time.Hour), To: vfBase().Add(24 * time.Hour)}

	empty, err := svc.SymptomShadowReport(context.Background(), biz.Scope{IsSuperuser: true}, q)
	if err != nil {
		t.Fatalf("空表 SymptomShadowReport: %v", err)
	}
	if empty.Formal.Symptoms != 0 || empty.Formal.Evidence != 0 {
		t.Fatalf("空表 formal = %d 症状 / %d 证据, want 0/0",
			empty.Formal.Symptoms, empty.Formal.Evidence)
	}
	if empty.Formal.Ratio != nil {
		t.Fatalf("空表 ratio = %v, want null（0 会被读成「一条都没并」）", *empty.Formal.Ratio)
	}
	if empty.Formal.ByFamily == nil {
		t.Fatal("by_family 是 null，必须是 []（前端拿 null 会崩）")
	}
	if empty.Formal.Basis == "" {
		t.Fatal("basis 是空串：报表读者分不清哪个是预测、哪个是事实")
	}

	// 有数据：6 条证据聚成 1 条症状 → ratio = 6
	f := vfNewFixture(t, 6, "P3")
	f.onlySymptomIDAfterAggregate(t, 601)
	report, err := f.svc.SymptomShadowReport(context.Background(), biz.Scope{IsSuperuser: true},
		biz.ShadowQuery{From: f.bucket.Add(-time.Hour), To: f.bucket.Add(time.Hour)})
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if report.Formal.Symptoms != 1 || report.Formal.Evidence != 6 {
		t.Fatalf("formal = %d 症状 / %d 证据, want 1/6",
			report.Formal.Symptoms, report.Formal.Evidence)
	}
	if report.Formal.Ratio == nil || *report.Formal.Ratio != 6 {
		t.Fatalf("formal.ratio = %v, want 6", report.Formal.Ratio)
	}
}

// TestVerifyReadPathsExcludeSymptomRows 独立复核 M2/M3/M4 三条读路径的排除。
//
// 与工程师的 alert_scope_type_test.go 分开写：那边的夹具是"每条用例一个症状 +
// 一个控制组"，这里用**同一个库同时压三条路径**，断言的是"症状行在这三条读
// 路径里都不存在，而设备行全都还在"。两条用例互为交叉验证。
func TestVerifyReadPathsExcludeSymptomRows(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	base := vfBase()

	for i := uint64(1); i <= 3; i++ {
		insertShadowIncident(t, db, i, "mechops_server_unreachable", ptrU64(12),
			biz.FaultFamilyUnreachable, base.Add(time.Duration(i)*time.Second))
		insertShadowScope(t, db, i, 3100+i, "S01", "dom:1", "P3")
	}
	// 一条**同形状**的症状行（同样的 scope/status/时间落点），只是 scope_type='fa'
	insertSymptomRow(t, db, 900, 12, biz.FaultFamilyUnreachable,
		base.Add(4*time.Second), alertmodel.StatusOpen)
	insertShadowScope(t, db, 900, 3101, "S01", "dom:1", "P1")

	// ---- M2：升级扫描 ----
	unacked, err := repo.ListUnackedIncidents(ctx, base.Add(24*time.Hour), 100)
	if err != nil {
		t.Fatalf("ListUnackedIncidents: %v", err)
	}
	if got := vfIDsOf(unacked); got != "[1 2 3]" {
		t.Fatalf("升级扫描 = %s, want [1 2 3]（症状行会被重复升级并覆写 labels_json）", got)
	}

	// ---- M3：红黑榜 ----
	noise, err := repo.NoiseRows(ctx, base.Add(-time.Hour), base.Add(time.Hour), nil)
	if err != nil {
		t.Fatalf("NoiseRows: %v", err)
	}
	if len(noise) != 1 || noise[0].RuleKey != "mechops_server_unreachable" || noise[0].Incidents != 3 {
		t.Fatalf("噪声行 = %+v, want 只有 mechops_server_unreachable / 3 条（"+
			"mechops_symptom 是聚合结果，不是原始告警）", noise)
	}

	// ---- M4：影子收敛比 ----
	shadow, total, err := repo.ScanShadow(ctx, biz.ShadowQuery{
		From: base.Add(-time.Hour), To: base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ScanShadow: %v", err)
	}
	if total != 3 {
		t.Fatalf("影子 total = %d, want 3（症状行是产出，不是输入）", total)
	}
	for _, r := range shadow {
		if r.IncidentID == 900 {
			t.Fatal("影子扫到了症状行：分子分母同时 +1，收敛比会从 6.4 掉到 3.7")
		}
	}
	// 控制组：同样三条读路径的**底层谓词**去掉 scope_type 过滤后必须能数到 4 行。
	// 没有这一步，用例在"症状行根本没造进窗口"时也是绿的。
	if n := countIncidentsWhere(t, db,
		`scope = ? AND deleted_at IS NULL AND first_fired_at >= ? AND first_fired_at < ?`,
		"mechops", base.Add(-time.Hour), base.Add(time.Hour)); n != 4 {
		t.Fatalf("控制组数到 %d 行, want 4（去掉过滤后症状行必须出现）", n)
	}
}

// TestVerifyEvidenceResourceCodeJoinsLedger 验证工程师自称的偏差 3：
// 证据行带 ResourceCode（join mechops_resources），summary 用台账编码而不是 #id。
func TestVerifyEvidenceResourceCodeJoinsLedger(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	bucket := vfBase()

	// 一台真实台账设备（挂到 3101）与一条没有台账行的设备（3102）
	res := &mechopsmodel.Resource{
		ID: 3101, ResourceCode: "CAM-S01-001", Name: "S01 卡口摄像机",
		ResourceType: "network_device", SiteID: 1, SiteCode: "SITE-1",
		SectionCode: "S01", Dom: "dom:1", Status: "unknown",
		Reachability: "unknown", Health: "unknown", Availability: "unknown",
	}
	if err := db.Create(res).Error; err != nil {
		t.Fatalf("create resource: %v", err)
	}
	insertShadowIncident(t, db, 1, "mechops_server_unreachable", ptrU64(12),
		biz.FaultFamilyUnreachable, bucket.Add(time.Second))
	insertShadowScope(t, db, 1, 3101, "S01", "dom:1", "P3")
	insertShadowIncident(t, db, 2, "mechops_server_unreachable", ptrU64(12),
		biz.FaultFamilyUnreachable, bucket.Add(2*time.Second))
	insertShadowScope(t, db, 2, 3102, "S01", "dom:1", "P3")

	rows, err := repo.ListUnboundEvidence(ctx, 100)
	if err != nil {
		t.Fatalf("ListUnboundEvidence: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("证据 = %d 条, want 2", len(rows))
	}
	codes := map[uint64]string{}
	for _, r := range rows {
		codes[r.ResourceID] = r.ResourceCode
	}
	if codes[3101] != "CAM-S01-001" {
		t.Fatalf("resource_id=3101 的 ResourceCode = %q, want CAM-S01-001（要 join mechops_resources）",
			codes[3101])
	}
	if codes[3102] != "" {
		t.Fatalf("没有台账行的设备 ResourceCode = %q, want \"\"（LEFT JOIN 不得丢行）", codes[3102])
	}
}
