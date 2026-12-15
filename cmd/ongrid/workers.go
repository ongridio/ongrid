package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	managerbizalert "github.com/ongridio/ongrid/internal/manager/biz/alert"
	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	managersvcaiops "github.com/ongridio/ongrid/internal/manager/service/aiops"
	managersvcalert "github.com/ongridio/ongrid/internal/manager/service/alert"
	managersvcedge "github.com/ongridio/ongrid/internal/manager/service/edge"
	managersvck8s "github.com/ongridio/ongrid/internal/manager/service/k8s"
	managersvctopology "github.com/ongridio/ongrid/internal/manager/service/topology"
	"github.com/ongridio/ongrid/internal/pkg/config"
	"github.com/ongridio/ongrid/internal/pkg/notify"
	"github.com/ongridio/ongrid/internal/pkg/prom"
	"golang.org/x/sync/errgroup"
)

func runWorkers(rootCtx context.Context, cfg *config.Config, log *slog.Logger, notifyRouter *notify.Router, storage *storageModule, settings *settingsModule, devices *devicesModule, alerts *alertsModule, telemetry *telemetryModule, aiops *aiopsModule, runtime *runtimeModule, automation *automationModule, http *httpModule, external *externalMCPModule, mechops *mechopsModule) error {
	eg, egCtx := errgroup.WithContext(rootCtx)
	if external.engine != nil {
		eg.Go(func() error { return external.engine.Run(egCtx) })
	}
	// PR-F: legacy metricIngester.Start flush loop removed — no MySQL writes.
	// eg.Go(func() error { return metricIngester.Start(egCtx) })
	eg.Go(func() error { return http.apiServer.Start(egCtx) })
	eg.Go(func() error { return http.metricsServer.Start(egCtx) })
	if devices.edgeUpgradeJobUC != nil {
		eg.Go(func() error {
			devices.edgeUpgradeJobUC.Run(egCtx)
			return nil
		})
	}

	// ADR-026: DB pool sampler ticks every 10s. database/sql.DBStats is
	// the canonical source for OpenConnections / InUse / Idle / WaitCount
	// — same numbers the runtime would print under pprof. We pull through
	// gorm's underlying *sql.DB. WaitCount is a monotone counter inside
	// database/sql, so we expose the delta (DBStats already accumulates).
	eg.Go(func() error { return prom.RunDBPoolSampler(egCtx, storage.sqlDB, storage.errDB, log) })

	// HLD-010: audit retention sweep — drops audit_logs rows older than
	// auditRetentionDays once a day at 03:00. Disabled when retention=0.
	eg.Go(func() error { return settings.auditUC.RunRetention(egCtx, settings.auditRetentionDays) })
	eg.Go(func() error { return managersvck8s.RunEventRetention(egCtx, devices.k8sUC, log) })
	eg.Go(func() error { return managersvck8s.RunTopologyReconcile(egCtx, devices.k8sUC, log) })
	if telemetry.apmProm != nil {
		eg.Go(func() error {
			return managersvctopology.RunServiceReconcile(egCtx, telemetry.apmService, devices.topologyUC, log)
		})
	}

	// ADR-026: chatruntime worker session sampler — surfaces orphan
	// worker accumulation as a gauge. The 161-orphan incident (v0.7.44)
	// would have lit up here at running > 10 for hours. Interval is 15s
	// because workers are short-lived and an orphan is unusual; faster
	// polling would just thrash the mutex.
	if runtime.aiopsRuntime != nil {
		eg.Go(func() error { return managersvcaiops.RunWorkerMetrics(egCtx, runtime.aiopsRuntime) })
	}

	// Packet captures outlive the HTTP/SSE turn that created them. Register
	// their domain reconciler with the generic Operation coordinator; future
	// operation kinds share this scheduler instead of adding another loop.
	eg.Go(func() error {
		return managersvcaiops.RunPacketCaptureOperations(egCtx, aiops.operationUC, aiops.packetCaptureUC, aiops.aiopsRepo, log)
	})

	// RCA investigator inflight gauge — samples concurrency cap usage.
	// Same 15s cadence as the worker sampler; cheap channel-len read.
	if automation.rcaInvConcrete != nil {
		eg.Go(func() error { return managersvcalert.RunInvestigatorMetrics(egCtx, automation.rcaInvConcrete) })
	}

	// Edge/device presence reconciler: per-event MarkOnline/MarkOffline can't
	// flip a device offline when its edge no longer exists (hard delete) or
	// re-registered under a new fingerprint, and a manager restart while an
	// edge is offline leaves the denormalised flag stale. Frontier can also
	// miss a final disconnect event after an abrupt host deletion, so mark
	// stale edge rows offline before syncing device presence. Runs once at
	// boot, then every 60s. See #145.
	eg.Go(func() error {
		return managersvcedge.RunPresenceReconcile(egCtx, devices.edgeUC, devices.deviceUC, devices.edgeOfflineThreshold, log)
	})

	// Pipeline evaluator: runs metric_raw / metric_anomaly /
	// metric_forecast / metric_burn_rate rules on a ticker. Also refreshes
	// the edge_last_seen_seconds_ago gauge (replacement
	// for edge_absence). PromQuerier is nil-safe — deployments without
	// cloud Prom skip every metric_* rule and just keep the gauge fresh.
	var alertPromQuerier managerbizalert.PromQuerier
	if telemetry.promQueryClient != nil {
		alertPromQuerier = telemetry.promQueryClient
	}
	if cfg.Alert.Enabled {
		eg.Go(func() error { return alerts.alertRules.Loop(egCtx) })
		// Legacy log_match / log_volume kinds still need a Loki client.
		// New log_search rules use logsBackendSvc below and therefore follow
		// the same Loki/Elasticsearch history plan as the Logs UI.
		pipelineEval := managerbizalert.NewPipelineEvaluator(managerbizalert.PipelineEvaluatorOpts{
			Usecase:                alerts.alertUC,
			Rules:                  alerts.alertRules,
			Notifier:               notifyRouter,
			Resolver:               alerts.alertResolver,
			Inhibitor:              alerts.alertInhibitor,
			DefaultChannels:        cfg.Notification.DefaultChannels,
			Cooldown:               cfg.Alert.Cooldown,
			Interval:               cfg.Alert.EvaluatorInterval,
			EdgeLister:             devices.edgeUC,
			PromQuerier:            alertPromQuerier,
			LogQuerier:             telemetry.lokiLogClient,
			LogSearcher:            telemetry.logsBackendSvc,
			DeviceIdentityResolver: managersvcalert.DeviceIdentityResolver(devices.deviceUC),
			Log:                    log.With(slog.String("comp", "alert-pipeline")),
		})
		eg.Go(func() error { return pipelineEval.Loop(egCtx) })

		// Delivery retry worker drains failed notification_deliveries with
		// linear backoff (delivery_tracking).
		retryWorker := managerbizalert.NewRetryWorker(managerbizalert.RetryWorkerOpts{
			Repo:        alerts.alertRepo,
			Notifier:    notifyRouter,
			Resolver:    alerts.alertResolver,
			Usecase:     alerts.alertUC,
			MaxAttempts: 5,
			Tick:        cfg.Alert.EvaluatorInterval,
			Log:         log.With(slog.String("comp", "alert-retry")),
		})
		eg.Go(func() error { return retryWorker.Loop(egCtx) })
	}

	if mechops != nil && mechops.enabled && mechops.domainSvc != nil {
		// Read-path workers (scope projection + sample ingestion) run on every
		// instance: projection is idempotent by incident-id watermark.
		eg.Go(func() error { return mechops.domainSvc.RunProjectionLoop(egCtx) })
		if mechops.sampleTap != nil {
			eg.Go(func() error { return mechops.sampleTap.Run(egCtx) })
		}
		// Stateful workers (state machine, summary rebuild, evaluator, cleanup)
		// run on exactly one instance (S-8), guarded by a session-scoped
		// advisory lock; other instances idle and take over after a crash.
		eg.Go(func() error {
			if !mechops.waitForWorkerLock(egCtx) {
				return nil
			}
			wg, wctx := errgroup.WithContext(egCtx)
			wg.Go(func() error { return mechops.domainSvc.RunStatusLoop(wctx) })
			// T-13：功能体状态推导。同样是有状态 worker（要维护抖动抑制的
			// pending），所以和状态机一组，靠 advisory lock 保证单实例。
			//
			// 调的是 biz 包的纯函数，不是 mechopsModule 上的方法：调优参数属于
			// 业务层，装配层只负责把它传进去。（这里一度写成
			// `mechops.FAStateLoopDefaults()`，而 `mechops` 在这个函数里是
			// *mechopsModule —— 编译期就挂，`go build ./...` 直接红。）
			wg.Go(func() error { return mechops.domainSvc.RunFAStateLoop(wctx, bizmechops.FAStateLoopDefaults()) })
			wg.Go(func() error { return mechops.domainSvc.RunSummaryLoop(wctx, 30*time.Second) })
			wg.Go(func() error { return mechops.domainSvc.RunCleanupLoop(wctx) })
			wg.Go(func() error { return mechops.domainSvc.RunEvaluatorLoop(wctx) })
			wg.Go(func() error { return mechops.domainSvc.RunEscalationLoop(wctx) })
			// T-55：月度备件消耗聚合。必须在这一组里 —— samples_months 是
			// "读-改-写"，两个实例同时跑会把月数多加一次。
			wg.Go(func() error { return mechops.domainSvc.RunSpareForecastLoop(wctx) })
			// T-18：影子统计（存量 fa_id 补写 + 每小时收敛比）。
			// 补写是**写操作**，必须与上面几个同组：WHERE fa_id IS NULL 让结果
			// 仍然正确，但多实例同时补同一批会产生无谓的写冲突与锁等待。
			wg.Go(func() error { return mechops.domainSvc.RunSymptomShadowLoop(wctx) })
			// T-18 正式版：症状落库与状态收敛（Pass A 绑定 / B 空症状收敛 /
			// C 证据增量重开，同 30s 循环）。
			//
			// 必须在这一组（advisory lock 内）：
			//   - Pass A 是"先算后写"，多实例同时跑会让同一 (FA, 族) 撞唯一键
			//     （靠 uniqueViolation 重试能活，但白烧写带宽与日志）；
			//   - Pass B/C 是 UPDATE 且要写 alert_events（每拍每条一行
			//     resolved/reopened 事件），并发跑会产生重复事件。
			//
			// 与 RunSymptomShadowLoop 的分工：那个是**预测**口径（如果聚合会怎样，
			// 每小时一次），这个是**事实**口径（真的建了哪些症状，30s 一次）。
			wg.Go(func() error { return mechops.domainSvc.RunSymptomLoop(wctx) })
			// T-30：工单 SLA 超时自动升级。必须在这一组（advisory lock 内）：
			// 升级会写工单行 + 追加 escalated 事件，多实例同时跑会给同一张单
			// 写两条事件（`sla_escalated_at` 的 write-once 只挡时间戳，不挡
			// 事件行）。
			wg.Go(func() error { return mechops.domainSvc.RunOrderSLALoop(wctx) })
			// T-34：巡检调度与超时回收。
			//
			// 必须在这一组（advisory lock 内）：
			//   - Pass A 会创建 run 行并推进 plans.last_scheduled_at —— 两个实例
			//     同时跑会给同一个到点计划建两条 run（run_code 的唯一键能挡住，
			//     但会白烧写与日志，而且"补跑"会被记两次）；
			//   - Pass B 是 UPDATE，并发跑会把同一条 run 写两次 aborted。
			//
			// 争表：本 loop 只写 mechops_inspection_plans / _runs，与上面几个
			// worker 不争表（对 mechops_resources / _metric_defs / _fa_members
			// 只做读，解析 scope 用）。
			wg.Go(func() error { return mechops.domainSvc.RunInspectionLoop(wctx) })
			// T-45：知识索引（mechops → Qdrant ongrid_mechops_kb）。
			//
			// 必须在这一组（advisory lock 内）：两条理由都不是性能。
			//   ① **清理与索引并发会删掉刚发布的内容** —— 一个实例的清理轮看到
			//      "draft 且 index_state=indexed"，同时另一个实例刚把它发布并写完
			//      索引，于是 point 被删掉、index_state 被改成 pending，而条目在
			//      库里的 status 已是 published。表现是"刚发布的知识搜不到，且
			//      反复重建索引也没用"。
			//   ② index_state 的两次 UPDATE 会互相覆盖，`index_attempts` 的退避
			//      档位因此不可信（退避的意义就是"别把 Qdrant 打爆"）。
			//
			// 端口未装配（没配 embedding 密钥）时它**不返回 not-wired**：循环照常
			// 起，只是每拍都不做事并记一条 info（"entries stay keyword-searchable"）。
			wg.Go(func() error { return mechops.domainSvc.RunKnowledgeIndexLoop(wctx) })
			// T-46：告警归并影子（每天一行 mechops_anomaly_results）。
			//
			// 必须在这一组（advisory lock 内）：它写 anomaly_results —— 多实例
			// 并发虽然靠 ON CONFLICT DO NOTHING 保证结果正确，但会产生无谓的
			// 写冲突与**互相矛盾的"本轮写入 N 行"日志**（一个写 1、另一个写 0，
			// 看日志的人会以为有两次计算）。
			wg.Go(func() error { return mechops.domainSvc.RunMergeShadowLoop(wctx) })
			// T-47：根因质量（每天一行 rootcause_quality_day）。同一组、同一条
			// 理由。**不与上面那条合成一个 loop**：合成之后这一行会被两条腿同时
			// 改（一个 commit 撞两次）—— 两个 loop 各一行，diff 互不相交，这是
			// 为并行付的一点点冗余（设计 §十 的注释）。
			wg.Go(func() error { return mechops.domainSvc.RunRootCauseQualityLoop(wctx) })
			// T-16 / FR-207：深采会话到期回收（sweep）。必须在这一组
			// （advisory lock 内）：回收会**下发**（把档位降回原档、generation+1），
			// 两个实例同时扫会让同一个 Edge 收到两次回退下发。
			//
			// 周期 30s 由 biz 定（DefaultDeepDiveSweepTick，理由写在
			// RunDeepDiveSweepLoop 的注释里：T2 是 5s/轮，会话是分钟级）。
			wg.Go(func() error {
				return mechops.domainSvc.RunDeepDiveSweepLoop(wctx, bizmechops.DefaultDeepDiveSweepTick)
			})
			// T-19 / FR-304 规则阶段治理：启动先补一次「启用但还没有影子规则」的
			// 模板实例化（老库升级后启动也补，不止首次 seed），然后周期性评估
			// 阶段（连续 7 天超预算 → 自动回 shadow）。同样在这一组：两条都是
			// 写（upsert alert_rules / 改 lifecycle_stage）。
			wg.Go(func() error { return mechops.domainSvc.RunRuleGovernanceLoop(wctx) })
			return wg.Wait()
		})
	}

	// Optional crons: wire when ready to enable (leave commented for now).
	// metricDownsampler := managerbizmetric.NewDownsampler(metricWriter, metricReader, log)
	// eg.Go(func() error { return metricDownsampler.Loop(egCtx) })
	// metricRetention := managerbizmetric.NewRetention(metricWriter, log)
	// eg.Go(func() error { return metricRetention.Loop(egCtx) })

	err := eg.Wait()

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutCancel()
	_ = shutCtx

	if err != nil && !errors.Is(err, context.Canceled) {
		log.Error("shutdown with error", slog.Any("err", err))
		return err
	}
	log.Info("ongrid shutdown complete")

	return nil
}
