package mechops

// T-18 正式版：RunSymptomLoop 的退出与开关语义。
//
// 三条必须成立的：
//	① ctx 取消 → 返回 nil（取消不是错误，与 RunFAStateLoop 同一立场）
//	② 端口没接上 → not-wired（而不是挂一个空转的循环，让"症状数一直是 0"
//	   看起来像"没有需要聚合的告警"）
//	③ 开关关掉 → **只停 Pass A**，Pass B/C 照跑（否则回滚会留下一批挂 open 的症状）
//	④ 单拍错误不中断循环（一次 DB 抖动不该让 worker 退出 —— 退出等于症状永远停止收敛）

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func TestRunSymptomLoopStopsOnContextCancel(t *testing.T) {
	repo := newAggregateRepo()
	svc := newAggregateService(repo, true, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 先取消：循环必须在第一拍之前就能退出
	done := make(chan error, 1)
	go func() { done <- svc.RunSymptomLoop(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("取消时 RunSymptomLoop 返回 %v, want nil（取消不是错误）", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ctx 已取消但 RunSymptomLoop 没有退出")
	}
}

func TestRunSymptomLoopNotWiredIsNotWiredYet(t *testing.T) {
	// 完全不给 Symptoms 端口。
	svc := New(Options{Config: Config{SymptomWrite: true}})
	err := svc.RunSymptomLoop(context.Background())
	if err == nil {
		t.Fatal("端口没接上时必须返回错误，不能挂一个空转的循环")
	}
	if !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("err = %v, want ErrNotWiredYet", err)
	}
}

// TestRunSymptomOnceKeepsReconcileWhenSwitchIsOff 是③：开关只 gate Pass A。
func TestRunSymptomOnceKeepsReconcileWhenSwitchIsOff(t *testing.T) {
	repo := newAggregateRepo(evRow(1, 12, 3101, FaultFamilyUnreachable, "P1", aggregateBase))
	svc := newAggregateService(repo, false, nil)
	svc.runSymptomOnce(context.Background())
	if repo.listCalls != 0 {
		t.Fatalf("Pass A 发了 %d 次查询，want 0（开关关掉时 Pass A 完全惰性）", repo.listCalls)
	}
	if repo.reconcileCalls != 1 {
		t.Fatalf("Pass B/C 调用 %d 次，want 1（开关不该停收敛）", repo.reconcileCalls)
	}
}

// TestRunSymptomOnceSurvivesSingleTickError 是④：单拍错误只进日志。
func TestRunSymptomOnceSurvivesSingleTickError(t *testing.T) {
	repo := newAggregateRepo()
	repo.listErr = errors.New("db is down")
	repo.reconcileErr = errors.New("db is down")
	svc := newAggregateService(repo, true, nil)
	// 不 panic、不返回错误（runSymptomOnce 没有返回值）—— 只要不炸就说明下一拍
	// 还有机会重试。
	svc.runSymptomOnce(context.Background())
	if repo.reconcileCalls != 1 {
		t.Fatalf("Pass A 失败不该阻止 Pass B/C，reconcile 调用 %d 次", repo.reconcileCalls)
	}
}

// TestSymptomAggregateTickIsThirtySeconds 钉住 30s：比 evaluator 的 10s 慢三倍
// （症状是聚合结果，晚 30s 不影响处置），比影子 worker 的 1 小时快得多（那是报表）。
func TestSymptomAggregateTickIsThirtySeconds(t *testing.T) {
	if SymptomAggregateTick != 30*time.Second {
		t.Fatalf("SymptomAggregateTick = %s, want 30s", SymptomAggregateTick)
	}
	if SymptomWindowSeconds != 600 {
		t.Fatalf("SymptomWindowSeconds = %d, want 600（必须复用降级版的口径）", SymptomWindowSeconds)
	}
	if SymptomEvidenceLimit <= 0 || SymptomReconcileLimit <= 0 {
		t.Fatalf("单拍上限必须为正数：evidence=%d reconcile=%d", SymptomEvidenceLimit, SymptomReconcileLimit)
	}
}
