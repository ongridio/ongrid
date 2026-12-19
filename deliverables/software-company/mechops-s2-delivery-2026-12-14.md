# 机电智慧运维 S2 作业闭环 · 交付说明

| 项 | 值 |
| --- | --- |
| 交付范围 | 开发任务分解 v1.0 阶段 2（S2）15 项 / 39.0 人日 |
| 分支 | `feat/mechops-s1-a` |
| 交付日期 | 2026-12-14 |
| 代码状态 | 15 项全部实现完毕；本地 `beb4e091`，远端 `73a2c53a`（内容一致、sha 不同，待网络恢复对齐） |
| 验收状态 | 工程验收通过；**视觉验收未执行**（无可用环境，见 §六） |
| 已知缺口 | 5 条登记（见 §五），均不阻塞交付 |

---

## 一、TL;DR

S2 的 15 项全部落地：工单闭环（防重、成本与 SLA、诊断、派单、复盘）、巡检线（计划执行、报告、失败项转单）、备件线（主数据、两级库存与原子扣减、盘点对账）、以及对应前端（工单详情面板、巡检页、备件库存页、H5 现场端）与页面群补齐。

数据库从 22 张表长到 **36 张**，权限键 **36 个**（S2 期间只新增 2 个、合并 1 个），Go 用例 **1199** 条、前端用例 **934** 条全绿。所有 Go 结论来自 Linux + cgo + `-race` 的真实构建，不是本机推断。

---

## 二、逐项交付

| 任务 | 人日 | 状态 | 主要交付物 | 验收证据 |
| --- | --- | --- | --- | --- |
| T-29 工单防重 + 症状转单 | 2.5 | ✅ | `order_guards.go`（`fa_id+fault_family+24h`、`resolution_missing` 关单门禁）、`order_symptom_uc.go` | 409 带既有单 ID/状态；`pending` 建议单不占额度；未填处置措施不能关闭 |
| T-30 四列成本与 SLA | 2.5 | ✅ | `order_cost.go`/`order_cost_uc.go`（费率快照 write-once、SLA 派生）、`order_sla_uc.go`（超时升级） | 单均成本可复算；费率读 `system_settings`；超时自动 `escalated` |
| T-31 根因 Top-5 与影响面 | 3.0 | ✅ | `root_cause.go`、`diagnosis_uc.go`、`GET /diagnosis/root-causes` `/impact` | 贡献值之和 = 总分；7 值 `retrieval_mode`，无知识命中不空集 |
| T-32 技术员画像与派单 | 2.5 | ✅ | `technician.go`、`dispatch_uc.go`、`/technicians` ×3 + `/assign-candidates` + `/assign` | 三维打分、`on_duty=false` 硬过滤、跨中心 409、只出候选 |
| T-33 复盘逾期与知识候选 | 2.0 | ✅ | `review_state.go`（24h 逾期派生）、`ValidateKnowledgeCandidates` | 关单 24h 冻结 `review_due_at`；必填项校验；候选需审核 |
| T-34 巡检计划与执行 | 3.0 | ✅ | `inspection.go`（2 表）、`inspection_uc.go`、6 条路由、`inspection_loop.go` | cron 计划；`write_verify` 默认关；四终态服务端派生 |
| T-35 巡检报告与转单 | 2.0 | ✅ | 报告正文端点、`orders.inspection_run_id` + 转单端点 | 列表不返回正文；一次巡检最多一张单（唯一索引） |
| T-36 备件主数据/绑定/替代 | 3.0 | ✅ | `spare_binding.go`（2 表 + `enabled` 列）、`spare_master_uc.go`、14 条路由 | 编码唯一 409、软删后可重建、有向替代、兼容级别三值 |
| T-37 两级库存/领用/补货 | 3.0 | ✅ | `stock.go`（2 表）、`spare_stock.go`（原子扣减 + CAS）、`spare_stock_uc.go`、14 条路由 | 五维回滚；`open_key` 开区间唯一；不足整单拒绝 |
| T-38 盘点与账面 409 | 2.5 | ✅ | `stocktake.go`（2 表）、`stocktake_uc.go`、12 条路由 | 冻结 `book_qty`；6 类原因方向矩阵；整单 409 + 两个出口；CAS 落账 |
| T-39 H5 巡检与领件 | 2.5 | ✅ | `inspection_merge_uc.go`（合并用例）、6 条 H5 路由、`H5Inspection.tsx`、`H5Spare.tsx`、离线队列扩展 | 分批合并（`skipped` 可覆盖、其余不可）；`skipped_codes` 回传；领件不入离线 |
| T-40 成本与 SLA 面板 | 2.0 | ✅ | `CostPanel.tsx`、`Orders.tsx` 接入 | 四列成本分列、`null`→「—」、超时红条、领件记录 |
| T-41 巡检页 | 2.5 | ✅ | `Inspection.tsx` | 三视图；正文单独拉取；失败项转单入口；`runnable=false` 显示 reason 原文 |
| T-42 备件库存页 | 3.0 | ✅ | `Spare.tsx`、`StockLevelBar.tsx` | 三态标签并存且不禁用；低库存单源判定；409 照抄服务端动作 |
| T-43 页面群补齐 | 3.0 | ✅ | `permissions_uc.go`（补 4 条菜单 + 集合相等断言）、5 页空态、`Sidebar.test.tsx` | 侧栏 17 条与后端菜单双向相等；`source` 由路由组决定 |

另有两笔工程债在 S2 期间清掉：`cdc16537`（`workers.go` 调用错类型，**HEAD 曾不可编译**）、`c55bd753` 与 `34f14f13`（两个被 Windows 粗时钟掩盖的时间断言）。

---

## 三、验证证据（事实）

| 项 | 结果 | 环境 |
| --- | --- | --- |
| `go build ./...` | 通过 | 10.7.30.47（gcc 11.4 + cgo 可用） |
| `go vet ./internal/manager/...` | 通过 | 同上 |
| `go-arch-lint` + 架构策略 11 条边界用例 | 无告警、全过 | 同上 |
| `go test -race`（biz / data·store / server·mechops） | 全绿：3.5s / 630s / 22s | 同上，带 `-timeout 40m` |
| Go 用例 | 1199 条顶层（含子测 3268） | 本机 `-count=1` |
| 前端 | `tsc` / `eslint` / `build` 通过；`vitest run src` **934 条 / 138 文件**全绿 | 本机 |

> 说明：本机无法编译 manager 全链（无 gcc，`internal/pkg/embedding` 走 cgo），所以**所有 Go 结论都以 47 上的真实构建为准**；本地只跑包级测试。

---

## 四、S2 期间六个值得留档的设计决定

每条都是"问题 → 决定 → 代价"，因为它们在未来最容易被"顺手改回去"。

1. **成本与 SLA 冻结在行上，不读时重算**。改一次费率会让去年所有单的成本与达成率一起变，而"当时承诺的时限"才是绩效该用的口径。代价是政策变更不追溯，需显式迁移。
2. **巡检失败项的转单必须带 `inspection_run_id`**（新列 + 唯一索引）。没有它，转出来的单和巡检之间没有任何连接，那正是 T-41 早期不敢放按钮的原因。
3. **库存扣减用条件 UPDATE + `RowsAffected==0` 即失败**，不用"先查后写"。后者在并发下有窗口，且失败时可能已扣掉一部分。代价是错误信息要重新拼（谁缺、缺多少）。
4. **盘点的"整单 409"不是逐行接受**。逐行接受会产出"已提交、但账面从未与任何时刻一致"的单据。代价是用户可能要点两次"重开"，因此服务端必须把两个出口一起返回。
5. **H5 的 `skipped` 不是结论**，可以被后来的真实结论覆盖；而伪造的 `skipped(not_reported)` **绝不落库** —— 一旦落了，派生逻辑会把它当成"已答"，把没做的项算成"故意跳过"，直接伪造完成率。
6. **`plans_version` 取全部计划、下发只取启用计划**（不对称）。取启用子集的 max 会让"停用最新计划"不改变版本号，现场按已停用的计划跑到缓存过期。

---

## 五、已知缺口（登记，未修）

| # | 缺口 | 影响 | 归属 |
| --- | --- | --- | --- |
| 1 | 软删的巡检计划不一定推 `updated_at` | `plans_version` 发现不了"删除"，只能靠 `plans[]` 集合差 | 二期；当前无删除端点，不可达 |
| 2 | CAS 比较的 `results_json` 是 TEXT 列 | MySQL 默认 `_ci`、SQLite 是 BINARY，仅差大小写的两份会被判成同一版 | 二期（需加 hash 列） |
| 3 | F 角色可绕过菜单直接访问 PC 页 | 菜单裁剪只挡入口，不挡 URL；行级隔离未做 | T-51（人员-中心矩阵） |
| 4 | 领件 409 的 `ShortageLine` 无 `part_name` | 前端只能用已加载的水位行反查补名，反查失败退回件号 | T-37 后续（展示列） |
| 5 | H5 建的 running run `report_md` 为空 | 与调度器建的 running run 观感不同（报表验收时可见） | 二期（报告渲染） |

另有两条口径决定需要业务侧确认（不是缺陷）：

- **R-36-5「班组长及以上确认」按"提交人自报 + 强制留痕"落地**，未做角色校验。真正的资格判断要绑人员-中心矩阵（T-51）；本期保证的是"被声明过的确认一定留痕"。
- **盘点进行中会封锁整个中心的领件**（局部盘点也封）。这是刻意的保守方向，需写进运维 SOP：盘点排在低峰、建单后尽快提交。

---

## 六、视觉验收（未执行，需真实环境）

**这一项没有做，也不能在本机做**：`cmd/ongrid` 需要 cgo，本机起不了后端；无库时所有页面只有空态。以下清单交给有 manager + 数据的执行者，逐条填写"通过/不通过"。

| # | 页面 | 断点/主题 | 通过标准 | 不通过特征 |
| --- | --- | --- | --- | --- |
| 1 | 备件库存·库存 | 390 | 表格在自身容器内横滚，页面无横向滚动条；操作列贴右缘且不透底 | 整页被撑出横滚；横向滚过时按钮下透字 |
| 2 | 同上 | 768/1280/1920 | ≥1024 两栏（树 260px + 表），<1024 单栏堆叠 | 树把表格压到 <600px、文字逐字换行 |
| 3 | 备件库存·盘点明细 | 390 | 8 列只在自己容器内滚；实盘输入框点得准 | 输入框被裁一半；操作列盖住备注 |
| 4 | 备件库存·状态列 | 1280 中/英 | 四种标签（含 Below floor / Discontinued / Part deleted）换行不断字 | 中文压成一列一字；英文溢出单元格 |
| 5 | 备件库存·浅色 | 1280 | 固定操作列与相邻单元格同色；水位条三色可辨 | 固定列出现深灰或亮白补丁 |
| 6 | 巡检计划 | 390 | Tab 可横滚；`runnable=false` 的 reason 原文完整可见 | reason 被截断或被标签压掉 |
| 7 | 处置工单·详情 | 390 | 未选择时是空卡（不是一行灰字）；事件流卡片内滚动 | 空卡裸文字；事件流撑长页面 |
| 8 | 处置工单·列表 | 390 | 筛选无结果有「清除筛选」且可用 | 只有一句"没有匹配" |
| 9 | H5 巡检·录入 | 390 真机 | 三个结论按钮命中区 ≥44px；备注不被键盘顶掉 | 需精确点；备注行滚不到 |
| 10 | H5 巡检·中间批 | 390 | 显示"还差 N 项，可继续补"，**全页无"完成"字样** | 出现"已完成"（现场会收工） |
| 11 | H5 领件·数量 | 390 真机 | `+/-` ≥44×44 戴手套可点；长件名两行换行 | 按钮 30px；件名被省略号截掉 |
| 12 | H5 领件·短缺 409 | 390 | 逐行显示"要 2 / 剩 1 / 差 1" | 只有一句"库存不足" |
| 13 | 全部 5 页 | 中/英切换 | 无中英混排；长英文不挤压相邻元素 | 中英并排、英文溢出 |
| 14 | 全部 5 页 | 深/浅 | `text-text`/`text-muted`/`text-faint` 三级都读得清 | 浅色下灰字发白 |

---

## 七、风险与建议下一步

1. **CI 从未跑过**。已修掉第一个必红项（`store` 包 `-race` 630s 超过 `go test` 默认 600s，会把全绿测试报成超时失败，见 `cb6ce6c7`）。真实 CI 结果仍未知，建议先让 `#622` 那批跑起来。
2. **`store` 包的 `-race` 成本**：630s 已贴在超时线上。`-timeout 30m` 只是抬上限，正面解法是把该包用例变便宜（共享建库夹具 / 独立用例并行），届时超时应收回。
3. **基线盘点必须走 `all:true`**（跨中心范围的门禁覆盖不到），这条要写进运维 SOP，否则"库存启用"那一步的保护是空的。
4. **T-51 行级隔离**是剩余最值得投入的一项：现在 F 角色能绕过菜单直连 PC 页面，而备件、巡检的读接口都没有中心维度过滤。

---

## 八、提交索引（本轮 24 个）

```
beb4e091 feat(web): give every page an entry the permissions actually allow
cb6ce6c7 chore(ci): give the race suite a timeout that fits the store package
7ad6a123 fix(web): one plan has one running round
7d1ea792 feat(web): give the field crew a screen for inspections and parts
50059e4a test(web): verify the field screens from the outside
7eef1f7d fix(mechops): let the first field batch stay open when it is partial
d85710a5 feat(mechops): let a field run be completed by more than one pass
abf68a23 feat(web): give the spare parts shelf a page it can be worked from
b627a635 test(web): verify the spare page from the outside
52e3007f fix(mechops): stop handing the client an action it cannot call
5fe31c5c feat(mechops): reconcile the books by counting them
4441e901 test(mechops): verify the stocktake slice independently
13e9f7d2 fix(mechops): name the short line, and stop trusting self-reported fields
6e1503eb test(mechops): verify the stock ledger independently
58c54bad feat(mechops): make stock a ledger and issue parts atomically
f0f7816b fix(mechops): stop projecting a deleted part as live in recommendations
edc4bb33 test(mechops): close the T-36 acceptance gaps an independent pass found
f00d8098 feat(mechops): make the spare-part master data and its relations real
bd1654fa feat(web): transfer failed inspection items into a work order
2e75b3e3 feat(mechops): turn failed inspection items into a work order
34f14f13 test(mechops): stop asserting an exact late-minute count
c55bd753 test(mechops): give the SLA fixture 15 minutes, not 15 nanoseconds
cdc16537 fix(mechops): call the FA state-loop defaults through the biz package
21273e50 feat(mechops): surface order cost and SLA, and add the inspection page
```

T-29…T-33 与 T-40/T-41 的提交发生在本轮日志窗口之前（S2 前半段会话），上表不含它们。
