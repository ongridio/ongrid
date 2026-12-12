package mechops

// ---------------------------------------------------------------------------
// T-34 验收（一）：scope 并集与上限、check_items 闭集、终态派生四例、
// write_verify 矩阵、坏 JSON 降级
//
// 这个文件里的每一条都对应设计文档里一个**会真出错**的点：
//
//	① scope 全空 = 400（不许退化成扫全网）
//	② scope 是并集 + 上限截断（不是报错）
//	③ check_items 四型闭集 + code 唯一 + metric 必须有 target
//	④ 终态：completed / abnormal / failed / failed(missing_required)
//	⑤ write_verify 三条分支（关 / dry-run / 未装配端口）
//	⑥ 坏 JSON 只废掉那一项/那个计划，**绝不 panic**
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// scope 解析用的最小替身
// ---------------------------------------------------------------------------

// fakeInspectionResourceRepo 只实现 ListResources（scope 解析唯一的读入口）。
type fakeInspectionResourceRepo struct {
	ResourceRepo
	rows []*mechops.Resource
}

func (f *fakeInspectionResourceRepo) ListResources(_ context.Context, q ResourceQuery) ([]*mechops.Resource, int64, error) {
	inIDs := func(id uint64) bool {
		if len(q.IDs) == 0 {
			return true
		}
		for _, v := range q.IDs {
			if v == id {
				return true
			}
		}
		return false
	}
	inSites := func(site uint64) bool {
		if len(q.SiteIDs) == 0 {
			return true
		}
		for _, v := range q.SiteIDs {
			if v == site {
				return true
			}
		}
		return false
	}
	matched := make([]*mechops.Resource, 0, len(f.rows))
	for _, r := range f.rows {
		if !inIDs(r.ID) || !inSites(r.SiteID) {
			continue
		}
		if q.ResourceType != "" && r.ResourceType != q.ResourceType {
			continue
		}
		if q.SectionCode != "" && r.SectionCode != q.SectionCode {
			continue
		}
		matched = append(matched, r)
	}
	total := int64(len(matched))
	// 分页：与 store 同语义（Offset / PageSize）。
	if q.PageSize <= 0 {
		q.Page = Page{Page: 1, PageSize: 20}
	}
	q.Page.Normalize()
	start := q.Offset()
	if start >= len(matched) {
		return nil, total, nil
	}
	end := start + q.PageSize
	if end > len(matched) {
		end = len(matched)
	}
	return matched[start:end], total, nil
}

// fakeInspectionFaRepo 只实现 ListMembersByFAIDs（scope 的 fa_ids 选择器）。
type fakeInspectionFaRepo struct {
	FaRepo
	members map[uint64][]uint64 // fa_id → resource_id
}

func (f *fakeInspectionFaRepo) ListMembersByFAIDs(_ context.Context, faIDs []uint64) ([]*mechops.FaMember, error) {
	out := make([]*mechops.FaMember, 0, len(faIDs))
	for _, fa := range faIDs {
		for _, rid := range f.members[fa] {
			out = append(out, &mechops.FaMember{FaID: fa, ResourceID: rid})
		}
	}
	return out, nil
}

func newInspectionService(opts ...func(*Options)) *Service {
	o := Options{
		Inspections: newFakeInspectionRepo(),
		Log:         testLogger(),
	}
	for _, fn := range opts {
		fn(&o)
	}
	return New(o)
}

// ---------------------------------------------------------------------------
// ① / ② scope
// ---------------------------------------------------------------------------

func TestParseInspectionScopeRejectsEmpty(t *testing.T) {
	// 全空 JSON 对象与全空选择器是同一件事。
	for _, raw := range []string{`{}`, `{"resource_ids":[],"section_code":"  "}`} {
		scope, err := ParseInspectionScope(raw)
		if err != nil {
			t.Fatalf("解析 %s 不该失败（空是合法 JSON，非法的是「什么都选」）: %v", raw, err)
		}
		if !scope.IsEmpty() {
			t.Fatalf("%s 应判为空 scope", raw)
		}
		if _, err := ValidateInspectionScope(scope); err == nil {
			t.Fatalf("%s 全空 scope 必须被拒（空 = 扫全网）", raw)
		} else if !strings.Contains(err.Error(), "mechops.empty_scope") {
			t.Fatalf("错误码必须是 mechops.empty_scope，got %v", err)
		}
	}
}

func TestParseInspectionScopeBadJSONDoesNotPanic(t *testing.T) {
	for _, raw := range []string{``, `   `, `{`, `[1,2,3]`, `null`, `{"resource_ids":"x"}`} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("坏 scope_json %q 让解析 panic 了：%v（一次 panic 会让整个调度循环停摆）", raw, r)
				}
			}()
			if _, err := ParseInspectionScope(raw); err == nil {
				t.Fatalf("坏 scope_json %q 必须返回错误", raw)
			}
		}()
	}
}

func TestValidateInspectionScopeNormalizes(t *testing.T) {
	scope, err := ValidateInspectionScope(InspectionScope{
		ResourceIDs:   []uint64{3, 1, 3, 0},
		ResourceTypes: []string{" camera ", "camera", ""},
		SectionCode:   "  TUN-A ",
	})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if len(scope.ResourceIDs) != 2 || scope.ResourceIDs[0] != 1 || scope.ResourceIDs[1] != 3 {
		t.Fatalf("resource_ids 应去重升序且丢掉 0，got %v", scope.ResourceIDs)
	}
	if len(scope.ResourceTypes) != 1 || scope.ResourceTypes[0] != "camera" {
		t.Fatalf("resource_types 应去空白去重，got %v", scope.ResourceTypes)
	}
	if scope.SectionCode != "TUN-A" {
		t.Fatalf("section_code 应去空白，got %q", scope.SectionCode)
	}
}

func TestResolveInspectionScopeIsUnion(t *testing.T) {
	resources := &fakeInspectionResourceRepo{rows: []*mechops.Resource{
		{ID: 1, ResourceType: "camera", SectionCode: "TUN-A", SiteID: 10},
		{ID: 2, ResourceType: "camera", SectionCode: "TUN-B", SiteID: 20},
		{ID: 3, ResourceType: "switch", SectionCode: "TUN-A", SiteID: 11},
		{ID: 4, ResourceType: "sensor", SectionCode: "TUN-C", SiteID: 21},
		{ID: 5, ResourceType: "camera", SectionCode: "TUN-C", SiteID: 21},
	}}
	svc := newInspectionService(func(o *Options) {
		o.Resources = resources
		o.Sites = &fakeSiteRepo{sites: map[uint64]*mechops.Site{
			10: {ID: 10, SiteCode: "S-10"},
			11: {ID: 11, SiteCode: "S-11"},
			20: {ID: 20, SiteCode: "S-20"},
			21: {ID: 21, SiteCode: "S-21"},
		}}
		o.FA = &fakeInspectionFaRepo{members: map[uint64][]uint64{7: {4}}}
	})

	// section=TUN-A（1,3）∪ resource_types=camera（1,2,5）∪ site_ids=[20]（2）∪ fa_ids=[7]（4）
	got, err := svc.ResolveInspectionScope(context.Background(), InspectionScope{
		SectionCode:   "TUN-A",
		ResourceTypes: []string{"camera"},
		SiteIDs:       []uint64{20},
		FaIDs:         []uint64{7},
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	want := []uint64{1, 3, 2, 5, 4}
	if len(got.ResourceIDs) != len(want) {
		t.Fatalf("并集 = %v, want %v", got.ResourceIDs, want)
	}
	seen := map[uint64]bool{}
	for _, id := range got.ResourceIDs {
		seen[id] = true
	}
	for _, id := range want {
		if !seen[id] {
			t.Fatalf("并集缺 %d：%v", id, got.ResourceIDs)
		}
	}
	if got.Truncated {
		t.Fatal("5 台设备不该被截断")
	}
	if len(got.Degraded) != 0 {
		t.Fatalf("不该有 degraded，got %v", got.Degraded)
	}
}

func TestResolveInspectionScopeTruncatesInsteadOfFailing(t *testing.T) {
	rows := make([]*mechops.Resource, 0, InspectionScopeMaxResources+50)
	for i := 1; i <= InspectionScopeMaxResources+50; i++ {
		rows = append(rows, &mechops.Resource{ID: uint64(i), ResourceType: "camera", SectionCode: "TUN-A"})
	}
	svc := newInspectionService(func(o *Options) { o.Resources = &fakeInspectionResourceRepo{rows: rows} })

	got, err := svc.ResolveInspectionScope(context.Background(), InspectionScope{SectionCode: "TUN-A"})
	if err != nil {
		t.Fatalf("超上限**不该报错**（运维配了大范围不该让整个计划失败）: %v", err)
	}
	if len(got.ResourceIDs) != InspectionScopeMaxResources {
		t.Fatalf("应截断到 %d 台，got %d", InspectionScopeMaxResources, len(got.ResourceIDs))
	}
	if !got.Truncated {
		t.Fatal("truncated 必须为 true")
	}
	if len(got.Degraded) != 1 || got.Degraded[0] != mechops.InspectionDegradedScopeTruncated {
		t.Fatalf("degraded 应含 %s，got %v", mechops.InspectionDegradedScopeTruncated, got.Degraded)
	}
}

func TestResolveInspectionScopeReportsMissingResource(t *testing.T) {
	svc := newInspectionService(func(o *Options) {
		o.Resources = &fakeInspectionResourceRepo{rows: []*mechops.Resource{{ID: 1, ResourceType: "camera"}}}
	})
	got, err := svc.ResolveInspectionScope(context.Background(), InspectionScope{ResourceIDs: []uint64{1, 99}})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(got.ResourceIDs) != 1 || got.ResourceIDs[0] != 1 {
		t.Fatalf("不存在的设备应被跳过，got %v", got.ResourceIDs)
	}
	found := false
	for _, d := range got.Degraded {
		if d == mechops.InspectionDegradedResourceMissing {
			found = true
		}
	}
	if !found {
		t.Fatalf("degraded 应含 %s，got %v", mechops.InspectionDegradedResourceMissing, got.Degraded)
	}
}

// ---------------------------------------------------------------------------
// ③ check_items
// ---------------------------------------------------------------------------

func TestValidateCheckItemsClosedSet(t *testing.T) {
	cases := []struct {
		name  string
		items []CheckItem
		ok    bool
	}{
		{"空数组", nil, false},
		{"缺 code", []CheckItem{{Type: mechops.InspectionItemManual}}, false},
		{"重复 code", []CheckItem{
			{Code: "a", Type: mechops.InspectionItemManual},
			{Code: "a", Type: mechops.InspectionItemPhoto},
		}, false},
		{"type 不在闭集", []CheckItem{{Code: "a", Type: "auto"}}, false},
		{"metric 缺 target", []CheckItem{{Code: "a", Type: mechops.InspectionItemMetric}}, false},
		{"metric 缺 resource_type", []CheckItem{
			{Code: "a", Type: mechops.InspectionItemMetric, Target: &CheckTarget{MetricName: "online"}},
		}, false},
		{"四型齐全", []CheckItem{
			{Code: "m", Type: mechops.InspectionItemMetric, Target: &CheckTarget{ResourceType: "camera", MetricName: "online"}},
			{Code: "p", Type: mechops.InspectionItemPhoto},
			{Code: "h", Type: mechops.InspectionItemManual, Required: true},
			{Code: "w", Type: mechops.InspectionItemWriteVerify},
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ValidateCheckItems(c.items)
			if c.ok && err != nil {
				t.Fatalf("应通过，got %v", err)
			}
			if !c.ok && err == nil {
				t.Fatal("应被拒绝")
			}
			if !c.ok && !strings.Contains(err.Error(), errs.ErrInvalid.Error()) {
				t.Fatalf("必须是 invalid（→ 400），got %v", err)
			}
		})
	}
}

func TestValidateCheckItemsCapsAtHundred(t *testing.T) {
	items := make([]CheckItem, 0, InspectionCheckItemsMax+1)
	for i := 0; i <= InspectionCheckItemsMax; i++ {
		items = append(items, CheckItem{Code: fmt.Sprintf("c%d", i), Type: mechops.InspectionItemManual})
	}
	if _, err := ValidateCheckItems(items); err == nil {
		t.Fatal("超过 100 项必须被拒绝")
	}
	if _, err := ValidateCheckItems(items[:InspectionCheckItemsMax]); err != nil {
		t.Fatalf("100 项应通过，got %v", err)
	}
}

func TestParseCheckItemsBadJSONDoesNotPanic(t *testing.T) {
	for _, raw := range []string{``, `{`, `[1]`, `"x"`} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("坏 check_items_json %q 让解析 panic 了：%v", raw, r)
				}
			}()
			if _, err := ParseCheckItems(raw); err == nil {
				t.Fatalf("坏 check_items_json %q 必须返回错误", raw)
			}
		}()
	}
}

// ---------------------------------------------------------------------------
// ④ 终态派生（四例 + 两条例外）
// ---------------------------------------------------------------------------

func TestDeriveInspectionOutcomeStates(t *testing.T) {
	svc := newInspectionService()
	items := []CheckItem{
		{Code: "a", Type: mechops.InspectionItemManual, Required: true},
		{Code: "b", Type: mechops.InspectionItemPhoto, Required: false},
	}
	plan := &mechops.InspectionPlan{ID: 1, PlanCode: "P1", Name: "P1"}

	cases := []struct {
		name    string
		results []CheckResult
		state   string
		reason  string
	}{
		{
			name: "全部正常 → completed",
			results: []CheckResult{
				{Code: "a", State: mechops.InspectionResultOK},
				{Code: "b", State: mechops.InspectionResultOK},
			},
			state: mechops.InspectionCompleted,
		},
		{
			name: "有异常 → abnormal（**不是 failed**：找到问题是巡检成功）",
			results: []CheckResult{
				{Code: "a", State: mechops.InspectionResultOK},
				{Code: "b", State: mechops.InspectionResultAbnormal, Detail: "3 号机离线"},
			},
			state: mechops.InspectionAbnormal,
		},
		{
			name: "单项执行失败 → failed",
			results: []CheckResult{
				{Code: "a", State: mechops.InspectionResultFailed, Detail: "采集不可达"},
				{Code: "b", State: mechops.InspectionResultOK},
			},
			state:  mechops.InspectionFailed,
			reason: "item_failed:a",
		},
		{
			name:    "必填项缺失 → failed(missing_required_items)",
			results: []CheckResult{{Code: "b", State: mechops.InspectionResultOK}},
			state:   mechops.InspectionFailed,
			reason:  mechops.InspectionReasonMissingRequiredItems,
		},
		{
			name:    "非必填项缺失 → completed（skipped，不影响结论）",
			results: []CheckResult{{Code: "a", State: mechops.InspectionResultOK}},
			state:   mechops.InspectionCompleted,
		},
	}

	now := time.Now()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := svc.deriveInspectionOutcome(context.Background(), plan, items, true, []uint64{1}, c.results,
				mechops.InspectionSourceH5Offline, now, now)
			if out.State != c.state {
				t.Fatalf("state = %q, want %q（results=%v）", out.State, c.state, out.Results)
			}
			if out.StateReason != c.reason {
				t.Fatalf("reason = %q, want %q", out.StateReason, c.reason)
			}
			if !strings.Contains(out.ReportMd, "| a |") {
				t.Fatalf("报告里必须出现计划项 a：\n%s", out.ReportMd)
			}
			if strings.TrimSpace(out.ReportMd) == "" {
				t.Fatal("report_md 不能为空（正文是 T-35 的载体）")
			}
			// 派生的 state 必须能进状态机（终态闭集）。
			if !CanTransitionInspectionRun(mechops.InspectionRunning, out.State) {
				t.Fatalf("派生出 %q 但 running 没有这条出边", out.State)
			}
		})
	}
}

func TestDeriveInspectionOutcomeKeepsUnknownItemButDoesNotCountIt(t *testing.T) {
	svc := newInspectionService()
	items := []CheckItem{{Code: "a", Type: mechops.InspectionItemManual, Required: true}}
	plan := &mechops.InspectionPlan{ID: 1, PlanCode: "P1"}
	now := time.Now()

	out := svc.deriveInspectionOutcome(context.Background(), plan, items, true, []uint64{1},
		[]CheckResult{
			{Code: "a", State: mechops.InspectionResultOK},
			{Code: "gone", State: mechops.InspectionResultAbnormal},
		}, mechops.InspectionSourceH5Offline, now, now)

	if out.State != mechops.InspectionCompleted {
		t.Fatalf("计划外 code 不该影响结论，got %q", out.State)
	}
	var unknown *CheckResult
	for i := range out.Results {
		if out.Results[i].Code == "gone" {
			unknown = &out.Results[i]
		}
	}
	if unknown == nil {
		t.Fatal("计划外的 code 必须**保留**在结果里（不静默丢弃）")
	}
	if !unknown.UnknownItem {
		t.Fatal("计划外的 code 必须被标 unknown_item")
	}
	if !strings.Contains(out.ReportMd, "计划外的检查项") {
		t.Fatalf("报告里必须单列计划外的项：\n%s", out.ReportMd)
	}
}

// ---------------------------------------------------------------------------
// ⑤ write_verify 矩阵
// ---------------------------------------------------------------------------

func TestWriteVerifyMatrix(t *testing.T) {
	items := []CheckItem{{Code: "w", Type: mechops.InspectionItemWriteVerify, Required: true}}
	now := time.Now()

	t.Run("计划未开启 → skipped(write_verify_disabled)，不是 failed", func(t *testing.T) {
		action := &fakeInspectionAction{}
		svc := newInspectionService(func(o *Options) { o.InspectionActions = action })
		plan := &mechops.InspectionPlan{ID: 1, WriteVerifyEnabled: false}
		out := svc.deriveInspectionOutcome(context.Background(), plan, items, true, []uint64{42}, nil,
			mechops.InspectionSourceH5Offline, now, now)
		if out.State != mechops.InspectionCompleted {
			t.Fatalf("没开写验证不是错，state = %q（应 completed）", out.State)
		}
		if len(out.Results) != 1 || out.Results[0].State != mechops.InspectionResultSkipped {
			t.Fatalf("结果应为 skipped，got %+v", out.Results)
		}
		if out.Results[0].Detail != mechops.InspectionReasonWriteVerifyDisabled {
			t.Fatalf("reason = %q, want %q", out.Results[0].Detail, mechops.InspectionReasonWriteVerifyDisabled)
		}
		if action.calls != 0 {
			t.Fatalf("关着的计划不该碰下发端口，calls = %d", action.calls)
		}
	})

	t.Run("开启 + dry_run → dry_run 且端口调用 0 次", func(t *testing.T) {
		action := &fakeInspectionAction{}
		svc := newInspectionService(func(o *Options) { o.InspectionActions = action })
		plan := &mechops.InspectionPlan{ID: 1, WriteVerifyEnabled: true}
		out := svc.deriveInspectionOutcome(context.Background(), plan, items, true, []uint64{42}, nil,
			mechops.InspectionSourceH5Offline, now, now)
		if out.Results[0].State != mechops.InspectionResultDryRun {
			t.Fatalf("结果应为 dry_run，got %+v", out.Results[0])
		}
		if !strings.Contains(out.Results[0].Detail, "resource_id=42") ||
			!strings.Contains(out.Results[0].Detail, "演练") {
			t.Fatalf("dry-run 的说明必须写明「将对 X 执行 Y」：%q", out.Results[0].Detail)
		}
		if action.calls != 0 {
			t.Fatalf("dry-run **连端口都不碰**，calls = %d", action.calls)
		}
		if !strings.Contains(out.ReportMd, "写验证演练") {
			t.Fatalf("报告必须有演练段：\n%s", out.ReportMd)
		}
	})

	t.Run("开启 + 非 dry_run + 端口 nil → failed(action_not_wired)", func(t *testing.T) {
		svc := newInspectionService() // InspectionActions 恒为 nil
		plan := &mechops.InspectionPlan{ID: 1, WriteVerifyEnabled: true}
		out := svc.deriveInspectionOutcome(context.Background(), plan, items, false, []uint64{42}, nil,
			mechops.InspectionSourceManual, now, now)
		if out.Results[0].State != mechops.InspectionResultFailed {
			t.Fatalf("未装配端口时必须 failed（**绝不静默成功**），got %+v", out.Results[0])
		}
		if out.Results[0].Detail != mechops.InspectionReasonActionNotWired {
			t.Fatalf("reason = %q", out.Results[0].Detail)
		}
		if out.State != mechops.InspectionFailed {
			t.Fatalf("state = %q, want failed", out.State)
		}
	})

	t.Run("开启 + 非 dry_run + 端口装配 → 调用 1 次", func(t *testing.T) {
		action := &fakeInspectionAction{}
		svc := newInspectionService(func(o *Options) { o.InspectionActions = action })
		plan := &mechops.InspectionPlan{ID: 1, WriteVerifyEnabled: true}
		out := svc.deriveInspectionOutcome(context.Background(), plan, items, false, []uint64{42}, nil,
			mechops.InspectionSourceManual, now, now)
		if action.calls != 1 {
			t.Fatalf("非 dry-run 必须真的调一次端口，calls = %d", action.calls)
		}
		if action.lastID != 42 || action.dryRun {
			t.Fatalf("端口入参错：resource=%d dryRun=%v", action.lastID, action.dryRun)
		}
		if out.Results[0].State != mechops.InspectionResultOK {
			t.Fatalf("下发成功应 ok，got %+v", out.Results[0])
		}
	})

	t.Run("客户端对 write_verify 项上报什么都被系统覆盖", func(t *testing.T) {
		action := &fakeInspectionAction{}
		svc := newInspectionService(func(o *Options) { o.InspectionActions = action })
		plan := &mechops.InspectionPlan{ID: 1, WriteVerifyEnabled: true}
		// 客户端谎报 ok —— 它没法下发写操作，这个 ok 只能是编的。
		out := svc.deriveInspectionOutcome(context.Background(), plan, items, true, []uint64{42},
			[]CheckResult{{Code: "w", State: mechops.InspectionResultOK, Detail: "客户端说做过了"}},
			mechops.InspectionSourceH5Offline, now, now)
		if out.Results[0].State != mechops.InspectionResultDryRun {
			t.Fatalf("write_verify 必须由系统判定，got %+v", out.Results[0])
		}
		if action.calls != 0 {
			t.Fatalf("dry-run 不该碰端口，calls = %d", action.calls)
		}
	})
}

// ---------------------------------------------------------------------------
// 状态机闭集
// ---------------------------------------------------------------------------

func TestInspectionStateMachineHasNoExitFromTerminalStates(t *testing.T) {
	terminals := []string{
		mechops.InspectionCompleted, mechops.InspectionAbnormal,
		mechops.InspectionFailed, mechops.InspectionAborted,
	}
	all := append([]string{mechops.InspectionRunning}, terminals...)
	for _, from := range terminals {
		for _, to := range all {
			if CanTransitionInspectionRun(from, to) {
				t.Fatalf("终态 %q 不该有出边（%q → %q）：要重跑就新建一条 run", from, from, to)
			}
		}
	}
	// running 必须能到四个终态。
	for _, to := range terminals {
		if !CanTransitionInspectionRun(mechops.InspectionRunning, to) {
			t.Fatalf("running → %q 必须是合法边", to)
		}
	}
	if CanTransitionInspectionRun("paused", mechops.InspectionCompleted) {
		t.Fatal("闭集外的状态不该有任何出边")
	}
	if CanTransitionInspectionRun(mechops.InspectionRunning, mechops.InspectionRunning) {
		t.Fatal("running → running 不是一条边")
	}
}

func TestIsTerminalInspectionState(t *testing.T) {
	if mechops.IsTerminalInspectionState(mechops.InspectionRunning) {
		t.Fatal("running 是唯一非终态")
	}
	for _, s := range []string{mechops.InspectionCompleted, mechops.InspectionAbnormal,
		mechops.InspectionFailed, mechops.InspectionAborted} {
		if !mechops.IsTerminalInspectionState(s) {
			t.Fatalf("%q 必须是终态", s)
		}
	}
	if mechops.IsTerminalInspectionState("paused") {
		t.Fatal("闭集外的状态不该被当成终态（黑名单写法会让「卡住」变成合法）")
	}
}

// planWith 造一个只填了调度相关三列的计划（cron / created_at / last_scheduled_at）。
//
// 单列一个助手而不是每处 struct literal：cron 的基线语义只有这三列参与，
// 逐个 literal 会把"这条用例到底在验哪一列"埋在五行赋值里。
func planWith(cronSpec string, createdAt time.Time, lastScheduledAt *time.Time) *mechops.InspectionPlan {
	return &mechops.InspectionPlan{
		CronSpec: cronSpec, CreatedAt: createdAt, LastScheduledAt: lastScheduledAt,
	}
}
