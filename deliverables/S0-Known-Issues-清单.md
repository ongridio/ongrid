# S0 Known Issues — 可直接建 Issue 的清单

> 来源：S0 三轮独立验证的原始发现（见 `S0-交付总结-机电智慧运维-v1.0.md` §5）。
> 共 **17 条待建**（另有 2 条已在 S0 内修复，列在文末备查）。
> 优先级判据：**P1 = 不报错但数据会错**；P2 = 功能不可用或明显误导；P3 = 文档/体验。

---

## 一、P1 · 不报错但数据会错（6 条，建议最先建）

### ISSUE-01 `asset_changes` 缺幂等键，重复提交会堆出多条换机记录

**标签**：`mechops` `data-integrity` `S1`
**归属**：S1（资产变更流程）

**现状**
`POST /v1/mechops/resources/{id}/changes` 每次调用都插入一条 `asset_changes`，无幂等键。同一批 `work_orders` / `inspection_runs` 已有 `client_op_id`，变更事件没有。

**复现**
1. 对一台设备提交 `type=replace` 的变更
2. 用同样的请求体再提交一次
3. 观察 `asset_changes` 出现两行，设备只换了一次

**影响**
审计无法判断真实换机次数；绩效与供应商评价的"换机频次"会虚高。

**建议修复**
加 `client_op_id` 列 + `(client_op_id)` 唯一索引，服务端命中重复时返回既有记录（或 409 并回传既有 ID）。

**验收标准**
- [ ] 同一 `client_op_id` 第二次提交不新增行
- [ ] 不同 `client_op_id` 的并发提交各生成一行
- [ ] 缺 `client_op_id` 时行为向后兼容（或明确要求必填并给迁移说明）

---

### ISSUE-02 `verification_state` 无后台 worker，只在读时重算

**标签**：`mechops` `data-integrity` `S1`
**归属**：S1（T-12~T-14 盘点）

**现状**
变更事件的 `verification_state` 采用"创建时同步求值 + 列表读到 `pending` 时复算落库"。没有定时任务推进。

**复现**
1. 提交一次换机变更
2. 不打开变更列表页
3. 直接查库，`verification_state` 长期为 `pending`

**影响**
任何离线统计 `verification_state='failed'` 的报表都会漏；变更验证率不可信。

**建议修复**
加后台 worker 定期推进 pending 行，或把"读时复算"扩展到所有查询路径（含报表）。

**验收标准**
- [ ] 创建变更后 N 分钟内自动落到终态，无需人工打开页面
- [ ] 离线报表能统计到 failed 数量
- [ ] worker 重启后不重复处理

---

### ISSUE-03 `/availability` 的 `granularity` 参数无效，不分桶

**标签**：`mechops` `api` `S1`
**归属**：S1（T-14）

**现状**
`internal/manager/data/mechops/store/status.go:252` 未使用 `q.Granularity`。查询返回整个窗口的单一汇总。

**复现**
```
GET /v1/mechops/availability?from=...&to=...&granularity=day   （窗口 3 天）
→ 返回 1 个点
```

**影响**
日报与趋势曲线退化成单点，前端按点画曲线会是一条直线。

**建议修复**
按 `granularity` 做时间分桶聚合（day/week/month），空桶补 0 或标注无数据。

**验收标准**
- [ ] `granularity=day` + 3 天数据返回 3 个点（含空桶处理）
- [ ] 各桶之和与整窗汇总一致（允许舍入误差 ≤0.1）
- [ ] 非法 granularity 返回 400

---

### ISSUE-04 FR-105 两条可用率口径未落实，`/availability` 今天就在输出错数

**标签**：`mechops` `business-logic` `S1` `P1`
**归属**：S1（T-12~T-14）

**现状**
两条已有记录的偏差（`store/s0_sa_recompute_test.go` 的 SKIP 里带数字）：

| 场景 | 实测 | PRD 要求 |
| --- | --- | --- |
| `lifecycle_state=maintenance` 但检修窗口内掉线 | 50.00% | 100.00%（检修不背锅） |
| `unknown` 状态迁移 | 100.00% | 50.00%（缺数据按不可用计） |

**影响**
**该端点已经对运维开放**。检修期扣可用率会让班组不背锅的锅背到自己头上；unknown 不计数则会把"看不见"算成"没发生"。

**建议修复**
- maintenance：剔除处于检修窗口的样本（需要窗口起止，不能只看 `lifecycle_state`）
- unknown：计入分母、不计入分子

**验收标准**
- [ ] 两个 SKIP 用例转绿（`TestAvailabilityMaintenanceStaysOutOfDenominator`、`TestAvailabilityUnknownIsCountedAsUnavailable`）
- [ ] 手工复算与接口结果差 ≤0.1 个百分点
- [ ] 检修窗口外掉线仍正常扣分

---

### ISSUE-05 `member_role` 无 DB 层枚举约束

**标签**：`mechops` `schema` `S1`
**归属**：S1（表结构补约束）

**现状**
`required` / `optional` / `redundant` 三态只在 biz 层校验，`fa_members.member_role` 是普通 varchar。

**复现**
直接用 SQL 或批量脚本插入 `member_role='primary'`，状态推导会把它当 `unknown` 处理。

**影响**
任何绕开 biz 的写入（脚本、导入工具、未来的批处理）都能种进非法值，**静默错算且无报错**。

**建议修复**
MySQL 加 CHECK 约束或改 ENUM；SQLite 用 CHECK（GORM tag 可表达）。同时在导入路径加预校验。

**验收标准**
- [ ] 直接 SQL 插入非法 role 被数据库拒绝
- [ ] 存量非法值有清理脚本（先查后修）
- [ ] biz 层校验保留（双保险）

---

### ISSUE-06 store 层 `UpdateItem` 不带 check 状态谓词

**标签**：`mechops` `data-integrity` `S1`
**归属**：S1（T-13 worker / 台账批处理）

**现状**
"提交后不可改"目前只由 biz 层守（`SubmitLedgerCheck` 判 `state != draft → 409`）。`store.UpdateItem` 本身不检查所属 check 的状态。

**影响**
未来任何直连 store 的写入（worker、批量导入、修数脚本）会静默绕过锁——包括 S1 的 `fa_state_history` 写入与台账批处理。

**建议修复**
`UPDATE ... WHERE check_id IN (SELECT id FROM ledger_checks WHERE state='draft')`，`RowsAffected==0` 返回冲突。

**验收标准**
- [ ] 对已提交单据直接调 `store.UpdateItem` 不生效
- [ ] 草稿单据照常可改
- [ ] 有 Go 测试覆盖（不经 biz）

---

## 二、P2 · 功能不可用或明显误导（6 条）

### ISSUE-07 抽检 300 上限按层键字符串序截断，会饿死后续层且无标志

**标签**：`mechops` `business-logic` `S0-口径` `S1`
**归属**：S0 口径说明 + T-09~T-11 前端展示

**现状**
`sampleStratified` 按层键字符串排序后累计取到 300 条。层键是字符串拼接，字典序 ≠ 业务序（`SEC-10` 排在 `SEC-2` 前）。

**复现**
12 层 × 每层 30 条候选 → 先吃满 `SEC-0/1/10/11/2..7`，**`SEC-8` 与 `SEC-9` 一条都抽不到**，响应里没有任何截断标志。

**影响**
某些管理中心永远进不了抽检样本，台账准确率的分母失真。

**建议修复**
按业务序（中心编码自然序）排序；响应增加 `truncated_strata` 或 `uncovered_strata` 字段；前端展示"本单未覆盖的层"。

**验收标准**
- [ ] 12 层场景下每层都有被抽中的机会（可用多轮采样验证）
- [ ] 响应能看出哪些层未覆盖
- [ ] 前端（T-11）展示未覆盖层

---

### ISSUE-08 `period` 无格式校验，任意字符串可入库

**标签**：`mechops` `validation` `S0`
**归属**：S0（建议当期补）

**现状**
`ledger_checks.period` 是自由文本。

**复现**
分别提交 `2026-Q1`、`2026Q1`、`2026-q1`、`2026-Q9`、`今年一季度`，全部 200 入库。

**影响**
- 列表按 `period` 精确匹配 → 同季度的两种写法互相看不见
- 默认单号 `LC-<period>-<seed>` 被污染
- 按 `period` GROUP BY 的报表会多出伪季度行

**建议修复**
加校验 `^\d{4}-Q[1-4]$`（若需要月度则扩展为 `^\d{4}-(Q[1-4]|M\d{2})$`）。

**验收标准**
- [ ] 非法格式返回 400 并给出正确格式示例
- [ ] 存量脏数据有清理/归一化脚本
- [ ] 前端（T-11）的 period 输入有同规则校验

---

### ISSUE-09 契约门禁在 Orders 未装配时 fail-open

**标签**：`mechops` `wiring` `S1`
**归属**：S0 分层观察 → S1 加固

**现状**
`dep.Orders == nil` 时，整改单阻断直接返回"没有未关闭单"，完整性规则静默消失。

**影响**
生产必然装配 Orders，所以线上不触发；但"部分装配"的环境（测试脚手架、未来的按需部署）会让规则无声失效。与契约门禁已经改成 fail-closed 的做法不一致。

**建议修复**
nil 时返回 `errs.ErrNotWiredYet`（501），与 `RequireActiveContract` 同口径；或加启动期必填依赖断言。

**验收标准**
- [ ] Orders 未装配时提交被拒（501 `not_wired`）
- [ ] 已装配时行为不变
- [ ] acceptance harness 的所有构造点都装配 Orders

---

### ISSUE-10 `RESOURCE_TYPE_LABELS` 未含 T-02 新增的 4 类，部分页面显示机器码

**标签**：`web` `i18n` `S1`
**归属**：S1（需先解决 Combobox 可测性）

**现状**
T-02 新增 `lane_device` / `gantry_device` / `power_device` / `service_area_device` 四类。为避免告警中心「资源类型」筛选从 10 项涨到 14 项、把共享 `Select` 推过 `options.length > 10` 的阈值切成 Combobox（既有用例会红），T-10 只新增了 `MECHOPS_NEW_TYPE_LABELS` 供功能体页使用。

**影响**
`Overview` / `Screen` / `Resources` 三页对 4 类新设备显示 `lane_device` 这类机器码。功能体页正常。

**建议修复**
让 Combobox 路径可被测试驱动（共享组件的事），再把 4 类并入统一字典。

**验收标准**
- [ ] 全站 13 类资源都显示中文名/英文名
- [ ] 告警中心筛选切换为 Combobox 后既有用例仍绿

---

### ISSUE-11 层级派生只向下，未来 3 级模板嵌套规则未定

**标签**：`mechops` `business-logic` `S1`
**归属**：S1（新增 21 类模板时复核）

**现状**
`InstantiateFaTemplate` 只在 `tpl.FaLevel < parent.FaLevel + 1` 时下移层级。当前 18 类只有 L1/L2，不受影响。

**影响**
S1 若新增 L3 模板，把它挂到 L1 节点下时，报的是 `fa_level 3 does not match parent X at level 1`（看起来像层级不匹配），而不是"层级过深"。错误语义会误导排障。

**建议修复**
S1 定嵌套规则时一并明确：是否允许跳级、L3 只能挂 L2 的约束如何表达。

**验收标准**
- [ ] 三级嵌套的合法/非法组合有明确的错误文案
- [ ] 有测试覆盖"L3 挂 L1"这一路径

---

### ISSUE-12 T-09/T-11 缺 light/dark 视觉验收留档

**标签**：`web` `visual` `S1`
**归属**：S1（联调环境）

**现状**
`Contracts.tsx`（契约页）与 `LedgerCheck.tsx`（抽检页）只做了功能测试与代码级检查，未做真实浏览器截图。T-10 已做（并被 QA 独立复测：320/390/1440 × 中英，越界元素 0）。

**影响**
按设计规范，视觉变更需 light/dark 各一张截图。这两页的窄屏与暗色表现未经验证。

**建议修复**
在联调环境（有登录态与运行中的 Manager）跑一次，四个组合各留一张：1280/390 × light/dark。

**验收标准**
- [ ] 4 张截图入库或附在 Issue
- [ ] 无横向溢出（`scrollWidth - clientWidth === 0`）
- [ ] 暗色下文字对比度达标

---

## 三、P3 · 文档与流程债（5 条）

### ISSUE-13 `routes_maperror_test.go` 仍宣称"错误码恰好十条"，实际已 12 条

**标签**：`mechops` `test-debt` `S0-收尾`
**归属**：S0 收尾 / 文档

**现状**
`server/mechops/routes_maperror_test.go:72` 的 docstring 写 "The union of every branch's output must be exactly these ten literals"，但 `inputs` 列表没有加入 S0 的两个新 sentinel，实际码表已是 12 条。

**影响**
这条保护性断言恒绿——下一个人加第 13 个码时它照样绿。已有 `TestMapErrorActuallyHasTwelveCodes` 兜住计数，但旧断言未删。

**建议修复**
删掉旧用例，或把 `inputs` 补全并改为按 `allCodes` 集合比对。

**验收标准**
- [ ] 新增错误码时该用例会红
- [ ] 码表数量与断言一致

---

### ISSUE-14 `nextContractVersion` 用 200 行扫描求 max+1

**标签**：`mechops` `performance` `S1`
**归属**：S1（契约版本）

**现状**
升版时用 `PageSize=200` 拉取同类型契约求最大值 +1。单类型契约超过 200 行时会算错版本，撞 `uk_dc_model` 后兜底成 409（不丢数据）；并发两次升版也落到 409 而非排队。

**影响**
契约多的类型（如摄像机，厂商型号多）升版会偶发 409，用户看到"已存在"但语义是并发冲突。

**建议修复**
改用 `MAX(version)` 聚合查询；或对 409 做一次重试（带抖动）。

**验收标准**
- [ ] 250 条同类型契约下升版得到正确的 max+1
- [ ] 并发升版不会出现两条同版本

---

### ISSUE-15 `CountItemsInDomains` 的软删边界会锁死抽检单

**标签**：`mechops` `ops-doc` `S1`
**归属**：文档 + S1（抽检单生命周期）

**现状**
`CountItemsInDomains` 的 JOIN 带 `res.delete_marker = 0`。抽检期间被抽中的设备若被软删，该单对本域操作员会变成 403（**含提交**）。

**影响**
方向是 fail-closed，正确；但"抽检单突然提交不了"很难查，现场会以为是权限问题。

**建议修复**
写进运维文档：抽检期间不要软删被抽中的设备；或提供"跳过已删设备"的显式操作。

**验收标准**
- [ ] 运维文档有此条目与恢复步骤
- [ ] 页面在 403 时给出可操作的提示（而非只显示错误码）

---

### ISSUE-16 `mechops:ledger:write` 只授给 admin

**标签**：`mechops` `rbac` `S1`
**归属**：T-09~T-11 联调前确认

**现状**
`roleFallback` 里 `mechops:ledger:write` 只给 admin，D/S/V 都没有。这与 FR-107 的用户故事（"作为集团机电部"）一致。

**影响**
若验收要求管理中心参与逐条判定，现场会是"页面能打开、点保存 403"。

**建议修复**
先确认权限模型：台账抽检的判定人到底是谁。确认后再补授权（或确认只有集团机电部可判定）。

**验收标准**
- [ ] 目标角色的判定/提交路径走通
- [ ] 非目标角色看到明确的"无权限"而非 403 裸码

---

### ISSUE-17 领用流水的月界依赖写入时区，非 UTC 部署会错月

**标签**：`mechops` `data-integrity` `S1`
**归属**：T-55（备件消耗基线）已按 UTC 口径实现，部署确认后闭环

**现状**
`mechops_work_order_events.created_at` 由 `AppendOrderEvent` 用 `time.Now()` 写入（进程本地时区），MySQL `DATETIME` 不带时区。T-55 的月度聚合按 UTC 半开区间 `[本月1日00:00Z, 次月1日00:00Z)` 切月（与 `noise_uc.go` 的 `DailyRuleHits` 同口径）。若部署时区为 `+08:00` 且 DSN 未固定 `loc=UTC`，月初/月末各 8 小时的领用会落到相邻月份。

**影响**
`mechops_spare_forecasts.actual_qty` 的单月数字偏移，12 个月窗口与 `samples_months` 的边界判断同步偏移。不报错，只在跨月几小时内可见。

**建议修复**
确认生产 DSN 的 `loc` 与容器时区（`TZ=UTC`）；确认后无需改代码。若要彻底消除依赖，应在写入侧统一 UTC 并迁移历史行（属 T-27/T-29 的既有行为，T-55 不改）。

**验收标准**
- [ ] 部署确认 DSN `loc=UTC` 或容器 `TZ=UTC`，本 ISSUE 关闭
- [ ] 若无法固定，运维文档写明"月报以 UTC 切月"，报表 `notes` 已有同口径声明

---

## 四、已在 S0 内修复，仅作追溯（2 条）

| # | 问题 | 修复提交 |
| --- | --- | --- |
| N7 | `fa_uc.go:365` 的 `AddFAMember` 函数头注释仍写「node-pattern FA takes child FAs, never resources (400)」，与 D-04 相反 | `87ac9697` |
| N10 | `Sidebar.test.tsx` 从 T-09 起腐化：加菜单未更新 `MENU_PATHS`，`menuCanRead` fail-open 使"只显示可读三项"断言看到 6 项 | `87ac9697` |

> N10 的教训值得单独记：**"只跑相关文件"会掩盖跨页腐化**。S1 起建议固定跑 `Sidebar.test.tsx` + 权限过滤两块，或把全量测试的 worker 钳到 2。

---

## 五、建 Issue 时的建议分组

| 里程碑 | 包含 | 条数 |
| --- | --- | --- |
| S1 开工前必清 | ISSUE-01、02、03、04、05、06 | 6 |
| S1 期间 | ISSUE-07、08、09、10、11、14 | 6 |
| S1 联调/验收前 | ISSUE-12、16、17 | 3 |
| 文档与收尾 | ISSUE-13、15 | 2 |
