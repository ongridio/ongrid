package store

// ---------------------------------------------------------------------------
// QA（Edward）独立验证 T-29：判重窗口语义 / `resolution` 写入路径 / 关单门禁
// （两道记录类：处置措施 → 三问标注；复盘已按说明书 FR-405 降级为关闭后 24h 内，
// 不再是关单前置）/ 症状转单。
//
// 全部走**真库**（newLedgerDB → mechops Migrate + alert Migrate）、真 store
// （New(db)）、真 biz 用例（biz.New），不修改任何生产代码与既有测试。
//
// 与工程师自带用例的差别（这是本文件存在的理由）：
//   - 工程师的 order_guards_test.go 用 fake 量状态矩阵；本文件量的是**真 SQL 谓词
//     + 真 Go 复判**两层同时生效时的结论（两层漂移只有真库能发现）。
//   - 工程师的 order_dedupe_e2e_test.go 没量"开了三天还没关的单"（这正是
//     "创建后 24h 窗"错解的漏点），也没量 `resolution` 是否**同一次 UPDATE**
//     落库、是否与事件链条数互不影响。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

const (
	qaFaID   = uint64(4242)
	qaResID  = uint64(3101)
	qaRes2ID = uint64(3102)
	qaRes3ID = uint64(3103)
	qaIncID  = uint64(61001)
	qaSymID  = uint64(71001)
	qaSym2ID = uint64(71002)
)

// qaStack 是一套真库栈。updates 统计"对 mechops_work_orders 的 UPDATE 语句条数"，
// 用来证明 `resolution` 与状态流转是**同一次** UPDATE 落库（不是先存一次再关一次）。
type qaStack struct {
	repo    *Repo
	svc     *biz.Service
	db      *gorm.DB
	updates int
}

func qaScope() biz.Scope {
	return biz.Scope{UserID: 9001, UserName: "qa", Role: "admin", IsSuperuser: true}
}

func newQAStack(t *testing.T) *qaStack {
	t.Helper()
	db := newLedgerDB(t)
	repo := New(db)
	q := &qaStack{repo: repo, db: db}
	q.svc = biz.New(biz.Options{
		Resources: repo, Alerts: repo, Orders: repo, Labels: repo, Symptoms: repo,
	})
	if err := db.Callback().Update().Before("gorm:update").Register("qa:count_order_updates",
		func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Schema != nil &&
				tx.Statement.Schema.Table == "mechops_work_orders" {
				q.updates++
			}
		}); err != nil {
		t.Fatalf("register update counter: %v", err)
	}
	q.seedResources(t)
	return q
}

// seedResources 建三台设备（newQAStack 已经调过；单独暴露给只造告警的子用例）。
func (q *qaStack) seedResources(t *testing.T) {
	t.Helper()
	for _, r := range []struct {
		id   uint64
		code string
	}{{qaResID, "QA-CAM-1"}, {qaRes2ID, "QA-CAM-2"}, {qaRes3ID, "QA-CAM-3"}} {
		res := &mechops.Resource{
			ResourceCode: r.code, Name: r.code, ResourceType: "camera",
			SiteID: 1, SectionCode: "S01", Dom: "dom:1", Enabled: true,
		}
		res.ID = r.id
		if err := q.db.Create(res).Error; err != nil {
			t.Fatalf("seed resource %d: %v", r.id, err)
		}
	}
}

// seedWorld 建三台设备 + 一条告警（带判重键 fa_id / fault_family）+ 投影行。
func (q *qaStack) seedWorld(t *testing.T) {
	t.Helper()
	q.seedIncident(t, qaIncID, ptrU64(qaFaID), biz.FaultFamilyUnreachable, time.Now().Add(-2*time.Hour), qaResID)
}

// seedIncident 直接建一行告警 + 投影。faID == nil 用来量"没有判重键的单一律不参与判重"。
func (q *qaStack) seedIncident(t *testing.T, id uint64, faID *uint64, family string,
	firstFired time.Time, resID uint64) {
	t.Helper()
	inc := &alertmodel.Incident{
		ID: id, Rule: "mechops_server_unreachable", RuleName: "server_unreachable",
		Scope: "mechops", ScopeType: "resource", Severity: "critical",
		Status: alertmodel.StatusOpen, Title: "QA 隧道 K12 照明回路失联",
		DedupeKey:  biz.DedupeKey("mechops_server_unreachable", id),
		LabelsJSON: fmt.Sprintf(`{"resource_id":"%d","mechops_level":"P2"}`, resID),
		EventCount: 3, FirstFiredAt: firstFired, LastFiredAt: firstFired,
		FaID: faID, FaultFamily: family,
	}
	if err := q.db.Create(inc).Error; err != nil {
		t.Fatalf("seed incident %d: %v", id, err)
	}
	insertShadowScope(t, q.db, id, resID, "S01", "dom:1", "P2")
}

// seedSymptom 造一条症状行（scope_type='fa'，parent_id IS NULL）+ 证据行 + 投影。
func (q *qaStack) seedSymptom(t *testing.T, id uint64, status string, firstFired time.Time,
	anchor uint64, evidence []uint64) {
	t.Helper()
	faID := qaFaID
	row := &alertmodel.Incident{
		ID: id, Rule: "mechops_fa_symptom", RuleName: "fa_symptom",
		Scope: "mechops", ScopeType: biz.SymptomScopeTypeFA, Severity: "critical",
		Status: status, Title: "FA-4242 · 通信中断",
		DedupeKey:  biz.DedupeKey("mechops_fa_symptom", id),
		LabelsJSON: fmt.Sprintf(`{"resource_id":"%d","mechops_level":"P2"}`, anchor),
		EventCount: 1, FirstFiredAt: firstFired, LastFiredAt: firstFired,
		FaID: &faID, FaultFamily: biz.FaultFamilyUnreachable,
	}
	if err := q.db.Create(row).Error; err != nil {
		t.Fatalf("seed symptom %d: %v", id, err)
	}
	insertShadowScope(t, q.db, id, anchor, "S01", "dom:1", "P2")
	for i, resID := range evidence {
		evID := id*1000 + uint64(i) + 1
		ev := &alertmodel.Incident{
			ID: evID, Rule: "mechops_server_unreachable", RuleName: "server_unreachable",
			Scope: "mechops", ScopeType: "resource", Severity: "critical",
			Status: alertmodel.StatusOpen, Title: "证据",
			DedupeKey:  biz.DedupeKey("mechops_server_unreachable", evID),
			LabelsJSON: fmt.Sprintf(`{"resource_id":"%d"}`, resID),
			EventCount: 1, FirstFiredAt: firstFired, LastFiredAt: firstFired,
			ParentID: ptrU64(id),
		}
		if err := q.db.Create(ev).Error; err != nil {
			t.Fatalf("seed evidence %d: %v", evID, err)
		}
		insertShadowScope(t, q.db, evID, resID, "S01", "dom:1", "P2")
	}
}

// create 用告警建单（P3：判重用例不该被 P1/P2 复盘门禁干扰）。
func (q *qaStack) create(t *testing.T, incID uint64, level string, bypass biz.DedupeBypass) (*mechops.WorkOrder, error) {
	t.Helper()
	id := incID
	return q.svc.CreateOrder(context.Background(), qaScope(), &mechops.WorkOrder{
		IncidentID: &id, Title: "QA 隧道 K12 照明回路失联", LevelCode: level,
	}, bypass)
}

func (q *qaStack) mustCreate(t *testing.T, incID uint64, level string) *mechops.WorkOrder {
	t.Helper()
	o, err := q.create(t, incID, level, biz.DedupeBypass{})
	if err != nil {
		t.Fatalf("建单失败：%v", err)
	}
	return o
}

func (q *qaStack) transit(t *testing.T, id uint64, to string, resolution ...string) (*biz.OrderDetail, error) {
	t.Helper()
	return q.svc.TransitionOrder(context.Background(), qaScope(), id, to, "qa", resolution...)
}

func (q *qaStack) mustTransit(t *testing.T, id uint64, to string, resolution ...string) {
	t.Helper()
	if _, err := q.transit(t, id, to, resolution...); err != nil {
		t.Fatalf("流转 %s 失败：%v", to, err)
	}
}

func (q *qaStack) advanceToResolved(t *testing.T, id uint64) {
	t.Helper()
	q.mustTransit(t, id, mechops.OrderAssigned)
	q.mustTransit(t, id, mechops.OrderProcessing)
	q.mustTransit(t, id, mechops.OrderResolved)
}

func (q *qaStack) label(t *testing.T, incidentID uint64) {
	t.Helper()
	if _, err := q.svc.PutAlertLabel(context.Background(), qaScope(), incidentID, biz.LabelAnswer{
		IsTrue: mechops.IsTrueTrue, RootCauseConfirmed: mechops.RootCauseConfirmed, Rework: mechops.ReworkNo,
	}); err != nil {
		t.Fatalf("标注失败：%v", err)
	}
}

// qaRawOrder 是"直接读库"的投影：断言的是列里真实的值，而不是某一层投影后的值。
type qaRawOrder struct {
	Status          string     `gorm:"column:status"`
	Resolution      string     `gorm:"column:resolution"`
	FaID            *uint64    `gorm:"column:fa_id"`
	FaultFamily     string     `gorm:"column:fault_family"`
	IncidentID      *uint64    `gorm:"column:incident_id"`
	ClosedAt        *time.Time `gorm:"column:closed_at"`
	FaultStartedAt  *time.Time `gorm:"column:fault_started_at"`
	PropsJSON       string     `gorm:"column:props_json"`
	ResourceIDsJSON string     `gorm:"column:resource_ids_json"`
	PrimaryResID    uint64     `gorm:"column:primary_resource_id"`
}

func (q *qaStack) rawOrder(t *testing.T, id uint64) qaRawOrder {
	t.Helper()
	var row qaRawOrder
	res := q.db.Raw(`SELECT status, resolution, fa_id, fault_family, incident_id,
		closed_at, fault_started_at, props_json, resource_ids_json, primary_resource_id
		FROM mechops_work_orders WHERE id = ?`, id).Scan(&row)
	if res.Error != nil {
		t.Fatalf("raw order %d: %v", id, res.Error)
	}
	if res.RowsAffected == 0 {
		t.Fatalf("工单 %d 不在库里", id)
	}
	return row
}

func (q *qaStack) backdate(t *testing.T, id uint64, column string, at time.Time) {
	t.Helper()
	if err := q.db.Model(&mechops.WorkOrder{}).Where("id = ?", id).
		UpdateColumn(column, at).Error; err != nil {
		t.Fatalf("backdate %s: %v", column, err)
	}
}

// ---------------------------------------------------------------------------
// ① `resolution` 的写入路径（本次最大增量）
// ---------------------------------------------------------------------------

// TestQAResolutionGateAndSingleUpdate 量四件事：
//  1. 不带 resolution 走 resolved→closed → 必须 ErrResolutionRequired，且**不落库**；
//  2. 只写空白的 resolution 等同于没写（R-7 的 TrimSpace 口径）；
//  3. 带 resolution → 成功，且落库的值**就是传的那个**（raw SQL）；
//  4. 这次关单对 mechops_work_orders 只有**一条** UPDATE，事件链只多**一条**
//     （证明 resolution 与状态流转同一次落库，没有"先存一次处置措施"的旁路）。
func TestQAResolutionGateAndSingleUpdate(t *testing.T) {
	t.Parallel()
	q := newQAStack(t)
	q.seedWorld(t)
	o := q.mustCreate(t, qaIncID, mechops.LevelP3)
	q.advanceToResolved(t, o.ID)

	// 1) 不带 resolution → 409 的 biz 载体，且库里什么都没变。
	_, err := q.transit(t, o.ID, mechops.OrderClosed)
	if !errors.Is(err, biz.ErrResolutionRequired) {
		t.Fatalf("不带 resolution 关单：err = %v, want ErrResolutionRequired", err)
	}
	row := q.rawOrder(t, o.ID)
	if row.Status != mechops.OrderResolved || row.Resolution != "" {
		t.Fatalf("被门禁拒绝后 status/resolution = %q/%q, want resolved/\"\"（拒绝时不应有任何落库）",
			row.Status, row.Resolution)
	}

	// 2) 只有空白字符 → 仍然拦。这是 R-7 的口径（只校 TrimSpace，不做文本质量判断）。
	if _, err := q.transit(t, o.ID, mechops.OrderClosed, "    "); !errors.Is(err, biz.ErrResolutionRequired) {
		t.Fatalf("空白 resolution：err = %v, want ErrResolutionRequired", err)
	}

	// 3)(4) 带正文 → 成功，值与 UPDATE 次数都要对。
	// 先打三问标注：本用例量的是 resolution 的写入路径与门禁顺序，不是标注门禁。
	q.label(t, qaIncID)
	const text = "已更换电源模块 A-12，三相电压恢复正常"
	q.updates = 0
	before, err := q.repo.ListOrderEvents(context.Background(), o.ID)
	if err != nil {
		t.Fatalf("ListOrderEvents: %v", err)
	}
	if _, err := q.transit(t, o.ID, mechops.OrderClosed, text); err != nil {
		t.Fatalf("带 resolution 关单失败：%v", err)
	}
	row = q.rawOrder(t, o.ID)
	if row.Resolution != text {
		t.Fatalf("落库的 resolution = %q, want %q（必须就是请求里传的那个值）", row.Resolution, text)
	}
	if row.Status != mechops.OrderClosed || row.ClosedAt == nil {
		t.Fatalf("status/closed_at = %q/%v, want closed/非空", row.Status, row.ClosedAt)
	}
	if q.updates != 1 {
		t.Fatalf("关单触发了 %d 条 UPDATE, want 1（resolution 必须与状态流转同一次落库）", q.updates)
	}
	after, err := q.repo.ListOrderEvents(context.Background(), o.ID)
	if err != nil {
		t.Fatalf("ListOrderEvents: %v", err)
	}
	if len(after) != len(before)+1 {
		t.Fatalf("关单新增事件 %d 条, want 1（多出一条 note 事件说明处置措施被单独存过一次）",
			len(after)-len(before))
	}
	if last := after[len(after)-1]; last.EventType != mechops.WOEventClosed {
		t.Fatalf("最后一条事件 = %q, want closed", last.EventType)
	}
}

// ---------------------------------------------------------------------------
// ② 判重占位的窗口语义（2026-12-16 PRD-001 严格验收 S-01 + r4 S-02b 收敛后）：
//
//	OPEN（pending/assigned/processing/escalated/resolved） 永占位，不看时间
//	cancelled / closed                                    永不占位（闭环即让位）
//
// ⚠️ closed 的**24h 冷却窗已被用户严格验收 S-01 推翻**（PRD FR-401 的原文是
// 「24 小时内**未闭环** → 409」），所以下面那个用例名里的 "CooldownWindow" 只是
// 历史名（docs 与 -run 过滤器都在引用它）；断言已按 S-02b 翻转到同一口径：
// SQL 谓词 `status NOT IN (cancelled, closed)` 与 Go 侧 `orderOccupiesDedupeSlot`
// 一致（r4 之前这两处口径不一致，正是该用例红的根因）。
// ---------------------------------------------------------------------------

// TestQAOpenOrderOccupiesForever 是"创建后 24h 窗"错解的**唯一**必红用例：
// 三天前创建、至今仍是 pending 的单必须继续占位。
func TestQAOpenOrderOccupiesForever(t *testing.T) {
	t.Parallel()
	q := newQAStack(t)
	q.seedWorld(t)
	first := q.mustCreate(t, qaIncID, mechops.LevelP3)
	q.backdate(t, first.ID, "created_at", time.Now().Add(-72*time.Hour))

	_, err := q.create(t, qaIncID, mechops.LevelP3, biz.DedupeBypass{})
	if !errors.Is(err, biz.ErrOrderDuplicate) {
		t.Fatalf("三天前创建、仍在 pending 的单没能占位：err = %v, want ErrOrderDuplicate"+
			"（这正是「创建后 24h 窗」方案的漏点：同故障会有两张在途单）", err)
	}
}

// TestQAClosedCooldownWindow 量 closed 的两侧 —— **口径 = S-01 / S-02b**：
//
//	① 在途再建 → 409（这一半必须保留：判重门禁没有被削弱）
//	② 关单后**立刻**再建 → 放行（闭环即让位；不再有 24h 冷却窗）
//	③ 关单时间回写到 25 小时前 → 同样放行（占位与否与 closed_at 无关）
//	④ 新单在途时再建 → 仍 409（每轮的"在途占位"都成立）
//
// 用例名保留 "CooldownWindow" 只为兼容 docs/r4 的 -run 过滤器；它断言的是
// **冷却窗已被取消**（原断言 23h 占位 / 25h 放行是旧口径）。
func TestQAClosedCooldownWindow(t *testing.T) {
	t.Parallel()
	q := newQAStack(t)
	q.seedWorld(t)
	first := q.mustCreate(t, qaIncID, mechops.LevelP3)

	// ① 在途再建 → 409。
	if _, err := q.create(t, qaIncID, mechops.LevelP3, biz.DedupeBypass{}); !errors.Is(err, biz.ErrOrderDuplicate) {
		t.Fatalf("在途再建：err = %v, want ErrOrderDuplicate（判重门禁不许被削弱）", err)
	}

	// ② 关单（处置措施先进 resolved，再给三问标注，最后关单）。
	q.advanceToResolved(t, first.ID)
	q.label(t, qaIncID)
	q.mustTransit(t, first.ID, mechops.OrderClosed, "已处置")

	// ③ 关单后**立刻**再建 → 放行（旧口径这里会 409，就是被 S-01 推翻的那条）。
	second, err := q.create(t, qaIncID, mechops.LevelP3, biz.DedupeBypass{})
	if err != nil {
		t.Fatalf("关单后立刻再建：err = %v, want 放行（closed 永不占位，S-01）", err)
	}
	if second.ID == first.ID {
		t.Fatal("第二张单复用了第一张的 id")
	}

	// ④ 新单在途 → 再建仍 409（放行不等于取消门禁）。
	if _, err := q.create(t, qaIncID, mechops.LevelP3, biz.DedupeBypass{}); !errors.Is(err, biz.ErrOrderDuplicate) {
		t.Fatalf("新单在途再建：err = %v, want ErrOrderDuplicate", err)
	}

	// ⑤ 把第二张也关掉、并把 closed_at 回写到 25 小时前：结论与 fresh 一致
	//    —— 占位与否不看 closed_at（旧口径 here 才算"冷却结束"）。
	q.advanceToResolved(t, second.ID)
	q.label(t, qaIncID) // UpsertLabel：重复标注是幂等的
	q.mustTransit(t, second.ID, mechops.OrderClosed, "已处置")
	q.backdate(t, second.ID, "closed_at", time.Now().Add(-25*time.Hour))
	if _, err := q.create(t, qaIncID, mechops.LevelP3, biz.DedupeBypass{}); err != nil {
		t.Fatalf("两张都已 closed（其中一张 25h 前）时建单失败：err = %v（应放行）", err)
	}
}

// TestQACancelledNeverOccupies：取消的单永不占位。
func TestQACancelledNeverOccupies(t *testing.T) {
	t.Parallel()
	q := newQAStack(t)
	q.seedWorld(t)
	first := q.mustCreate(t, qaIncID, mechops.LevelP3)
	q.mustTransit(t, first.ID, mechops.OrderCancelled)
	if _, err := q.create(t, qaIncID, mechops.LevelP3, biz.DedupeBypass{}); err != nil {
		t.Fatalf("作废单拦住了真单：err = %v", err)
	}
}

// TestQANoDedupeKeyFallsToDeviceGate：判重键残缺时，**老的** (fa_id, fault_family)
// 门禁判不了 —— 这是 FR-401 的原文口径，r44 一个字没改它。
//
// r44 / P2-11（D-r44-1）补的正是这块"判不了的空间"：同设备 + 同来源类型
// 已有在途单 → 409（出口是 force + ≥4 字理由）。所以本用例现在断言两件事：
//
//	① 拦住第二张单的是**设备级**门禁（错误文案写 device-level，不是 `fa 0 / …`）
//	   —— 顺便证明老门禁仍然没在残缺键上乱判；
//	② 带 force + 理由 → 第二张单建得出来（门禁有出口，不是死路）。
//
// 改这条断言的理由（R-6）：原来的期望是"fa_id 为 NULL / fault_family 为空串
// 时第二张单直接放行"，而"放行"正是存量 28 张重复单攒出来的方式。P2-11 要的
// 就是把这个口子收掉，因此这条期望被需求变更**刻意**取代，不是为了让测试变绿
// 而弱化门禁。
func TestQANoDedupeKeyFallsToDeviceGate(t *testing.T) {
	t.Parallel()
	t.Run("fa_id_null", func(t *testing.T) {
		q := newQAStack(t)
		const incID = uint64(62001)
		q.seedIncident(t, incID, nil, biz.FaultFamilyUnreachable, time.Now(), qaResID)

		first := q.mustCreate(t, incID, mechops.LevelP3)
		if row := q.rawOrder(t, first.ID); row.FaID != nil {
			t.Fatalf("落库 fa_id = %v, want NULL", *row.FaID)
		}
		_, err := q.create(t, incID, mechops.LevelP3, biz.DedupeBypass{})
		if !errors.Is(err, biz.ErrOrderDuplicate) {
			t.Fatalf("fa_id 为 NULL 时设备级门禁没有生效：err = %v, want ErrOrderDuplicate", err)
		}
		if !strings.Contains(err.Error(), "device-level") {
			t.Fatalf("错误文案 = %q, want 含 device-level（说明是设备级门禁拦的，不是老门禁乱判）", err)
		}
		if _, ferr := q.create(t, incID, mechops.LevelP3,
			biz.DedupeBypass{Force: true, Reason: "qa: fa_id 为 NULL 的合理双单"}); ferr != nil {
			t.Fatalf("带 force + 理由仍然建不出来：%v（门禁必须留出口）", ferr)
		}
	})

	t.Run("fault_family_empty", func(t *testing.T) {
		q := newQAStack(t)
		const incID = uint64(62002)
		q.seedIncident(t, incID, ptrU64(qaFaID), "", time.Now(), qaResID)

		q.mustCreate(t, incID, mechops.LevelP3)
		_, err := q.create(t, incID, mechops.LevelP3, biz.DedupeBypass{})
		if !errors.Is(err, biz.ErrOrderDuplicate) {
			t.Fatalf("fault_family 为空串时设备级门禁没有生效：err = %v, want ErrOrderDuplicate", err)
		}
		if !strings.Contains(err.Error(), "device-level") {
			t.Fatalf("错误文案 = %q, want 含 device-level", err)
		}
		if _, ferr := q.create(t, incID, mechops.LevelP3,
			biz.DedupeBypass{Force: true, Reason: "qa: fault_family 为空的合理双单"}); ferr != nil {
			t.Fatalf("带 force + 理由仍然建不出来：%v", ferr)
		}
	})
}

// TestQASuggestionOrderDoesNotOccupy 量两件事：
//   - source=system_suggestion 的建议单不占判重位（真库，走完整 SQL + Go 复判）；
//   - 该判定在 **Go 侧**：store 包的非测试源码里不出现 system_suggestion，
//     也就是没有把 props_json 匹配下推成 LIKE。
func TestQASuggestionOrderDoesNotOccupy(t *testing.T) {
	t.Parallel()
	q := newQAStack(t)
	q.seedWorld(t)

	suggestion := &mechops.WorkOrder{
		OrderNo: "QA-SUGGEST-1", Title: "系统建议单",
		PrimaryResourceID: qaResID, ResourceIDsJSON: fmt.Sprintf("[%d]", qaResID),
		FaID: ptrU64(qaFaID), FaultFamily: biz.FaultFamilyUnreachable,
		LevelCode: mechops.LevelP3, Status: mechops.OrderPending,
		Dom: "dom:1", SectionCode: "S01", SiteCode: "SITE-1",
		ImpactScopeJSON: "[]", AttachmentsJSON: "[]", ReviewJSON: "{}",
		PropsJSON: `{"source":"system_suggestion"}`,
	}
	if err := q.db.Create(suggestion).Error; err != nil {
		t.Fatalf("seed suggestion order: %v", err)
	}
	if _, err := q.create(t, qaIncID, mechops.LevelP3, biz.DedupeBypass{}); err != nil {
		t.Fatalf("建议单占了判重位：err = %v（机器猜出来的单不该挡住人建的单）", err)
	}

	// 反向断言：判定不在 SQL 里。
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read store dir: %v", err)
	}
	scanned := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		body, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		scanned++
		if strings.Contains(string(body), "system_suggestion") {
			t.Fatalf("%s 里出现了 system_suggestion：判定被下推到 SQL 了"+
				"（TEXT 列无索引，LIKE 既慢又会误匹配）", name)
		}
	}
	if scanned < 10 {
		t.Fatalf("只扫到 %d 个非测试源文件，扫描没有真的发生", scanned)
	}
}

// ---------------------------------------------------------------------------
// ③ force 只放宽判重，且必须留痕
// ---------------------------------------------------------------------------

func TestQAForceSemantics(t *testing.T) {
	t.Parallel()
	q := newQAStack(t)
	q.seedWorld(t)
	first := q.mustCreate(t, qaIncID, mechops.LevelP3)

	// 理由不足 4 字 → 400 的 biz 载体（errs.ErrInvalid）。
	if _, err := q.create(t, qaIncID, mechops.LevelP3, biz.DedupeBypass{Force: true, Reason: "换班"}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("force + 2 字理由：err = %v, want errs.ErrInvalid", err)
	}

	// 理由够长 → 放行，diff 见事件 payload（raw 读库）。
	const reason = "换班交接：两个班组各留一张单"
	second, err := q.create(t, qaIncID, mechops.LevelP3, biz.DedupeBypass{Force: true, Reason: reason})
	if err != nil {
		t.Fatalf("force + 合法理由建单失败：%v", err)
	}
	if second.ID == first.ID {
		t.Fatal("force 之后仍然是同一张单")
	}
	var payload string
	if err := q.db.Raw(`SELECT payload_json FROM mechops_work_order_events
		WHERE order_id = ? AND event_type = ?`, second.ID, mechops.WOEventCreated).
		Scan(&payload).Error; err != nil {
		t.Fatalf("read created payload: %v", err)
	}
	var ev map[string]any
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		t.Fatalf("decode payload %q: %v", payload, err)
	}
	if ev["force"] != true {
		t.Fatalf("payload.force = %v, want true", ev["force"])
	}
	if ev["bypass_reason"] != reason {
		t.Fatalf("payload.bypass_reason = %v, want %q", ev["bypass_reason"], reason)
	}
	if fmt.Sprint(ev["duplicate_of"]) != fmt.Sprint(first.ID) {
		t.Fatalf("payload.duplicate_of = %v, want %d", ev["duplicate_of"], first.ID)
	}

	// force 不放宽关单门禁：force 建出的这一张，没写处置措施仍然关不掉。
	q.advanceToResolved(t, second.ID)
	q.label(t, qaIncID)
	if _, err := q.transit(t, second.ID, mechops.OrderClosed); !errors.Is(err, biz.ErrResolutionRequired) {
		t.Fatalf("force 建的单跳过了 resolution 门禁：err = %v（force 只放宽判重）", err)
	}
}

// ---------------------------------------------------------------------------
// ④ 门禁顺序与 details.blockers 全集
// ---------------------------------------------------------------------------

// TestQAGateOrderAndBlockers 三缺 → 缺标注 → 两道都补齐即放行（P1 未复盘可关单，
// 复盘降级为「关闭后 24h 内」→ 关单后仍可 SubmitReview）。
func TestQAGateOrderAndBlockers(t *testing.T) {
	t.Parallel()
	q := newQAStack(t)
	q.seedWorld(t)
	o := q.mustCreate(t, qaIncID, mechops.LevelP1) // P1：两道门禁都会命中（复盘不算）
	q.advanceToResolved(t, o.ID)

	assertGate := func(err error, primary string, blockers []string) {
		t.Helper()
		var gate *biz.CloseGateError
		if !errors.As(err, &gate) {
			t.Fatalf("err = %T(%v), want *biz.CloseGateError", err, err)
		}
		if gate.Primary != primary {
			t.Fatalf("primary = %q, want %q", gate.Primary, primary)
		}
		if strings.Join(gate.Blockers, ",") != strings.Join(blockers, ",") {
			t.Fatalf("blockers = %v, want %v（必须是全集，不能只报第一个）", gate.Blockers, blockers)
		}
		// 两个哨兵的映射：primary 决定 errors.Is 命中谁。
		if primary == biz.CloseBlockerResolution && !errors.Is(err, biz.ErrResolutionRequired) {
			t.Fatal("primary=resolution 时 errors.Is(ErrResolutionRequired) 必须为真")
		}
		if primary == biz.CloseBlockerLabel && !errors.Is(err, biz.ErrLabelRequired) {
			t.Fatal("primary=label 时 errors.Is(ErrLabelRequired) 必须为真")
		}
		if !errors.Is(err, errs.ErrConflict) {
			t.Fatal("两种 blocker 都必须 Is(errs.ErrConflict)（mapError 漏配时兜底 409 而不是 500）")
		}
	}

	_, err := q.transit(t, o.ID, mechops.OrderClosed)
	assertGate(err, biz.CloseBlockerResolution,
		[]string{biz.CloseBlockerResolution, biz.CloseBlockerLabel})

	_, err = q.transit(t, o.ID, mechops.OrderClosed, "已处置")
	assertGate(err, biz.CloseBlockerLabel, []string{biz.CloseBlockerLabel})

	// 打三问 → **P1 未复盘也能关单**。说明书 FR-405 的原话是「关闭后 24 小时内
	// 复盘」，复盘是关单后的欠账；review_missing 当门禁会把这句话变成
	// 「关闭前必须先复盘」，与 FR-405 的验收（逾期标记 / 复盘率可统计）冲突。
	q.label(t, qaIncID)
	if _, err := q.transit(t, o.ID, mechops.OrderClosed, "已处置"); err != nil {
		t.Fatalf("打三问后 P1 未复盘仍关不掉：%v（FR-405：复盘在关单后，不在关单前）", err)
	}

	// 关单之后 SubmitReview 仍然可用（它早就对 closed 放开），这是 FR-405 的
	// 「关闭后 24h 内复盘」在代码里的唯一入口 —— 门禁摘了，这条路径必须通。
	if _, err := q.svc.SubmitReview(context.Background(), qaScope(), o.ID, biz.ReviewInput{
		RootCauseClass: "power_module", Timeline: []string{"t0 发现", "t1 更换"}, SLAMet: true,
		Rework: biz.ReviewReworkNo, PartsUsed: &biz.PartsUsed{Status: biz.PartsStatusNone},
	}); err != nil {
		t.Fatalf("关单后 SubmitReview: %v（门禁摘了却提交不了复盘，等于把 FR-405 关死）", err)
	}
}

// ---------------------------------------------------------------------------
// ⑦ 故障起点的来源（Q-3 扩到告警单之后的两条口径）
// ---------------------------------------------------------------------------

// TestQAFaultStartedAtSource 量四件事（口径：有键 = 来源可考，无键 = 来源不可考）：
//  1. 不显式传 → 落库 = incident.first_fired_at，props 记 fault_started_source=incident；
//  2. **显式传 → 显式值赢**（不能被 incident 覆盖），且 props 里**没有**
//     fault_started_source 这个键（不是空串、不是 "caller"）；
//  3. 显式路径的 `props.source` 仍然存在（"这张单从哪来"与"故障起点从哪来"是两件事）；
//  4. 症状单那条路径不受影响（= symptom.first_fired_at + "symptom"，见
//     TestQASymptomOrderMapping）。
func TestQAFaultStartedAtSource(t *testing.T) {
	t.Parallel()
	q := newQAStack(t)
	const incID = uint64(63001)
	firstFired := time.Now().Add(-5 * time.Hour).Truncate(time.Second)
	q.seedIncident(t, incID, ptrU64(qaFaID), biz.FaultFamilyUnreachable, firstFired, qaResID)

	// 1) 默认：取告警首发时刻，来源可考。
	first := q.mustCreate(t, incID, mechops.LevelP3)
	row := q.rawOrder(t, first.ID)
	if row.FaultStartedAt == nil || row.FaultStartedAt.Unix() != firstFired.Unix() {
		t.Fatalf("默认 fault_started_at = %v, want %v（incident.first_fired_at）",
			row.FaultStartedAt, firstFired)
	}
	var props map[string]any
	if err := json.Unmarshal([]byte(row.PropsJSON), &props); err != nil {
		t.Fatalf("decode props: %v", err)
	}
	if props["fault_started_source"] != biz.FaultStartedSourceIncident {
		t.Fatalf("props.fault_started_source = %v, want %q",
			props["fault_started_source"], biz.FaultStartedSourceIncident)
	}
	if props["source"] != biz.OrderSourceAlert {
		t.Fatalf("props.source = %v, want %q", props["source"], biz.OrderSourceAlert)
	}

	// 2)(3) 显式传 → 显式值赢，且来源键必须**不存在**。
	explicit := time.Now().Add(-90 * time.Minute).Truncate(time.Second)
	id := incID
	second, err := q.svc.CreateOrder(context.Background(), qaScope(), &mechops.WorkOrder{
		IncidentID: &id, Title: "QA 显式起点", LevelCode: mechops.LevelP3,
		FaultStartedAt: &explicit,
	}, biz.DedupeBypass{Force: true, Reason: "QA 验显式故障起点不被覆盖"})
	if err != nil {
		t.Fatalf("显式传 fault_started_at 建单失败：%v", err)
	}
	row = q.rawOrder(t, second.ID)
	if row.FaultStartedAt == nil || row.FaultStartedAt.Unix() != explicit.Unix() {
		t.Fatalf("显式 fault_started_at 被覆盖：落库 %v, want %v",
			row.FaultStartedAt, explicit)
	}
	// 用 map[string]json.RawMessage 断言**键的存在性**：空串也会"存在"，所以
	// 必须查键、不能查值。这是"有键 = 来源可考"这条规则的唯一正确断言方式。
	rawProps := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(row.PropsJSON), &rawProps); err != nil {
		t.Fatalf("decode props: %v", err)
	}
	if got, exists := rawProps["fault_started_source"]; exists {
		t.Fatalf("显式传 fault_started_at 时 props 出现了 fault_started_source=%s；"+
			"裁定：显式值的来源不可考 → 必须**没有这个键**（不是空串、不是 caller）", got)
	}
	if _, exists := rawProps["source"]; !exists {
		t.Fatalf("显式路径把 props.source 一起删了（%s）：来源与故障起点是两件事", row.PropsJSON)
	}
	if got := string(rawProps["source"]); got != `"`+biz.OrderSourceAlert+`"` {
		t.Fatalf("显式路径 props.source = %s, want %q", got, biz.OrderSourceAlert)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 症状转单
// ---------------------------------------------------------------------------

// TestQASymptomOrderMapping 逐列对设计 §5.3 的映射表：
// incident_id = 症状行 id、fa_id/fault_family 继承、fault_started_at = first_fired_at、
// props.fault_started_source = symptom、resource_ids_json 锚点置首、status = pending。
func TestQASymptomOrderMapping(t *testing.T) {
	t.Parallel()
	q := newQAStack(t)
	anchor := qaResID
	firstFired := time.Now().Add(-36 * time.Hour).Truncate(time.Second)
	q.seedSymptom(t, qaSymID, biz.SymptomStatusOpen, firstFired,
		anchor, []uint64{qaRes2ID, qaRes3ID, qaRes2ID})

	out, err := q.svc.CreateOrderFromSymptom(context.Background(), qaScope(), qaSymID, biz.SymptomOrderInput{})
	if err != nil {
		t.Fatalf("症状转单失败：%v", err)
	}
	row := q.rawOrder(t, out.ID)
	if row.IncidentID == nil || *row.IncidentID != qaSymID {
		t.Fatalf("incident_id = %v, want %d（症状单的关联字段就是症状行 id）", row.IncidentID, qaSymID)
	}
	if row.FaID == nil || *row.FaID != qaFaID {
		t.Fatalf("fa_id = %v, want %d（从症状继承）", row.FaID, qaFaID)
	}
	if row.FaultFamily != biz.FaultFamilyUnreachable {
		t.Fatalf("fault_family = %q, want %q", row.FaultFamily, biz.FaultFamilyUnreachable)
	}
	if row.FaultStartedAt == nil || row.FaultStartedAt.Unix() != firstFired.Unix() {
		t.Fatalf("fault_started_at = %v, want %v（Q-3：用症状 first_fired_at，不用 now）",
			row.FaultStartedAt, firstFired)
	}
	if row.PrimaryResID != anchor {
		t.Fatalf("primary_resource_id = %d, want %d（锚点）", row.PrimaryResID, anchor)
	}
	var props map[string]any
	if err := json.Unmarshal([]byte(row.PropsJSON), &props); err != nil {
		t.Fatalf("decode props %q: %v", row.PropsJSON, err)
	}
	if props["source"] != biz.OrderSourceSymptom {
		t.Fatalf("props.source = %v, want %q", props["source"], biz.OrderSourceSymptom)
	}
	if props["fault_started_source"] != "symptom" {
		t.Fatalf("props.fault_started_source = %v, want symptom", props["fault_started_source"])
	}
	if props["symptom_id"] != float64(qaSymID) {
		t.Fatalf("props.symptom_id = %v, want %d", props["symptom_id"], qaSymID)
	}
	var ids []uint64
	if err := json.Unmarshal([]byte(row.ResourceIDsJSON), &ids); err != nil {
		t.Fatalf("decode resource_ids %q: %v", row.ResourceIDsJSON, err)
	}
	if len(ids) != 3 || ids[0] != anchor {
		t.Fatalf("resource_ids_json = %v, want 锚点置首且去重后 3 台", ids)
	}
	if out.Status != mechops.OrderPending {
		t.Fatalf("status = %q, want pending（建单即待派）", out.Status)
	}
}

// TestQASymptomOrderRespectsGates：转单受 24h 判重约束，且**不豁免**标注门禁。
func TestQASymptomOrderRespectsGates(t *testing.T) {
	t.Parallel()
	q := newQAStack(t)
	q.seedSymptom(t, qaSymID, biz.SymptomStatusOpen, time.Now().Add(-2*time.Hour), qaResID, []uint64{qaResID})

	first, err := q.svc.CreateOrderFromSymptom(context.Background(), qaScope(), qaSymID,
		biz.SymptomOrderInput{LevelCode: mechops.LevelP3})
	if err != nil {
		t.Fatalf("第一次转单失败：%v", err)
	}
	// 再转一次 → 判重拦住（设计 §5.5：一条症状能转多张，但要 force）。
	_, err = q.svc.CreateOrderFromSymptom(context.Background(), qaScope(), qaSymID,
		biz.SymptomOrderInput{LevelCode: mechops.LevelP3})
	if !errors.Is(err, biz.ErrOrderDuplicate) {
		t.Fatalf("同一症状第二次转单：err = %v, want ErrOrderDuplicate", err)
	}
	// force + 理由 → 放行。
	if _, err := q.svc.CreateOrderFromSymptom(context.Background(), qaScope(), qaSymID,
		biz.SymptomOrderInput{LevelCode: mechops.LevelP3, Force: true, BypassReason: "换班交接留两张单"}); err != nil {
		t.Fatalf("症状转单 force 失败：%v", err)
	}

	// 标注门禁**零代码覆盖**症状单：不给症状打三问就关不掉。
	q.advanceToResolved(t, first.ID)
	if _, err := q.transit(t, first.ID, mechops.OrderClosed, "已处置"); !errors.Is(err, biz.ErrLabelRequired) {
		t.Fatalf("症状单跳过了标注门禁：err = %v, want ErrLabelRequired"+
			"（关单门禁读 GetLabel(incident_id)，而 incident_id 就是症状行 id）", err)
	}
	q.label(t, qaSymID)
	if _, err := q.transit(t, first.ID, mechops.OrderClosed, "已处置"); err != nil {
		t.Fatalf("给症状打三问后仍关不掉：%v", err)
	}
}

// TestQASymptomResolvedRejected：resolved 症状拒绝转单（Q-4）。
func TestQASymptomResolvedRejected(t *testing.T) {
	t.Parallel()
	q := newQAStack(t)
	q.seedSymptom(t, qaSymID, biz.SymptomStatusResolved, time.Now().Add(-2*time.Hour), qaResID, []uint64{qaResID})

	_, err := q.svc.CreateOrderFromSymptom(context.Background(), qaScope(), qaSymID, biz.SymptomOrderInput{})
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("resolved 症状转单：err = %v, want errs.ErrConflict", err)
	}
	if errors.Is(err, biz.ErrOrderDuplicate) {
		t.Fatal("resolved 症状不该表现为判重 409")
	}
	// 不是症状行（普通设备告警 / 证据行）→ 404。
	const plainInc = qaIncID
	q.seedIncident(t, plainInc, ptrU64(qaFaID), biz.FaultFamilyUnreachable, time.Now(), qaResID)
	if _, err := q.svc.CreateOrderFromSymptom(context.Background(), qaScope(), plainInc, biz.SymptomOrderInput{}); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("拿普通告警当症状转单：err = %v, want errs.ErrNotFound", err)
	}
}
