# M1-B 检查点评估 — 距关闭差两项

**检查点**：M1-B（B 批合并）· **方案依据**：`S1-开工方案-机电智慧运维-v1.2.md` §6
**日期**：2026-12-12 · **分支**：`feat/mechops-s1-a`（HEAD `924d1b14`）

---

## 0 结论

**M1-B 不能关闭。三条门条件满足两条，只剩症状聚合这一条。**

| # | 门条件 | 结论 |
|---|---|---|
| 1 | 两口径修正 + 分桶 | ✅ **满足** |
| 2 | 症状聚合影子跑通 | ❌ **未开工**（唯一未满足项） |
| 3 | 深采两条验收过 | ✅ **满足**（2026-12-12 补齐，见 §1.3） |

第 2 条有一个**日历下限**：它要求影子**跑**两周攒收敛比，不是"代码写完"就算。这一点决定了 M1-B 的最早可关闭时间，加班解决不了。

---

## 1 逐条核对

### 1.1 第 1 条：两口径修正 + 分桶 —— 满足

| 项 | 证据 |
|---|---|
| ISSUE-04（maintenance 剔分母、unknown 进分母不进分子） | `4c188de4`；`store/status.go` 的 `Availability` SQL；`TestAvailabilityMaintenanceStaysOutOfDenominator`、`TestAvailabilityUnknownIsCountedAsUnavailable` 转绿 |
| ISSUE-03（granularity 真分桶） | `2343b6ab`；`bucketColumn()` 按引擎分支，week 取周一；10 个 Availability 用例 |
| 前端确认可见 | `924d1b14`；Overview 的「可用率与 SLA」区块出现趋势曲线与「时间」列 |

口径说明也同步改正了（页面底部原来写「unknown 不计入分母」，与修复后的 SQL 相反 —— 数字对、说明错，已修）。

### 1.2 第 2 条：症状聚合影子跑通 —— 未开工

| 检查项 | 实测 |
|---|---|
| `biz/mechops/symptom_uc.go` | **不存在** |
| `store/symptom.go` | **不存在** |
| `evaluator.go` 里的 `aggregate()` | **不存在** |
| `alert_incidents.fa_id` / `fault_family` | **未加**（会签单已出，待签） |
| `alert_incidents.scope_type='fa'` 的写入方 | 无 |
| 收敛比统计 | 无 |

T-18 的六项交付（`symptom_uc.go`、`evaluator.go` 插聚合、`store/symptom.go`、`ports.go`、`service.go`、`model/alert/model.go` +2 列）**一项都没动**。

### 1.3 第 3 条：深采两条验收 —— 已满足（2026-12-12 补齐）

补齐前这里记的是"实现与验收都没有"，现在两条都落了，两端一起改：

| # | 方案要求 | 实现 | 测试 |
|---|---|---|---|
| 1 | 深采期间暂停该 target 的 `collect_overdue` 判定 | spec 新增 `suppress_overdue`（仅 T2 档为 true）；Edge 的 `overdueFlag` 见到它就返回 0 | `TestOverdueFlagIsSuppressedDuringDeepDive`（**先验基线**：普通 5s 档 + 12s 无样本 = 1，再验抑制后 = 0）、`TestOverdueSuppressionIsPerTarget`、`TestParseSpecCarriesSuppressOverdue` |
| 2 | `generation` churn：一次会话恰好 2 次递增、回退后 interval 回原值、并发会话不互踩 | `StartDeepDive` / `StopDeepDive` 各触发一次 `ApplyEdgeTiers`；`SweepExpiredDeepDives` 处理过期 | `TestDeepDiveSessionDrivesExactlyTwoDispatches`、`TestConcurrentDeepDiveSessionsDoNotCollide`、`TestSweepExpiredDeepDivesRestoresTier` |

两处设计取舍值得记：

- **为什么不透传 `tier` 给 Edge**：tier 是 manager 的运营分类，Edge 不该理解；而"别拿 `2×interval` 判采集过期"是采集语义，Edge 必须理解。两者分开传，避免运营把 T1 配成 5s 时被误抑制。
- **为什么不靠"下一次定时分档"回退**：定时分档是分钟级、深采 TTL 是 30 分钟，结束后 Edge 会多采一个周期，链路继续被压满而运营看不见；且"恰好两次"可断言，定时器兜底不可断言。

**一处遗留，写明不算已实现**：`SweepExpiredDeepDives` 目前**没有接到任何定时循环**（worker 装配在 `cmd/ongrid`，本切片不动那条）。也就是说显式 Start/Stop 的两条下发是通的，而"TTL 到期自动回档"要等接线后才生效。

---

## 2 第 2 条的日历下限（这条最容易在排期上被漏掉）

方案 §6 写的是「症状聚合**影子跑通**」，§4.4 给了降级版的做法：

> 可先做"只写不改结构"：加列 + 写值 + 影子统计（收敛比、证据行数），**但不开 `/symptoms` 前端入口**……正好用它跑两周攒收敛比。

所以第 2 条的完成标准不是"端点返回 200"，而是**攒够两周真实告警的收敛比数据**。这意味着：

```
会签完成 → T-18 代码（3 人日）→ 影子跑 14 天 → M1-B 可关
                                            ↑ 这 14 天不可压缩
```

如果目标是"这个季度关 M1-B"，那 T-18 的代码必须在**两周前**就上线。现在（12-12）动手，影子最早 12 月中下旬起跑，M1-B 最早在**明年 1 月初**具备关闭条件。

这个约束我建议直接写进排期，而不是等到评审会上才被问"为什么说要两周"。

---

## 3 关闭路线图

只剩两件事，第二件含不可压缩的等待：

| 序 | 事项 | 依赖 | 代价 | 状态 |
|---|---|---|---|---|
| 1 | ~~T-16 补完两条验收~~ | 无 | ~1.0 人日 | ✅ **已完成**（`ed748302`） |
| 2 | **发出会签单** | 无（材料已就绪） | 0（等对方回） | **待发** |
| 3 | **T-18 症状聚合** | 会签签字 + `alert_incidents` 加列 | 3 人日 + 影子 14 天 | 未开工 |

**现在的关键路径就是会签。** T-16 已经清掉，Roadmap 上再没有"不依赖任何人"的活可干 —— 会签单每压一天，两周的日历下限就往后推一天。

---

## 4 这不阻塞什么

M1-B 未关闭**不影响** B 批其余任务并行：

| 任务 | 状态 | 是否受 M1-B 影响 |
|---|---|---|
| T-14 SA 加权可用率 | ✅ 已交付 | 否 |
| T-17 时序质量四值 | 未开工 | 否 |
| T-20 噪声预算与红黑榜 | 未开工 | 否 |
| T-25 设备卡 + 扫码留痕 | 未开工（依赖 T-24，已就绪） | 否 |
| T-26 报修 | 未开工（依赖 T-25） | 否 |
| T-18 症状聚合 | 未开工 | **是**（自身即门条件） |

只有 T-18 自身卡在会签上。其余五项与 M1-B 无耦合。

---

## 5 建议

1. **M1-A 先关**（报告见 `deliverables/M1-A-检查点关闭报告-v1.0.md`），它的五项门条件都已满足，只剩 CI 补 `-race`。
2. **M1-B 剩两个里程碑**，别让它挂在"未关闭"状态里没有进度感：
   - **M1-B′（代码完成）**：第 1 条 ✅ + 第 3 条 ✅（已满足）+ T-18 代码合入影子模式 → 目标：会签后 1 周内
   - **M1-B（检查点关闭）**：影子满 14 天、收敛比 ≥5:1 → 目标：M1-B′ 后 2 周
3. **会签单今天就发**。它现在是关键路径上唯一"等别人"的环节，早一天签，日历下限就早一天起跑。

---

## 附：判定依据（可复核）

```
$ ls internal/manager/biz/mechops/symptom_uc.go internal/manager/data/mechops/store/symptom.go
  → No such file or directory        （第 2 条仍未开工 —— 唯一剩的一条）

$ go test -run 'DeepDive|Overdue|ParseSpec' \
    ./internal/manager/biz/mechops/ ./internal/edgeagent/plugins/mechops/
  → 6 个用例全绿                      （第 3 条的证据，提交 ed748302）

$ go test -count=1 ./internal/manager/biz/mechops/ ./internal/manager/data/mechops/store/ \
    ./internal/manager/server/mechops/ ./internal/manager/service/mechops/ \
    ./internal/edgeagent/plugins/mechops/ ./tests/mechops/...
  → 全绿
  （另：internal/edgeagent/plugins/logs 有 1 个用例在 Windows 上失败 ——
    filepath.IsAbs("/var/log/**/*.log") 在 Windows 判为非常规绝对路径，
    与本次改动无关，Linux/CI 上应绿）
```
