// Package auditctx 提供跨域审计事件契约，不依赖任何业务或存储包。
package auditctx

type Event struct {
	// Actor — filled by the middleware from JWT claims, by handlers
	// for failed-auth or anon paths.
	UserID    *uint64
	UserEmail string
	Role      string
	IP        string
	UserAgent string
	RequestID string

	// Action — must be one of the canonical model.Action* constants.
	Action       string
	ResourceType string
	ResourceID   string
	ResourceName string

	// Outcome.
	Status       string // success|failure|denied
	ErrorCode    string
	ErrorMessage string

	// Center is the dom of the object a DENIED request was after ("dom:7").
	//
	// T-51 §4.4: it needs to be a column, not payload, because P2-1 asks "count
	// the cross-centre attempts per centre" and parsing JSON in SQL is banned
	// across dialects (T-36-38 §八.2). Empty is legal for a KEY-level refusal
	// (there is no object, so there is no centre); the row-level refusals always
	// fill it.
	Center string
	// DenyCode is the closed-set reason of a denial (no_key / out_of_center /
	// out_of_assignee / out_of_scan_scope / role_unresolved).
	//
	// Only meaningful when Status == StatusDenied, and then it must NOT be
	// empty (P0-6.3: a blank reason is indistinguishable from a missing row).
	// Every other BC leaves both new fields at their zero value, so their rows
	// are byte-identical to before (NOT NULL DEFAULT '').
	DenyCode string

	// Free-form structured detail. Caller is responsible for redacting
	// secrets BEFORE passing in (LLM keys, passwords, tokens). Pass a
	// map or struct; the usecase JSON-encodes.
	Payload any
}

// Status enum — bounded set used by both the writer and the list filter.
const (
	StatusSuccess = "success"
	StatusFailure = "failure"
	StatusDenied  = "denied"
)

// Canonical actions. The naming convention is verb_resource in
// snake_case — kept deliberately small. Sub-flavours (enable vs disable,
// role-change vs password-reset, single vs bulk) live in the payload,
// not the action name, so the UI's action dropdown stays short and the
// audit row's payload tells the operator exactly what changed.
//
// Operator feedback 2026-05-20: the prior 38-action enum mixed
// CRUD verbs with state-transition flavours (rule_enable / rule_disable)
// and per-setting names (llm_key_set / grafana_config_set), which made
// the action filter sprawl. The current set collapses those to the
// underlying verb + a payload that carries the specifics.
const (
	// Record interactive sign-ins and revocations, never routine refreshes.
	ActionAuthLogin        = "auth_login"
	ActionAuthLogout       = "auth_logout"
	ActionSessionRevoke    = "session_revoke"
	ActionWebshellReplay   = "webshell_replay"
	ActionWebshellCommands = "webshell_commands"
	ActionAuthLoginFailed  = "auth_login_failed"
	ActionMCPCall          = "mcp_call"
	ActionMCPTokenCreate   = "mcp_token_create"
	ActionMCPTokenUpdate   = "mcp_token_update"
	ActionMCPTokenDelete   = "mcp_token_delete"

	// User CRUD. role / password / profile field changes all surface as
	// user_update — the payload field carries which field flipped.
	ActionUserCreate = "user_create"
	ActionUserUpdate = "user_update"
	ActionUserDelete = "user_delete"
	ActionUserExport = "user_export"

	// Device CRUD. enable / disable / bulk-delete fold into update /
	// delete + a payload (e.g. {"enabled": false, "count": 3}).
	ActionDeviceUpdate = "device_update"
	ActionDeviceDelete = "device_delete"

	// Alert rule CRUD. enable / disable fold into update with payload
	// {"enabled": <bool>}.
	ActionRuleCreate = "rule_create"
	ActionRuleUpdate = "rule_update"
	ActionRuleDelete = "rule_delete"

	ActionIncidentAck     = "incident_ack"
	ActionIncidentResolve = "incident_resolve"
	ActionIncidentSilence = "incident_silence"

	// Settings umbrella. LLM key / Grafana config / SSH key writes all
	// land here; payload carries {"key": "...", "category": "..."}.
	// Sensitive values are redacted upstream.
	ActionSettingUpdate = "setting_update"
	ActionSettingDelete = "setting_delete"

	ActionChannelCreate = "channel_create"
	ActionChannelUpdate = "channel_update"
	ActionChannelDelete = "channel_delete"

	ActionRepoCreate = "repo_create"
	ActionRepoUpdate = "repo_update"
	ActionRepoDelete = "repo_delete"
	ActionRepoSync   = "repo_sync"

	ActionSkillInstall   = "skill_install"
	ActionSkillUninstall = "skill_uninstall"

	// mechops domain (v0.9 D-4). Follows the same <resource>_<verb>
	// snake_case convention as every other action in this file so audit
	// filters / reports that match on patterns stay uniform. Resource
	// names are singular, mirroring incident_ack. Only user-meaningful
	// operations get a constant — read paths stay un-audited.
	ActionMechopsStatusExport    = "mechops_status_export"
	ActionMechopsResourcesExport = "mechops_resources_export"
	ActionMechopsAuditExport     = "mechops_audit_export"
	ActionMechopsAlertAck        = "mechops_alert_ack"
	ActionMechopsAlertSilence    = "mechops_alert_silence"
	ActionMechopsAlertEscalate   = "mechops_alert_escalate"
	ActionMechopsAlertResolve    = "mechops_alert_resolve"
	// ActionMechopsAlertExport 是红黑榜导出（T-20）。导出属于"用户可见的
	// 一次性取数"，与其它 export 同待遇。
	ActionMechopsAlertExport = "mechops_alert_export"
	// ActionMechopsResourceQrPrint 记一次二维码打印（T-28）。打印一次留一条，
	// 用于回答"这张标签是谁什么时候贴上去的"。
	ActionMechopsResourceQrPrint = "mechops_resource_qr_print"
	ActionMechopsStatusManual    = "mechops_status_manual"
	ActionMechopsCollectDispatch = "mechops_collect_dispatch"
	ActionMechopsOrderCreate     = "mechops_order_create"
	ActionMechopsOrderTransition = "mechops_order_transition"
	ActionMechopsOrderReview     = "mechops_order_review"
	ActionMechopsOrderAction     = "mechops_order_action" // 已下线（PRD-001 §2.3.2，见文件末注）

	// mechops catalog / ledger / collect / rule / view writes (v0.9 D-4
	// follow-up). Same <resource>_<verb> convention; one constant per
	// handler that actually changes state — validate/preview endpoints are
	// pure reads and deliberately get none.
	ActionMechopsResourceTypeCreate      = "mechops_resource_type_create"
	ActionMechopsResourceTypeUpdate      = "mechops_resource_type_update"
	ActionMechopsMetricDefCreate         = "mechops_metric_def_create"
	ActionMechopsSiteCreate              = "mechops_site_create"
	ActionMechopsSiteUpdate              = "mechops_site_update"
	ActionMechopsSiteDelete              = "mechops_site_delete"
	ActionMechopsResourceCreate          = "mechops_resource_create"
	ActionMechopsResourceUpdate          = "mechops_resource_update"
	ActionMechopsResourceDelete          = "mechops_resource_delete"
	ActionMechopsResourceImport          = "mechops_resource_import"
	ActionMechopsResourcePromote         = "mechops_resource_promote" // 已下线（PRD-001 §2.3.1，见文件末注）
	ActionMechopsProfileCreate           = "mechops_collect_profile_create"
	ActionMechopsProfileUpdate           = "mechops_collect_profile_update"
	ActionMechopsProfileDelete           = "mechops_collect_profile_delete"
	ActionMechopsTargetCreate            = "mechops_collect_target_create"
	ActionMechopsTargetUpdate            = "mechops_collect_target_update"
	ActionMechopsTargetDelete            = "mechops_collect_target_delete"
	ActionMechopsRuleTemplateCreate      = "mechops_rule_template_create"
	ActionMechopsRuleTemplateUpdate      = "mechops_rule_template_update"
	ActionMechopsRuleTemplateDelete      = "mechops_rule_template_delete"
	ActionMechopsRuleTemplateInstantiate = "mechops_rule_template_instantiate"
	ActionMechopsViewTemplateCreate      = "mechops_view_template_create"
	ActionMechopsViewTemplateUpdate      = "mechops_view_template_update"

	// S0 slice (FR-101 契约 / FR-102 生命周期与变更 / FR-104 功能体 /
	// FR-107 抽检). Same <resource>_<verb> convention. One constant per handler
	// that changes state; the /permissions and list endpoints get none.
	ActionMechopsContractCreate    = "mechops_data_contract_create"
	ActionMechopsContractUpdate    = "mechops_data_contract_update"
	ActionMechopsContractTest      = "mechops_data_contract_test"
	ActionMechopsResourceLifecycle = "mechops_resource_lifecycle_update"
	ActionMechopsAssetChangeCreate = "mechops_asset_change_create"
	ActionMechopsFACreate          = "mechops_functional_asset_create"
	ActionMechopsFAUpdate          = "mechops_functional_asset_update"
	ActionMechopsFADelete          = "mechops_functional_asset_delete"
	ActionMechopsFAConfirm         = "mechops_functional_asset_confirm"
	ActionMechopsFAMemberAdd       = "mechops_functional_asset_member_add"
	ActionMechopsFAMemberRemove    = "mechops_functional_asset_member_remove"
	ActionMechopsFAInstantiate     = "mechops_functional_asset_instantiate"
	ActionMechopsLedgerCheckCreate = "mechops_ledger_check_create"
	ActionMechopsLedgerCheckItem   = "mechops_ledger_check_item_update"
	ActionMechopsLedgerCheckSubmit = "mechops_ledger_check_submit"
	ActionMechopsLedgerCheckDelete = "mechops_ledger_check_delete"

	// T-55：登记一次备件领用（POST /orders/{id}/part-issues）。写的是工单事件
	// 而不是备件主数据，所以用 part_issue 这个名词；"谁在哪张单上领了什么、
	// 几个"由 payload 承载，不拆成多个动作名。
	ActionMechopsPartIssue = "mechops_part_issue"

	// T-21：写/改一条告警标注（POST /alerts/{id}/label）。命名遵
	// <resource>_<verb> 与既有一致（resource 用单数 alert_label）。
	//
	// 为什么它必须留痕：标注可以覆写重写，而 is_true 同时是 T-19 规则准入用的
	// 误报率分子 —— 一个人把 false 改成 true 就能把误报率打下来、把规则放行。
	// 审计日志是这条链上唯一的防篡改线（没有删除接口，所以"抹掉标注"这条更
	// 便宜的旁路不存在）。
	ActionMechopsAlertLabel = "mechops_alert_label"

	// T-32：技术员档案的登记与修改（POST / PATCH /technicians）。
	//
	// 为什么必须留痕：技能是**手工录的、没有历史版本**，而它直接决定派单排序
	// （"谁会修这类设备"）。一次误改没有留痕就无法复原 —— 这也是 POST 撞
	// user_id 一律 409、禁止 upsert 的另一半理由。
	ActionMechopsTechnicianCreate = "mechops_technician_create"
	ActionMechopsTechnicianUpdate = "mechops_technician_update"

	// T-34：巡检计划与执行（POST/PATCH /inspection/plans、POST /inspection/runs）。
	//
	// 为什么必须留痕：一份计划决定"哪些设备多久被看一次"。把 scope 悄悄改小
	// 或者把 enabled 关掉，在报表上只表现为"报告变少了" —— 与"设备变少了"
	// 完全无法区分。写验证的开关同理（谁能打开 write_verify_enabled 是安全面）。
	ActionMechopsInspectionPlanCreate = "mechops_inspection_plan_create"
	ActionMechopsInspectionPlanUpdate = "mechops_inspection_plan_update"
	ActionMechopsInspectionRunSubmit  = "mechops_inspection_run_submit"

	// T-36：备件主数据与两张关系表（FR-503）。
	//
	// **只开三个动作**，而本切片的写端点有 9 个 —— 这不是漏，是本文件顶部那条
	// 既定约定：「动词 + 资源，子品类进 payload」（enable vs disable、单条 vs
	// 批量都收在 update 里）。折叠的对应关系：
	//
	//	_action=create   POST   /spare-parts
	//	_action=update   PATCH  /spare-parts/{id}（含 enabled 翻转）
	//	                 POST   /spare-parts/{id}/discontinue（payload {discontinued:true}）
	//	_action=relation POST   /spare-parts/{id}/bindings
	//	                 DELETE /spare-parts/{id}/bindings/{bid}
	//	                 POST·PATCH·DELETE /spare-parts/{id}/substitutes[/{sid}]
	//	                 （payload {kind:"fault_binding"|"substitute", verb:"create"|...}）
	//
	// 为什么绑定与替代能共用一个动作名：它们是同一类操作 —— "把两个东西关联
	// 起来/解除关联"，而审计要看的是"谁在什么时候动了哪条关联"。`kind` 把两者
	// 分开，筛选时按 action + payload.kind 两级就够，不需要在动作下拉框里多出
	// 六个几乎同名的选项。
	//
	// 为什么这三个必须留痕：故障绑定决定"现场该拿几个件"，替代关系决定"能不能
	// 用别的件顶"。两者都是事故复盘时被质疑的第一批数据（"为什么让我领 4 个"、
	// "谁批的用替代件"），而它们的改动在业务上**不留版本**。
	ActionMechopsSparePartCreate = "mechops_spare_part_create"
	ActionMechopsSparePartUpdate = "mechops_spare_part_update"
	ActionMechopsSpareRelation   = "mechops_spare_relation"

	// T-37 库存实物账（FR-504）：4 个动作覆盖 12 个写端点，折叠规则同 T-36。
	//
	// 为什么是"库位 / 水位 / 补货 / 重算"四个而不是每端点一个：
	//
	//	stock_location_write  库位树的建与改（含停用）。改层级与改编码是同一个
	//	                      动作 —— 它们都改变"货在哪"这个问题。
	//	stock_level_write     水位的建与改 + 看板三态 + 扫码空箱。四件事的共同点
	//	                      是"只改配置或只发信号，不动数量"，所以它们能共用
	//	                      一个动作；`kind` 把它们分开（见 payload）。
	//	stock_replenish       补货单的建 / 到货登记。R-37-8 的出入库在这里，它是
	//	                      **唯一会改两个库位数量**的动作。
	//	stock_recount         按明细重算汇总（R-37-11）。它不改明细、只改缓存，
	//	                      但"汇总数为什么变了"必须可追，所以单独一个动作。
	//
	// 领用**不在这里**：它沿用 T-55 已有的 `mechops_part_issue`（一个动作覆盖
	// 成功与失败两种 status），不新开第二个名字 —— 否则"这张单领了几次件"
	// 的筛选会漏掉一半。
	// ActionMechopsPartReplaceBack 是 R-36-4 的"应急替代件已换回原型号"。
	//
	// 为什么它**不并进** `mechops_part_issue`（最初就是那么写的）：那两个动作的
	// 语义是相反的 —— 一个"领出去"、一个"还回来"。并进同一个键之后，"这张单
	// 领了几次件""换回来了几次"只能靠 payload 反推，而审计的下拉框里永远只有
	// 一个选项。`resource_id` 仍用**工单 id**（与领用同一命名空间），所以
	// "按工单查这张单的全部备件动作"照样一次查全 —— 两个目标不冲突。
	ActionMechopsPartReplaceBack = "mechops_part_replace_back"

	// T-38 盘点（FR-505）：2 个动作覆盖 12 个写端点，折叠规则同前两个切片。
	//
	//	stocktake_create  建单 / 录入 / 盘盈行 / 排除 / 重开 —— 它们的共同点是
	//	                  "只动单据、不动库存"，`kind` 分开（create/patch/surplus/
	//	                  exclude/reopen）。
	//	stocktake_submit  提交。它是**唯一会改库存**的盘点动作（R-38-7），也是
	//	                  唯一需要回答"谁在什么时候把账面改成了实盘"的动作。
	//
	// 为什么"重开"归 create 而不是独立键：重开的产物是一张新单（与建单同一个
	// 产物、同一批明细、同样冻结账面），而它的**因**（账面变了）已经由
	// stocktake_submit 那条失败的请求在日志里说清楚了。
	ActionMechopsStocktakeCreate = "mechops_stocktake_create"
	ActionMechopsStocktakeSubmit = "mechops_stocktake_submit"

	ActionMechopsStockLocationWrite = "mechops_stock_location_write"
	ActionMechopsStockLevelWrite    = "mechops_stock_level_write"
	ActionMechopsStockReplenish     = "mechops_stock_replenish"
	ActionMechopsStockRecount       = "mechops_stock_recount"

	// T-52：系统设置变更与通知渠道测试（FR-904）。
	//
	// 两个动作而不是一个：**"改了配置"与"验证了通知链路"是两件事**，审计读者
	// （与 T-52 要求的"配置变更审计"）问的是前者，而值班问"我上次发测试消息
	// 到底成功了没有"问的是后者。合并成一个动作会让后一个问题只能靠 payload 猜。
	//
	// 设置变更的 payload 里必须带 `changes: [{key, from, to}]` —— 只记"谁进来
	// 点过保存"而不记改成什么，等于没审计。
	ActionMechopsSettingsUpdate   = "mechops_settings_update"
	ActionMechopsNotificationTest = "mechops_notification_test"

	// T-44 知识条目（FR-601）：**4 个动作**覆盖 9 个写端点，折叠规则同前三个切片。
	//
	//	knowledge_create   建（含"从复盘候选采纳"）
	//	knowledge_publish  发布 / **驳回**。驳回必须留痕：候选的"已处理"标记
	//	                   不能写回 review_json（那里每次覆写，见 review_state.go
	//	                   的"同一候选被采纳两次"缺陷），所以"审过但没通过"的
	//	                   唯一证据就是这一行审计。payload 带 decision 与 note。
	//	knowledge_archive  归档（下架）。下架理由进 payload —— 半年后要能回答
	//	                   "这条为什么不能用"。
	//	knowledge_reindex  手动重建索引。它不改内容，但"我按了重试"这件事在
	//	                   排障时必须可见（否则"索引一直失败"与"没人重试过"
	//	                   无法区分）。
	//
	// delete 与 update 不在这里：软删与改正文的产物仍然是同一条知识，`_publish`
	// 的行已经能回答"谁让它上线的"；而**正文变更是最需要留痕的一次编辑**，
	// 所以它复用 `knowledge_publish`（payload.review_reset=true 表示这次编辑把
	// 条目打回了 draft）。少开两个几乎同名的动作，审计下拉框才有用。
	ActionMechopsKnowledgeCreate  = "mechops_knowledge_create"
	ActionMechopsKnowledgePublish = "mechops_knowledge_publish"
	ActionMechopsKnowledgeArchive = "mechops_knowledge_archive"
	ActionMechopsKnowledgeReindex = "mechops_knowledge_reindex"

	// T-49 / T-50 绩效与周期报表（FR-704 / FR-705）：5 个动作覆盖 7 个写端点，
	// 折叠规则同前四个切片（动词 + 资源，子品类进 payload）。
	//
	//	performance_lock    锁定一个 (周期, 范围) 的绩效快照。
	//	                    必须留痕：这一行是"五维之和 = 总量**曾被证明过**"的
	//	                    唯一外部证据（details 里的 dim/field 只在失败时出现，
	//	                    成功时是一句"我算过、对得上"）。
	//	performance_export  导出绩效 CSV。**FR-704 的验收原文就是「导出留痕」** ——
	//	                    它不是一个可选项，是这条验收本身。未锁时的导出（实时数）
	//	                    同样留痕：那是最容易被当成正式结论带走的一份数。
	//	report_schedule     建 / 改报表排期（含启停与改渠道，payload.op 分开）。
	//	                    必须留痕：一份排期决定"以后每周谁会收到什么"，把渠道
	//	                    悄悄改到别人那里在报表上只表现为"我没收到"。
	//	report_trigger      立即生成一次（ad_hoc / run-now）。payload 带窗口与
	//	                    scope —— "这份报表是谁什么时候点的"必须能回答。
	//	report_redeliver    重发（上限 3 次，D-3 手动重试）。payload 带 attempt 与
	//	                    结果 —— 第 4 次会被 409 挡掉，那一次也要有痕迹。
	ActionMechopsPerformanceLock   = "mechops_performance_lock"
	ActionMechopsPerformanceExport = "mechops_performance_export"
	ActionMechopsReportSchedule    = "mechops_report_schedule"
	ActionMechopsReportTrigger     = "mechops_report_trigger"
	ActionMechopsReportRedeliver   = "mechops_report_redeliver"

	// T-48 AI 评测台（金标集 / 证据卡 / 阶段迁移）：3 个动作覆盖 4 个写端点，
	// 折叠规则同前五个切片（动词 + 资源，子品类进 payload）。
	//
	//	ai_eval_golden_import  录金标集（根因案例批量 / 知识问答单条）。必须留痕：
	//	                       金标集是"模型凭什么算达标"的**唯一依据**，往里面
	//	                       塞什么内容决定了模型能不能上线。payload 带
	//	                       facet / written / skipped / duplicates。
	//	ai_eval_evidence_card  出一张证据卡。它是"这批参数、这份金标、这组数"的
	//	                       快照，也是上线的唯一凭据。payload 带 card_id /
	//	                       fingerprint / golden_digest / idempotent ——
	//	                       三个月后要能回答"这次上线凭的是哪张卡、卡里的数
	//	                       是什么"。
	//	ai_eval_stage          AI 模型的阶段迁移（上线 / 回退 / 降级 / 退场）。
	//	                       上线与被拒（409）**都要留痕**：409 的 details 只
	//	                       活在响应里，"谁试图在没有证据卡的时候把模型推上线"
	//	                       在日志里查不到就等于没发生。payload 带 stage_from /
	//	                       stage_to / reason / block_reason / took_ms / readback。
	ActionMechopsAIEvalGoldenImport = "mechops_ai_eval_golden_import"
	ActionMechopsAIEvalEvidenceCard = "mechops_ai_eval_evidence_card"
	ActionMechopsAIEvalStage        = "mechops_ai_eval_stage"

	// PRD-001 §2.4.5：H5 离线补传（POST /h5/sync）。
	//
	// 为什么整批只写**一条**聚合审计：路由表的审计是"一次请求一条"（单槽
	// auditctx.WithSlot），批量写 N 条要绕过那个机制；而"谁在什么时候一次补传了
	// 多少条、几条被拒"这个聚合事实已经足够可查 —— 逐条明细由各用例自己写
	// 工单事件 / 巡检 run 行（它们本来就有事实日志）。
	//
	// payload 形状（handler_h5.go h5Sync）：
	//
	//	{channel:"h5", items:N, synced:n, replayed:n, conflict:n, forbidden:n,
	//	 failed:n, kinds:{"report":a, "inspection_run":b}}
	ActionMechopsH5Sync = "mechops_h5_sync"

	// PRD-001 FR-207「诊断深采」的两个动作（T-16 的 HTTP 接线，验收缺陷 P1-3）。
	//
	// 为什么 start / stop 分成两个动作而不是折叠成一个 deep_dive 加 payload：
	// 这两件事在运维语义上方向相反 —— start 把一条边抬到 5 秒档（会把链路与
	// Edge 压满），stop 把档位还回去。审计要能一眼回答"谁在什么时候把这条边
	// 调到 5 秒档、又是什么时候调的回去"；折叠之后这个问题只能靠 payload
	// 反推，而 payload 在列表页是折叠的。
	//
	// 会话自动到期（sweep）**不写审计**：那不是人的动作，写进去会让"谁调的
	// 深采"这个问题在大量系统行里失去意义。到期只记 slog。
	ActionMechopsDeepDiveStart = "mechops_deep_dive_start"
	ActionMechopsDeepDiveStop  = "mechops_deep_dive_stop"

	// FR-109 编码申请与审批（T-65）：6 个动作覆盖 8 个写端点，折叠规则同前几片。
	//
	//	code_request_create   建草稿（POST /code-requests）
	//	code_request_update   PATCH（改草稿 / 改被驳回的单，payload.op 分开）
	//	code_request_submit   提交（生成/对齐 pending 草稿）
	//	code_request_cancel   取消（移除 pending 草稿）
	//	code_request_approve  通过并赋码（payload 带生成的码清单 —— 那一串码是
	//	                      这张标签上印的东西，事后唯一能追的就是这一行）
	//	code_request_reject   驳回（payload 带驳回原因）
	//
	// 为什么审批与驳回分两个动作：方向相反、审计读者问的问题也不同（"谁批的"
	// vs "谁驳回的、为什么"）。折叠成一个 approve + payload.decision 会让"被驳回
	// 的单有哪些"只能靠 JSON 反查。
	//
	// 为什么取消与提交分开：提交会造资源草稿（台账里多出几行），取消会把它们
	// 删掉 —— 两个都改台账，但改的方向相反，合并之后"台账里这几行为什么没了"
	// 在审计里查不出来。
	ActionMechopsCodeRequestCreate  = "mechops_code_request_create"
	ActionMechopsCodeRequestUpdate  = "mechops_code_request_update"
	ActionMechopsCodeRequestSubmit  = "mechops_code_request_submit"
	ActionMechopsCodeRequestCancel  = "mechops_code_request_cancel"
	ActionMechopsCodeRequestApprove = "mechops_code_request_approve"
	ActionMechopsCodeRequestReject  = "mechops_code_request_reject"
	// ActionMechopsCodeDictAddVersion 是追加一个编码字典版本（只有 A 能做）。
	// 必须留痕：字典决定"谁能拿到哪个码"，而一个字被改掉的含义是"以前批过的
	// 码现在不合法了"。
	ActionMechopsCodeDictAddVersion = "mechops_code_dict_add_version"
	// ActionMechopsCodeExport 是导出编码查询（FR-109 验收原文「导出留痕」）。
	// 与其它 export 同待遇：它是把台账编码带走的一次性取数。
	ActionMechopsCodeExport = "mechops_code_export"
	// ActionMechopsCodeReassign 是 T-66b 的主码全量重赋（`ongrid
	// recode-province-codes` 子命令落库时每批写 1 行）。
	//
	// 为什么重赋必须留痕：它**改的是印在标签上的那串码**，事后唯一能回答
	// "这台设备的号什么时候变的、从什么变成什么"的就是这一行（payload 里带
	// batch / dom / 计数 / out 路径，逐行的 old→new 在 CSV 里）。`--rollback`
	// 也写同一个 action，payload 带 {"direction":"rollback"}。
	//
	// 这是本轮**唯一有意的计数变化**（mechops 审计 action 8 → 9，设计 §0）。
	ActionMechopsCodeReassign = "mechops_code_reassign"
	// ActionMechopsCodeMetaBackfill 是 T-66c 的存量补码（`ongrid
	// backfill-code-meta` 子命令落库时每批写 1 行）。
	//
	// 为什么**不复用** mechops_code_reassign：审计 action 是筛选维度（前端
	// 时间线、导出、判缺陷都按它过滤）。混名之后 `action=mechops_code_reassign`
	// 查出来的行里有一半根本没换过主码 —— 那比多一个常量贵得多。复用只在
	// payload 里加 `phase=meta` 的代价是永久的口径污染。
	//
	// 它改的是**印在标签上的两列登记信息**（equip_name_code /
	// equip_position_code），payload 带 {direction, batch, dom, 计数, out}，
	// 逐行 old→new 在 CSV 里；`--rollback` 也写同一个 action、payload 带
	// {"direction":"rollback"}。
	//
	// mechops 审计 action 常量 9 → 10（设计 §E，本轮唯一有意的计数变化）。
	ActionMechopsCodeMetaBackfill = "mechops_code_meta_backfill"
)

// 已下线但仍被保留的 mechops 审计动作（PRD-001 §2.3，裁决③）。
//
// 为什么"删了端点还要留常量"：`audit_logs` 是历史事实表，库里已经有这些
// action 字符串的行。删掉常量不会删掉历史行，却会让"服务端认识的 action 取值
// 集合"与库里的历史行对不上 —— 审计查询的下拉框/白名单会漏掉它们，看起来
// 像"那批操作不存在"。
//
// 所以规则是：**常量保留，产出点删除**。这两个动作从此不再产生新行；二期把
// 端点加回来时直接复用同一个常量（不必再想一个新名字，否则同一个动作会有
// 两个字符串，历史行会被切成两半）。
//
//	ActionMechopsOrderAction     →  POST /orders/{id}/actions（FR-404 二期），见 §2.3.2
//	ActionMechopsResourcePromote →  POST /discovery/candidates/{id}/promote，见 §2.3.1

// ResourceType buckets used in the resource_type column. Same flat-list
// convention as Action — group in the UI, not the data.
const (
	ResourceUser     = "user"
	ResourceDevice   = "device"
	ResourceIncident = "incident"
	ResourceSetting  = "setting"
	ResourceRule     = "rule"
	ResourceChannel  = "channel"
	ResourceRepo     = "repo"
	ResourceSkill    = "skill"
	ResourceLLM      = "llm"
	ResourceGitKey   = "git_ssh_key"
	ResourceGrafana  = "grafana"
	ResourceRAG      = "rag"
	ResourceAudit    = "audit"
	ResourceAuth     = "auth"
	ResourceMechops  = "mechops"
)
