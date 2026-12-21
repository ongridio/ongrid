package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/ongridio/ongrid/internal/pkg/config"
	"github.com/ongridio/ongrid/internal/pkg/logger"
	"github.com/ongridio/ongrid/internal/pkg/notify"
	"github.com/ongridio/ongrid/internal/pkg/prom"
	"github.com/ongridio/ongrid/internal/pkg/resultanalysis"
)

// version is overwritten at build time via -ldflags.
var version = "dev"

func main() {
	if len(os.Args) == 2 && os.Args[1] == resultanalysis.WorkerArg {
		if err := resultanalysis.Worker(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			if errors.Is(err, resultanalysis.ErrOutputLimit) {
				os.Exit(resultanalysis.OutputLimitExitCode)
			}
			os.Exit(1)
		}
		return
	}
	// T-66b 主码全量重赋（维护子命令）。拦截点与 resultanalysis.WorkerArg 同形：
	// 复用现有二进制、不起 HTTP / worker / tracing、不开 bootstrapStorage（它会跑
	// migration）。退出码 0 = 完成且无冲突；2 = 完成但有冲突 / 回滚 cas_miss /
	// 审计失败；1 = 参数、DB 或取数失败（见 recode_province_codes.go 文件头）。
	if len(os.Args) >= 2 && os.Args[1] == recodeSubcommand {
		os.Exit(runRecodeProvinceCodes(os.Args[2:]))
	}
	// T-66c 存量设备补码（维护子命令，与 recodeSubcommand 并列）。同样不开
	// bootstrapStorage；退出码口径一致（0 完成无冲突 / 2 有冲突或审计失败 /
	// 1 参数、DB 或取数失败，见 backfill_code_meta.go 文件头）。
	if len(os.Args) >= 2 && os.Args[1] == codeMetaSubcommand {
		os.Exit(runBackfillCodeMeta(os.Args[2:]))
	}
	// C2（docs/21 §4.2）：存量主码"位置段二次重赋"（位置段 `ACC-*` → `AZ????`，
	// 主码与位置码两列同改）。与上两个子命令并列，同样不开 bootstrapStorage；
	// 退出码口径一致（0 完成无冲突 / 2 有冲突或审计失败 / 1 参数、映射表、DB
	// 或取数失败，见 restage_province_codes.go 文件头九条纪律）。
	if len(os.Args) >= 2 && os.Args[1] == restageSubcommand {
		os.Exit(runRestageProvinceCodes(os.Args[2:]))
	}
	if err := run(); err != nil {
		os.Exit(1)
	}
}

func run() (runErr error) {
	fmt.Fprintf(os.Stderr, "ongrid %s starting\n", version)

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "config load: %v\n", err)
		return err
	}

	log := logger.WithService(logger.New(slog.LevelInfo), "ongrid")
	log.Info("configuration loaded",
		slog.String("http_addr", cfg.HTTPAddr),
		slog.String("metrics_addr", cfg.MetricsAddr),
		slog.String("frontier_addr", cfg.FrontierClient.Addr),
		slog.String("frontier_service_name", cfg.FrontierClient.ServiceName),
		slog.String("db_dialect", cfg.DB.Dialect),
		slog.String("version", version),
	)

	// Parent context cancelled on SIGINT/SIGTERM.
	rootCtx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	var cleanup startupCleanup
	defer func() {
		// Preserve fatal exits: shutdown hooks previously ran only on normal return.
		if runErr == nil {
			defer cancel()
			cleanup.run()
		}
	}()

	tracing := bootstrapTracing(rootCtx, log, &cleanup, cfg.Traces.SplitTenants)
	storage, err := bootstrapStorage(rootCtx, cfg, log)
	if err != nil {
		return err
	}
	iam, err := bootstrapIAM(rootCtx, cfg, log, storage)
	if err != nil {
		return err
	}

	// Prometheus registry shared by all BCs.
	reg := prom.NewRegistry()
	// Self-observability collectors (alert evaluator latency, prom remote_write
	// outcome). Registered once here so package-globals in internal/pkg/prom
	// are non-nil before any evaluator tick or promwrite Push runs.
	prom.RegisterManagerMetrics(reg, log.With(slog.String("comp", "prom-manager-metrics")))
	notifyRouter := notify.NewFromConfig(cfg.Notification, log.With(slog.String("comp", "notify")))

	settings := bootstrapSettings(rootCtx, cfg, log, storage)
	models := bootstrapModels(rootCtx, cfg, log, reg, settings)
	devices := bootstrapDevices(rootCtx, cfg, log, storage, iam, settings)
	alerts := bootstrapAlerts(rootCtx, cfg, log, storage)
	telemetry, err := bootstrapTelemetry(rootCtx, cfg, log, storage, settings, models, devices, alerts)
	if err != nil {
		return err
	}
	mechops, err := bootstrapMechOps(rootCtx, cfg, log, reg, storage, iam, alerts, telemetry, devices, notifyRouter, settings)
	if err != nil {
		return err
	}
	tunnel, err := bootstrapTunnel(rootCtx, cfg, log, &cleanup, storage, iam, devices, alerts, telemetry, mechops)
	if err != nil {
		return err
	}
	aiops := bootstrapAIOps(cfg, log, notifyRouter, storage, settings, models, devices, alerts, telemetry, tunnel)
	// #59 EP-6 action skills: the skill service is owned by aiops, which is
	// assembled after mechops (aiops needs tunnel, tunnel needs mechops), so
	// the port is attached here instead of inside bootstrapMechOps.
	//
	// Guarded: bootstrapMechOps returns an empty module when
	// ONGRID_MECHOPS_ENABLED=false, so domainSvc is nil in the default
	// configuration. Calling the setter unconditionally dereferences the nil
	// receiver and panics at boot (hit on the 10.7.30.47 rollout).
	if mechops.domainSvc != nil {
		mechops.domainSvc.SetSkillPort(newSkillAdapter(aiops.skillSvc))
	}
	knowledge := bootstrapKnowledge(rootCtx, cfg, log, storage, settings, telemetry, aiops)
	// T-44/T-45 知识线：向量索引端口 + 根因知识端口。
	//
	// 与上面 SetSkillPort 同一形状、同一理由 —— knowledge 模块在 mechops 之后
	// 装配（mechops 是 tunnel 的前置），所以端口只能在构造之后挂。
	//
	// 两处 nil 保护都是**必须**的：
	//   · domainSvc 在 ONGRID_MECHOPS_ENABLED=false 时是 nil（默认配置），
	//     无条件解引用会在启动时 panic（10.7.30.47 那次rollout 踩过）；
	//   · newKnowledgeIndexAdapter 在 embedder 为 nil（没配
	//     ONGRID_EMBEDDING_API_KEY）时返回 nil，而 nil 端口在 biz 侧就是
	//     "degraded=embedder_unconfigured" —— 不挂比挂一个空实现更诚实。
	if mechops.domainSvc != nil {
		if idx := newKnowledgeIndexAdapter(knowledge.embedder, knowledge.qdrantClient,
			log.With(slog.String("comp", "mechops-knowledge"))); idx != nil {
			mechops.domainSvc.SetKnowledgeIndex(idx)
		}
		// 根因端口：实现方就是本域自己（Options.Knowledge 的契约由 T-31 冻结），
		// 所以这里挂的是同一个对象 —— root_cause_uc.go 一个字符不用改。
		mechops.domainSvc.SetKnowledgePort(mechops.domainSvc)
	}
	runtime := bootstrapRuntime(rootCtx, cfg, log, reg, tracing, models, devices, telemetry, tunnel, aiops, settings)
	automation := bootstrapAutomation(rootCtx, cfg, log, reg, notifyRouter, &cleanup, storage, settings, models, alerts, telemetry, aiops, runtime, mechops)
	system := bootstrapSystem(cfg, storage, iam, settings, models, telemetry, aiops, knowledge, automation)
	extensions := bootstrapExtensions(rootCtx, cfg, log, reg, notifyRouter, storage, settings, devices, alerts, tunnel, aiops, runtime, automation, iam)
	imbridge := bootstrapIMBridge(rootCtx, cfg, log, storage, models, devices, alerts, telemetry, aiops, runtime, extensions, reg)
	external, err := bootstrapExternalMCP(cfg, log, reg, storage, settings, devices, tunnel, aiops, extensions)
	if err != nil {
		return err
	}
	http, err := buildHTTPServers(cfg, log, reg, iam, settings, devices, telemetry, tunnel, aiops, runtime, imbridge, automation, system, extensions, external, mechops)
	if err != nil {
		return err
	}
	return runWorkers(rootCtx, cfg, log, notifyRouter, storage, settings, devices, alerts, telemetry, aiops, runtime, automation, http, external, mechops)
}

// startupCleanup preserves the original reverse shutdown order.
type startupCleanup []func()

func (c *startupCleanup) add(fn func()) { *c = append(*c, fn) }

func (c *startupCleanup) run() {
	// Defer every hook so a panicking hook does not skip earlier acquisitions.
	for _, fn := range *c {
		defer fn()
	}
}
