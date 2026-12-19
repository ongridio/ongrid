package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	iambizuser "github.com/ongridio/ongrid/internal/iam/biz/user"
	iammodel "github.com/ongridio/ongrid/internal/iam/model"
	manageralertbiz "github.com/ongridio/ongrid/internal/manager/biz/alert"
	managerbizedge "github.com/ongridio/ongrid/internal/manager/biz/edge"
	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	managerbizsecret "github.com/ongridio/ongrid/internal/manager/biz/secret"
	managerbizsetting "github.com/ongridio/ongrid/internal/manager/biz/setting"
	managersvcskill "github.com/ongridio/ongrid/internal/manager/biz/skill"
	biztopology "github.com/ongridio/ongrid/internal/manager/biz/topology"
	alertstore "github.com/ongridio/ongrid/internal/manager/data/alert/store"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	topologymodel "github.com/ongridio/ongrid/internal/manager/model/topology"
	mechopsserver "github.com/ongridio/ongrid/internal/manager/server/mechops"
	mechopssvc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/config"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/notify"
	pkgpromquery "github.com/ongridio/ongrid/internal/pkg/promquery"
	"github.com/ongridio/ongrid/internal/pkg/secretbox"
	"github.com/ongridio/ongrid/internal/pkg/tunnel"
	"github.com/prometheus/client_golang/prometheus"
)

// mechopsModule is the wiring surface consumed by http.go and workers.go.
type mechopsModule struct {
	enabled   bool
	h5Enabled bool
	handler   *mechopsserver.Handler
	service   *mechopssvc.Service
	domainSvc *bizmechops.Service
	sampleTap *mechopsSampleTap
	// edgeConfig carries the tunnel caller once bootstrapTunnel has built it,
	// so StageCredentials can ship secrets (boot order: tunnel after mechops).
	edgeConfig *edgeConfigAdapter

	// workerLock serialises the four stateful workers across manager
	// instances (S-8). sqlite / single-instance deployments acquire it
	// immediately; MySQL uses a session-scoped advisory lock held on a
	// dedicated connection.
	sqlDB    *sql.DB
	dialect  string
	lockConn *sql.Conn
	log      *slog.Logger
}

// waitForWorkerLock blocks until this instance owns the mechops worker lock,
// retrying every 30s so a crashed holder is replaced automatically. It
// returns false only when ctx is cancelled.
func (m *mechopsModule) waitForWorkerLock(ctx context.Context) bool {
	if m == nil || m.sqlDB == nil || m.dialect != "mysql" {
		return true
	}
	for {
		conn, err := m.sqlDB.Conn(ctx)
		if err == nil {
			var got sql.NullInt64
			if qerr := conn.QueryRowContext(ctx, "SELECT GET_LOCK('ongrid:mechops:workers', 0)").Scan(&got); qerr == nil && got.Valid && got.Int64 == 1 {
				m.lockConn = conn // held for the process lifetime
				m.log.Info("mechops: worker lock acquired")
				return true
			}
			_ = conn.Close()
		}
		m.log.Debug("mechops: worker lock busy; retrying in 30s", slog.Any("err", err))
		select {
		case <-ctx.Done():
			return false
		case <-time.After(30 * time.Second):
		}
	}
}

// bootstrapMechOps wires the mechops domain. It MUST run before
// bootstrapTunnel so the PromIngester decorator can wrap Wiring (⑫).
func bootstrapMechOps(
	_ context.Context,
	cfg *config.Config,
	log *slog.Logger,
	reg *prometheus.Registry,
	storage *storageModule,
	iam *iamModule,
	alerts *alertsModule,
	telemetry *telemetryModule,
	devices *devicesModule,
	notifyRouter *notify.Router,
	settings *settingsModule,
) (*mechopsModule, error) {
	mod := &mechopsModule{}
	if !cfg.MechOps.Enabled {
		log.Info("mechops: disabled (ONGRID_MECHOPS_ENABLED=false)")
		return mod, nil
	}
	// #62 evaluator self-observability. Registered before the workers start so
	// the first tick already has live counters; nil-safe when registration
	// fails (helpers no-op on a nil vector).
	bizmechops.RegisterMetrics(reg, log.With(slog.String("comp", "mechops-metrics")))
	repo := mechopsdata.New(storage.db)
	// FR-506：把「停产备件 × 受影响在役资源」投影成 mechops_spare_part_discontinued
	// 序列供 Prometheus 抓取（规则模板 spare_discontinued 的指标生产者）。
	bizmechops.RegisterSpareDiscontinuedCollector(reg, repo, log.With(slog.String("comp", "mechops-metrics")))
	edgeConfig := newEdgeConfigAdapter(devices, log)
	iamAdapter := newIAMDomainAdapter(iam)
	userDirectory := newUserDirectoryAdapter(iam)
	domain := bizmechops.New(bizmechops.Options{
		Config:    mechOpsBizConfig(cfg),
		Types:     repo,
		Sites:     repo,
		Resources: repo,
		Collect:   repo,
		Status:    repo,
		Alerts:    repo,
		Orders:    repo,
		Views:     repo,
		// S0 / FR-101 + FR-104. Both are served by the same *store.Repo — the
		// repository is one GORM implementation behind every consumer interface,
		// so wiring is a matter of handing it over once per interface.
		Contracts: repo,
		FA:        repo,
		Ledger:    repo,
		// T-55：备件四表（主数据 / 库位 / 分地点库存 / 消耗基线）。
		// 同一个 *store.Repo 实现，一次交付即可。
		Spares: repo,
		// T-36：备件关系两表 + 主数据写入面（FR-503）。
		//
		// 与 Spares 是两个不同的**接口**、同一个 *store.Repo 实现。分开接是为了让
		// "T-55 的读路径只读"在类型上成立；漏了这一行会让 T-36 的 14 个端点
		// 全部 501 mechops.not_wired（而不是静默返回空列表）。
		SpareMaster: repo,
		// T-37：两级库存、看板、领用扣减、补货与流水（FR-504，第 33/34 张表）。
		//
		// 第三个备件端口、同一个 *store.Repo。漏了这一行的后果是：
		//   - 14 个库存端点全部 501 mechops.not_wired；
		//   - **关单的「待换回」门禁被跳过**（它 nil 时按设计跳过，避免让
		//     "库存端口没接"变成"所有单关不掉"）—— 于是"应急替代件没换回也能
		//     关单"这条 P0 规则会静默失效。所以这一行必须与 T-37 的代码同批上线。
		SpareStock: repo,
		// T-38：盘点两表（FR-505，第 35/36 张表）。同一个 *store.Repo。
		//
		// 漏了这一行的后果是 12 个盘点端点全部 501；而**领用的"盘点进行中
		// 不可领件"门禁不受影响**（它走 SpareStock.HasOpenStocktake）——
		// 所以这个装配缺陷不会伪装成"盘点功能没上线"，它只会让盘点做不了。
		Stocktakes: repo,
		// FR-109：编码申请单与编码字典版本（mechops_code_requests 第 44 张、
		// mechops_code_dict_versions 第 45 张）+ FR-108 的赋码落库。同一个 *store.Repo。
		//
		// 漏了这一行的后果是确定的：12 条编码端点全部 501 mechops.not_wired
		// （**不返回空列表** —— 空列表长得像"还没有任何申请单"，而真相是装配
		// 缺陷），编码查询导出也一样。newService 里还有一次从 Resources 做类型
		// 断言的自动接续（同 FR-703 的 SAMonthly），但那是兜底，不是借口：
		// 这一行必须显式写出来（"哪个任务装配了哪个端口"要能从装配文件读出来）。
		CodeRequests: repo,
		// T-49：绩效五维评价（mechops_performance_snapshots，第 38 张表）。
		// 同一个 *store.Repo。
		//
		// 漏了这一行的后果：绩效四个端点全部 501 mechops.not_wired（**不返回空
		// 视图** —— 空视图长得像"这个周期没有工单"，而真相是装配缺陷；而那四个
		// 端点里有一个是**锁定**，空视图会让"锁了但没数据"和"没锁"无法区分）。
		Performance: repo,
		// T-50：周期报表的跑批行（mechops_report_runs，第 39 张表）。同一个 *store.Repo。
		//
		// 漏了这一行：报表 9 个端点全部 501。注意它 not-wired **不影响平台报表**
		// （平台 biz/report 一行不改）：机电报表只是少了一个域。
		// PeriodReport（平台 report 域的适配器）由 bootstrapAutomation 在构造之后
		// 通过 SetPeriodReportPort 挂上 —— 它要回调本域用例，有装配环。
		ReportRuns: repo,
		// T-46 / T-47：AI 评测底座两张表（mechops_anomaly_models 第 40 张、
		// mechops_anomaly_results 第 41 张）。同一个 *store.Repo。
		//
		// 漏了这一行：两条 /ai-eval/* 端点与两个 loop 全部 501
		// mechops.not_wired（**不返回空报表** —— 空报表长得像"一切安静"，
		// 会让两周影子的结论变成"没有收敛问题"）。
		//
		// 注意 `mechops_anomaly_models` 的两行种子不在装配层：它由
		// `store.Migrate` 里的 `ensureAnomalyModels` **无条件**种下（在
		// `if !seed` 之前）—— 那是"代码自己的运行契约"，不是运维该录的业务
		// 目录，缺它则 worker 无处写结果。
		AIEval: repo,
		// T-44：知识条目（mechops_knowledge_entries，第 37 张表）。同一个 *store.Repo。
		//
		// 漏了这一行的后果是确定的：T-44/T-45 的 12 条端点全部 501
		// mechops.not_wired（**不返回空列表** —— 空列表长得像"还没录知识"），
		// 而索引 worker 直接返回 not-wired（而不是空转，空转会让"从来没有索引过"
		// 看起来像"没有待索引的条目"）。
		KnowledgeRepo: repo,
		// T-18：影子统计 + 症状落库的存储方法（ScanShadow / ListFaIDMissing /
		// SetIncidentFaIDs / ListUnboundEvidence / UpsertSymptoms / Reconcile /
		// 正式收敛比）。同样是同一个 *store.Repo；不接会让
		// GET /symptoms/shadow 与两个 worker 报 501 not_wired，而不是返回一张
		// 看起来"一切安静"的空报表。
		Symptoms: repo,
		// T-21：告警标注（mechops_alert_labels）。同一个 *store.Repo。
		//
		// 这一行漏了会让**所有关闭工单的动作 501**（门禁 fail-closed，
		// 设计 R-3）—— 所以它与 Labels 的实现在同一个 PR 内交付。表由启动时
		// Migrate 建，不存在"表没建但代码在跑"的正常窗口。
		//
		// 同时它让 T-19 的误报率端口自愈装配上（newService 里接
		// falsePositiveAdapter），否则规则准入闸门永远是 no_false_positive_data。
		Labels: repo,
		// T-13：状态循环的实时取数与流水。同一个 store.Repo 实现两个端口。
		FAState:        repo,
		FAStateHistory: repo,
		// T-19：规则生命周期三列（lifecycle_stage / stage_entered_at / stage_reason）。
		// 误报率与噪声预算两个端口的实现分别在 T-21 / T-20，现在留空 —— 空端口
		// 会让 canary 一律被拦住（"尚无标注数据"），这正是期望的行为。
		RuleStages: repo,
		Audit:      repo,
		IAM:        iamAdapter,
		Metrics:    newMetricAdapter(telemetry.promQueryClient),
		Notify:     newNotifyAdapter(notifyRouter, alerts, log),
		EdgeConfig: edgeConfig,
		Topology:   newTopologyAdapter(devices, repo, log),
		Edges:      newEdgeDeviceAdapter(devices),
		// MetricWriter publishes the domain's own counters through the
		// package-level vectors RegisterMetrics registered above.
		MetricWriter: bizmechops.PromMetricWriter{},
		EdgeHealth:   newEdgeHealthAdapter(devices),
		Investigator: newInvestigatorAdapter(alertstore.NewInvestigationRepo(storage.db)),
		Credential:   newCredentialAdapter(storage),
		// T-30：成本费率（mechops_cost/labor_rate_cent_per_hour 与
		// mechops_cost/downtime_loss_cent_per_minute）。配置入口是既有的
		// PUT /v1/system-settings/{category}/{key}，本任务零新增端点。
		//
		// nil 只会在 settings 模块缺失时出现（正常装配不会）：那会让成本补录
		// 报 501，而**不会**让详情页失败 —— 派生只看行上的快照。
		Settings: newSettingsAdapter(settings),
		// T-53：数据保留（mechops_fa_state_history / mechops_alert_labels 的
		// 硬删 + 过期行计数）。同一个 *store.Repo。
		//
		// nil 时清理循环会**跳过**这两张表并如实报 wired=false（不是 501：
		// 后台任务没有 HTTP 调用方）。装配在这里是为了让"端口漏接"在启动时
		// 就能从 GET /retention/status 看到，而不是等半年后磁盘满了才发现。
		Retention: repo,
		// T-52：通知渠道可达性（清单 + 测试消息）。走 alert 域的渠道表与
		// 既有的 sender 工厂 —— 见 newNotifyProbeAdapter。
		NotifyProbe: newNotifyProbeAdapter(alerts, notifyRouter, log),
		// T-32：技术人员画像（mechops_technicians）。同一个 *store.Repo。
		//
		// 漏装配的后果是确定的：候选列表与名录都 501 not_wired，而提示文案还
		// 写着"先登记人员"—— 那个入口打不开。所以它与表在同一个 PR 内交付。
		Technicians: repo,
		// T-32：账号状态（只解决"这个账号还能不能用"）。
		//
		// nil（iam 未装配）时**候选照常返回**，只是不做停用账号过滤；
		// 装配了但 List 报错时同样不过滤，只是把 directory_available 置 false
		// 并留一条 Warn。绝不 5xx、绝不空列表 —— 过滤依据缺失不能变成故障。
		Users: userDirectory,
		// T-34：巡检计划与执行（第 29/30 张表）。同一个 *store.Repo。
		//
		// 漏装配的后果是确定的：巡检全部端点 501、RunInspectionLoop 直接返回
		// not-wired（而不是空转）—— 空转会让"巡检从来没有触发过"看起来像
		// "计划都还没到点"。所以它与两张表在同一个 PR 内交付。
		Inspections: repo,
		// T-34：**本期显式为 nil，这是"dry_run=false 不可达"的第二道锁**。
		//
		// 第一道是 HTTP 层（POST /inspection/runs 传 dry_run=false → 400
		// mechops.write_verify_locked），这里是第二道：即使有人把 400 去掉，
		// 非 dry-run 路径也只会 failed(action_not_wired)，**绝不静默成功**
		// （静默成功会让"演练"变成"以为做过"）。
		//
		// 打开真下发的那一天必须同时做三件事：装配一个真的 InspectionActionPort、
		// 去掉 HTTP 400、补权限键与二次确认（设计 Q-5 登记给 T-51）。
		InspectionActions: nil,
		Log:               log,
	})
	svc := mechopssvc.New(domain, iamAdapter)
	// T-24 现场端：企微 OAuth 适配器 + 复用平台签发器。
	// 三个必填项缺一就整组不挂（mod.h5Enabled=false），服务照常启动 ——
	// PC 控制台不该因为企微没配就起不来。
	if cfg.WeCom.H5Enabled() {
		wecom := mechopssvc.NewWeComOAuth(mechopssvc.WeComSettings{
			CorpID: cfg.WeCom.CorpID, Secret: cfg.WeCom.Secret,
			AgentID: cfg.WeCom.AgentID, BaseURL: cfg.WeCom.BaseURL,
		})
		// DT-C-03：企微 userid → 平台用户的映射。数据源是
		// `mechops_technicians.wecom_user_id`（同一个 *store.Repo），运维入口是
		// POST/PATCH /v1/mechops/technicians —— 不靠"userid 恰好是数字"去猜用户。
		// 没有档案的企微成员仍然 403 h5_identity_unmapped（fail-closed）。
		wecom.WithResolver(mechopssvc.DirectoryResolver(repo))
		domain.SetH5Ports(wecom, mechopssvc.NewSignerIssuer(iam.signer))
		mod.h5Enabled = true
	}

	mod.enabled = true
	mod.handler = mechopsserver.New(svc)
	mod.service = svc
	mod.domainSvc = domain
	mod.sampleTap = newMechopsSampleTap(domain, log)
	mod.edgeConfig = edgeConfig
	mod.sqlDB = storage.sqlDB
	mod.dialect = cfg.DB.Dialect
	mod.log = log.With(slog.String("comp", "mechops-workers"))
	log.Info("mechops: wired",
		slog.Int("rule_eval_seconds", cfg.MechOps.RuleEvalSeconds),
		slog.Int("offline_timeout_seconds", cfg.MechOps.OfflineTimeoutSeconds),
		slog.Bool("metrics_wired", telemetry.promQueryClient != nil))
	return mod, nil
}

func mechOpsBizConfig(cfg *config.Config) bizmechops.Config {
	m := cfg.MechOps
	return bizmechops.Config{
		Enabled:                m.Enabled,
		DefaultIntervalSeconds: m.DefaultCollectIntervalSeconds,
		MinIntervalSeconds:     m.CollectMinIntervalSeconds,
		StatusEvalSeconds:      m.StatusEvalIntervalSeconds,
		RuleEvalSeconds:        m.RuleEvalSeconds,
		OfflineTimeoutSeconds:  m.OfflineTimeoutSeconds,
		DegradedFailures:       m.DegradedConsecutiveFailures,
		StateDebounceSeconds:   m.StateDebounceSeconds,
		HistoryRetentionDays:   m.StatusHistoryRetentionDays,
		StormWindowSeconds:     m.AlertStormWindowSeconds,
		StormMaxPerWindow:      m.AlertStormMaxPerWindow,
		MaxTargetsPerEdge:      m.MaxCollectTargetsPerEdge,
		WorkerConcurrency:      m.WorkerConcurrency,
		ScreenRefreshSeconds:   m.ScreenRefreshSeconds,
		ScreenRoute:            m.ScreenFullscreenRoute,
		ImpactMaxDepth:         m.ImpactMaxDepth,
		MetricLabelAllowlist:   m.MetricLabelAllowlist,
		SeedCatalogs:           m.MigrateSeedCatalogs,
		FeatureFlags:           m.FeatureFlags,
		// T-18 正式版：症状落库开关。默认 false 时 Pass A 不发查询、不写库；
		// Pass B/C 仍每 30s 跑（既有症状要能收敛）。
		SymptomWrite: m.SymptomWrite,
	}
}

// ---------------------------------------------------------------------------
// IAM adapter — casbin `dom` is the numeric org id here, so the mechops
// domain identifier is rendered as "dom:<orgID>".
// ---------------------------------------------------------------------------

// orgLister 是 iam 组织表的最小读面：只取 `List(ctx)`。
//
// 窄接口（而不是直接要 *iambizorg.Service）：adapter 单测不必拖进整个 IAM
// 装配；而 `iam/biz/org.UseCase` 恰好有 `List(ctx) ([]*Org, error)`，
// 满足它的对象只有这一个，所以生产侧不需要任何转换。
type orgLister interface {
	List(ctx context.Context) ([]*iammodel.Org, error)
}

// iamDomainListTimeout 是 Domains() 自己的时间预算。
//
// 端口（mechops/ports.go 的 IAMPort.Domains()）不带 ctx —— 改端口签名会波及
// biz 侧全部 fake 与调用点（T-51 的替身一个不留）。所以这里自带 2s 上限：
// orgs 表是几十行、单条 `SELECT * FROM orgs`，同进程启动路径上的
// orgSvc.List 实测可忽略；2s 是"绝不拖住页面加载"的兜底，不是性能假设。
const iamDomainListTimeout = 2 * time.Second

type iamDomainAdapter struct {
	enf iamAuthzEnforcer
	// orgs 是 dom 树的来源（O-14）。nil = 未装配 → Domains() 返回 nil, nil
	// （与从前那个桩同形：PermissionsMe 的 `len(all) > 0` 兜住，不污染 doms）。
	orgs orgLister
}

type iamAuthzEnforcer interface {
	Allow(ctx context.Context, userID, orgID uint64, obj, act string) bool
	UserOrgs(ctx context.Context, userID uint64) ([]uint64, error)
	// T-51: the two read-only mechops queries the per-centre decision path needs.
	MechopsRolesOf(ctx context.Context, userID uint64) (map[string]string, error)
	MechopsGrantsOf(ctx context.Context, role string) (map[string]struct{}, error)
}

func newIAMDomainAdapter(iam *iamModule) *iamDomainAdapter {
	if iam == nil || iam.authzEnf == nil {
		return nil
	}
	a := &iamDomainAdapter{enf: iam.authzEnf}
	// 显式判 nil 再赋：把 (*iambizorg.Service)(nil) 装进接口会得到一个
	// "非 nil 接口 + nil 指针"，`a.orgs == nil` 变成 false，Domains() 就会
	// 在未装配时直接调用 List 而 panic。
	if iam.orgSvc != nil {
		a.orgs = iam.orgSvc
	}
	return a
}

func (a *iamDomainAdapter) DomainsOf(ctx context.Context, userID uint64) ([]string, error) {
	if a == nil || a.enf == nil {
		return nil, nil
	}
	orgs, err := a.enf.UserOrgs(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(orgs))
	for _, oid := range orgs {
		out = append(out, "dom:"+strconv.FormatUint(oid, 10))
	}
	return out, nil
}

func (a *iamDomainAdapter) Allow(ctx context.Context, userID uint64, dom, obj, act string) (bool, error) {
	if a == nil || a.enf == nil {
		return false, nil
	}
	oid, err := parseDom(dom)
	if err != nil {
		return false, err
	}
	return a.enf.Allow(ctx, userID, oid, obj, act), nil
}

// Domains 返回 dom 树 = 组织树（O-14 的根治点：这里原先是 `return nil, nil`）。
//
// 三条口径：
//
//   - **不过滤任何组织**（含 `默认组织`）：mechops 的 dom 就是 casbin 的 org id，
//     不存在"非中心组织"这回事；过滤会造出一份与 orgs 表不一致的答案。
//   - **按 org id 数值升序**：字符串序会把 `dom:10` 排到 `dom:2` 前面。前端
//     `normalizeCentres` 会再归一，但后端只输出一种确定序，日志与 diff 才可比。
//   - **错误透传不吞**：`List` 出错就返回 err。把 IAM 故障伪装成"你没有中心"
//     是最坏的假象（超管会以为系统没数据）；`PermissionsMe` 那边只记一行 warn
//     并退回 sc.Domains，行为不变但不再静默。
//
// 不缓存：调用面只有 /permissions/me（每次页面加载 1 次）与 /permissions/domains
// （手动）。缓存会引入"新建组织后 doms 不更新"的不一致，得不偿失。
func (a *iamDomainAdapter) Domains() ([]string, error) {
	if a == nil || a.orgs == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), iamDomainListTimeout)
	defer cancel()
	orgs, err := a.orgs.List(ctx)
	if err != nil {
		return nil, err
	}
	if len(orgs) == 0 {
		// 空表 → nil（而不是空切片）：PermissionsMe 的 `len(all) > 0` 兜住，
		// 不会把空 doms 当成"dom 树是空的"覆盖掉 sc.Domains。
		return nil, nil
	}
	ids := make([]uint64, 0, len(orgs))
	for _, o := range orgs {
		if o == nil {
			continue
		}
		ids = append(ids, o.ID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, "dom:"+strconv.FormatUint(id, 10))
	}
	return out, nil
}

// MechopsRolesOf returns centre → mechops role, keyed by "dom:<orgID>" (the
// manager-side spelling). It is a READ: no policy is written, so no other BC can
// observe a difference (T-51 §1.4).
func (a *iamDomainAdapter) MechopsRolesOf(ctx context.Context, userID uint64) (map[string]string, error) {
	if a == nil || a.enf == nil {
		return nil, nil
	}
	byOrg, err := a.enf.MechopsRolesOf(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(byOrg))
	for org, role := range byOrg {
		out["dom:"+org] = role
	}
	return out, nil
}

// MechopsGrantsOf returns one role's expanded key set (process-cached inside
// authz, invalidated when the matrix is seeded at boot).
func (a *iamDomainAdapter) MechopsGrantsOf(ctx context.Context, role string) (map[string]struct{}, error) {
	if a == nil || a.enf == nil {
		return map[string]struct{}{}, nil
	}
	return a.enf.MechopsGrantsOf(ctx, role)
}

// ---------------------------------------------------------------------------
// T-32 账号目录适配器（UserDirectoryPort）
// ---------------------------------------------------------------------------

// userDirectoryTTL 是快照的存活时间。
//
// 60s 的出处：派单面板是**人工点击**的频率（秒级到分钟级），而 IAM 的用户表在
// 内网是百级规模 —— 一次全量 List 在这个频率下可以忽略。真正的风险不是频率而是
// **缓存错误的后果**：把停用账号当成可用会让工单派进黑洞，所以错误一律不缓存。
const userDirectoryTTL = 60 * time.Second

// userDirectoryAdapter 把 IAM 的用户表收窄成"user_id → status"。
//
// 形状为什么是 List 全量而不是 GetByID 单查：internal/iam/biz/user 只有
// GetByID（单查，N 次往返）与 List（全量、无分页）。一个路段十几号人，选后者。
// IAM 侧将来加 ListBrief 时**只改这个适配器**（端口契约不变，设计 R-8）。
//
// 三条实现纪律：
//   - **错误不缓存**：IAM 抖一下不该让后面 60 秒全丢过滤能力；
//   - 缓存的是只读快照，调用方不得修改返回的 map；
//   - sync.Mutex 串行化，不引 singleflight（人工点击频率，没有惊群）。
type userDirectoryAdapter struct {
	uc   *iambizuser.Usecase
	now  func() time.Time
	mu   sync.Mutex
	at   time.Time
	snap map[uint64]string
}

func newUserDirectoryAdapter(iam *iamModule) *userDirectoryAdapter {
	if iam == nil || iam.userUC == nil {
		return nil // = 端口未接入，用例降级（不做停用过滤），不是故障
	}
	return &userDirectoryAdapter{uc: iam.userUC, now: time.Now}
}

func (a *userDirectoryAdapter) Statuses(ctx context.Context) (map[uint64]string, error) {
	if a == nil || a.uc == nil {
		return nil, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.snap != nil && a.now().Sub(a.at) < userDirectoryTTL {
		return a.snap, nil
	}
	// Usecase.List 已清空 PassHash（usecase.go），所以这里不会把口令哈希带进
	// mechops 域 —— 这是"用既有能力而不是新开一条查询"的前提。
	users, err := a.uc.List(ctx)
	if err != nil {
		return nil, err // ⚠️ 错误不缓存
	}
	snap := make(map[uint64]string, len(users))
	for _, u := range users {
		if u == nil {
			continue
		}
		snap[u.ID] = u.Status
	}
	a.snap, a.at = snap, a.now()
	return snap, nil
}

func parseDom(dom string) (uint64, error) {
	v, err := strconv.ParseUint(strings.TrimPrefix(dom, "dom:"), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid dom %q", dom)
	}
	return v, nil
}

// ---------------------------------------------------------------------------
// Prometheus adapter
// ---------------------------------------------------------------------------

type metricAdapter struct{ client *pkgpromquery.Client }

func newMetricAdapter(c *pkgpromquery.Client) *metricAdapter {
	if c == nil {
		return nil
	}
	return &metricAdapter{client: c}
}

func (m *metricAdapter) Query(ctx context.Context, expr string) ([]bizmechops.MetricSeries, error) {
	res, err := m.client.Query(ctx, expr, time.Now())
	if err != nil {
		return nil, err
	}
	return decodePromResult(res)
}

func (m *metricAdapter) QueryRange(ctx context.Context, expr string, from, to time.Time, step time.Duration) ([]bizmechops.MetricSeries, error) {
	res, err := m.client.QueryRange(ctx, expr, from, to, step)
	if err != nil {
		return nil, err
	}
	return decodePromResult(res)
}

func decodePromResult(res *pkgpromquery.InstantResult) ([]bizmechops.MetricSeries, error) {
	if res == nil || len(res.Result) == 0 {
		return nil, nil
	}
	switch res.ResultType {
	case "vector":
		var rows []struct {
			Metric map[string]string `json:"metric"`
			Value  []any             `json:"value"`
		}
		if err := json.Unmarshal(res.Result, &rows); err != nil {
			return nil, err
		}
		out := make([]bizmechops.MetricSeries, 0, len(rows))
		for _, r := range rows {
			out = append(out, bizmechops.MetricSeries{
				Labels: r.Metric,
				Values: []bizmechops.MetricPoint{{Ts: time.Now(), Value: promFloat(r.Value[1])}},
			})
		}
		return out, nil
	case "matrix":
		var rows []struct {
			Metric map[string]string `json:"metric"`
			Values [][]any           `json:"values"`
		}
		if err := json.Unmarshal(res.Result, &rows); err != nil {
			return nil, err
		}
		out := make([]bizmechops.MetricSeries, 0, len(rows))
		for _, r := range rows {
			series := bizmechops.MetricSeries{Labels: r.Metric}
			for _, v := range r.Values {
				if len(v) < 2 {
					continue
				}
				series.Values = append(series.Values, bizmechops.MetricPoint{
					Ts: time.Unix(int64(promFloat(v[0])), 0), Value: promFloat(v[1]),
				})
			}
			out = append(out, series)
		}
		return out, nil
	}
	return nil, nil
}

func promFloat(v any) float64 {
	switch x := v.(type) {
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	case float64:
		return x
	}
	return 0
}

// ---------------------------------------------------------------------------
// Notification adapter — reuses the existing channel rows + senders.
//
// The chain itself lives in service/mechops (consumer-defined ports, S-4); this
// adapter's only job is to bind those ports to the real biz/alert symbols at
// the assembly point (AGENTS.md: no direct biz→biz import).
// ---------------------------------------------------------------------------

// notifyAdapter satisfies bizmechops.NotifyPort.
type notifyAdapter struct {
	chain *mechopssvc.NotifyChain
	log   *slog.Logger
}

func newNotifyAdapter(router *notify.Router, alerts *alertsModule, log *slog.Logger) *notifyAdapter {
	if alerts == nil || alerts.alertRepo == nil || router == nil {
		return nil
	}
	chain := mechopssvc.NewNotifyChain(mechopssvc.NotifyChainOptions{
		Incidents:   alerts.alertRepo,      // GetIncidentByID
		Channels:    alerts.alertResolver,  // ChannelsFor (severity/scope/rule pinning)
		Inhibitor:   alerts.alertInhibitor, // Suppress (inhibition rules)
		Deliveries:  alerts.alertUC,        // RecordDelivery / FinishDelivery
		Sender:      router,                // SendVia
		BuildSender: manageralertbiz.BuildSenderFromChannel,
		Log:         log.With("comp", "mechops-notify"),
	})
	return &notifyAdapter{chain: chain, log: log.With("comp", "mechops-notify")}
}

func (n *notifyAdapter) Notify(ctx context.Context, req bizmechops.NotifyRequest) (bizmechops.NotifyResult, error) {
	if n == nil || n.chain == nil {
		return bizmechops.NotifyResult{}, nil
	}
	return n.chain.Notify(ctx, req)
}

// ---------------------------------------------------------------------------
// Topology adapter (#57) — walks the existing nodes / relations graph.
// ---------------------------------------------------------------------------

// topologyLister is the narrow slice of biz/topology.Usecase the impact walk
// needs. Declared locally so the adapter stays testable and the wiring only
// depends on two methods.
type topologyLister interface {
	ListRelations(ctx context.Context, f biztopology.RelationListFilter) ([]*topologymodel.Relation, int64, error)
	GetNode(ctx context.Context, id uint64) (*topologymodel.Node, error)
}

// topologyRelationPage is the per-node relation page the walk requests. The
// graph is operator-curated (tens of edges per node), so one page is enough;
// the value is a bound, not a pagination loop.
const topologyRelationPage = 200

// topologyResourceResolver 把拓扑节点映射回 mechops 资源（node_id 绑定）。
// root-cause 的拓扑邻居候选按 ResourceID 归并，Describe 不回填它会让
// 拓扑邻居永远被跳过、degraded 恒含 topology_unavailable。
type topologyResourceResolver interface {
	ResourceIDByNode(ctx context.Context, nodeID uint64) (uint64, error)
}

type topologyAdapter struct {
	uc  topologyLister
	res topologyResourceResolver
	log *slog.Logger
}

func newTopologyAdapter(devices *devicesModule, res topologyResourceResolver, log *slog.Logger) *topologyAdapter {
	if devices == nil || devices.topologyUC == nil {
		return nil
	}
	return &topologyAdapter{uc: devices.topologyUC, res: res, log: log.With(slog.String("comp", "mechops-topology"))}
}

// Impact returns the blast radius of nodeID: root plus everything within
// maxDepth hops. Traversal rules (depth bound, cycle safety, dangling-edge
// tolerance) live in bizmechops.WalkImpact so they are unit-tested without a
// database; this method is only the graph adapter.
func (t *topologyAdapter) Impact(ctx context.Context, nodeID uint64, maxDepth int) ([]bizmechops.ImpactNode, error) {
	if t == nil || t.uc == nil || nodeID == 0 {
		return nil, nil
	}
	nodes, err := bizmechops.WalkImpact(ctx, &topologyGraph{uc: t.uc, res: t.res, log: t.log}, nodeID, maxDepth)
	if err != nil {
		return nil, fmt.Errorf("mechops: topology walk: %w", err)
	}
	return nodes, nil
}

// topologyGraph adapts biz/topology's relation + node API onto the domain's
// ImpactGraph seam.
type topologyGraph struct {
	uc  topologyLister
	res topologyResourceResolver
	log *slog.Logger
}

// Neighbours follows every relation touching nodeID, in both directions.
func (g *topologyGraph) Neighbours(ctx context.Context, nodeID uint64) ([]uint64, error) {
	relations, _, err := g.uc.ListRelations(ctx, biztopology.RelationListFilter{
		SrcOrDstID: nodeID, Limit: topologyRelationPage,
	})
	if err != nil {
		return nil, err
	}
	out := make([]uint64, 0, len(relations))
	for _, rel := range relations {
		peer := rel.DstID
		if peer == nodeID {
			peer = rel.SrcID
		}
		if peer != 0 {
			out = append(out, peer)
		}
	}
	return out, nil
}

// Describe projects one topology node onto the impact view.
func (g *topologyGraph) Describe(ctx context.Context, nodeID uint64) (*bizmechops.ImpactNode, error) {
	node, err := g.uc.GetNode(ctx, nodeID)
	if err != nil {
		// A node deleted between the relation read and this call is not an
		// error for the walk — the relation is simply stale.
		g.log.Debug("mechops: impact node unavailable", slog.Uint64("node", nodeID), slog.Any("err", err))
		return nil, nil
	}
	if node == nil {
		return nil, nil
	}
	projected := impactNode(node, 0)
	if g.res != nil {
		if rid, err := g.res.ResourceIDByNode(ctx, node.ID); err == nil {
			projected.ResourceID = rid
		}
	}
	return &projected, nil
}

func impactNode(n *topologymodel.Node, distance int) bizmechops.ImpactNode {
	if n == nil {
		return bizmechops.ImpactNode{Distance: distance}
	}
	return bizmechops.ImpactNode{
		NodeID: n.ID, NodeType: n.Type, Name: n.Name, Distance: distance,
	}
}

// ---------------------------------------------------------------------------
// Skill adapter (#59) — runs EP-6 action skills through the existing registry.
// ---------------------------------------------------------------------------

// skillRunner is the narrow slice of biz/skill.Service the port needs.
type skillRunner interface {
	List(ctx context.Context, caller managersvcskill.Caller, category string) []managersvcskill.SkillSummary
	Execute(ctx context.Context, caller managersvcskill.Caller, in managersvcskill.ExecuteInput) (*managersvcskill.ExecuteOutput, error)
}

type skillAdapter struct{ svc skillRunner }

func newSkillAdapter(svc skillRunner) *skillAdapter {
	if svc == nil {
		return nil
	}
	return &skillAdapter{svc: svc}
}

// Run executes one skill. target edge/device travel as params (EP-6 action
// specs declare `edge_id` / `device_id`); skills that run on the manager
// (ScopeManager) ignore them.
func (a *skillAdapter) Run(ctx context.Context, skillKey string, params map[string]any, actorID uint64) (map[string]any, error) {
	if a == nil || a.svc == nil {
		return nil, fmt.Errorf("mechops: skill port not wired")
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("mechops: encode action params: %w", err)
	}
	out, err := a.svc.Execute(ctx, managersvcskill.Caller{UserID: actorID, Role: "admin"}, managersvcskill.ExecuteInput{
		Key:      skillKey,
		DeviceID: uintParam(params, "device_id"),
		EdgeID:   uintParam(params, "edge_id"),
		Params:   raw,
	})
	if err != nil {
		return nil, err
	}
	result := map[string]any{"ok": true}
	if out != nil {
		if len(out.Result) > 0 {
			var decoded any
			if err := json.Unmarshal(out.Result, &decoded); err == nil {
				result["result"] = decoded
			} else {
				result["result"] = string(out.Result)
			}
		}
		if out.Error != "" {
			result["ok"] = false
			result["error"] = out.Error
		}
	}
	return result, nil
}

// List exposes the action-capable skills for /extension-points/skills.
func (a *skillAdapter) List(ctx context.Context) ([]bizmechops.SkillInfo, error) {
	if a == nil || a.svc == nil {
		return []bizmechops.SkillInfo{}, nil
	}
	summaries := a.svc.List(ctx, managersvcskill.Caller{Role: "admin"}, "")
	out := make([]bizmechops.SkillInfo, 0, len(summaries))
	for _, skill := range summaries {
		out = append(out, bizmechops.SkillInfo{
			Key:         skill.Key,
			Title:       skill.Name,
			DangerLevel: string(skill.Class),
			Description: skill.Description,
		})
	}
	return out, nil
}

// uintParam reads an optional numeric param that may arrive as JSON number,
// float64, int or string (action params come from an operator form).
func uintParam(params map[string]any, key string) uint64 {
	raw, ok := params[key]
	if !ok {
		return 0
	}
	switch v := raw.(type) {
	case float64:
		return uint64(v)
	case int:
		return uint64(v)
	case int64:
		return uint64(v)
	case uint64:
		return v
	case string:
		parsed, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return 0
		}
		return parsed
	default:
		return 0
	}
}

// ---------------------------------------------------------------------------
// Edge device adapter (S-9) — is this edge a host-bound agent?
// ---------------------------------------------------------------------------

// hostBindingLookup is the narrow slice of the device repo the gate needs.
type hostBindingLookup interface {
	LookupHostDevice(ctx context.Context, edgeID uint64) (uint64, error)
}

type edgeDeviceAdapter struct{ repo hostBindingLookup }

func newEdgeDeviceAdapter(devices *devicesModule) *edgeDeviceAdapter {
	if devices == nil || devices.edgeDeviceRepo == nil {
		return nil
	}
	return &edgeDeviceAdapter{repo: devices.edgeDeviceRepo}
}

// IsHostBound reports whether edgeID owns a host device (edge_devices
// type=host). A gateway / tunnel-only edge has no collector runtime, so
// dispatch to it must fail fast (409 mechops.conflict) instead of pretending
// to succeed and never collecting.
func (a *edgeDeviceAdapter) IsHostBound(ctx context.Context, edgeID uint64) (bool, error) {
	if a == nil || a.repo == nil || edgeID == 0 {
		return false, nil
	}
	deviceID, err := a.repo.LookupHostDevice(ctx, edgeID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return false, nil // known edge, simply not host-bound
		}
		return false, err
	}
	return deviceID != 0, nil
}

// ---------------------------------------------------------------------------
// Edge health adapter (S-14) — mechops plugin buffer state from the heartbeat.
// ---------------------------------------------------------------------------

type edgeHealthAdapter struct{ uc *managerbizedge.Usecase }

func newEdgeHealthAdapter(devices *devicesModule) *edgeHealthAdapter {
	if devices == nil || devices.edgeUC == nil {
		return nil
	}
	return &edgeHealthAdapter{uc: devices.edgeUC}
}

// BufferHealth reports the mechops plugin's ring-buffer depth / overflow as last
// reported on the edge heartbeat (in-memory on the manager side).
func (a *edgeHealthAdapter) BufferHealth(_ context.Context, edgeID uint64) (int, bool, bool, error) {
	if a == nil || a.uc == nil || edgeID == 0 {
		return 0, false, false, nil
	}
	items := a.uc.PluginHealth(edgeID)
	for _, item := range items {
		if item.Name != mechopsPluginName {
			continue
		}
		return item.BufferDepth, item.BufferOverflow, true, nil
	}
	return 0, false, false, nil
}

const mechopsPluginName = "mechops"

// ---------------------------------------------------------------------------
// Investigator adapter (D-14) — alert AI report → mechops diagnosis view.
// ---------------------------------------------------------------------------

type investigatorAdapter struct{ repo investigationReader }

type investigationReader interface {
	GetByIncident(ctx context.Context, incidentID uint64) (*alertmodel.InvestigationReport, error)
}

func newInvestigatorAdapter(repo investigationReader) *investigatorAdapter {
	if repo == nil {
		return nil
	}
	return &investigatorAdapter{repo: repo}
}

// Report projects the alert investigation report onto the mechops view model.
// A missing report stays errs.ErrNotFound so the caller can tell "not
// investigated yet" from "store broken".
func (a *investigatorAdapter) Report(ctx context.Context, incidentID uint64) (*bizmechops.InvestigationReport, error) {
	if a == nil || a.repo == nil || incidentID == 0 {
		return nil, errs.ErrNotWiredYet
	}
	rep, err := a.repo.GetByIncident(ctx, incidentID)
	if err != nil {
		return nil, err
	}
	if rep == nil {
		return nil, errs.ErrNotFound
	}
	confidence := 0.0
	if rep.Confidence != nil {
		confidence = *rep.Confidence
	}
	return &bizmechops.InvestigationReport{
		Status: rep.Status, RootCause: rep.RootCause,
		EvidenceJSON: rep.EvidenceJSON, FindingsMD: rep.FindingsMD,
		Confidence: confidence,
	}, nil
}

// ---------------------------------------------------------------------------
// Credential adapter (D-4) — resolve a credential_ref and seal it for the Edge.
// ---------------------------------------------------------------------------

type credentialAdapter struct{ uc *managerbizsecret.Usecase }

func newCredentialAdapter(storage *storageModule) *credentialAdapter {
	if storage == nil || storage.secretUC == nil {
		return nil
	}
	return &credentialAdapter{uc: storage.secretUC}
}

// Seal resolves the vault entry and returns the AES-GCM sealed JSON payload.
// The plaintext field map exists only in this function's stack frame: it is
// never logged, never returned, and never persisted outside the vault.
func (a *credentialAdapter) Seal(ctx context.Context, ref string) (string, error) {
	if a == nil || a.uc == nil {
		return "", errs.ErrNotWiredYet
	}
	fields, err := a.uc.ResolveFields(ctx, ref)
	if err != nil {
		return "", err
	}
	if len(fields) == 0 {
		return "", fmt.Errorf("mechops: credential %q has no fields", ref)
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return "", fmt.Errorf("mechops: encode credential %q: %w", ref, err)
	}
	sealed, err := secretbox.Encrypt(string(raw))
	if err != nil {
		return "", fmt.Errorf("mechops: seal credential %q: %w", ref, err)
	}
	return sealed, nil
}

// ---------------------------------------------------------------------------
// Edge config adapter — upserts edge_plugin_configs.spec_json for "mechops".
// ---------------------------------------------------------------------------

type edgeConfigAdapter struct {
	devices *devicesModule
	log     *slog.Logger

	mu     sync.Mutex
	caller edgeCaller
}

func newEdgeConfigAdapter(devices *devicesModule, log *slog.Logger) *edgeConfigAdapter {
	if devices == nil || devices.pluginConfigUC == nil {
		return nil
	}
	return &edgeConfigAdapter{devices: devices, log: log.With("comp", "mechops-edge")}
}

func (e *edgeConfigAdapter) Dispatch(ctx context.Context, edgeID uint64, generation int64, specJSON string) error {
	if e == nil {
		return fmt.Errorf("mechops: edge config port not wired")
	}
	// UpsertSpec routes through Set, which validates the plugin name, persists
	// spec_json and fires the edge reload signal.
	return e.devices.pluginConfigUC.UpsertSpec(ctx, edgeID, "mechops", true, specJSON)
}

// edgeCaller is the narrow tunnel surface needed to push secrets to one edge
// (satisfied by *managersvcfb.Client).
type edgeCaller interface {
	Call(ctx context.Context, edgeID uint64, method string, body []byte) ([]byte, error)
}

// SetCaller wires the tunnel after it exists (boot order: tunnel is assembled
// after mechops). Until then StageCredentials reports ErrNotWiredYet instead of
// pretending the secrets landed.
func (e *edgeConfigAdapter) SetCaller(c edgeCaller) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.caller = c
	e.mu.Unlock()
}

// StageCredentials ships the sealed credential slots to the Edge in ONE
// write_mechops_secrets call (frozen: that method is the only credential
// channel). keys are "<resource_code>/<slot>".
func (e *edgeConfigAdapter) StageCredentials(ctx context.Context, edgeID uint64, generation int64, secrets map[string]string) error {
	if e == nil {
		return fmt.Errorf("mechops: edge config port not wired")
	}
	e.mu.Lock()
	caller := e.caller
	e.mu.Unlock()
	if caller == nil {
		return errs.ErrNotWiredYet
	}
	if len(secrets) == 0 {
		return nil
	}
	keys := make([]string, 0, len(secrets))
	for key := range secrets {
		keys = append(keys, key)
	}
	sort.Strings(keys) // deterministic payload order
	req := tunnel.WriteMechopsSecretsRequest{Generation: generation, Secrets: make([]tunnel.WriteMechopsSecretRequest, 0, len(keys))}
	for _, key := range keys {
		code, slot := key, "default"
		if idx := strings.LastIndex(key, "/"); idx > 0 {
			code, slot = key[:idx], key[idx+1:]
		}
		req.Secrets = append(req.Secrets, tunnel.WriteMechopsSecretRequest{
			ResourceCode: code, Slot: slot, Content: secrets[key],
		})
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("mechops: encode secrets: %w", err)
	}
	raw, err := caller.Call(ctx, edgeID, tunnel.MethodWriteMechopsSecrets, body)
	if err != nil {
		return fmt.Errorf("mechops: write_mechops_secrets edge=%d: %w", edgeID, err)
	}
	var resp tunnel.WriteMechopsSecretsResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("mechops: decode write_mechops_secrets response: %w", err)
	}
	if !resp.OK {
		return fmt.Errorf("mechops: write_mechops_secrets rejected generation %d", generation)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Heartbeat target-health sink (D-21)
// ---------------------------------------------------------------------------

// mechopsTargetHealthSink forwards the mechops plugin's per-target health from
// the edge heartbeat into the domain, so manager restarts recover target state
// from the next heartbeat.
type mechopsTargetHealthSink struct{ mod *mechopsModule }

func newMechopsTargetHealthSink(mod *mechopsModule) *mechopsTargetHealthSink {
	if mod == nil || mod.domainSvc == nil {
		return nil
	}
	return &mechopsTargetHealthSink{mod: mod}
}

// IngestTargetHealth maps the edge BC rows onto the domain's TargetHealth.
func (s *mechopsTargetHealthSink) IngestTargetHealth(ctx context.Context, edgeID uint64, plugin string, targets []managerbizedge.PluginTargetHealth) error {
	if s == nil || s.mod == nil || s.mod.domainSvc == nil || plugin != mechopsPluginName {
		return nil
	}
	health := make([]bizmechops.TargetHealth, 0, len(targets))
	for _, t := range targets {
		health = append(health, bizmechops.TargetHealth{
			ID: t.ID, Name: t.Name, Kind: t.Kind, State: t.State,
			LastError: t.LastError, Samples: t.Samples,
			LastSuccessAt: t.LastSuccessAt, UpdatedAt: t.UpdatedAt,
		})
	}
	return s.mod.domainSvc.IngestTargetHealth(ctx, edgeID, health)
}

// ---------------------------------------------------------------------------
// T-30 成本费率：system_settings 适配器
// ---------------------------------------------------------------------------

// newSettingsAdapter 把 biz/setting.Service 适配成 mechops 的 SettingsPort。
//
// 为什么值得一个显式的适配器（而不是把 biz/setting.Service 直接当端口传进去）：
// 端口是**消费方定义**的（ports.go 的 SettingsPort），形状只有
// `Get(category,key) → (value, found, err)` 一个方法。让 mechops 依赖整个
// setting Service 会把"以后给 setting 加方法"变成"mechops 的编译依赖变了"。
//
// 返回值可能是 nil（settings 模块缺失时）：那会让成本补录如实报 501，而不是
// 用 0 费率静默记一笔 0 元人工。
func newSettingsAdapter(settings *settingsModule) bizmechops.SettingsPort {
	if settings == nil || settings.settingSvc == nil {
		return nil
	}
	return &settingsAdapter{svc: settings.settingSvc}
}

type settingsAdapter struct {
	svc *managerbizsetting.Service
}

// Get 直接转调 biz/setting：`found=false` 与 `err != nil` 的区分由那一层
// 已经保证（ErrNotFound 被折成 found=false，其它错误原样上抛）。mechops 侧
// 正是靠这个区分决定 409 还是 500。
func (a *settingsAdapter) Get(ctx context.Context, category, key string) (string, bool, error) {
	if a == nil || a.svc == nil {
		return "", false, nil
	}
	return a.svc.Get(ctx, category, key)
}

// Set 是 T-52 新增的写侧（运行开关与保留期）。转调 biz/setting.Service.Set，
// 于是校验、缓存失效与日志都留在那个域里 —— mechops 不自己写 system_settings。
//
// sensitive 恒 false：mechops_ops 里的键是开关与天数，没有秘密。把 true 传进来
// 会让通用设置页把它们当密钥掩码显示（值变成 ****），运维就再也核对不了自己
// 配了多少天。
func (a *settingsAdapter) Set(ctx context.Context, category, key, value string, sensitive bool) error {
	if a == nil || a.svc == nil {
		return fmt.Errorf("%w: settings module is not wired", errs.ErrNotWiredYet)
	}
	return a.svc.Set(ctx, category, key, value, sensitive)
}

// ---------------------------------------------------------------------------
// T-52：通知渠道可达性（清单 + 测试消息）
// ---------------------------------------------------------------------------

// newNotifyProbeAdapter 把 alert 域的渠道表与 sender 工厂适配成
// bizmechops.NotifyProbePort。
//
// 为什么测试发送不走 NotifyPort.Notify：那个方法的第一句是
// `req.IncidentID == 0 → 返回空`（它要按 incident 解析渠道、抑制与投递行）。
// 为了让"发一条测试消息"能过那道门，就得伪造一条 incident —— 那会在
// alert_incidents 里留下一条永远关不掉的垃圾行，而"清理过期数据"正是同一批
// 验收的另一条。所以测试发送走**渠道层**：列 enabled 渠道 → build sender →
// 发送 → 计数，**一行业务表都不写**。
func newNotifyProbeAdapter(alerts *alertsModule, router *notify.Router, log *slog.Logger) bizmechops.NotifyProbePort {
	if alerts == nil || alerts.alertRepo == nil || router == nil {
		return nil
	}
	return &notifyProbeAdapter{repo: alerts.alertRepo, router: router, log: log.With("comp", "mechops-notify-probe")}
}

type notifyProbeAdapter struct {
	repo   *alertstore.Repo
	router *notify.Router
	log    *slog.Logger
}

// ListEnabledNotifyChannels 只出五列，config_json 一个字节都不出
// （那里是 webhook URL / 企微 secret / SMTP 口令，配置页不需要、也不该看到）。
func (a *notifyProbeAdapter) ListEnabledNotifyChannels(ctx context.Context) ([]bizmechops.NotifyChannelRow, error) {
	if a == nil || a.repo == nil {
		return []bizmechops.NotifyChannelRow{}, nil
	}
	rows, err := a.repo.ListEnabledChannels(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]bizmechops.NotifyChannelRow, 0, len(rows))
	for _, ch := range rows {
		if ch == nil || !ch.Enabled {
			continue
		}
		out = append(out, bizmechops.NotifyChannelRow{
			ID:               ch.ID,
			Name:             ch.Name,
			ChannelType:      ch.ChannelType,
			Enabled:          ch.Enabled,
			MatchSeverityMin: ch.MatchSeverityMin,
		})
	}
	return out, nil
}

// Probe 逐个渠道发一条测试消息。
//
// 统计口径与 NotifyChain 一致（sent / failed 各自 +1，一个渠道失败不影响其它
// 渠道），因为运维对"3 个渠道里 2 个成功"的理解方式与生产投递必须是同一个。
// 渠道的 match_severity_min 也照样生效：一个"只收 critical"的渠道收到 warning
// 级别的测试消息会跳过，跳过**不计入 failed**（它没失败，是没匹配上）——
// 这一点与生产投递同样一致，否则测试结果会与真实行为不符。
func (a *notifyProbeAdapter) Probe(ctx context.Context, in bizmechops.NotifyProbeInput) (bizmechops.NotifyResult, error) {
	out := bizmechops.NotifyResult{}
	if a == nil || a.repo == nil || a.router == nil {
		return out, fmt.Errorf("%w: notify probe is not wired", errs.ErrNotWiredYet)
	}
	channels, err := a.repo.ListEnabledChannels(ctx)
	if err != nil {
		return out, err
	}
	severity := notify.Severity(in.Severity)
	if severity == "" {
		severity = notify.SeverityWarning
	}
	msg := notify.Message{
		Subject:    in.Subject,
		Body:       in.Body,
		Severity:   severity,
		Source:     "mechops",
		DedupeKey:  "mechops.test_notification",
		Labels:     map[string]string{"rule": "mechops.test_notification"},
		OccurredAt: time.Now(),
	}
	pinned := make(map[uint64]struct{}, len(in.ChannelIDs))
	for _, id := range in.ChannelIDs {
		pinned[id] = struct{}{}
	}
	sent, failed := 0, 0
	for _, ch := range channels {
		if ch == nil || !ch.Enabled {
			continue
		}
		if len(pinned) > 0 {
			if _, ok := pinned[ch.ID]; !ok {
				continue
			}
		}
		if !probeChannelMatches(ch, in.Severity) {
			a.log.Info("mechops: probe skipped channel below its severity floor",
				"channel", ch.Name, "floor", ch.MatchSeverityMin, "severity", in.Severity)
			continue
		}
		sender, buildErr := manageralertbiz.BuildSenderFromChannel(ch)
		if buildErr != nil {
			failed++
			a.log.Warn("mechops: probe build sender failed", "channel", ch.Name, "err", buildErr)
			continue
		}
		if sendErr := a.router.SendVia(ctx, msg, sender); sendErr != nil {
			failed++
			a.log.Warn("mechops: probe send failed", "channel", ch.Name, "err", sendErr)
			continue
		}
		sent++
	}
	out.Sent = sent
	out.Failed = failed
	return out, nil
}

// probeChannelMatches applies the channel's own severity floor.
//
// 空 match_severity_min = 任何级别都收（与 biz/alert 的渠道解析同一语义）。
// 未知级别一律**不匹配**（fail-closed）：宁可少发一条测试消息，也不要在运维
// 以为渠道通的时候其实配错了一个级别名。
func probeChannelMatches(ch *alertmodel.Channel, severity string) bool {
	floor := strings.TrimSpace(ch.MatchSeverityMin)
	if floor == "" {
		return true
	}
	rank := map[string]int{"info": 1, "warning": 2, "critical": 3}
	got, ok := rank[strings.ToLower(strings.TrimSpace(severity))]
	if !ok {
		return false
	}
	want, ok := rank[strings.ToLower(floor)]
	if !ok {
		return false
	}
	return got >= want
}
