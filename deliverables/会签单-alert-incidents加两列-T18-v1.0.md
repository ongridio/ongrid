# 会签单 — `alert_incidents` 加两列（T-18 症状聚合前置）

**编号**：CS-001 · **状态**：待签 · **提出**：机电运维（mechops）S1-B 批 · **日期**：2026-12-12

---

> **状态变更（2026-12-12，项目负责人决定）**：本项目为单人开发，无独立 alert 域 owner / DBA / QA，
> 三方会签流程不适用，**跳过会签**。本文件转为**技术决策记录（ADR）**：
> §1 字段定义、§3 对 alert 域的影响评估、§4 发布与回滚、§6 未决问题仍然有效并被实际执行；
> §7 签字页作废（保留以说明曾有会签要求）。
> **风险自留**：DDL 由项目负责人自行执行，`alert_incidents` 行数、pt-osc 需求、低峰窗口由本人确认。
> 若后续接入运维团队，仍需在执行前补一次知会。

## 0 一句话结论

给 `alert_incidents` 加 **2 个可空/带默认值的列**（`fa_id`、`fault_family`）和 **1 个索引**。alert 域的 **biz 代码一行不改**，只动 model 与 migrate。存量读写路径全部不变，旧版本代码不认识这两列也能正常跑。

---

## 1 变更内容

### 1.1 精确到字段

```go
// model/alert/model.go 的 Incident 结构体，追加两个字段：
//
// FaID 指向功能体（mechops_functional_assets.id）。**无法归属到功能体**的
// 告警为 NULL —— 注意不是"设备级告警一律为 NULL"：设备级告警只要该设备是
// 某个 FA 的成员，就应当回填。不用 0 当哨兵：0 和自增 id 无法区分，而"这条
// 告警没有归属功能体"是一个需要被查询的真实状态（WHERE fa_id IS NULL）。
FaID *uint64 `gorm:"column:fa_id;index:idx_alert_incidents_fa_id"`

// FaultFamily 是故障族，取「为什么坏」这一根轴（unreachable / service_down /
// performance / alarm_input / collect_health / other），由 mechops 侧从规则
// 模板推导，alert 侧不做枚举校验。**不取子系统轴**（rsu_link / toll_lane）：
// 同一座收费站的一次故障会同时命中 RSU、栏杆机、费显、摄像机，按子系统分族
// 会把它们拆成多组，症状收敛（6 条 → 1 条）永远不成立；"哪里坏"由 fa_id 表达。
// 空串 = 未归类（DDL 默认值），新代码永不写空串。
FaultFamily string `gorm:"column:fault_family;size:64;not null;default:''"`
```

> **追加第 3 列（2026-12-12，项目负责人批准）**：T-18 正式版落库时增加 `parent_id BIGINT UNSIGNED NULL`
> （`idx_alert_incidents_parent_id`），用于"证据行 → 所属症状"的反向追溯。
>
> **为什么 label 方案不可行**（这是加列的唯一理由）：`UpsertIncidents` 的更新分支会无条件
> 覆写 `labels_json`（`data/mechops/store/alert.go:205` 的 `updates` map），而证据行由 evaluator
> 每 10s 持续写。任何存在 label 里的关联，生命周期不超过一个评估拍。
>
> 该列可空、无外键，对存量行与旧代码完全透明（gorm 读 `SELECT *` 时多余列被忽略；
> 但**新代码配旧库仍会报 `Unknown column`**，迁移先行的要求不变）。

### 1.2 由 AutoMigrate 生成的等价 DDL

```sql
-- MySQL 8.0
ALTER TABLE alert_incidents ADD COLUMN fa_id BIGINT UNSIGNED NULL;
ALTER TABLE alert_incidents ADD COLUMN fault_family VARCHAR(64) NOT NULL DEFAULT '';
CREATE INDEX idx_alert_incidents_fa_id ON alert_incidents (fa_id);

-- SQLite（开发/单机部署）
ALTER TABLE alert_incidents ADD COLUMN fa_id INTEGER NULL;
ALTER TABLE alert_incidents ADD COLUMN fault_family TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_alert_incidents_fa_id ON alert_incidents (fa_id);
```

alert 域用的是 `gorm.AutoMigrate`（`internal/manager/data/alert/store/migrate.go:18`），它**只加列不删列、不改列**，所以上面三条就是实际会执行的语句。

### 1.3 有一件事要说清楚，避免误读

方案原文写的是「`alert_incidents` +2 列（`fa_id`/`fault_family`），写 `fa_id`/`fault_family`/`scope_type="fa"`」。

**`scope_type` 不是新列**，它已经存在（`model/alert/model.go` 的 `ScopeType string`，size 32）。`"fa"` 只是往这一列里写的一个**新取值**。所以：

- 表结构变更：**2 列 + 1 索引**
- alert 域代码变更：**0 行**
- 新取值 `scope_type='fa'`：由 mechops 侧写入，alert 侧不校验枚举（现无 CHECK 约束）

---

## 2 为什么必须动 alert 域的模型，而不是 mechops 自己的表

T-18 要做的是「6 条设备告警 → 1 条症状」。症状行**必须是告警行**，因为它要出现在 `/alerts` 列表里、要走告警的 ack/resolve 流程、要进通知渠道。这些能力全在 alert 域。

替代方案是把症状存进 mechops 自己的表，那就等于：
- 症状不在 `/alerts` 里，运维要开两个页面看告警
- 确认/关闭要走两套状态机
- 通知渠道要再接一次

所以症状必须是 `alert_incidents` 的一行。它需要两个字段来表达"这是哪条功能体的哪种故障"，这两个字段 alert 域现在没有。

**规模判断（推断，需 DBA 确认）**：这是 2 个标量列 + 1 个单列索引，不是业务重构。`fa_id` 可空、`fault_family` 带默认值，存量行不需要回填。

---

## 3 对 alert 域的影响评估

| 关注点 | 结论 | 依据 |
|---|---|---|
| biz 层逻辑 | **零改动** | 新增列不被任何 alert 侧用例读写；`aggregate()` 在 mechops biz 里 |
| 读路径 `/alerts` | 不变 | 查询是 mechops 域的 `IncidentQuery` → INNER JOIN `mechops_alert_scope`，不 SELECT 这两列 |
| 写路径 | 不变 | alert 域只写自己的规则产物；这两列由 mechops store 在 `UpsertIncidents` 时写入 |
| 通知/去重 | 不变 | `DedupeKey` 语义不动，FA 症状只是新增一种 key 变体（具体格式在 T-18 定型，会签不预置） |
| 旧版本代码 | 兼容 | gorm 默认 `SELECT *`，多出来的列在映射到结构体时被忽略，不报错 |
| 回滚 | 干净 | 见 §4 |

**唯一的真实风险**是 DDL 本身，不是代码。

---

## 4 发布与回滚

### 4.1 发布顺序

| 步 | 动作 | 说明 |
|---|---|---|
| 1 | 先在**一个** manager 实例上跑 AutoMigrate | 加列 + 建索引。索引创建是耗时操作（见 4.3） |
| 2 | 确认 DDL 完成后再滚动其余实例 | 避免多实例同时尝试 DDL 造成锁等待 |
| 3 | 部署新版本代码 | 新代码写 `fa_id`/`fault_family`，旧行保持 NULL/'' |

### 4.2 回滚

| 层 | 方式 | 数据影响 |
|---|---|---|
| 应用 | 直接回滚到上一版镜像 | 无。旧代码不读这两列 |
| 结构（紧急） | `DROP INDEX idx_alert_incidents_fa_id`；`ALTER TABLE alert_incidents DROP COLUMN fa_id, DROP COLUMN fault_family` | 丢弃这两列的值。这些值只由新代码写入，回滚后旧代码也不会再写，**没有回填价值** |

**不需要数据修复**：这两列对既有行是 NULL/''，语义就是"未归类"，与新代码的默认行为一致。

### 4.3 DDL 耗时（DBA 请确认）

| 项 | 判断 |
|---|---|
| 加列 | MySQL 8.0.12+ 支持 INSTANT ADD COLUMN（加在末尾），**秒级**，不阻塞 DML |
| 建索引 | INPLACE + 允许并发 DML，但**要扫全表**。耗时随行数线性增长 |
| SQLite | 单机部署，表规模小，`ALTER TABLE ADD COLUMN` 瞬时；建索引同样扫表 |

**需要 DBA 给一个数**：`alert_incidents` 当前行数。参考阈值（经验值，非精确）：

- < 100 万行：通常 10 秒内完成，可直接在线做
- 100 万 ~ 500 万行：分钟级，建议低峰窗口
- \> 500 万行：建议 `pt-online-schema-change` 或 `gh-ost`，不要直接 DDL

---

## 5 请签什么

只需要确认三件事，**不涉及 alert 域的业务逻辑**：

| # | 签字人 | 确认内容 | 阻塞什么 |
|---|---|---|---|
| 1 | **alert 域 owner** | ① 同意 `model.Incident` 加 `FaID`/`FaultFamily` 两个字段；② 确认 alert 侧**没有**别处会写这两个列（避免两个域抢写同一列） | B 批合并 |
| 2 | **DBA** | ① 存量表加列的兼容性与锁影响；② 给出 `alert_incidents` 行数以便决定是否走 pt-osc；③ 同意低峰执行 | B 批合并 |
| 3 | **QA** | 回归 `alert_vp8_test.go` / `alert_order_test.go` / `projection_review_test.go` —— 加列后这三个文件必须仍然全绿 | 合并前 |

> 会签**不阻塞开发**：T-18 可以先用"只写不改结构"的降级版本来做（加列 + 写值 + 影子统计，不开 `/symptoms` 前端入口，不改 `DedupeKey` 现有语义），正好用它跑两周攒收敛比。**但必须在 B 批合并前签完**，否则 DDL 一上线就是回归风险。

---

## 6 未决问题

| # | 问题 | 影响 | 谁定 |
|---|---|---|---|
| 1 | `fault_family` 的取值集合要不要加 CHECK 约束 | 不加 = 可以种脏值，但加约束在 MySQL 8.0.16 以下不生效（与 ISSUE-05 同样的坑） | alert 域 owner + DBA |
| 2 | `fa_id` 要不要外键约束 `REFERENCES mechops_functional_assets(id)` | 现表无外键先例；功能体软删后 fa_id 会指向已删行 | 架构 |
| 3 | 索引是否需要复合 `(fa_id, last_fired_at)` | T-18 按 fa_id 聚合时若还要按时间排序，单列索引可能不够 | 待 T-18 的查询定型 |

第 3 条建议**先按单列索引上**，等 T-18 的查询定型再评估 —— 现在多建一个复合索引，很可能在第一个月就被证明用不上。

---

## 7 会签记录（签字页）

> 三方独立表态，不以群内"收到/同意"的口头回复代替。回签可以是邮件、企微文字或本页批注截图，
> 但**结论、姓名、日期**三项必须齐全。

| 角色 | 姓名 | 结论 | 日期 | 条件 / 备注 |
| --- | --- | --- | --- | --- |
| alert 域 owner |  | ☐ 同意　☐ 有条件同意　☐ 不同意 |  |  |
| DBA |  | ☐ 同意　☐ 有条件同意　☐ 不同意 |  |  |
| QA |  | ☐ 同意　☐ 有条件同意　☐ 不同意 |  |  |

### 7.1 DBA 必填数据

| 项 | 值 |
| --- | --- |
| `alert_incidents` 当前行数 |  |
| 是否需 pt-osc / gh-ost | ☐ 不需要（直接 ALTER）　☐ 需要 |
| 计划执行窗口 |  |
| 是否确认"DBA 意见"以本次线上行数为准 | ☐ 是 |

> 行数决定 §4.3 的耗时估算是否成立。没有这个数，4.1 的"先迁移再发布"只能靠猜时间窗。

### 7.2 生效条件

1. 三方结论均为「同意」，或「有条件同意」且条件已在本页写明并被提出方确认落实；
2. §7.1 的 DBA 数据已填；
3. §6 的四条未决问题中，第 1 条（`fault_family` 取值轴）已有明确结论——**它是唯一会改变数据含义的一条**，
   即使三方都同意 DDL，取值轴未定也不能开始累计影子数据，否则两周后作废。

任一条件不满足：本次 DDL 不执行，退回设计。

### 7.3 会签完成后

1. 本页回填并归档到 `deliverables/`（文件名加 `-已签` 后缀，原件保留）；
2. 解除 T-18 正式版的阻塞，开始累计 14 天影子收敛比；
3. PR 描述里引用本页，作为 DDL 上线的授权依据。

---

## 附：变更清单（可贴进 PR）

```
M  internal/manager/model/alert/model.go      +2 字段（+ 注释）
   （migrate.go 不用改：AutoMigrate 遍历 allModels 时自动带上新列）
```

alert 域的实际代码改动就这一个文件、两行字段声明。
