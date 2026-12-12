# M1-B 检查点评估 — 距关闭差两项

**检查点**：M1-B（B 批合并）· **方案依据**：`S1-开工方案-机电智慧运维-v1.2.md` §6
**日期**：2026-12-12 · **分支**：`feat/mechops-s1-a`（HEAD `924d1b14`）

---

## 0 结论

**M1-B 不能关闭。三条门条件满足一条，两条未满足。**

| # | 门条件 | 结论 |
|---|---|---|
| 1 | 两口径修正 + 分桶 | ✅ **满足** |
| 2 | 症状聚合影子跑通 | ❌ **未开工** |
| 3 | 深采两条验收过 | ❌ **实现与验收都没有** |

其中第 2 条有一个**日历下限**：它要求影子**跑**两周攒收敛比，不是"代码写完"就算。这一点决定了 M1-B 的最早可关闭时间，加班解决不了。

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

### 1.3 第 3 条：深采两条验收 —— 实现与验收都没有

先说清**做了什么**，避免把"部分完成"说成"没做"：

| 已做 | 证据 |
|---|---|
| T2 深采会话槽位管理（≤5 会话/Edge、FA 级匹配、注入时钟、惰性过期） | `biz/mechops/t2_session.go`；`tier_uc_test.go` 5 个会话用例（`:410` `:429` `:437`） |
| 档位分类支持 T2 会话优先 | `tier_uc.go:114-118`「T2 会话压过一切」 |
| 按目标下发档位周期 | `ApplyEdgeTiers`；`TestDispatchSpecCarriesTierInterval` |

**没做的正是方案 §2.4.1 那两条**：

| # | 方案要求 | 实测 |
|---|---|---|
| 1 | 深采期间暂停该 target 的 `collect_overdue` 判定 | **无实现**。`overdueFlag` 在 Edge 侧 `edgeagent/plugins/mechops/plugin.go:379-384`（2×interval 无样本即报）。5s 档下 10s 无样本就报 `collect_overdue` —— 深采一开始就误报采集失败 |
| 2 | `generation` churn 测试：一次深采会话**恰好 2 次**递增、回退后 interval 回原值、并发两会话不互踩 | **无测试**。现有 `TestApplyEdgeTiersBumpsGenerationWithoutNewRows`（`tier_uc_test.go:204`）测的是"重复下发 `generation+1` 不新增行"，与深采的两次 dispatch 不是一回事 |

也就是说：**深采会话能建、能占槽、能被分类成 T2，但没有"会话启动 → 升档下发 → 到期回退下发"这条链路**，也没有 Edge 侧的误报抑制。这正是 B-3 裁决（"批准两次 dispatch"）要求补的部分。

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

按依赖排序，三件事：

| 序 | 事项 | 依赖 | 代价 | 谁 |
|---|---|---|---|---|
| 1 | **发出会签单** | 无（材料已就绪） | 0（等对方回） | Jerry |
| 2 | **T-16 补完两条验收** | 无（不依赖会签） | ~1.0 人日（深采两次 dispatch 接线 + Edge overdue 抑制 + churn 测试） | 可立即开工 |
| 3 | **T-18 症状聚合** | 会签签字 + `alert_incidents` 加列 | 3 人日 + 影子 14 天 | 会签后 |

**建议顺序：先 2 后 3。** 理由：T-16 不依赖任何人，一个人日就能把第 3 条门条件补绿；T-18 卡在会签上，等的这段时间正好用来做 T-16。等 T-18 开工时，M1-B 就只剩"跑时间"这一件事。

如果把顺序反过来（等会签时干等），两周的日历下限会被白白推后。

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
2. **M1-B 改成两个里程碑**，别让它挂在"未关闭"状态里没有进度感：
   - **M1-B′（代码完成）**：第 1 条 ✅ + 第 3 条补绿 + T-18 代码合入影子模式 → 目标：会签后 1 周内
   - **M1-B（检查点关闭）**：影子满 14 天、收敛比 ≥5:1 → 目标：M1-B′ 后 2 周
3. **会签单今天就发**。它现在是关键路径上唯一"等别人"的环节，早一天签，日历下限就早一天起跑。

---

## 附：判定依据（可复核）

```
$ ls internal/manager/biz/mechops/symptom_uc.go internal/manager/data/mechops/store/symptom.go
  → No such file or directory        （T-18 未开工）

$ grep -rn "collect_overdue" --include=*_test.go internal/
  → 无输出                            （深采 overdue 抑制无测试）

$ grep -n "T2\|t2" internal/manager/biz/mechops/tier_uc.go
  → 仅分类与下发；无"会话驱动两次 dispatch"的接线

$ go test -count=1 ./internal/manager/biz/mechops/ ... → 723 用例全绿
  （现有测试确实全绿 —— 但 M1-B 的两条门条件没有对应的测试可跑）
```
