package main

import (
	"context"
	managersvcaiops "github.com/ongridio/ongrid/internal/manager/service/aiops"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/google/uuid"
	aiopsinvestigator "github.com/ongridio/ongrid/internal/manager/biz/aiops/investigator"
	managerbizalert "github.com/ongridio/ongrid/internal/manager/biz/alert"
	"github.com/ongridio/ongrid/internal/manager/biz/alert/investigator"
	managerbizflow "github.com/ongridio/ongrid/internal/manager/biz/flow"
	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	managerbizreport "github.com/ongridio/ongrid/internal/manager/biz/report"
	manageralertdata "github.com/ongridio/ongrid/internal/manager/data/alert/store"
	managerflowdata "github.com/ongridio/ongrid/internal/manager/data/flow/store"
	managerreportdelivery "github.com/ongridio/ongrid/internal/manager/data/report"
	managerreportdata "github.com/ongridio/ongrid/internal/manager/data/report/store"
	managerserverflow "github.com/ongridio/ongrid/internal/manager/server/flow"
	managerserverreport "github.com/ongridio/ongrid/internal/manager/server/report"
	managersvcalert "github.com/ongridio/ongrid/internal/manager/service/alert"
	managersvcflow "github.com/ongridio/ongrid/internal/manager/service/flow"
	"github.com/ongridio/ongrid/internal/pkg/config"
	"github.com/ongridio/ongrid/internal/pkg/notify"
	"github.com/prometheus/client_golang/prometheus"
)

type automationModule struct {
	rcaInvConcrete *investigator.Usecase
	reportHandler  *managerserverreport.Handler
	flowInvoker    *managersvcflow.ToolInvoker
	flowUC         *managerbizflow.Usecase
	flowHandler    *managerserverflow.Handler
}

// T-50：多收一个 mechops 参数 —— 机电周期报表的生成端要回调本域服务
// （ClaimReportRun / BuildPeriodReport / FinishReportRun / MarkRunDelivered）。
// mechops 模块在 automation 之前装配（main.go），所以这里拿得到。
func bootstrapAutomation(rootCtx context.Context, cfg *config.Config, log *slog.Logger, reg *prometheus.Registry, notifyRouter *notify.Router, cleanup *startupCleanup, storage *storageModule, settings *settingsModule, models *modelsModule, alerts *alertsModule, telemetry *telemetryModule, aiops *aiopsModule, runtime *runtimeModule, mechops *mechopsModule) *automationModule {
	// Two-tier proactive investigation wiring:
	//
	//   1. The ai_initial_diagnosis emitter (~3 paragraphs on
	//      the alert timeline, lightweight, single LLM call via
	//      correlate_incident) — fast read for operators glancing at
	//      the incident timeline.
	//
	//   2. The new structured-report investigator (PR-2): spawns the
	//      incident-investigator chatruntime worker, persists the full
	//      transcript as kind='investigation' session, writes a row to
	//      investigation_reports for the IncidentDetail page. Gated by
	//      ONGRID_INVESTIGATOR_ENABLED=true (default off — heavy LLM
	//      cost; only flip when operators want auto-RCA).
	//
	// Both share the alert.Investigator interface and chain via
	// investigatorChain so each new-fire fans out to both. Either side
	// can be nil — the chain skips nil.
	var initialInv managerbizalert.Investigator
	if hasConfiguredLLMProvider(models.llmRouter) {
		initial := aiopsinvestigator.New(
			models.llmClient,
			managersvcaiops.NewBackgroundToolInvoker(aiops.toolsReg.BuildBaseTools().AllTools()),
			alerts.alertRepo,
			aiopsinvestigator.Config{},
			log,
		)
		cleanup.add(initial.Close)
		initialInv = initial
		log.Info("alert: AI initial-diagnosis investigator wired",
			slog.String("model_source", "llm_default"))
	} else {
		log.Info("alert: AI investigator disabled (no LLM provider)")
	}

	var (
		rcaInv managerbizalert.Investigator
		// rcaInvConcrete keeps the *investigator.Usecase handle so the
		// manual-trigger HTTP endpoint (POST /v1/alerts/incidents/{id}/investigation)
		// can call Enqueue directly. The alert.Investigator interface only
		// exposes InvestigateAsync which discards ctx; the trigger needs
		// the richer Enqueue signature.
		rcaInvConcrete *investigator.Usecase
	)
	if os.Getenv("ONGRID_INVESTIGATOR_ENABLED") == "true" {
		concreteRt := runtime.aiopsRuntime
		if concreteRt == nil {
			log.Warn("structured RCA investigator skipped: chatruntime runtime not available")
		} else {
			invRepo := manageralertdata.NewInvestigationRepo(storage.db)
			maxCC := 5
			if v := os.Getenv("ONGRID_INVESTIGATOR_MAX_CONCURRENT"); v != "" {
				if n, err := strconv.Atoi(v); err == nil && n > 0 {
					maxCC = n
				}
			}
			// Empty provider/model means the extractor follows the live
			// llm.MultiClient default — the same default_provider +
			// <provider>_default_model the home-page picker writes and
			// invalidateLLMRouter refreshes. Env vars remain an explicit
			// operator override for rare cases.
			sumProvider := os.Getenv("ONGRID_INVESTIGATOR_SUMMARIZER_PROVIDER")
			sumModel := os.Getenv("ONGRID_INVESTIGATOR_SUMMARIZER_MODEL")
			// Keep in sync with investigator.NewUsecase's default. That
			// default was raised to 120s for slower reasoning models, but
			// this bootstrap used to pin 30s explicitly, overriding it and
			// making every Pass-2 structured extraction time out on busy
			// clusters. Operators can tune it without a rebuild.
			sumTimeout := 120 * time.Second
			if v := os.Getenv("ONGRID_INVESTIGATOR_SUMMARIZER_TIMEOUT"); v != "" {
				if n, err := strconv.Atoi(v); err == nil && n > 0 {
					sumTimeout = time.Duration(n) * time.Second
				}
			}
			rcaInvConcrete = investigator.NewUsecase(invRepo, concreteRt, models.llmClient, investigator.Config{
				Enabled:            true,
				MinSeverity:        firstNonEmpty(os.Getenv("ONGRID_INVESTIGATOR_MIN_SEVERITY"), "warning"),
				DedupWindow:        5 * time.Minute,
				WorkerTimeout:      5 * time.Minute,
				AgentName:          "incident-investigator",
				SummarizerModel:    sumModel,
				SummarizerProvider: sumProvider,
				SummarizerTimeout:  sumTimeout,
				MaxConcurrent:      maxCC,
				// Fall-back language for auto-fire + backfill (no request
				// context, no Accept-Language). Manual triggers override per
				// request. Default "en" so a fresh deployment matches the
				// English SPA by default; ops sets ONGRID_DEFAULT_LOCALE=zh
				// for an explicitly Chinese-default install.
				// See [[feedback_ai_output_locale]].
				DefaultLocale: firstNonEmpty(os.Getenv("ONGRID_DEFAULT_LOCALE"), "en"),
			}, log)
			// Same InvestigationRepo also implements the
			// related-alerts query (same DB handle, different method).
			rcaInvConcrete = rcaInvConcrete.
				WithRelatedQuerier(invRepo).
				// Salvage seam: when the worker hits the eino
				// MaxStep cap, read its partial trail back from
				// chat_messages and synthesise a low-confidence
				// report instead of an empty failure.
				WithMessageReader(aiops.aiopsRepo).
				WithEvidenceReader(aiops.aiopsRepo).
				WithLocaleResolver(settings.settingSvc)
			rcaInv = rcaInvConcrete
			log.Info("alert: structured RCA investigator wired",
				slog.String("summarizer_provider", firstNonEmpty(sumProvider, "llm_default")),
				slog.String("summarizer_model", firstNonEmpty(sumModel, "llm_default")))
		}
	}

	if chained := managerbizalert.ChainInvestigators(initialInv, rcaInv); chained != nil {
		alerts.alertUC.SetInvestigator(chained)
	}

	// Report scheduler + API (HLD-014): scheduled operational reports.
	// Routes are mounted even when the LLM runtime is unavailable, so the
	// UI can list existing reports and surface a clear not-configured
	// error on generate instead of a route-level 404.
	reportRepo := managerreportdata.NewRepo(storage.db)
	// T-50：投递器建在 LLM 分支**外面** —— 机电报表不需要 LLM，但它要推送
	// （FR-705 的「定时推送」）。建在分支里会让"没配 LLM 的部署"连推送都没有了。
	reportDeliverer := managerreportdelivery.NewNotificationDeliverer(alerts.alertRepo, notifyRouter)
	var reportGen managerbizreport.Generator
	reportSchedulerReady := false
	if reportRT := runtime.aiopsRuntime; reportRT != nil {
		// Pass the prom query client for fleet resource trends; a typed-nil
		// guard mirrors the tools wiring so a missing client stays a clean
		// untyped nil (collector degrades Resource.Available=false).
		var reportProm managerreportdata.PromQuerier
		if telemetry.promQueryClient != nil {
			reportProm = telemetry.promQueryClient
		}
		reportGen = managerbizreport.NewWorkerGenerator(
			reportRepo,
			managerreportdata.NewFactsCollector(storage.db, reportProm),
			reportRT,
			managerbizreport.GeneratorConfig{
				DefaultLocale:   firstNonEmpty(os.Getenv("ONGRID_DEFAULT_LOCALE"), "en"),
				PublicURL:       cfg.PublicURL,
				TimeoutProvider: settings.settingSvc.AgentLLMTimeout,
			},
			log,
		).
			WithDeliverer(reportDeliverer).
			WithReadyCheck(models.llmSettingsResolver.CheckReady)
		reportSchedulerReady = true
		log.Info("report: generator wired")
	} else {
		reportGen = managerbizreport.NewUnavailableGenerator("LLM provider not configured")
		log.Info("report: API wired without generator", slog.String("reason", "LLM provider not configured"))
	}
	// ---- T-50：机电周期报表的生成端（按 scope_json.kind 分流）----
	//
	// **这个装饰器替换上面那个生成器**，因为生成端必须按 scope_json.kind 分流：
	// 平台的 FactsCollector 只认 fleet_tags / edge_ids / severity_min，
	// `ParseScope` 对未知键静默忽略 —— 直接把 mechops 的 scope_json 丢进去会生成
	// 一份**平台车队报告**（不是报错，是一份看起来正常的错报告）。
	//
	// 它**不实现** `Ready(ctx) error` → 平台的 ensureGeneratorReady 放行，于是
	// 没配 LLM 的部署里机电报表也能跑（机电报表是纯 SQL + 模板 Markdown）。
	// 非 mechops 报表的 ready 检查在装饰器内部显式做，失败落一条 failed 行。
	var mechopsDomain *bizmechops.Service
	if mechops != nil {
		mechopsDomain = mechops.domainSvc
	}
	reportRouter := newMechopsReportAdapter(mechopsReportDeps{
		Repo:      reportRepo,
		ReadRepo:  reportRepo,
		Delegate:  reportGen,
		Deliverer: reportDeliverer,
		Svc:       mechopsDomain,
		PublicURL: cfg.PublicURL,
		Log:       log,
	})
	// 环在这里合上：适配器要回调本域用例，而它自己也得在平台 Usecase 构造之前
	// 就位（Usecase 持有的 generator 就是它）。所以端口在构造之后挂。
	if mechopsDomain != nil {
		mechopsDomain.SetPeriodReportPort(reportRouter)
	}
	reportUC := managerbizreport.NewUsecase(reportRepo, reportRouter, uuid.NewString).
		WithReadRepo(reportRepo).
		WithDefaultLocale(firstNonEmpty(os.Getenv("ONGRID_DEFAULT_LOCALE"), "en"))
	// ---- T-50 D-1 的**保守替代**：只在确实存在 kind=mechops 排期时放行排期器 ----
	//
	// 不无条件置 true：那会让平台自己的报表在无 LLM 时从"报错不落行"变成"落一条
	// failed 行" —— 这是平台域的行为变化，而本任务只该改机电域。
	// 代价：启动期多一次查询（本域排期是"每周期 × 每范围一条"的量级，可忽略）。
	//
	// 回滚：把下面这一段去掉、恢复 `reportSchedulerReady = reportRT != nil` 的
	// 那一行判断即可（`bootstrap_automation.go` 这一处是唯一回滚点）。
	if !reportSchedulerReady {
		if n := countMechopsSchedules(rootCtx, reportRepo, log); n > 0 {
			reportSchedulerReady = true
			log.Info("report: scheduler armed for mechops schedules", slog.Int("count", n))
		}
	}
	if reportSchedulerReady {
		managerbizreport.NewScheduler(reportUC, log).Start(rootCtx)
		log.Info("report: scheduler wired")
	}
	reportHandler := managerserverreport.NewHandler(reportUC)

	// Flow orchestration (HLD-016): user-authored workflow DAGs executed
	// over the existing agent / tool / notify subsystems. Routes mount
	// even when the LLM runtime is down — tool/notify/condition nodes
	// still work; only agent nodes degrade with a clear error.
	flowRepo := managerflowdata.NewRepo(storage.db)
	flowRunRepo := managerflowdata.NewRunRepo(storage.db)
	// Captured so MCP tools (discovered later, after mcpUC exists) can be
	// appended to the same dispatch map the flow engine uses.
	flowInvoker := managersvcflow.NewToolInvoker(aiops.toolsReg, reg)
	flowExec := managerbizflow.Executors{
		Tools:  flowInvoker,
		Notify: managersvcflow.Notifier{Channels: alerts.alertRepo, Router: notifyRouter},
		LLM:    managersvcflow.LLMRunner{Client: models.llmClient},
	}
	if flowRT := runtime.aiopsRuntime; flowRT != nil {
		flowExec.Agent = managersvcflow.AgentRunner{Runtime: flowRT}
	}
	flowUC := managerbizflow.NewUsecase(flowRepo, flowRunRepo,
		managerbizflow.NewEngine(flowExec, flowRunRepo, log), log).
		WithToolCatalog(managersvcflow.ToolCatalog{Registry: aiops.toolsReg}).
		WithLLM(managersvcflow.LLMRunner{Client: models.llmClient})
	flowUC.HealStaleRuns(rootCtx)
	// HLD-016 triggers: alert dispatcher (auto-start matching flows when an
	// alert fires) + cron scheduler (time-based flows). Both nil-safe and
	// independent of the LLM runtime — tool/notify/condition flows run
	// regardless of whether agent nodes are usable.
	alerts.alertUC.SetWorkflowDispatcher(managerbizflow.NewDispatcher(flowUC, log))
	managerbizflow.NewScheduler(flowUC, log).Start(rootCtx)
	flowHandler := managerserverflow.NewHandler(flowUC)
	log.Info("flow: orchestration wired (alert + cron triggers active)")

	// Boot compensation pass for the structured RCA path: incidents that
	// fired while no LLM provider was configured had their auto-investigation
	// silently skipped (RecordFiring nil-checks the investigator), so the
	// IncidentDetail page would show status=not_started forever. Now that
	// the investigator is wired, re-enqueue any unstarted incidents in the
	// last 24h through the normal severity / inflight / concurrency-cap
	// gates. Bounded by limit=100 to cap the LLM burst (the global
	// concurrency cap further damps it). Goroutine + brief detached ctx so
	// boot doesn't block on the DB scan.
	if rcaInvConcrete != nil {
		go managersvcalert.BackfillInvestigations(rcaInvConcrete, alerts.alertUC, log)
	}

	return &automationModule{
		rcaInvConcrete: rcaInvConcrete,
		reportHandler:  reportHandler,
		flowInvoker:    flowInvoker,
		flowUC:         flowUC,
		flowHandler:    flowHandler,
	}
}
