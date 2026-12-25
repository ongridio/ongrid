package mechops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// FR-703 月度关账的测试替身
// ---------------------------------------------------------------------------

type samonthlyFA struct {
	FaRepo
	rows []*mechops.FunctionalAsset
}

func (f *samonthlyFA) ListFAs(_ context.Context, q FaQuery) ([]*mechops.FunctionalAsset, int64, error) {
	out := make([]*mechops.FunctionalAsset, 0, len(f.rows))
	for _, fa := range f.rows {
		if len(q.Domains) > 0 {
			ok := false
			for _, d := range q.Domains {
				if d == fa.Dom {
					ok = true
					break
				}
			}
			if !ok {
				continue
			}
		}
		out = append(out, fa)
	}
	return out, int64(len(out)), nil
}

type samonthlyHistory struct {
	FAStateHistoryRepo
	byFA map[uint64][]*mechops.FaStateHistory
}

func (h *samonthlyHistory) ListFAStateHistoryWindow(_ context.Context, faID uint64, from, to time.Time) ([]*mechops.FaStateHistory, error) {
	var out []*mechops.FaStateHistory
	var prev *mechops.FaStateHistory
	for _, r := range h.byFA[faID] {
		if r.OccurredAt.After(from) {
			if !r.OccurredAt.After(to) {
				out = append(out, r)
			}
			continue
		}
		if prev == nil || r.OccurredAt.After(prev.OccurredAt) {
			prev = r
		}
	}
	if prev != nil {
		out = append([]*mechops.FaStateHistory{prev}, out...)
	}
	return out, nil
}

type fakeSAMonthlyRepo struct {
	mu        sync.Mutex
	rows      map[string]*mechops.SAMonthlyClosing
	nextID    uint64
	createErr error
	// getHook / createHook 用来注入并发冲突（第 1 次 Get 说没有，Create 说冲突，
	// 第 2 次 Get 读到别人写的那行）。
	getCalls int
	onGet    func(call int) (*mechops.SAMonthlyClosing, error)
}

func newFakeSAMonthlyRepo() *fakeSAMonthlyRepo {
	return &fakeSAMonthlyRepo{rows: map[string]*mechops.SAMonthlyClosing{}}
}

func samonthlyKey(month, scopeKey string) string { return month + "|" + scopeKey }

func (f *fakeSAMonthlyRepo) GetSAMonthlyClosing(_ context.Context, month, scopeKey string) (*mechops.SAMonthlyClosing, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	if f.onGet != nil {
		return f.onGet(f.getCalls)
	}
	if row, ok := f.rows[samonthlyKey(month, scopeKey)]; ok {
		cp := *row
		return &cp, nil
	}
	return nil, fmt.Errorf("%w: sa monthly closing %s/%s", errs.ErrNotFound, month, scopeKey)
}

func (f *fakeSAMonthlyRepo) CreateSAMonthlyClosing(_ context.Context, c *mechops.SAMonthlyClosing) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return f.createErr
	}
	k := samonthlyKey(c.Month, c.ScopeKey)
	if _, exists := f.rows[k]; exists {
		return fmt.Errorf("%w: duplicate sa monthly closing", errs.ErrConflict)
	}
	f.nextID++
	c.ID = f.nextID
	cp := *c
	f.rows[k] = &cp
	return nil
}

// samonthlyTestService 装配两个中心各一台 FA + 全月 normal 的状态流水。
func samonthlyTestService(t *testing.T) (*Service, *fakeSAMonthlyRepo, time.Time, time.Time) {
	t.Helper()
	const month = "2025-11"
	from := time.Date(2025, 11, 1, 0, 0, 0, 0, time.Local)
	to := time.Date(2025, 12, 1, 0, 0, 0, 0, time.Local)
	fas := []*mechops.FunctionalAsset{
		{ID: 1, FaCode: "FA-A", FaType: "tunnel", Dom: "dom-a", State: mechops.FaStateNormal},
		{ID: 2, FaCode: "FA-B", FaType: "tunnel", Dom: "dom-b", State: mechops.FaStateNormal},
	}
	hist := &samonthlyHistory{byFA: map[uint64][]*mechops.FaStateHistory{
		1: {{ID: 11, FunctionalAssetID: 1, ToState: mechops.FaStateNormal, OccurredAt: from}},
		2: {{ID: 12, FunctionalAssetID: 2, ToState: mechops.FaStateNormal, OccurredAt: from}},
	}}
	monthly := newFakeSAMonthlyRepo()
	svc := New(Options{
		FA:             &samonthlyFA{rows: fas},
		FAStateHistory: hist,
		SAMonthly:      monthly,
	})
	return svc, monthly, from, to
}

func TestSAMonthlyCloseRejectsInvalidMonthAndFuture(t *testing.T) {
	svc, _, _, _ := samonthlyTestService(t)
	ctx := context.Background()
	bad := []string{"", "2026-1", "2026-13", "2026-00", "26-01", "2026/12", "abcd-ef", "2026-12-01", "-001-01"}
	for _, m := range bad {
		if _, err := svc.CloseMonthlySA(ctx, superScope(), m); !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("CloseMonthlySA(%q) err = %v, want invalid", m, err)
		}
		if _, err := svc.GetMonthlyClosing(ctx, superScope(), m); !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("GetMonthlyClosing(%q) err = %v, want invalid", m, err)
		}
	}
	// 未来月份：起点晚于 now+1 个月 → 400 invalid。取当前月 +3 个月，保证
	// 不会被月末 AddDate 归一化吃掉边界。
	now := time.Now()
	future := time.Date(now.Year(), now.Month()+3, 1, 0, 0, 0, 0, time.Local).Format("2006-01")
	if _, err := svc.CloseMonthlySA(ctx, superScope(), future); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("future month %s err = %v, want invalid", future, err)
	}
	// 当月允许关闭（验收需要当前环境可用）。
	current := now.Format("2006-01")
	if _, err := svc.CloseMonthlySA(ctx, superScope(), current); err != nil {
		t.Fatalf("current month %s rejected: %v", current, err)
	}
}

func TestSAMonthlyCloseWindowScopeIdempotentAndIsolation(t *testing.T) {
	svc, _, from, to := samonthlyTestService(t)
	ctx := context.Background()
	const month = "2025-11"

	// 超管关账：作用域键 "all"，窗口为本地时区该月 [1 日 00:00, 次月 1 日 00:00)。
	v, err := svc.CloseMonthlySA(ctx, superScope(), month)
	if err != nil {
		t.Fatalf("CloseMonthlySA: %v", err)
	}
	if v.AlreadyClosed {
		t.Fatal("first close: already_closed = true, want false")
	}
	if v.ScopeKey != "all" {
		t.Fatalf("scope_key = %q, want all", v.ScopeKey)
	}
	if !v.WindowFrom.Equal(from) || !v.WindowTo.Equal(to) {
		t.Fatalf("window = %v..%v, want %v..%v（本地时区该月边界）", v.WindowFrom, v.WindowTo, from, to)
	}
	if v.WindowFrom.Hour() != 0 || v.WindowFrom.Minute() != 0 || v.WindowFrom.Second() != 0 ||
		v.WindowFrom.Location() != time.Local {
		t.Fatalf("window_from = %v, want local midnight", v.WindowFrom)
	}
	if v.ClosedBy != "ops" || v.ClosedAt.IsZero() {
		t.Fatalf("closed_by/at = %q/%v, want ops/non-zero", v.ClosedBy, v.ClosedAt)
	}
	if v.Report.Total != 2 || len(v.Report.Items) != 2 || len(v.Report.Ranking) != 2 {
		t.Fatalf("report total=%d items=%d ranking=%d, want 2/2/2", v.Report.Total, len(v.Report.Items), len(v.Report.Ranking))
	}

	// 幂等：第二次返回既有快照（already_closed=true），closed_at/payload 不变。
	firstClosedAt := v.ClosedAt
	v2, err := svc.CloseMonthlySA(ctx, superScope(), month)
	if err != nil {
		t.Fatalf("second CloseMonthlySA: %v", err)
	}
	if !v2.AlreadyClosed {
		t.Fatal("second close: already_closed = false, want true")
	}
	if !v2.ClosedAt.Equal(firstClosedAt) {
		t.Fatalf("second close changed closed_at: %v -> %v（关账不可覆盖）", firstClosedAt, v2.ClosedAt)
	}
	if v2.Report.Total != 2 {
		t.Fatalf("second close report total = %d, want 2 (既有快照)", v2.Report.Total)
	}

	// 作用域隔离：dom-a 调用只能看到 dom-a 的 FA，且读不到超管的 "all" 快照。
	scA := Scope{UserID: 3, UserName: "alice", Role: RoleOperator, Domains: []string{"dom-a"}}
	va, err := svc.CloseMonthlySA(ctx, scA, month)
	if err != nil {
		t.Fatalf("CloseMonthlySA(dom-a): %v", err)
	}
	if va.ScopeKey != "dom-a" || va.AlreadyClosed {
		t.Fatalf("dom-a scope=%q already=%v, want dom-a/false", va.ScopeKey, va.AlreadyClosed)
	}
	if va.Report.Total != 1 || len(va.Report.Items) != 1 || va.Report.Items[0].FaCode != "FA-A" {
		t.Fatalf("dom-a report items = %+v, want only FA-A", va.Report.Items)
	}
	if va.ClosedBy != "alice" {
		t.Fatalf("closed_by = %q, want alice", va.ClosedBy)
	}

	// dom-b 非超管读不到 dom-a 的关账（按自己的 scope_key 点查 → 404）。
	scB := Scope{UserID: 4, UserName: "bob", Role: RoleOperator, Domains: []string{"dom-b"}}
	if _, err := svc.GetMonthlyClosing(ctx, scB, month); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("dom-b read before close err = %v, want ErrNotFound", err)
	}
	// 非超管也读不到超管的 all。
	if _, err := svc.GetMonthlyClosing(ctx, scA, month); err != nil {
		t.Fatalf("dom-a read own closing: %v", err)
	}
	// 多中心：排序后逗号拼接。
	scAB := Scope{UserID: 5, Role: RoleOperator, Domains: []string{"dom-b", "dom-a"}}
	vab, err := svc.CloseMonthlySA(ctx, scAB, month)
	if err != nil {
		t.Fatalf("CloseMonthlySA(dom-a,dom-b): %v", err)
	}
	if vab.ScopeKey != "dom-a,dom-b" {
		t.Fatalf("multi-centre scope_key = %q, want dom-a,dom-b", vab.ScopeKey)
	}
	if vab.Report.Total != 2 {
		t.Fatalf("multi-centre report total = %d, want 2", vab.Report.Total)
	}

	// 零中心非超管 fail-closed：不含任何 FA。
	scZero := Scope{UserID: 6, Role: RoleOperator}
	vz, err := svc.CloseMonthlySA(ctx, scZero, month)
	if err != nil {
		t.Fatalf("CloseMonthlySA(zero-centre): %v", err)
	}
	if vz.ScopeKey != "" || vz.Report.Total != 0 {
		t.Fatalf("zero-centre scope=%q total=%d, want \"\"/0（fail-closed）", vz.ScopeKey, vz.Report.Total)
	}
}

func TestSAMonthlyClosingReportRankingRoundTripAndFreeze(t *testing.T) {
	const month = "2025-10"
	from := time.Date(2025, 10, 1, 0, 0, 0, 0, time.Local)
	to := time.Date(2025, 11, 1, 0, 0, 0, 0, time.Local)
	span := to.Sub(from)
	fas := []*mechops.FunctionalAsset{
		{ID: 1, FaCode: "FA-HIGH", FaType: "tunnel", Dom: "dom-a", State: mechops.FaStateNormal},
		{ID: 2, FaCode: "FA-LOW", FaType: "tunnel", Dom: "dom-a", State: mechops.FaStateNormal},
	}
	hist := &samonthlyHistory{byFA: map[uint64][]*mechops.FaStateHistory{
		1: {{ID: 1, FunctionalAssetID: 1, ToState: mechops.FaStateNormal, OccurredAt: from}},
		2: {
			{ID: 2, FunctionalAssetID: 2, ToState: mechops.FaStateNormal, OccurredAt: from},
			// 最后 10% 时间 unknown → 可信度 90% < 95，不参与排名。
			{ID: 3, FunctionalAssetID: 2, ToState: mechops.FaStateUnknown, OccurredAt: from.Add(span * 9 / 10)},
		},
	}}
	monthly := newFakeSAMonthlyRepo()
	svc := New(Options{
		FA:             &samonthlyFA{rows: fas},
		FAStateHistory: hist,
		SAMonthly:      monthly,
	})
	ctx := context.Background()

	closed, err := svc.CloseMonthlySA(ctx, superScope(), month)
	if err != nil {
		t.Fatalf("CloseMonthlySA: %v", err)
	}
	// FA1 100% normal → 排名第 1；FA2 可信度 90 → 不参与排名，但仍在 items 里。
	if len(closed.Report.Ranking) != 1 || closed.Report.Ranking[0].FAID != 1 {
		t.Fatalf("ranking = %+v, want only FA 1", closed.Report.Ranking)
	}
	if closed.Report.Ranking[0].AvailabilityPct == nil || *closed.Report.Ranking[0].AvailabilityPct != 100 {
		t.Fatalf("ranking[0].availability_pct = %v, want 100", closed.Report.Ranking[0].AvailabilityPct)
	}
	var low *FAAvailability
	for i := range closed.Report.Items {
		if closed.Report.Items[i].FAID == 2 {
			low = &closed.Report.Items[i]
		}
	}
	if low == nil || low.RankingEligible || low.RankingExcludedReason != RankingExcludedLowTrust {
		t.Fatalf("low-trust item = %+v, want excluded data_trust_below_threshold", low)
	}

	// 读回：排名/可信度/汇总字段与关账时逐项一致（快照保存与读回一致）。
	got, err := svc.GetMonthlyClosing(ctx, superScope(), month)
	if err != nil {
		t.Fatalf("GetMonthlyClosing: %v", err)
	}
	if !got.AlreadyClosed {
		t.Fatal("GetMonthlyClosing already_closed = false, want true")
	}
	if got.Report.Total != closed.Report.Total || len(got.Report.Items) != len(closed.Report.Items) ||
		len(got.Report.Ranking) != len(closed.Report.Ranking) {
		t.Fatalf("round trip report differs: got %+v want %+v", got.Report, closed.Report)
	}
	// 比较 JSON 形态（指针字段、时间、排名逐字节一致）。
	a, _ := json.Marshal(closed.Report)
	b, _ := json.Marshal(got.Report)
	if string(a) != string(b) {
		t.Fatalf("report round trip JSON differs:\n got  %s\n want %s", b, a)
	}

	// 冻结：关账之后补录一条流水把 FA1 改成 down，再次 Close 仍是旧快照。
	hist.muAppend(1, &mechops.FaStateHistory{
		ID: 99, FunctionalAssetID: 1, ToState: mechops.FaStateDown,
		OccurredAt: from.Add(span / 2),
	})
	again, err := svc.CloseMonthlySA(ctx, superScope(), month)
	if err != nil {
		t.Fatalf("CloseMonthlySA after mutation: %v", err)
	}
	if !again.AlreadyClosed {
		t.Fatal("re-close already_closed = false, want true")
	}
	if again.Report.Ranking[0].AvailabilityPct == nil || *again.Report.Ranking[0].AvailabilityPct != 100 {
		t.Fatalf("re-close recomputed report: ranking[0]=%+v, want frozen 100", again.Report.Ranking[0])
	}

	// 响应 JSON 字段名检查：already_closed 与 report.ranking 平铺在约定位置。
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal view: %v", err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal view: %v", err)
	}
	for _, key := range []string{"month", "scope_key", "window_from", "window_to", "report", "closed_by", "closed_at", "already_closed"} {
		if _, ok := obj[key]; !ok {
			t.Errorf("view JSON missing key %q", key)
		}
	}
	if !strings.Contains(string(obj["report"]), `"ranking"`) {
		t.Errorf("report JSON missing ranking: %s", obj["report"])
	}
}

// muAppend 在测试里给假流水追加一条（模拟关账后数据变化）。
func (h *samonthlyHistory) muAppend(faID uint64, row *mechops.FaStateHistory) {
	h.byFA[faID] = append(h.byFA[faID], row)
}

func TestSAMonthlyCloseConflictRereadsExisting(t *testing.T) {
	svc, monthly, _, _ := samonthlyTestService(t)
	ctx := context.Background()
	const month = "2025-11"
	// 并发场景：第一次 Get 说没有；Create 时另一次请求已经写入 → ErrConflict；
	// 第二次 Get 读到既有行。
	existing := &mechops.SAMonthlyClosing{
		ID: 77, Month: month, ScopeKey: "all",
		WindowFrom: time.Date(2025, 11, 1, 0, 0, 0, 0, time.Local),
		WindowTo:   time.Date(2025, 12, 1, 0, 0, 0, 0, time.Local),
		Payload:    `{"total":1,"items":[],"ranking":[]}`,
		ClosedBy:   "winner",
		ClosedAt:   time.Now().Add(-time.Minute),
	}
	monthly.onGet = func(call int) (*mechops.SAMonthlyClosing, error) {
		if call == 1 {
			return nil, fmt.Errorf("%w: not yet", errs.ErrNotFound)
		}
		cp := *existing
		return &cp, nil
	}
	monthly.createErr = fmt.Errorf("%w: duplicate", errs.ErrConflict)
	v, err := svc.CloseMonthlySA(ctx, superScope(), month)
	if err != nil {
		t.Fatalf("CloseMonthlySA conflict: %v", err)
	}
	if !v.AlreadyClosed {
		t.Fatal("conflict result already_closed = false, want true")
	}
	if v.ClosedBy != "winner" || v.Report.Total != 1 {
		t.Fatalf("conflict result = %+v, want existing winner snapshot", v)
	}
}

func TestSAMonthlyNotWiredAndAutoWiredFromFA(t *testing.T) {
	ctx := context.Background()
	bare := New(Options{})
	if _, err := bare.CloseMonthlySA(ctx, superScope(), "2025-11"); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("unwired Close err = %v, want ErrNotWiredYet", err)
	}
	if _, err := bare.GetMonthlyClosing(ctx, superScope(), "2025-11"); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("unwired Get err = %v, want ErrNotWiredYet", err)
	}

	// FA 端口同时实现 SAMonthlyRepo（生产 *store.Repo 即如此）：Options 不显式
	// 传 SAMonthly 也应在 newService 自动接上。
	from := time.Date(2025, 11, 1, 0, 0, 0, 0, time.Local)
	to := time.Date(2025, 12, 1, 0, 0, 0, 0, time.Local)
	combined := &samonthlyCombinedFA{
		samonthlyFA: &samonthlyFA{rows: []*mechops.FunctionalAsset{
			{ID: 1, FaCode: "FA-A", FaType: "tunnel", Dom: "dom-a", State: mechops.FaStateNormal},
		}},
		repo: newFakeSAMonthlyRepo(),
	}
	svc := New(Options{
		FA: combined,
		FAStateHistory: &samonthlyHistory{byFA: map[uint64][]*mechops.FaStateHistory{
			1: {{ID: 1, FunctionalAssetID: 1, ToState: mechops.FaStateNormal, OccurredAt: from}},
		}},
	})
	v, err := svc.CloseMonthlySA(ctx, superScope(), "2025-11")
	if err != nil {
		t.Fatalf("auto-wired Close: %v", err)
	}
	if !v.WindowFrom.Equal(from) || !v.WindowTo.Equal(to) || v.Report.Total != 1 {
		t.Fatalf("auto-wired result = %+v", v)
	}
}

type samonthlyCombinedFA struct {
	*samonthlyFA
	repo *fakeSAMonthlyRepo
}

func (c *samonthlyCombinedFA) GetSAMonthlyClosing(ctx context.Context, month, scopeKey string) (*mechops.SAMonthlyClosing, error) {
	return c.repo.GetSAMonthlyClosing(ctx, month, scopeKey)
}

func (c *samonthlyCombinedFA) CreateSAMonthlyClosing(ctx context.Context, row *mechops.SAMonthlyClosing) error {
	return c.repo.CreateSAMonthlyClosing(ctx, row)
}
