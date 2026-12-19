package mechops

// ---------------------------------------------------------------------------
// T-34 验收（三）：用例层
//
// 五条都会在真实部署上出事：
//
//	① `dry_run=false` → 400（第一道锁；第二道是端口装配 nil）
//	② 重复 `client_op_id` → 返回既有 run 且 **replayed=true**（不是 409）
//	③ 缺必填项 → failed（**不静默接受**）
//	④ 列表**不含 report_md**（T-35 的验收原文）
//	⑤ 客户端传 state 一律不看（服务端派生）
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// seedPlan 往 fake repo 里放一份可跑的计划。
func seedPlan(t *testing.T, repo *fakeInspectionRepo, items []CheckItem, scope InspectionScope, tweak func(*mechops.InspectionPlan)) *mechops.InspectionPlan {
	t.Helper()
	validatedItems, err := ValidateCheckItems(items)
	if err != nil {
		t.Fatalf("seed items: %v", err)
	}
	validatedScope, err := ValidateInspectionScope(scope)
	if err != nil {
		t.Fatalf("seed scope: %v", err)
	}
	plan := &mechops.InspectionPlan{
		PlanCode:       "PLAN-1",
		Name:           "隧道 A 日巡",
		CronSpec:       "0 9 * * *",
		ScopeJSON:      marshalJSON(validatedScope),
		Dom:            "dom-a", // T-51 P1-3：计划必有中心归属（dom='' 对任何人不可见）
		CheckItemsJSON: marshalJSON(validatedItems),
		Enabled:        true,
		CreatedAt:      time.Now().Add(-24 * time.Hour),
	}
	if tweak != nil {
		tweak(plan)
	}
	return repo.addPlan(plan)
}

func TestCreateInspectionPlanDefaultsAndValidation(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	ctx := context.Background()
	sc := Scope{UserID: 7, IsSuperuser: true}

	t.Run("默认值：enabled=true、write_verify_enabled=false", func(t *testing.T) {
		out, err := svc.CreateInspectionPlan(ctx, sc, &InspectionPlanCreateInput{
			Dom: "dom-a",
			PlanCode:   "P-DEFAULT",
			Name:       "默认值计划",
			CronSpec:   "0 9 * * *",
			Scope:      &InspectionScope{SectionCode: "TUN-A"},
			CheckItems: []CheckItem{{Code: "a", Type: mechops.InspectionItemManual, Required: true}},
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if !out.Enabled {
			t.Fatal("enabled 缺省应为 true（新建的计划默认要跑）")
		}
		if out.WriteVerifyEnabled {
			t.Fatal("write_verify_enabled 缺省必须是 false —— 默认值是安全面，不是便利性")
		}
		if out.CreatedBy != 7 {
			t.Fatalf("created_by = %d, want 7", out.CreatedBy)
		}
		if !out.Runnable {
			t.Fatalf("刚建的计划应可跑，reason=%q", out.Reason)
		}
	})

	t.Run("空 scope → 400（mechops.empty_scope）", func(t *testing.T) {
		_, err := svc.CreateInspectionPlan(ctx, sc, &InspectionPlanCreateInput{
			Dom: "dom-a",
			PlanCode:   "P-EMPTY",
			Name:       "空范围",
			CronSpec:   "0 9 * * *",
			Scope:      &InspectionScope{},
			CheckItems: []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		})
		if err == nil || !strings.Contains(err.Error(), "mechops.empty_scope") {
			t.Fatalf("空 scope 必须被 400 挡住（不许退化成扫全网），got %v", err)
		}
		if !strings.Contains(err.Error(), errs.ErrInvalid.Error()) {
			t.Fatalf("必须是 invalid → 400，got %v", err)
		}
	})

	t.Run("scope 缺省（nil）也按空处理", func(t *testing.T) {
		_, err := svc.CreateInspectionPlan(ctx, sc, &InspectionPlanCreateInput{
			Dom: "dom-a",
			PlanCode:   "P-NIL",
			Name:       "没有 scope",
			CronSpec:   "0 9 * * *",
			CheckItems: []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		})
		if err == nil || !strings.Contains(err.Error(), "mechops.empty_scope") {
			t.Fatalf("缺 scope 必须被拒，got %v", err)
		}
	})

	t.Run("cron 非法 → 400", func(t *testing.T) {
		_, err := svc.CreateInspectionPlan(ctx, sc, &InspectionPlanCreateInput{
			Dom: "dom-a",
			PlanCode:   "P-CRON",
			Name:       "坏 cron",
			CronSpec:   "0 0 31 2 *",
			Scope:      &InspectionScope{SectionCode: "TUN-A"},
			CheckItems: []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		})
		if err == nil || !strings.Contains(err.Error(), errs.ErrInvalid.Error()) {
			t.Fatalf("永不成立的 cron 必须在写入时被拒，got %v", err)
		}
	})

	t.Run("plan_code 重复 → 409", func(t *testing.T) {
		_, err := svc.CreateInspectionPlan(ctx, sc, &InspectionPlanCreateInput{
			Dom: "dom-a",
			PlanCode:   "P-DEFAULT", // 上面刚建过
			Name:       "重名",
			CronSpec:   "0 9 * * *",
			Scope:      &InspectionScope{SectionCode: "TUN-A"},
			CheckItems: []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		})
		if err == nil || !strings.Contains(err.Error(), errs.ErrConflict.Error()) {
			t.Fatalf("重名必须 409，got %v", err)
		}
	})
}

func TestUpdateInspectionPlanRejectsLastScheduledAt(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	plan := seedPlan(t, repo, []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		InspectionScope{SectionCode: "TUN-A"}, nil)

	_, err := svc.UpdateInspectionPlan(context.Background(), Scope{IsSuperuser: true}, plan.ID, InspectionPlanPatch{
		LastScheduledAt: json.RawMessage(`"2026-03-01T00:00:00+08:00"`),
	})
	if err == nil || !strings.Contains(err.Error(), "last_scheduled_at") {
		t.Fatalf("PATCH 必须拒收 last_scheduled_at（它是调度器自己的状态），got %v", err)
	}
	// null 等同于没传（有些客户端会显式清空）。
	if _, err := svc.UpdateInspectionPlan(context.Background(), Scope{IsSuperuser: true}, plan.ID,
		InspectionPlanPatch{LastScheduledAt: json.RawMessage(`null`)}); err != nil {
		t.Fatalf("显式 null 应被当成没传，got %v", err)
	}
}

func TestListInspectionPlansFiltersBySection(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	ctx := context.Background()

	seedPlan(t, repo, []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		InspectionScope{SectionCode: "TUN-A"}, nil)
	seedPlan(t, repo, []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		InspectionScope{SectionCode: "TUN-B"}, func(p *mechops.InspectionPlan) {
			p.PlanCode = "PLAN-2"
			p.Name = "隧道 B 日巡"
		})

	all, total, err := svc.ListInspectionPlans(ctx, Scope{IsSuperuser: true}, InspectionPlanFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(all) != 2 || total != 2 {
		t.Fatalf("应返回 2 份计划，got %d / total %d", len(all), total)
	}
	one, _, err := svc.ListInspectionPlans(ctx, Scope{IsSuperuser: true}, InspectionPlanFilter{SectionCode: "TUN-B"})
	if err != nil {
		t.Fatalf("list by section: %v", err)
	}
	if len(one) != 1 || one[0].SectionCode != "TUN-B" {
		t.Fatalf("按路段过滤失效：%+v", one)
	}
}

func TestCreateInspectionRunRejectsDryRunFalse(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	plan := seedPlan(t, repo, []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		InspectionScope{SectionCode: "TUN-A"}, nil)

	no := false
	_, _, err := svc.CreateInspectionRun(context.Background(), Scope{UserID: 9, Domains: []string{"dom-a"}}, &InspectionRunInput{
		PlanID: plan.ID, DryRun: &no,
		Results: []CheckResult{{Code: "a", State: mechops.InspectionResultOK}},
	})
	if err == nil || !strings.Contains(err.Error(), "mechops.write_verify_locked") {
		t.Fatalf("dry_run=false 必须 400（第一道锁），got %v", err)
	}
	if !strings.Contains(err.Error(), errs.ErrInvalid.Error()) {
		t.Fatalf("必须是 invalid → 400，got %v", err)
	}
	if len(repo.runs) != 0 {
		t.Fatalf("被拒绝的请求不该建 run，got %d", len(repo.runs))
	}
}

func TestCreateInspectionRunDefaultsDryRunTrue(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	plan := seedPlan(t, repo, []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		InspectionScope{SectionCode: "TUN-A"}, nil)

	view, replayed, err := svc.CreateInspectionRun(context.Background(), Scope{UserID: 9, Domains: []string{"dom-a"}}, &InspectionRunInput{
		PlanID:  plan.ID,
		Results: []CheckResult{{Code: "a", State: mechops.InspectionResultOK}},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if replayed {
		t.Fatal("首次提交不该是 replay")
	}
	if !view.DryRun {
		t.Fatal("dry_run 缺省必须是 true（本期强制）")
	}
	if view.State != mechops.InspectionCompleted {
		t.Fatalf("state = %q, want completed", view.State)
	}
	if view.Source != mechops.InspectionSourceManual {
		t.Fatalf("source 缺省应为 manual，got %q", view.Source)
	}
	if view.ExecutorID == nil || *view.ExecutorID != 9 {
		t.Fatalf("executor_id 应记为提交人，got %v", view.ExecutorID)
	}
}

func TestCreateInspectionRunRejectsSchedulerSource(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	plan := seedPlan(t, repo, []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		InspectionScope{SectionCode: "TUN-A"}, nil)

	_, _, err := svc.CreateInspectionRun(context.Background(), Scope{UserID: 9, Domains: []string{"dom-a"}}, &InspectionRunInput{
		PlanID:  plan.ID,
		Source:  mechops.InspectionSourceScheduler,
		Results: []CheckResult{{Code: "a", State: mechops.InspectionResultOK}},
	})
	if err == nil || !strings.Contains(err.Error(), "reserved for the inspection worker") {
		t.Fatalf("客户端不许伪造 source=scheduler（会污染完成率与断档判定），got %v", err)
	}
}

// TestCreateInspectionRunIdempotentReplay 是断网补传的核心：重复提交返回**既有
// run 且 200**，不是 409、也不新建。
func TestCreateInspectionRunIdempotentReplay(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	plan := seedPlan(t, repo, []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		InspectionScope{SectionCode: "TUN-A"}, nil)
	opID := "3f2a-bulk-upload-1"
	in := &InspectionRunInput{
		PlanID: plan.ID, Source: mechops.InspectionSourceH5Offline, ClientOpID: &opID,
		Results: []CheckResult{{Code: "a", State: mechops.InspectionResultAbnormal, Detail: "3 号机离线"}},
	}

	first, replayed, err := svc.CreateInspectionRun(context.Background(), Scope{UserID: 9, Domains: []string{"dom-a"}}, in)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	if replayed {
		t.Fatal("首次提交不该是 replay")
	}
	second, replayed, err := svc.CreateInspectionRun(context.Background(), Scope{UserID: 9, Domains: []string{"dom-a"}}, in)
	if err != nil {
		t.Fatalf("second（补传必须成功，不能 409）: %v", err)
	}
	if !replayed {
		t.Fatal("重复 client_op_id 必须标成 replay")
	}
	if second.ID != first.ID {
		t.Fatalf("必须返回**既有** run：first=%d second=%d", first.ID, second.ID)
	}
	if len(repo.runs) != 1 {
		t.Fatalf("库里的 run 数 = %d，want 1（重复补传不许新建）", len(repo.runs))
	}
	if second.State != mechops.InspectionAbnormal {
		t.Fatalf("既有 run 的 state 应保持 abnormal，got %q", second.State)
	}
}

func TestCreateInspectionRunMissingRequiredIsFailed(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	plan := seedPlan(t, repo, []CheckItem{
		{Code: "must", Type: mechops.InspectionItemManual, Required: true},
		{Code: "nice", Type: mechops.InspectionItemManual, Required: false},
	}, InspectionScope{SectionCode: "TUN-A"}, nil)

	view, _, err := svc.CreateInspectionRun(context.Background(), Scope{UserID: 9, Domains: []string{"dom-a"}}, &InspectionRunInput{
		PlanID:  plan.ID,
		Results: []CheckResult{{Code: "nice", State: mechops.InspectionResultOK}},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if view.State != mechops.InspectionFailed {
		t.Fatalf("缺必填项必须 failed（缺一半项被判 completed 会让完成率变假），got %q", view.State)
	}
	if view.StateReason != mechops.InspectionReasonMissingRequiredItems {
		t.Fatalf("state_reason = %q", view.StateReason)
	}
}

func TestCreateInspectionRunIgnoresClientState(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	plan := seedPlan(t, repo, []CheckItem{{Code: "a", Type: mechops.InspectionItemManual, Required: true}},
		InspectionScope{SectionCode: "TUN-A"}, nil)

	// 客户端谎报"全 ok"，但同时有一条 abnormal 项 —— 服务端必须自己算。
	view, _, err := svc.CreateInspectionRun(context.Background(), Scope{UserID: 9, Domains: []string{"dom-a"}}, &InspectionRunInput{
		PlanID: plan.ID,
		Results: []CheckResult{
			{Code: "a", State: mechops.InspectionResultAbnormal},
			{Code: "ghost", State: mechops.InspectionResultOK, Detail: ""},
		},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if view.State != mechops.InspectionAbnormal {
		t.Fatalf("state 必须由服务端派生（abnormal），got %q", view.State)
	}
	if len(view.Degraded) == 0 || view.Degraded[0] != mechops.InspectionDegradedUnknownItem {
		t.Fatalf("计划外 code 应记 degraded=unknown_item，got %v", view.Degraded)
	}
}

func TestCreateInspectionRunRejectsBadTimes(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	plan := seedPlan(t, repo, []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		InspectionScope{SectionCode: "TUN-A"}, nil)

	future := time.Now().Add(30 * time.Minute)
	if _, _, err := svc.CreateInspectionRun(context.Background(), Scope{UserID: 9, Domains: []string{"dom-a"}}, &InspectionRunInput{
		PlanID: plan.ID, FinishedAt: &future,
		Results: []CheckResult{{Code: "a", State: mechops.InspectionResultOK}},
	}); err == nil {
		t.Fatal("finished_at 超前 now 超过 5 分钟必须被拒")
	}

	start := time.Now()
	end := start.Add(-time.Hour)
	if _, _, err := svc.CreateInspectionRun(context.Background(), Scope{UserID: 9, Domains: []string{"dom-a"}}, &InspectionRunInput{
		PlanID: plan.ID, StartedAt: &start, FinishedAt: &end,
		Results: []CheckResult{{Code: "a", State: mechops.InspectionResultOK}},
	}); err == nil {
		t.Fatal("started_at 晚于 finished_at 必须被拒")
	}

	// 5 分钟以内的时钟漂移要容忍 —— 现场手机时钟常常快几分钟。
	drift := time.Now().Add(3 * time.Minute)
	if _, _, err := svc.CreateInspectionRun(context.Background(), Scope{UserID: 9, Domains: []string{"dom-a"}}, &InspectionRunInput{
		PlanID: plan.ID, FinishedAt: &drift,
		Results: []CheckResult{{Code: "a", State: mechops.InspectionResultOK}},
	}); err != nil {
		t.Fatalf("3 分钟的漂移应被容忍，got %v", err)
	}
}

// TestListInspectionRunsOmitsReportMd 是 T-35 的验收原文：正文只在报告端点给。
func TestListInspectionRunsOmitsReportMd(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	plan := seedPlan(t, repo, []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		InspectionScope{SectionCode: "TUN-A"}, nil)

	created, _, err := svc.CreateInspectionRun(context.Background(), Scope{UserID: 9, Domains: []string{"dom-a"}}, &InspectionRunInput{
		PlanID:  plan.ID,
		Results: []CheckResult{{Code: "a", State: mechops.InspectionResultOK}},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	views, total, err := svc.ListInspectionRuns(context.Background(), Scope{IsSuperuser: true}, InspectionRunFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(views) != 1 || total != 1 {
		t.Fatalf("列表 = %d / total %d，want 1/1", len(views), total)
	}
	raw, err := json.Marshal(views[0])
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), "report_md") {
		t.Fatalf("列表响应**不许**包含 report_md：\n%s", raw)
	}
	if views[0].PlanCode != plan.PlanCode {
		t.Fatalf("plan_code 应带上，got %q", views[0].PlanCode)
	}

	// 报告端点才给正文。
	report, err := svc.InspectionReport(context.Background(), Scope{IsSuperuser: true}, created.ID)
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if !strings.Contains(report.ReportMd, plan.PlanCode) {
		t.Fatalf("报告正文应含计划编号：\n%s", report.ReportMd)
	}
	if report.State != mechops.InspectionCompleted {
		t.Fatalf("报告 state = %q", report.State)
	}
}

func TestListInspectionRunsRejectsUnknownStateFilter(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })

	if _, _, err := svc.ListInspectionRuns(context.Background(), Scope{IsSuperuser: true},
		InspectionRunFilter{State: "paused"}); err == nil {
		t.Fatal("闭集外的 state 过滤必须 400（否则返回空列表看起来像「没有这种记录」）")
	}
	for _, state := range []string{
		mechops.InspectionRunning, mechops.InspectionCompleted, mechops.InspectionAbnormal,
		mechops.InspectionFailed, mechops.InspectionAborted,
	} {
		if _, _, err := svc.ListInspectionRuns(context.Background(), Scope{IsSuperuser: true},
			InspectionRunFilter{State: state}); err != nil {
			t.Fatalf("state %q 应被接受：%v", state, err)
		}
	}
}

func TestInspectionUseCasesReportNotWired(t *testing.T) {
	svc := New(Options{Log: testLogger()})
	ctx := context.Background()
	sc := Scope{IsSuperuser: true}

	if _, _, err := svc.ListInspectionPlans(ctx, sc, InspectionPlanFilter{}); !strings.Contains(err.Error(), errs.ErrNotWiredYet.Error()) {
		t.Fatalf("端口未装配必须报 not-wired（501），got %v", err)
	}
	if _, _, err := svc.ListInspectionRuns(ctx, sc, InspectionRunFilter{}); !strings.Contains(err.Error(), errs.ErrNotWiredYet.Error()) {
		t.Fatalf("端口未装配必须报 not-wired（501），got %v", err)
	}
	if _, _, err := svc.CreateInspectionRun(ctx, sc, &InspectionRunInput{PlanID: 1}); !strings.Contains(err.Error(), errs.ErrNotWiredYet.Error()) {
		t.Fatalf("端口未装配必须报 not-wired（501），got %v", err)
	}
	if err := svc.RunInspectionLoop(ctx); !strings.Contains(err.Error(), errs.ErrNotWiredYet.Error()) {
		t.Fatalf("loop 未装配必须报 not-wired 而不是空转，got %v", err)
	}
}
