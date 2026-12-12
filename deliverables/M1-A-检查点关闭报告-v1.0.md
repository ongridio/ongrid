# M1-A 检查点关闭报告

**检查点**：M1-A（A 批合并）· **方案依据**：`S1-开工方案-机电智慧运维-v1.2.md` §6
**日期**：2026-12-12 · **分支**：`feat/mechops-s1-a`（已同步 `origin`，HEAD `924d1b14`）

---

## 0 结论

**M1-A 的五项门条件全部满足，检查点可以关闭。**

一条保留：方案 §3.3 的回归基线包含 `go test -race`，本机没有 gcc，这一项**未执行**，需由 CI 补跑。它不影响功能结论（无 race 报告不代表有 race，只代表没测过），但在 CI 出绿之前，**"合并"这个动作应以 CI 通过为准**，不以本报告为准。

---

## 1 五项门条件逐条核对

| # | 门条件（方案 §6） | 结论 | 证据 |
|---|---|---|---|
| 1 | **22 张表** | ✅ | `store/migrate.go` 的 `allModels()` 实测 22 项；`migrate_test.go` 本轮补了**数量断言**（22）与 `mechops_fa_state_history` 的存在性断言 |
| 2 | **三算例全绿** | ✅ | `fa_state_test.go:69` 风机 2/3→`degraded`、`:126` 双 RSU 1/2、`:187` 收费站 6/8 车道；`:242` `required` 缺→`down`。四条均 PASS |
| 3 | **三档可下发** | ✅ | `tier_uc.go:113 ClassifyTier` / `:338 ApplyEdgeTiers`；`tier_uc_test.go` 12 个用例，含「重复下发 `generation+1` 不新增行」（`:204`）与「T1 由 `criticality≥4` 或类型白名单派生」 |
| 4 | **五阶段可迁移** | ✅ | `governance_uc.go`；`governance_uc_test.go` 12 个用例，含 shadow→canary 需满 2 周、误报 >20% 拦在 canary 外、`retired` 终态拒绝一切迁移 |
| 5 | **H5 + F 同批可开放** | ✅ | 后端 `h5_uc.go`/`handler_h5.go`/`service/mechops/h5_auth.go`/`routes.go:198 RegisterH5`；前端 `web/src/pages/mechops/h5/`（5 组件）+ `api/h5.ts`；`App.tsx` 挂 `/mechops/h5` 与 `/mechops/h5/*`，全屏、无 Layout、无 RequireAuth |

### 1.1 第 1 条为什么这次才真正被覆盖

`migrate_test.go` 原来只断言 **21 张表的"存在性"**，既没有数量断言，也没列 `mechops_fa_state_history`。也就是说：T-13 加了第 22 张表，测试**照样全绿** —— 门条件"22 张表"此前只靠人工核对 `allModels()`，没有任何自动化保护。

本轮补了两条：

```go
// 表名列表里加上 mechops_fa_state_history
// 外加一条：if n := len(allModels()); n != 22 { t.Errorf(...) }
```

现在再加表而不登记，或者登记了但 `allModels()` 没接上，都会红。

### 1.2 第 5 条的"同批"是硬要求，不是排期偏好

方案 §2.3 写了理由，这里复核一遍结论仍然成立：H5 的所有端点都挂在 `mechops:h5:use` 上，而 F 是唯一该被授这个键的角色。F 若留到 S3，S1 的 H5 只能用 Operator/Section 跑 —— 等于把现场端做成"任何管理员都能用、任何技师都不能用"，做完也不能开放，G1 的「H5 月活 ≥80%」直接无解。

所以 H5 与 F 是**同一个交付物**，缺一个整条不成立。当前两者都在 A 批内，条件满足。

---

## 2 回归执行记录

执行时间 2026-12-12 08:0x，HEAD `924d1b14`。

| 层 | 命令 | 结果 |
|---|---|---|
| Go · biz | `go test ./internal/manager/biz/mechops/` | ✅ |
| Go · store | `go test ./internal/manager/data/mechops/store/` | ✅ |
| Go · server | `go test ./internal/manager/server/mechops/` | ✅ |
| Go · service | `go test ./internal/manager/service/mechops/` | ✅ |
| Go · 验收 | `go test ./tests/mechops/...` | ✅ |
| **Go 合计** | `-count=1` 重跑，统计 `--- PASS` | **723 个用例** |
| web · mechops + middleware + apm | `vitest run`（worker 钳 2） | ✅ **28 文件 / 181 用例** |
| web · Sidebar | `vitest run src/components/Sidebar.test.tsx` | ✅ 13 用例（N10 腐化点） |
| web · 类型 | `tsc -b --noEmit` | ✅ |
| web · lint | `eslint`（改动文件） | ✅ 0 error |

### 2.1 未执行项

| 项 | 原因 | 谁补 |
|---|---|---|
| `go test -race` | 本机无 gcc（`which gcc` 为空），`-race` 需要 cgo | **CI** |
| 真机视觉验收（light/dark × 1280/390） | 需联调环境与登录态 | 联调阶段（ISSUE-12） |

---

## 3 保留条款

| # | 条款 | 影响 |
|---|---|---|
| R-1 | `-race` 未跑 | 合并前 CI 必须出绿；本报告的"✅"不含竞态检测 |
| R-2 | 企微 OAuth 走通与否需联调 | 四项配置由业务方声明就绪，代码侧无 stub 上线路径（`H5IdentityPort` 仅作测试替身缝）；`h5_routes_test.go` 只验证了"配置齐 → 路由存在"，**没验证真实换 token** |
| R-3 | `last_scanned_by` 只记最后一次扫码 | 方案 §2.7 已登记取舍：A 扫过、B 再扫后，A 打不开该设备卡（403）。交接班场景的正确做法是开工单，不是加扫码日志表 |

R-2 是这一批**最需要用真实环境验一次**的东西。R-1 和 R-3 是已知且已登记的。

---

## 4 关闭依据的提交

| 提交 | 内容 |
|---|---|
| `4c188de4` | P 批：ISSUE-04/05/06 |
| `50022c45` `a0986847` `95be80c6` | T-12 FA 状态推导 |
| `6e4a2a21` | T-13 流水 + evaluation loop（含 D-06） |
| `3acf7079` | T-15 三档 |
| `9870e1f8` | T-16 深采会话绑定（会话槽位；两条追加验收于 `ed748302` 补齐，见 M1-B 评估） |
| `466e857d` | T-19 五阶段 |
| `9c1de313` | T-56 F 角色行级隔离 |
| `11ddddcc` | T-24 H5 后端 |
| `4d0ea70f` | T-24 H5 前端（本轮补齐） |
| `65f5f8bd` | 冻结断言同步（菜单 12→14、ObjActs 32→34、availability 75→50） |

---

## 5 签署

| 角色 | 确认什么 | 签字 |
|---|---|---|
| mechops 域 owner | 五项门条件成立；三条保留条款已知悉 | |
| QA | 回归记录可复现（命令与用例数见 §2） | |
| CI | `-race` 出绿后方可执行合并 | |

> 本报告只关闭**检查点**，不关闭**合并动作**。合并仍需：CI 绿 + alert 域会签（会签单见 `deliverables/会签单-alert-incidents加两列-T18-v1.0.md`，它是 M1-B 的前置，不挡 M1-A）。
