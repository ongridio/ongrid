# T-48 AI 评测台、证据卡与一键回退 —— 增量设计 v1.0

| 项 | 值 |
| --- | --- |
| 覆盖任务 | **T-48**（3.0 人日，依赖 T-45 ✅ / T-46 ✅ / T-47 ✅） |
| 需求来源 | `deliverables/产品设计与实施规划-机电智慧运维-v1.0.md` §7.2（**评测台/金标集/证据卡/回退 的原文都在这一张表里**）· §9 · `开发任务分解` §4.4（金标集不建表）· 任务分解 R-09 |
| 基线 | `main` @ `2ea7224f`（T-46/T-47 已合并，`ai_eval_uc.go` 2038 行 / 表 41 张 / 键 45 个） |
| 表数变化 | **41 → 41**（**0 张新表、0 列新列**） |
| 键面变化 | **45 → 45**（**0 个新键**，见 Q2 裁决） |
| 菜单变化 | **20 → 20**（全程无前端，验收给 curl / go test） |
| 文件数 | 新增 9 / 修改 6 = **15** |
| 任务数 | **5**（T48-1..5，合计 3.2 人日，见 §七 的降级位） |
| 最大风险 | **T-46/T-47 的 QA 独立验证里有 2 条"只读面"硬断言会直接打红**（源码字符串断言，非语义断言）。本设计把它们**改写为白名单**而不是删掉，并把 T-48 的新代码**全部放到新文件**，让另一条断言自动保持绿（§零 ③、§十一） |

---

## 零、对派单前提的九处核实（**五处更正、四处确认**）

| # | 派单前提 | 实测 | 处置 |
| --- | --- | --- | --- |
| ① | 「`governance_uc.go` 已有完整的阶段机，复用还是另建」 | `NextStage` 的**唯一**前置门槛是 `StageStats.FalsePositiveRate float64` + `FalsePositiveHasData`（`governance_uc.go:182-199`）；本线的读数是**整数千分比 bp**，而 `ai_eval_uc.go:24` 的纪律是「**float64 不参与任何判定**」，`ai_eval_uc.go:29` 明写「与 T-18 的 float64 是**显式偏差**」。硬复用要么破浮点纪律，要么把"证据卡"伪造成一个误报率 | **更正**：复用**常量 + 阶段闭集 + `StageVerdict` 形状**（`governance_uc.go` **一字不改**），**不复用 `NextStage`**。新增同形的 `aiModelStageVerdict`（§3.3） |
| ② | 「Q2 在 (a) 读键承载写 / (b) 扩第 46 键 之间选」 | **存在第三条路**：`mechops:governance:write` **已经存在且只发 A**（`roles.go:69` 的 S 列表明写「Deliberately absent: … governance:write」；D 的 26 键里也没有；V/F 更没有）。且 `routes.go:258-264` 为它写过原话：「`alerts:write` 是"改这条规则的内容"，而 `governance:write` 是"**批准这条规则上线/下线**"—— 后者是治理动作」 | **更正为 (c)**：复用 `mechops:governance:write`（§1.1-Q2）。**零键面改动** |
| ③ | 「T-48 的内容开 §3 还是新文件」 | 两条**源码级硬断言**把 T-48 挡在 `ai_eval_uc.go` 与 `handler_ai_eval.go` 之外：<br>· `qa_s3d_diag_independent_test.go:1309 TestQAS3DShadowStageIsTheOnlyStage` 读 `ai_eval_uc.go` 原文，禁 `"UpdateAnomalyModel" "RetireModel" "PromoteModel" "UpdateColumn" ".Update(" ".Delete(" ".Save("` 六个串 + 禁 `"AnomalyStageCanary" "AnomalyStageActive" "StageCanary" "StageActive"` 四个串，且要求**每一处 `Stage:` 赋值都必须含 `model.Stage`**；<br>· `qa_s3d_ai_eval_routes_test.go:214 TestQAS3DHandlerHasNoWriteOrAuditAction` 读 `handler_ai_eval.go` 原文，禁 `"audit" "Audit" "http.MethodPost" "Upsert" "Insert"` | **更正**：T-48 的代码**全部新文件** —— `biz/mechops/ai_eval_gate_uc.go` + `server/mechops/handler_ai_eval_gate.go`。`ai_eval_uc.go` 只加**两个字段**（`Degraded`/`DegradeReason` on `MergeModelView`）与一个**不含禁用串**的调用 `Degraded: modelDegraded(model)`；`handler_ai_eval.go` **一字不动** ⇒ 这两条断言自动保持绿，**T-47 的 QA 测试一行都不改** |
| ④ | 「`/ai-eval` 只读端点 2 条，写动作留给 T-48」 | 确认。且 `routes.go:334-335` 两条 GET 已挂 `alerts:list` / `diagnosis:list`；`qa_s3d_ai_eval_routes_test.go:245` 有「全 routes.go 不许出现任何 `/ai-eval/` 的写方法注册」的**循环断言** | **确认**，但那条断言**必须改写**（无法回避）：改成**白名单**（§十一）。另有 `TestQAS3DEndpointsAreGetOnly` 只针对 `/ai-eval/merge/shadow` 与 `/ai-eval/root-cause/quality` 两个**具体路径**，T-48 的新路径不同 ⇒ 它自动保持绿 |
| ⑤ | 「`mechops:ai:eval` 键不存在」 | 确认：45 键里 `alerts`/`diagnosis`/`governance` 有，**没有任何 `ai` 相关键**（`keys.go:39-88` 逐行）。`KeyCount=45`、`PendingEndpointsMax=1`、`RouteKeys=44` | **确认**。并且**不需要新建**（Q2） |
| ⑥ | 「回退 ≤30s 靠什么保证 —— 有没有缓存要失效」 | **没有缓存**。`GetAnomalyModel` 只有 1 个调用点（`ai_eval_uc.go:1075 requireAnomalyModel`），实现是 `r.ctx(ctx).Where(...).First(&out)`，`Service` 不持有任何 model 快照（`dep.AIEval` 每次现读） | **确认**：无缓存可失效。≤30s 是**墙钟**，实际 = 一次 UPDATE + 一次 HTTP 往返（毫秒级）。证明方法见 §十 |
| ⑦ | 「`AIEvalRepo` 端口」 | 端口有 8 个方法，**没有任何 Update/Set**（`ports.go:4330-4386`）。`store/ai_eval.go:9` 的纪律是「**别顺手补一个 UpdateResult**」——那条纪律的主语是**结果表** | **必须加** `SetAnomalyModelStage`（写**模型表**的 stage/enabled，正是 `governance:write` 的语义），与结果表纪律不冲突。设计在 §四 显式标注「不动结果表」 |
| ⑧ | 「加表要同步 `mechopsTableCount` + 4 处字面量」 | `ai_eval_verify_test.go:72` 另有 `mechopsTableCount != 41` 的独立字面量断言 | **T-48 零新表 ⇒ `mechopsTableCount`（41）与那 4+1 处字面量一处都不动**（这是"不建表"冻结裁决的最大副作用红利） |
| ⑨ | 「T-46/T-47 的护栏：产品路径没有任何代码能写 `eval`」 | 确认。唯一读点在 `store/ai_eval.go:228 CountEvalCases`（`subject_type='eval'` 计数，按 `kind` JOIN 模型）与 `diagnosis_uc.go:707` 的 `ListAnomalyResults(SubjectType:'eval')` → `goldenCasesOf` | **改写护栏的措辞，不改写它的实现**：从「没有任何路径能写 eval」改为「**只有评测台的两个录入端点能写 eval**」（§五-④） |

另核实（非派单、但影响开工）：
- `AnomalyModel` 有 `stage / stage_entered_at / model_version / params_json / params_hash / enabled` 六列齐全，**T-48 不需要加列**（"灰度中心"与"证据卡指针"都进证据卡的 `payload_json`，不进列 — §2.5 论证）。
- `diagnosis_uc.go:690-711` 的金标集探测链路已就绪：`CountEvalCases(kind) → GoldenSet → goldenBlockedReason → evaluateTop5`。**T-48 落地后这段代码一行不改**，`verdict` 自动从 `unverified/no_golden_set` 变成 `pass/fail`（这是 T-47 交付说明里的原话承诺）。
- `AnomalyResultListLimit = 1000`（`ports.go:4443`）—— 大于 200/300，金标集一次读得完。⚠️ 但 **300 + 200 + 卡行** 合计可能逼近 1000：`ListAnomalyResults` 按 `(subject_type, subject_id, model_id)` 排序且带 `SubjectType` 过滤，评测台**必须按 subject_type 分别读**，不许一次全读（§八-7）。

---

## 一、总体方案

### 1.1 七个问题的裁决

| # | 问题 | 裁决 | 一句话理由 |
| --- | --- | --- | --- |
| **Q1** | 上线/回退的机制 | **复用常量与阶段闭集，不复用 `NextStage`**。判定写成同形的 `aiModelStageVerdict`（纯函数，在 `ai_eval_gate_uc.go`）。`governance_uc.go` **零改动** | `NextStage` 的门槛是 `float64` 误报率 + "没有标注数据就拦住"，而本线的读数是整数 bp、门槛是**证据卡 + 金标集规模**。硬套会把"有没有证据卡"伪装成一个误报率，那是最糟的一种"复用" |
| **Q2** | `ai:eval` 键 | **(c) 复用 `mechops:governance:write`**：A-only、已有路由、`RouteKeys` 是**去重集合** ⇒ 仍是 44、欠账仍是 1、`KeyCount` 仍是 45、126 条 p 行不变 | 用读键承载写的真正代价不是"不好看"，是 **V（只读角色，持 `alerts:list`）因此获得批准模型上线的能力** —— 那正好是 T-51 P0-3.1 花一个键去堵的同一类洞（"V 能取走 CSV"）。扩 46 键的代价我算过：`KeyCount` 45→46、A 45→46 行、`ExpectedPolicies()` 126→127、`TestKeySurfaceIsFortyFive`、`TestGrantsMatchFrozenCounts`、`iam/authz_mechops_test`、`tests/mechops/acceptance` 4 个文件 9 处字面量（T-49/T-50 已踩过）、T-51 手册 §3.2 表 —— **为一把已有且语义完全一致的钥匙移动 9 处断言，收益是负的** |
| **Q2-b** | D/S 要不要能操作评测台 | **不要，且不应该**。写动作全部 A-only（现状即如此，不动矩阵）。**读**仍然 A/D/S/V 都能（复用 `alerts:list`/`diagnosis:list`）⇒ 「评测得看得到、批得只有 A 能批」 | D 的写面是值班分诊、S 的写面是台账与实物账。让 S 能批准 AI 模型全量，等于让路段管理员决定全路段算法行为；与 T-51 把 `governance:write` 单列给 A 的分权同源。一致性先例：知识发布（`knowledge:write`）、规则 stage（`governance:write`）都是 A-only |
| **Q3** | 证据卡的形态 | **不建表、不加列**。证据卡 = **一行 `subject_type='eval_case'`** 的 `mechops_anomaly_results`；`subject_id` = **跑批号**；卡面（基线/评测结果/回退方式/owner/到期复核日，逐字来自产品设计 §7.2）在 `payload_json` | 冻结裁决（任务分解 §4.4）已经写好「证据卡存 `payload_json`」，且 `model/mechops/ai_eval.go:134` 已为它预留 `AnomalySubjectEvalCase = "eval_case"`。**建表要动 41→42 + 5 处字面量，收益 0** |
| **Q3-b** | "无证据卡不得上线"的落点与状态码 | **biz 层硬门禁**（不只是 handler）→ **409** `mechops.evidence_card_required` + `details.{block_reason,next_step}`。**不是 403** | 403 会走 `writeErr` 的 denied 分支并提示"去要权限"，而 A **有**权限 —— 那是"状态不满足"。先例：`dispatch_uc.go:15` 的跨中心 409、`stocktake` 的账面变动 409、`governance_uc.go:392` 的 `conflict("rule is at X and cannot move to Y")` |
| **Q3-c** | 金标集 vs 跑批结果 vs 证据卡 | **三层，各占一个 subject 位**：<br>`eval` 行 = **金标集条目**（资产，一次录入永不改），`score=NULL/verdict=unverified/verdict_reason=no_samples`；<br>`eval_case` 行 = **证据卡**（一张卡 = 一次跑批的读数快照 + 卡面 + 逐案例明细）；<br>卡的判定**不由结果表那一列承担**，由 `payload.card.verdict` 承担 | `uk_anomaly_result(model_id, subject_type, subject_id)` 是"一 slot 一行"的铁约束。资产写一次、卡可以多张，所以它们**必须**是两个 subject_type。这不是审美，是唯一键决定的 |
| **Q4** | 500/200/300 是什么 | 逐字出自产品设计 **§7.2**：「金标集 \| **500 条告警（真/假）、200 条根因案例、300 条知识问答**」。三份落点见 §2.1 | 不是拍的数，也不是我推的。R-09 的「500 条标注 / 未达 200 条按未验证」是同一件事的**目标/门槛**两面 |
| **Q4-b** | 谁录、怎么录 | **A 录**（`governance:write`）。`POST /ai-eval/golden-cases` 批量录 200 条根因案例；`POST /knowledge/entries/{code}/eval-cases` 单条录知识问答（挂知识条目，天然带 `entry_code` 校验）。**不做 CSV 导入端点**（见 §十二-R4） | 批量体在一次请求里（≤200 行/次），不需要文件上传那一整套（解析/编码/临时文件/回滚） |
| **Q5** | 指标可复现 | **卡指纹 + 幂等槽位**：`fingerprint = sha256(model_code \| model_version \| params_hash \| golden_digest \| readings \| card_face)`，`subject_id` 由指纹折叠而来 ⇒ 同一份金标 + 同一份参数 + 同一份卡面重跑，**撞唯一键 ⇒ 不写第二行 ⇒ 返回同一张卡**（`idempotent:true`） | "重跑得到同一组数"如果只是文档约定，它随时会漂；挂在唯一索引上之后，**算法不确定就会表现成"多出一张卡"**，而这件事是可见的（`GET evidence-cards` 的行数） |
| **Q6** | 回退成功率 100% / ≤30s | 分母 = **合法回退请求**（起点 ∈ {canary, active, shadow}）；分子 = **200 且 read-after-write 回读 `stage==shadow && enabled==false`**。`retired` 起点是 409（终态）**不计入分母**。≤30s = **墙钟**，实测 `took_ms`，无缓存无 TTL | "回退成功"不能只看 HTTP 200：必须回读出"真的回去了"。`retired` 起点不能算失败 —— 它本来就不在"已上线"集合里 |
| **Q7** | 与三条前序任务的衔接 | `mergeStageVerdict` **不动**（`Next` 恒空是 T-47 的 QA 断言 `qa_s3d_diag_independent_test.go:1342`）；护栏措辞改写、实现不改；灰度"≤2 中心"进卡的 `payload`（`canary_sites[]`，超 `CanaryMaxSites` 400），并**诚实登记它是空语义**（无在线消费方） | 三条前序的**判定**一行不改，是本次设计的第一约束；所有衔接都做成**加**而不是**改** |

### 1.2 分层落点（新增 / 修改）

| 层 | 新增 | 修改 | 一句话职责 |
| --- | --- | --- | --- |
| model | `model/mechops/ai_eval_gate.go` | — | 金标/证据卡的**闭集常量 + struct + 纯函数**（`GoldenFacet`、`EvidenceCardView`、`CardFace`、`GoldenScale`、指纹折叠）。零 IO、零派生比率（同 `ai_eval.go` 的分工） |
| biz | `biz/mechops/ai_eval_gate_uc.go` | `biz/mechops/ai_eval_uc.go`（**只加 2 个响应字段**）、`biz/mechops/ports.go`（`AIEvalRepo` +3、`LabelRepo` +1） | §3.1 金标集 / §3.2 跑批与证据卡 / §3.3 阶段闸门与回退。**不碰 DB** |
| data | `store/ai_eval_gate.go` | `store/label.go`（+`CountAlertLabels` 一句 `COUNT(*)`） | 金标幂等写 / 卡的幂等写 / 模型 stage 写（**唯一写 stage 的地方**） |
| server | `server/mechops/handler_ai_eval_gate.go` | `server/mechops/routes.go`（+6 条）、`server/mechops/handler_knowledge.go`（+1 条路由的 handler） | 解析/响应/审计。**`handler_ai_eval.go` 一字不动**（Q3 的 ③） |
| 共享 | — | `internal/pkg/auditctx/event.go` + `model/audit/log.go`（**3 个 action**） | 折叠规则同前四个切片：动词 + 资源，子品类进 `payload` |

**权限：0 个新键。**

| 键 | 覆盖面 | A | D | S | V | F |
| --- | --- | --- | --- | --- | --- | --- |
| `mechops:governance:write`（**既有**） | 全部 **4 条写路由**：录金标 / 出证据卡 / 阶段迁移（上线·回退·退场）/ 从知识条目录金标问答 | ✅ | ❌ | ❌ | ❌ | ❌ |
| `mechops:alerts:list`（既有） | `GET /ai-eval/golden-cases`、`GET /ai-eval/models` | ✅ | ✅ | ✅ | ✅ | ❌ |
| `mechops:diagnosis:list`（既有） | `GET /ai-eval/models/{code}/evidence-cards` | ✅ | ✅ | ✅ | ✅ | ❌ |

**为什么不给 V 任何写**：V 持 `alerts:list`。若用 `alerts:list` 承载写端点（Q2 的 (a)），V 就能 `POST /ai-eval/models/{code}/stage` 把一个 shadow 模型推到 active —— 而这把钥匙的全部意义是"批准上线"。T-51 P0-3.1 为"V 能导出 CSV"专门开了一个键；这里同样不能开洞。

**`Menu` 不加条目**：T-54 的三页是 Knowledge / Performance / Reports，**没有 AI 评测页**。加一条挂不上页面的菜单会让 `/permissions/me` 出现死入口（`permissions_uc.go:32` 的既有教训），且会打红 `TestQAS3DMenuUnchangedAndNoNewEntries`（它断言菜单 20 条且不含 `ai-eval`）。

---

## 二、数据设计（**不建表、不加列、不加键**）

### 2.1 三份金标集的落点

| facet | 规模（§7.2 原文） | 落点 | 现状 | T-48 做什么 |
| --- | --- | --- | --- | --- |
| `alert_labels` | **500 条告警（真/假）** | `mechops_alert_labels`（T-21 已有表） | 已有表、已有标注闭环接口 | **只读**：`LabelRepo.CountAlertLabels(from,to)` 数实测条数（新增 1 个端口方法）。**不新建写入路径** —— 这 500 条的产出方式是"值班员关单时答三问"，那条闭环 T-21 已交付 |
| `rootcause_cases` | **200 条根因案例** | `mechops_anomaly_results`，`subject_type='eval'`，`model_id` = rootcause 模型，`subject_id` = 案例序号 1..N | T-47 已有 `CountEvalCases(kind='rootcause')` + `goldenBlockedReason` + `min_golden_cases=200` | **新增第 1 条写 `eval` 的路径**：`POST /ai-eval/golden-cases` |
| `knowledge_qa` | **300 条知识问答** | `mechops_anomaly_results`，`subject_type='eval'`，**`model_id = 0`**，`subject_id` = 序号 1..M | 无落点（`kind` 闭集只有 `merge`/`rootcause`） | **新增第 2 条写 `eval` 的路径**：`POST /knowledge/entries/{code}/eval-cases` + `/ai-eval/golden-cases` 的批量分支 |

### 2.2 两条行的形状（`eval` 与 `eval_case`）

**A. 金标集条目（`subject_type='eval'`）**

```jsonc
// payload_json —— 顶层五个键是 T-47 的 goldenCasesOf 要读的（它 unmarshal 成
// evalCase{case_id, incident_id, resource_id, fault_code, scoring_version}），
// 多出来的键会被忽略 ⇒ 加字段不会破 T-47 的解析。
{
  "case_id": 41,                 // 案例业务号（= subject_id，人看的那一版）
  "incident_id": 900123,         // 锚在一条发生过的告警上（T-31 的裁定）
  "resource_id": 7702,           // 标准答案：根因所在资源
  "fault_code": "FAULT_POWER_OFF",
  "scoring_version": "rc-v1",    // 按版本分批，不同批不得混算
  "facet": "rootcause_cases",    // "rootcause_cases" | "knowledge_qa"
  "entry_code": "",              // knowledge_qa 才有：期望被引用的知识条目
  "expect_refusal": false,       // knowledge_qa 才有：这条应当被拒答
  "imported_at": "2026-12-15T10:00:00Z",
  "imported_by": "admin@example.test"
}
// score = NULL, verdict = "unverified", verdict_reason = "no_samples"
```

**为什么资产行的三态是 `unverified / no_samples`**：`buildResult` 的三条不变量是 panic 级程序不变式，其中 `verdict==unverified ⟺ score==NULL` **没有例外通道**。金标条目不是一次计算的结论，它没有可评样本 —— 在 8 个 reason token 里 `no_samples` 是唯一如实的那个。**读的人不该把它读成"评测不达标"**：评测结论在卡的 `payload.card.verdict` 里，不在这一行。

**B. 证据卡（`subject_type='eval_case'`）**

```jsonc
// subject_id = 200  (跑批号)
// score / verdict / verdict_reason = 由 buildResult 算出的**主指标**三态
//   rootcause → AnomalyScoreOf(rootcause, eval_case) = top5_hit_rate_bp / 800
//   merge     → AnomalyScoreOf(merge, eval_case)     = "" ⇒ unverified/unknown_metric
//               （⚠️ 见 §2.5 的显式声明：merge 的卡面判定在 payload.card.verdict）
{
  "card": {
    "baseline":  { "top5_hit_rate_bp": 640, "compression_bp": 480, "note": "上线前基线（规则/关键词检索）" },
    "eval_result": { "top5_hit_rate_bp": 835, "cases": 200, "hits": 167 },
    "rollback_recipe": "POST /v1/mechops/ai-eval/models/rootcause.quality.v1/stage {\"action\":\"rollback\",\"reason\":\"...\"}",
    "owner": "admin@example.test",
    "review_due_at": "2027-03-15T00:00:00Z"
  },
  "model_code": "rootcause.quality.v1",
  "model_version": 1,
  "params_hash": "3f2a…",           // "同一份参数"的机读凭证（T-46 既有列的值）
  "golden_digest": "9b1c…",         // sha256(排序后的金标条目三元组) —— "同一份金标"
  "fingerprint": "c07e…",           // 卡的身份（见 §3.2），唯一索引把它变成约束
  "run_no": 200,
  "case_readings": [                // 逐案例明细（≤200 条；卡是快照，不是明细表）
    { "case_id": 1, "incident_id": 900123, "expect_resource_id": 7702,
      "hit": true, "hit_rank": 2, "retrieval_mode": "template_only" }
  ],
  "golden": [                       // 三份金标在出卡那一刻的实测规模（§3.1 的同一段）
    { "facet": "alert_labels",    "actual": 512, "min": 200, "target": 500, "verdict": "pass" },
    { "facet": "rootcause_cases", "actual": 200, "min": 200, "target": 200, "verdict": "pass" },
    { "facet": "knowledge_qa",    "actual": 300, "min": 300, "target": 300, "verdict": "pass" }
  ],
  "canary_sites": ["G3", "G5"],     // 灰度中心（≤ CanaryMaxSites=2）—— 见 §2.5
  "signed_by": "admin@example.test",
  "self_signed": true,              // 出卡人 == 模型 owner 时留痕（T-44 R-2 先例）
  "truncated": false,
  "ran_at": "2026-12-15T10:20:00Z"
}
```

### 2.3 卡的"五字段"逐字来自产品设计 §7.2

| §7.2 原文 | 字段 | 门禁是否用它 |
| --- | --- | --- |
| **基线** | `card.baseline` | 否（披露用）。**不参与判定**：基线是"上线前是多少"，用它判"现在够不够好"会把标准交给历史 |
| **评测结果** | `card.eval_result` + `score/verdict` 列 + `golden[]` | **是**：`golden[].verdict` 必须全 `pass`；主指标 `verdict` 必须 `pass` |
| **回退方式** | `card.rollback_recipe` | 是（非空校验）。空配方 = 一张"出了事不知道怎么退"的卡，拒收 |
| **owner** | `card.owner` | 是（非空校验） |
| **到期复核日** | `card.review_due_at` | **是**：超过它 ⇒ `evidence_card_expired` ⇒ 拦住上线 |

### 2.4 为什么 `model_id = 0` 是"300 条知识问答"的落点（**代价显式登记**）

三条路我都算过：

| 方案 | 代价 | 结论 |
| --- | --- | --- |
| A. 加第三个 `kind='knowledge'` + 第三行 `anomalyModelSeeds` | 动 T-46 的 `allAnomalyKinds` 闭集 + `AnomalyScoreOf` 新口径 + **打红 `qa_s3d_ai_eval_store_test.go:425`（它断言插 2 行、`n != 2` 即失败，因为 `len(models)` 变成 3）** ⇒ 直接触碰"不要动 T-46/T-47"红线 | ❌ |
| B. 塞进 rootcause 的 `eval` 行 | **污染 200 条门槛**：`CountEvalCases(kind='rootcause')` 会把 300 条问答算成根因案例成 500 ⇒ 用凑数换达标。这是本次设计明确禁止的那类作弊 | ❌ |
| **C. `model_id = 0`（无模型归属的金标资产）** | 多一个哨兵语义；`CountEvalCases` 的 INNER JOIN 天然看不见它（**这正是我们要的**：问答金标不该被任何 `kind` 的分母算进去）；需 T-48 自己一个 `CountUnattributedEvalCases` | ✅ |

**C 的两个性质证明它安全**：
1. `CountEvalCases` 走 `JOIN mechops_anomaly_models m ON m.id = r.model_id`，`model_id=0` 不匹配任何行 ⇒ **T-47 的两条金标读数完全不受影响**（`TestQAS3DProductDBNeverHasGoldenSet` 也照旧是 0）。
2. 全库无外键（项目惯例 `store/ai_eval.go:27`），`model_id=0` 不会触发约束错误。
3. 它在 `GET /ai-eval/golden-cases` 里**显式列名** `facet: "knowledge_qa"`，不做任何"看起来像有模型归属"的伪装。

⚠️ 由此带来的一个读法必须写进响应：`GET /ai-eval/golden-cases` 的 `rootcause_cases.actual` **只数 `kind='rootcause'` 的行**，`knowledge_qa.actual` 只数 `model_id=0` 的行，两个数互不进入对方的分母。

### 2.5 显式声明的三处"不完美"（不假装）

| # | 不完美 | 为什么保留 | 影响面 |
| --- | --- | --- | --- |
| ① | `merge` 模型的卡，那一行 `verdict` 恒为 `unverified/unknown_metric` | `AnomalyScoreOf(merge, eval_case)` 在 T-46 的口径表里**刻意未登记**，而 `ai_eval_uc_test.go:665` 的表驱动断言"未登记的组合必须是 unknown"—— 我去补一行会打红 T-46 的测试。**卡面的判定在 `payload.card`，不在列上** | merge 模型的 `stage` 门禁看 `payload.card.golden[]` 与 `payload.card.readings`，**不读那一列**（§3.3 写死） |
| ② | `canary_sites` 是**空语义**：没有按中心的行为差异 | T-46/T-47 的两条线**只算度量、不生效**（"只算不写"是 T-46 的立场）⇒ 两条线上根本没有"某个中心的 AI 生效"这回事 | 只做 `≤ CanaryMaxSites` 的**形状校验**与披露。登记为已知缺口 R2 |
| ③ | `degraded` 今天恒为 `true` | 两条模型的 `stage` 现在都是 `shadow` ⇒ `degraded = !(stage=="active" && enabled)` 恒真。**这是事实，不是 bug**：今天的 AI 结论一条都没有生效 | `MergeModelView` 加 2 个字段，两条既有报表端点自动带出（"响应结构只增字段"） |

---

## 三、接口清单（**7 条：5 写 + 2 读**，统一前缀 `/v1/mechops`）

| # | 方法 | 路径 | 权限 | 请求 / 响应要点 |
| --- | --- | --- | --- | --- |
| 1 | GET | `/ai-eval/golden-cases` | `alerts:list` | `?facet=` → `{facets:[{facet,actual,min,target,verdict,verdict_reason,note}], total}`。**空库三份都 `unverified`（`no_golden_set`），绝不 `pass`** |
| 2 | POST | `/ai-eval/golden-cases` | `governance:write` | `{facet:"rootcause_cases", items:[{case_id?,incident_id,resource_id,fault_code,scoring_version}]}`（≤200 条/次）→ 201 `{written,skipped,duplicates,next_seq}`。**幂等**：同 `case_id` 重复 → `skipped` 不报错 |
| 3 | GET | `/ai-eval/models` | `alerts:list` | `{items:[{model_code,kind,stage,stage_entered_at,model_version,params_hash,enabled,degraded,degrade_reason,gate:{can_promote,can_rollback,block_reason,detail,evidence_card_id,next_stage}}], total}` |
| 4 | POST | `/ai-eval/models/{code}/evidence-cards` | `governance:write` | `{owner?,review_due_at,canary_sites?:[],rollback_recipe?,note?}` → 201/200 `{card_id,run_no,fingerprint,golden_digest,written,idempotent,golden[],readings:{...},verdict}`。<br>**同一指纹再调 → 200 + `idempotent:true`（不写第二行）** |
| 5 | GET | `/ai-eval/models/{code}/evidence-cards` | `diagnosis:list` | `?limit=&current_only=` → `{items:[卡摘要…], current:{…}, total}`。`current` = 与当前 `model_version + params_hash` 匹配的最新一张 |
| 6 | POST | `/ai-eval/models/{code}/stage` | `governance:write` | `{action:"promote\|rollback\|demote\|retire\|evaluate", reason}` → 200 `{from,to,enabled,degraded,took_ms,effective_at,readback:{stage,enabled},block_reason?}`；不满足门禁 → **409** `mechops.evidence_card_required` + `details` |
| 7 | POST | `/knowledge/entries/{code}/eval-cases` | `governance:write` | `{question,expect_refusal?}` → 201 `{case_id,entry_code,seq}`。**从知识条目跳评测**的入口（`handler_knowledge.go`），校验条目存在且 `status=published` |

**另外两条既有端点只加字段（不改契约）**：`MergeModelView` 加 `degraded: bool` + `degrade_reason: string` ⇒ `GET /ai-eval/merge/shadow` 与 `GET /ai-eval/root-cause/quality` 自动带出 §7.2 要求的「`degraded=true` 显式标注」。

**错误码落点**（`writeErr` 已按 `errs` 哨兵映射）：
| 场景 | 状态 | code / details |
| --- | --- | --- |
| 无证据卡 / 卡版本不匹配 / 卡过期 / 卡内有 unverified 段 / 金标集不完整 | **409** | `mechops.evidence_card_required` + `{block_reason, next_step}` |
| `retired` 起点做任何迁移 | **409** | `mechops.stage_terminal` |
| 不合法迁移（如 `shadow→active` 跳级） | **409** | `mechops.stage_transition_invalid` |
| `canary_sites` 超 `CanaryMaxSites` | **400** | `mechops.canary_sites_too_many` |
| `review_due_at` 缺失 / 已过期 / 回退配方为空 | **400** | `mechops.invalid_argument`（带 `details.field`） |
| 端口未装配（`dep.AIEval == nil`） | **501** | 沿用 `errs.ErrNotWiredYet`（与 T-46/T-47 的 501 同口径，**不返回空报表**） |
| `model_code` 不存在 | **404** | 沿用 `errs.ErrNotFound` |

---

## 四、数据结构与接口

### 4.1 类图

见 `docs/class-diagram-t48.mermaid`（同内容内联）：

```mermaid
classDiagram
    class AnomalyModel {
      +uint64 ID
      +string ModelCode
      +string Kind
      +string Stage
      +time.Time StageEnteredAt
      +int ModelVersion
      +string ParamsJSON
      +string ParamsHash
      +bool Enabled
      +MergeParams() MergeParams
      +QualityParams() QualityParams
    }

    class AnomalyResult {
      +uint64 ID
      +uint64 ModelID
      +int ModelVersion
      +string SubjectType
      +uint64 SubjectID
      +*int Score
      +string Verdict
      +string VerdictReason
      +string PayloadJSON
      +time.Time RanAt
    }

    class GoldenFacetSpec {
      <<value>>
      +string Facet
      +int Min
      +int Target
      +string SubjectType
    }

    class GoldenScale {
      +string Facet
      +int Actual
      +int Min
      +int Target
      +bool Present
      +string Verdict
      +string VerdictReason
      +string Note
    }

    class GoldenImportItem {
      +uint64 CaseID
      +uint64 IncidentID
      +uint64 ResourceID
      +string FaultCode
      +string ScoringVersion
      +string Facet
      +string EntryCode
      +bool ExpectRefusal
    }

    class CardFace {
      +string Owner
      +time.Time ReviewDueAt
      +string RollbackRecipe
      +string BaselineNote
      +string[] CanarySites
      +string Note
    }

    class EvidenceCardPayload {
      +string ModelCode
      +int ModelVersion
      +string ParamsHash
      +string GoldenDigest
      +string Fingerprint
      +int RunNo
      +CardFace Face
      +GoldenScale[] Golden
      +CaseReading[] CaseReadings
      +string SignedBy
      +bool SelfSigned
      +bool Truncated
      +string CardVerdict
      +string CardVerdictReason
    }

    class CaseReading {
      +uint64 CaseID
      +uint64 IncidentID
      +uint64 ExpectResourceID
      +bool Hit
      +int HitRank
      +string RetrievalMode
      +string Note
    }

    class ModelGate {
      +string ModelCode
      +string Stage
      +bool Enabled
      +bool Degraded
      +string DegradeReason
      +bool CanPromote
      +bool CanRollback
      +string NextStage
      +string BlockReason
      +string Detail
      +uint64 EvidenceCardID
      +time.Time CardReviewDueAt
    }

    class EvidenceCardView {
      +uint64 SubjectID
      +string ModelCode
      +int ModelVersion
      +string Fingerprint
      +string GoldenDigest
      +string Verdict
      +string VerdictReason
      +int ScoreBP
      +CardFace Face
      +GoldenScale[] Golden
      +int Cases
      +int Hits
      +bool Current
      +bool Expired
      +time.Time RanAt
    }

    class StageGateStats {
      +bool EvidenceCardPresent
      +bool EvidenceCardFresh
      +bool EvidenceCardUnexpired
      +bool EvidenceCardAllPass
      +bool GoldenComplete
      +int DaysWithData
      +int CanarySites
    }

    class AIEvalRepo {
      <<interface>>
      +GetAnomalyModel(ctx, code) *AnomalyModel
      +ListAnomalyModels(ctx, kind) []AnomalyModel
      +InsertAnomalyResults(ctx, rows) (int, error)
      +GetAnomalyResult(ctx, modelID, subjectType, subjectID) *AnomalyResult
      +ListAnomalyResults(ctx, q) ([]AnomalyResult, int64, error)
      +CountAnomalyResultDays(ctx, modelID, subjectType, from, to) AnomalyDaySpan
      +CountEvalCases(ctx, kind) (int, error)
      +ScanMergeInput(ctx, q) ([]MergeRow, int64, error)
      +SetAnomalyModelStage(ctx, code, stage, enabled, reason, now) (ModelStageWrite, error)
      +CountUnattributedEvalCases(ctx, subjectType) (int, error)
      +ListAnomalyResultsByModel(ctx, modelID, subjectType, limit) ([]AnomalyResult, error)
    }

    class LabelRepo {
      <<interface>>
      +ListLabelsForExport(ctx, q) ([]LabelExportRow, int64, error)
      +CountAlertLabels(ctx, from, to) (int, error)
    }

    class Service {
      +GoldenCases(ctx, sc, q) *GoldenScaleView
      +ImportGoldenCases(ctx, sc, in) *GoldenImportResult
      +AnomalyModels(ctx, sc) *AnomalyModelListView
      +IssueEvidenceCard(ctx, sc, code, in) *EvidenceCardIssueResult
      +EvidenceCards(ctx, sc, code, q) *EvidenceCardListView
      +MoveModelStage(ctx, sc, code, in) *ModelStageTransition
      +aiModelStageVerdict(model, stats, now) StageVerdict
      +modelDegraded(model) (bool, string)
      +evalCardFingerprint(p) string
    }

    Service --> AIEvalRepo : dep.AIEval
    Service --> LabelRepo : dep.Labels
    AIEvalRepo ..> AnomalyModel : 读写
    AIEvalRepo ..> AnomalyResult : 只 append
    Service ..> GoldenFacetSpec : 用闭集
    Service ..> GoldenScale : 产出
    Service ..> ModelGate : 产出
    Service ..> EvidenceCardView : 产出
    Service ..> StageGateStats : 入参
    EvidenceCardPayload ..> CardFace
    EvidenceCardPayload ..> GoldenScale
    EvidenceCardPayload ..> CaseReading
    EvidenceCardView ..> EvidenceCardPayload : 解析 payload_json
    ModelGate ..> EvidenceCardView : current + gate
    GoldenImportItem ..> AnomalyResult : 折成 eval 行
    EvidenceCardPayload ..> AnomalyResult : 折成 eval_case 行
```

### 4.2 新增闭集与常量（`model/mechops/ai_eval_gate.go`）

```go
// 三份金标集的口径（**唯一一处定义**，逐字来自产品设计 §7.2）
const (
    GoldenFacetAlertLabels    = "alert_labels"      // 500 条告警（真/假）
    GoldenFacetRootCauseCases = "rootcause_cases"   // 200 条根因案例
    GoldenFacetKnowledgeQA    = "knowledge_qa"      // 300 条知识问答

    // 目标规模（§7.2 原文）
    GoldenTargetAlertLabels    = 500
    GoldenTargetRootCauseCases = 200
    GoldenTargetKnowledgeQA    = 300

    // 证明门槛（"未达门槛按未验证交付"）：告警面沿用 T-46 的 aiEvalMinLabels=200；
    // 根因面沿用 DefaultQualityMinGoldenCases=200；问答面**就是 300**（§7.2 只给
    // 了一个数，没有第二个更低的门槛 —— 不替它编一个 200）
    GoldenMinAlertLabels    = 200
    GoldenMinRootCauseCases = 200
    GoldenMinKnowledgeQA    = 300
)

// 卡的配置上限
const (
    GoldenImportMaxBatch   = 200   // 单次批量录入上限（200 条/次 = 一次推完）
    EvidenceCardMaxSamples = 200   // 单张卡最多重算几条金标案例（成本闸）
    EvidenceCardDefaultDue = 90 * 24 * time.Hour // 到期复核日缺省 = 出卡 + 90 天
)

// 闸门 reason 闭集：前 5 个是 T-48 新增，其余复用 governance_uc.go 的既有 token
const (
    GateReasonNoEvidenceCard      = "no_evidence_card"
    GateReasonCardStale           = "evidence_card_stale"
    GateReasonCardExpired         = "evidence_card_expired"
    GateReasonCardUnverified      = "evidence_card_unverified"
    GateReasonGoldenIncomplete    = "golden_set_incomplete"
    // 复用：StageReasonWaitShadow / StageReasonShadowComplete / StageReasonWaitCanary /
    //       StageReasonCanaryComplete / StageReasonTerminal / StageReasonStay
    // 新增两条"到点可前进"的 token（与 StageReasonShadowComplete 同义但更准确）
    GateReasonReadyToCanary = "ready_to_canary"
    GateReasonReadyToActive = "ready_to_active"
    GateReasonRolledBack    = "rolled_back"
)
```

**为什么 `GoldenMinKnowledgeQA = 300` 而不是 200**：`§7.2` 只给了 300 这一个数。编一个更低的门槛等于把验收标准偷偷调松。若产品要 200，改这一个常量即可（有测试盯着它等于 300，改的时候会被迫读这段注释）。

### 4.3 `aiModelStageVerdict`（纯函数，**与 `NextStage` 同形**）

```go
// aiModelStageVerdict 是"这条 AI 模型能不能往前走"的唯一判定。
//
// 与 governance_uc.go 的 NextStage **同形不同源**：同样先看终态、再看当前阶段、
// 再按"时间闸 → 数据闸 → 质量闸"的顺序裁决；同样返回 StageVerdict。
//
// 与 NextStage 的**两处不同**（都是本线的事实，不是偏好）：
//   1. 质量闸是**证据卡**，不是 float64 误报率。本线所有读数都是整数 bp
//      （ai_eval_uc.go:24「float64 不参与任何判定」），把"有没有卡"伪装成一个
//      误报率会让门槛既能被"0%"骗过、又不查卡。
//   2. "没有数据"的形态是 `EvidenceCardPresent=false` 而不是
//      `FalsePositiveHasData=false`。语义相同：**宁可卡住，也不放没验证过的
//      东西出去**（governance_uc.go:26 的原话）。
//
// 判定顺序（写死，防止"先判质量再判时间"这种会漏掉等待原因的排法）：
//   retired                        → terminal_state（终态，任何量都挪不动）
//   shadow   : 时间闸 → 数据闸 → 证据卡闸 →（全过）ready_to_canary / Next=canary
//   canary   : 时间闸(28d) → 证据卡闸 →（全过）ready_to_active / Next=active
//   active   : stay
//   candidate: manual_promotion_required（时间不会替人做决定）
func aiModelStageVerdict(stage string, enteredAt time.Time, stats StageGateStats, now time.Time) StageVerdict
```

**判定表（每一行都是一条测试）**：

| 当前 stage | 条件 | Next | Reason |
| --- | --- | --- | --- |
| retired | 任意 | — | `terminal_state` |
| shadow | `now - enteredAt < ShadowMinDuration` | — | `shadow_window_not_elapsed` |
| shadow | `stats.DaysWithData < 1` | — | `no_samples`（安静不是证明） |
| shadow | `!stats.EvidenceCardPresent` | — | `no_evidence_card` |
| shadow | `!stats.EvidenceCardFresh` | — | `evidence_card_stale` |
| shadow | `!stats.EvidenceCardUnexpired` | — | `evidence_card_expired` |
| shadow | `!stats.GoldenComplete` | — | `golden_set_incomplete` |
| shadow | `!stats.EvidenceCardAllPass` | — | `evidence_card_unverified` |
| shadow | 全部通过 | `canary` | `ready_to_canary` |
| canary | `now - enteredAt < CanaryMinDuration` | — | `canary_window_not_elapsed` |
| canary | `stats.CanarySites > CanaryMaxSites` | — | `canary_sites_exceeded` |
| canary | 证据卡三闸任一不过 | — | 同上对应的 reason |
| canary | 全部通过 | `active` | `ready_to_active` |
| active | 任意 | — | `stay` |

**证据卡四闸的判据（写死，全在一个函数里）**：
| 闸 | 判据 |
| --- | --- |
| `EvidenceCardPresent` | 存在至少一张 `eval_case` 行（本模型、`payload.model_code == 本模型`） |
| `EvidenceCardFresh` | 其中最新一张的 `payload.model_version == model.ModelVersion` **且** `payload.params_hash == model.ParamsHash`（改参数就等于作废旧卡 —— 这就是"参数一变 model_version+1"的**另一头**） |
| `EvidenceCardUnexpired` | `now.Before(card.card.review_due_at)`（**严格小于**：到期日当天 00:00 之后即过期） |
| `EvidenceCardAllPass` + `GoldenComplete` | 卡的 `golden[].verdict` 全 `pass` **且** 卡的 `card_verdict == pass`（rootcause 看 `top5_hit_rate_bp >= 800`；**merge 看 `payload.card.eval_result` 里的压缩比 / P1 / 误合并三段都 pass** —— 不读那一列，见 §2.5-①） |

---

## 五、三个关键流程

### 5.1 录入金标集（200 条根因案例 / 300 条知识问答）

```mermaid
sequenceDiagram
    autonumber
    participant A as Admin(A) / curl
    participant H as handler_ai_eval_gate.go
    participant S as Service(ai_eval_gate_uc.go)
    participant L as LabelRepo
    participant R as AIEvalRepo(store/ai_eval_gate.go)

    A->>H: POST /ai-eval/golden-cases {facet:"rootcause_cases", items[200]}
    H->>H: decode + 条数 <= GoldenImportMaxBatch(200)
    H->>S: ImportGoldenCases(ctx, sc, in)
    S->>S: 校验每条：incident_id>0 / resource_id>0 / scoring_version 认得
    Note over S: scoring_version 不认识 → 400<br/>（不猜、不默认用最新，同 T-47 的口径）
    S->>R: ListAnomalyResults(model_id=rootcause, subject_type='eval', limit=1000)
    R-->>S: 已有 0..N 条金标（解析出已有 case_id 集合）
    S->>S: 去重：已在库里的 case_id 进 skipped（幂等）
    S->>S: subject_id = 已有最大 seq + 1 起顺排
    S->>R: InsertAnomalyResults(rows)  // ON CONFLICT DO NOTHING
    R-->>S: written / 0
    S->>L: CountAlertLabels(from,to)  // 只为回读 500 面
    S-->>H: {written, skipped, duplicates, next_seq}
    H->>H: auditSuccess(mechops_ai_eval_golden_import)
    H-->>A: 201

    Note over R: 金标行的 score=NULL / verdict=unverified / reason=no_samples<br/>T-47 的 goldenBlockedReason 立刻从 no_golden_set 变成 ""（可算）
```

**录完的**即时效果（这是"金标集 200"的可验证形态，不用重启 worker）：
`GET /ai-eval/root-cause/quality` 的 `golden_set.cases` 从 0 变 200、`golden_set.present` 从 false 变 true，`top5.verdict_reason` 从 `no_golden_set` 变 `ok / metric_below_target`（**T-47 的代码一行没改**）。

### 5.2 出证据卡（跑批 + 写 `eval_case` 行）

```mermaid
sequenceDiagram
    autonumber
    participant Adm as Admin(A)
    participant H as handler_ai_eval_gate.go
    participant S as Service(ai_eval_gate_uc.go)
    participant RC as Service.RootCauses(T-31, 复用)
    participant R as AIEvalRepo

    Adm->>H: POST /ai-eval/models/{code}/evidence-cards<br/>{owner?, review_due_at, canary_sites?, rollback_recipe?}
    H->>S: IssueEvidenceCard(ctx, sc, code, in)
    S->>R: GetAnomalyModel(code)   // 不存在 → 404（不是 500）
    S->>S: 校验卡面：owner 非空 / review_due_at 在未来 /<br/>len(canary_sites) <= CanaryMaxSites(2) / rollback_recipe 非空
    S->>R: CountEvalCases(kind) + CountUnattributedEvalCases('eval') + CountAlertLabels()
    R-->>S: 三份金标 actual ⇒ GoldenScale[] (pass / fail / unverified)
    S->>S: golden_digest = sha256(排序后的 (case_id,incident_id,resource_id,fault_code,scoring_version))
    S->>R: ListAnomalyResults(本模型, 'eval', limit=1000) → goldenCasesOf()
    loop 最多 EvidenceCardMaxSamples(200) 条金标案例
        S->>RC: RootCauses(ctx, Scope{IsSuperuser:true}, incident_id, 5, default)
        RC-->>S: *RootCauseView（候选 5 个，含 ResourceID）
        S->>S: hit = 候选里有没有 expect_resource_id；记 hit_rank / retrieval_mode
    end
    S->>S: cases > samples ⇒ truncated=true ⇒ 主指标强制 unverified（T-46 立场）
    S->>S: 主指标 bp = hits*1000/cases ⇒ verdictAtLeast(target=800)
    S->>S: fingerprint = sha256(model_code|model_version|params_hash|<br/>golden_digest|readings|card_face)
    S->>R: ListAnomalyResults(本模型, 'eval_case')  // 找同指纹的既有卡
    alt 已有同指纹
        R-->>S: 一张既有卡
        S-->>H: {card_id, idempotent:true, written:0, fingerprint}
        H-->>Adm: 200（不写第二行 —— "指标可复现"的机读化）
    else 没有
        S->>S: subject_id = 既有最大 run_no + 1
        S->>R: InsertAnomalyResults([eval_case 行])  // ON CONFLICT DO NOTHING
        R-->>S: written=1（或 0：并发撞号）
        S-->>H: {card_id, idempotent:false, written}
        H->>H: auditSuccess(mechops_ai_eval_evidence_card)
        H-->>Adm: 201
    end
```

### 5.3 上线门禁 + 一键回退（**≤30s 的那条链**）

```mermaid
sequenceDiagram
    autonumber
    participant Adm as Admin(A)
    participant H as handler_ai_eval_gate.go
    participant S as Service(ai_eval_gate_uc.go)
    participant R as AIEvalRepo
    participant DB as mechops_anomaly_models

    rect rgb(255,245,230)
    Note over Adm,DB: ① 上线（promote）：硬门禁在这里
    Adm->>H: POST /ai-eval/models/{code}/stage {action:"promote", reason}
    H->>S: MoveModelStage(ctx, sc, code, in)
    S->>R: GetAnomalyModel(code)
    R-->>S: model（stage=shadow, stage_entered_at, params_hash）
    S->>R: CountAnomalyResultDays(model.ID, 'merge_day'|'rootcause_quality_day')
    S->>R: ListAnomalyResults(本模型, 'eval_case', limit=20) → 解析 payload
    S->>S: 取 current 卡 ⇒ StageGateStats{Present,Fresh,Unexpired,AllPass,GoldenComplete}
    S->>S: v := aiModelStageVerdict(model.Stage, model.StageEnteredAt, stats, now)
    alt v.Next == ""
        S-->>H: EvidenceCardRequiredError{BlockReason: v.Reason, Detail: v.Detail}
        H->>H: auditFailure(mechops_ai_eval_stage)
        H-->>Adm: 409 mechops.evidence_card_required<br/>details{block_reason, next_step}
        Note over DB: stage **一个字都没改** —— 这是门禁，不是提示
    else v.Next != ""
        S->>R: SetAnomalyModelStage(code, v.Next, enabled=true, reason, now)
        R->>DB: UPDATE stage, stage_entered_at, updated_at WHERE model_code=?
        S->>R: GetAnomalyModel(code)   // read-after-write 回读
        R-->>S: 新 stage（回读值进响应，不信任内存里的变量）
        S-->>H: ModelStageTransition{from,to,enabled,degraded,took_ms,readback}
        H->>H: auditSuccess(mechops_ai_eval_stage, payload{stage_from,stage_to,reason})
        H-->>Adm: 200
    end
    end

    rect rgb(235,245,255)
    Note over Adm,DB: ② 一键回退（rollback）：不查证据卡（回退不需要许可）
    Adm->>H: POST /ai-eval/models/{code}/stage {action:"rollback", reason}
    H->>S: MoveModelStage(...)
    S->>R: GetAnomalyModel(code)   // 每次请求现读，**无缓存**
    S->>S: 起点允许集 {canary, active, shadow}；retired → 409 stage_terminal
    S->>R: SetAnomalyModelStage(code, "shadow", enabled=false, reason, now)
    R->>DB: ① 一条 UPDATE：stage='shadow', enabled=false, stage_entered_at=now
    S->>R: GetAnomalyModel(code)   // ② read-after-write 回读
    R-->>S: readback{stage:"shadow", enabled:false}
    S->>S: took_ms = now.Sub(start)  // 实测墙钟
    S-->>H: {from,to,enabled:false,degraded:true,took_ms,effective_at,readback}
    H->>H: auditSuccess(mechops_ai_eval_stage, payload{action:"rollback",reason})
    H-->>Adm: 200
    Note over Adm,DB: ③ 下一个请求立刻看到（无缓存无 TTL）：<br/>GET /ai-eval/merge/shadow → model.stage=shadow, enabled=false, degraded=true<br/>GET /ai-eval/models → gate.can_promote=false, block_reason=no_evidence_card(卡已作废)
    Note over DB: ④ worker 下一拍不写：MergeShadowOnce 开头 if !model.Enabled → Skipped=model_disabled<br/>（1h 一拍 —— 所以"≤30s"的证明面是 ①②③，不含 worker 停<br/>worker 只写 *_day 观测行，不产生任何对外生效的 AI 行为）
    end
```

---

## 六、文件清单

| 文件 | 动作 | 职责 |
| --- | --- | --- |
| `internal/manager/model/mechops/ai_eval_gate.go` | 新增 | 三份金标闭集 + 目标/门槛常量 + 闸门 reason 闭集 + `GoldenImportItem` / `CardFace` / `CaseReading` / `EvidenceCardPayload` / `GoldenScale` / `GoldenScaleView` / `ModelGate` / `EvidenceCardView` + `FingerprintOf()`（**纯函数，零 IO**） |
| `internal/manager/biz/mechops/ai_eval_gate_uc.go` | 新增 | §3.1 `GoldenCases` / `ImportGoldenCases`；§3.2 `IssueEvidenceCard` / `EvidenceCards` / `runGoldenBatch`；§3.3 `aiModelStageVerdict` / `AnomalyModels` / `MoveModelStage` / `modelDegraded`；`EvidenceCardRequiredError` 等 3 个错误类型 |
| `internal/manager/biz/mechops/ai_eval_uc.go` | 修改 | **只加 2 个字段**：`MergeModelView.Degraded` / `DegradeReason`；赋值写 `Degraded: modelDegraded(model)`（**不含任何被 T-47 源码断言禁用的串**，§零-③） |
| `internal/manager/biz/mechops/ports.go` | 修改 | `AIEvalRepo` +3（`SetAnomalyModelStage` / `CountUnattributedEvalCases` / `ListAnomalyResultsByModel`）；`LabelRepo` +1（`CountAlertLabels`）；四个查询/结果结构 |
| `internal/manager/data/mechops/store/ai_eval_gate.go` | 新增 | `SetAnomalyModelStage`（**唯一写 `stage`/`enabled` 的地方**，一条 `UPDATE`，回读返回）+ 金标/卡的幂等写（复用 `InsertAnomalyResults`）+ `CountUnattributedEvalCases` + `ListAnomalyResultsByModel` |
| `internal/manager/data/mechops/store/label.go` | 修改 | +`CountAlertLabels(ctx, from, to) (int, error)`（一句 `COUNT(*)`，不改任何既有方法） |
| `internal/manager/server/mechops/handler_ai_eval_gate.go` | 新增 | 6 条路由的 handler（解析 / 转发 / 审计 / 409 的 details）。**`handler_ai_eval.go` 一字不动** |
| `internal/manager/server/mechops/handler_knowledge.go` | 修改 | +`createKnowledgeEvalCase`（`POST /knowledge/entries/{code}/eval-cases`，复用 `knowledgeCode(r)`） |
| `internal/manager/server/mechops/routes.go` | 修改 | +6 条路由（**4 条写全部挂 `mechops:governance:write`**），并在注释里写明"写路由挂在既有治理键上、V/F 不持" |
| `internal/pkg/auditctx/event.go` | 修改 | +3 个 action：`mechops_ai_eval_golden_import` / `mechops_ai_eval_evidence_card` / `mechops_ai_eval_stage` |
| `internal/manager/model/audit/log.go` | 修改 | 3 个 action 的 re-export（同前四个切片） |
| `internal/manager/biz/mechops/ai_eval_gate_uc_test.go` | 新增 | 闸门表驱动（14 行判定表全覆盖）、指纹稳定性、金标三态、三个错误类型的 `Is()`/`ErrorDetail()` |
| `internal/manager/server/mechops/routes_ai_eval_gate_test.go` | 新增 | 7 条路由的权限面（A 200 / D·S·V 写 403 / V 读 200）、409 的 details、**"所有 `/ai-eval/*` 写路由的守卫键必须是 `governance:write`"** |
| `internal/manager/data/mechops/store/ai_eval_gate_verify_test.go` | 新增 | 幂等写 / 无 delete_marker / `eval` 行只由评测台两处端点写（§八-6）/ `model_id=0` 不被 `CountEvalCases` 看见 |
| `internal/manager/server/mechops/qa_s3d_ai_eval_routes_test.go` | **修改（必改）** | 把「不许出现 `/ai-eval/` 写方法」的循环断言**改写为白名单**（§十一）—— 这是唯一必须改的 T-47 测试文件 |

**表数 / 键数 / 菜单数一处都不变** ⇒ `mechopsTableCount`（41）与 `knowledge_verify_test.go` / `performance_verify_test.go` / `qa_knowledge_http_test.go` / `migrate.go` / `ai_eval_verify_test.go:72` 的 5 处字面量**全部不动**。

---

## 七、任务列表（5 条，合计 3.2 人日）

| Task | 名称 | 源文件 | 依赖 | 人日 | 优先级 |
| --- | --- | --- | --- | --- | --- |
| **T48-1** | 金标集资产：闭集 + 录入 + 三份规模的读数 | `model/mechops/ai_eval_gate.go`、`biz/mechops/ai_eval_gate_uc.go`（§3.1）、`biz/mechops/ports.go`、`store/ai_eval_gate.go`、`store/label.go`、`biz/mechops/ai_eval_gate_uc_test.go`（前半） | — | 0.6 | P0 |
| **T48-2** | 证据卡：跑批 + 卡面 + 指纹幂等 | `biz/mechops/ai_eval_gate_uc.go`（§3.2）、`model/mechops/ai_eval_gate.go`（卡结构）、`store/ai_eval_gate.go`（卡的幂等写）、`biz/mechops/ai_eval_gate_uc_test.go`（后半）、`store/ai_eval_gate_verify_test.go` | T48-1 | 0.7 | P0 |
| **T48-3** | 阶段闸门 + 一键回退 + `degraded` 显式标注 | `biz/mechops/ai_eval_gate_uc.go`（§3.3）、`store/ai_eval_gate.go`（`SetAnomalyModelStage`）、`biz/mechops/ai_eval_uc.go`（+2 字段）、`model/mechops/ai_eval_gate.go`（`ModelGate`） | T48-1, T48-2 | 0.7 | P0 |
| **T48-4** | HTTP 层 + 权限路由 + 审计 | `server/mechops/handler_ai_eval_gate.go`、`server/mechops/handler_knowledge.go`（+1 handler）、`server/mechops/routes.go`（+6 路由）、`auditctx/event.go`、`model/audit/log.go` | T48-2, T48-3 | 0.6 | P0 |
| **T48-5** | 验证 + 改写 T-47 的只读面断言 + 验收脚本 | `server/mechops/routes_ai_eval_gate_test.go`、`server/mechops/qa_s3d_ai_eval_routes_test.go`（**改写**）、`biz/mechops/ai_eval_gate_uc_test.go`（闸门表驱动）、`store/ai_eval_gate_verify_test.go`（结构断言） | T48-1..4 | 0.6 | P0 |

**依赖图**

```mermaid
graph LR
    T1["T48-1 金标集资产<br/>0.6"] --> T2["T48-2 证据卡<br/>0.7"]
    T1 --> T3["T48-3 阶段闸门+回退<br/>0.7"]
    T2 --> T3
    T2 --> T4["T48-4 HTTP+权限+审计<br/>0.6"]
    T3 --> T4
    T1 --> T5["T48-5 验证+断言改写<br/>0.6"]
    T3 --> T5
    T4 --> T5
```

**0.5 人日的降级位**（真排不下时按序砍，砍到哪条在交付说明里登记）：
1. 砍 `knowledge_qa` 的 300 条**规模读数**（`POST /knowledge/entries/{code}/eval-cases` 保留，`GET /ai-eval/golden-cases` 少一个 facet）—— 但**不砍门禁**：`GoldenComplete` 缺 facet 时按 `unverified/golden_set_incomplete` 处理（fail-closed，绝不放行）。
2. 砍卡的 `case_readings[]` 逐案例明细（读数照算，明细留空数组），`GET evidence-cards` 少一段。
3. **不可砍**：证据卡硬门禁、回退、指纹幂等、金标 200 的录入 —— 这四件是验收本身。

---

## 八、共享知识（写给实现的人）

1. **写路径全部新增，判定一行不改。** T-46/T-47 的 `MergeShadowOnce` / `RootCauseQualityOnce` / `mergeStageVerdict` / `evaluateTop5` / `evaluateMisMerge` / `RecomputeRootCauseView` **一个字都不动**。所有衔接做成"加"。
2. **T-48 的代码不许进 `ai_eval_uc.go` 与 `handler_ai_eval.go`**（除了 `MergeModelView` 的 2 个字段）。原因不是风格，是这两条源码字符串断言（§零-③）。往 `ai_eval_uc.go` 里写 `StageActive` 这三个字会打红 `TestQAS3DShadowStageIsTheOnlyStage`。
3. **`degraded` 只有一个定义**：`degraded = !(model.Stage == "active" && model.Enabled)`。所以它在 `ai_eval_gate_uc.go` 的 `modelDegraded(model)` 里算，三处（`MergeModelView` / `ModelGate` / 回退响应）都调它 —— 不许三处各写一遍。
4. **跨方言三禁照旧**：不在 SQL 里解析 JSON（`payload_json` 一律 Go 侧反序列化）、不用方言日期函数、不用 `CAST`。所有"卡面 / 金标 / 读数"的解析都在 Go。
5. **结果表仍是 append-only。** T-48 只**新增**两个写入口（`eval`、`eval_case`），**不加** `UpdateResult` / `DeleteResult`。`store/ai_eval.go:9` 的那句"别顺手补一个 UpdateResult"依然有效 —— 本次加的 `SetAnomalyModelStage` 写的是**模型表**，不是结果表。
6. **"只有评测台能写 eval"这条护栏要变成结构断言**：`store/ai_eval_gate_verify_test.go` 里（真库 + 有数据）：
   ```
   调 MergeShadowOnce + RootCauseQualityOnce → 断言 subject_type IN ('eval','eval_case') 共 0 行
   调 ImportGoldenCases(2 条)                → 断言 'eval' 行 = 2 行且只属于评测台
   调 IssueEvidenceCard                      → 断言 'eval_case' 行 = 1 行
   ```
   这是把 T-47 那句「产品路径不存在能写 eval 的函数」从**注释**变成**测试**。
7. **`ListAnomalyResults` 必须按 `subject_type` 分别读**（`AnomalyResultListLimit=1000`，300 金标 + 200 金标 + 若干卡行会挤在一个 limit 里，混读会让总数被截断而"看起来刚好 200 条"）。
8. **`subject_id` 的两套含义别混**：`eval` 行是**案例序号**（1..N，录入时顺排，不可改）；`eval_case` 行是**跑批号**（1..M，每次新卡 +1）。两者都在 `uk_anomaly_result(model_id, subject_type, subject_id)` 里，subject_type 不同所以不冲突。
9. **金标行的 `verdict_reason` 只能是 `no_samples`**（`verdict=unverified` ⟺ `score=NULL` 是 `buildResult` 的 panic 守卫，8 个 reason token 里只有它是"这一行没有可评样本"）。**不要为了"看起来像有结论"去改这一列。**
10. **审计在事务外**（`auditmw`），所以**失败也要记**：409 的门禁拒绝正是最需要那一行的一刻（"谁试图在没有证据卡的时候把模型推上线"）。复用 `auditFailure` / `auditSuccess`。
11. **审计 payload 必带 facts**：`stage_from` / `stage_to` / `reason` / `block_reason` / `card_id` / `fingerprint` / `self_signed`。半年后要能回答"这次上线是谁批的、凭哪张卡、卡里的数是什么"。
12. **错误带 details 的做法**：biz 里定义 `EvidenceCardRequiredError{BlockReason, Detail, NextStep}`，实现 `Is(errs.ErrConflict)` + `ErrorDetail() any`；`writeErr` 会自动取（`routes.go` 的 mapError 顺序 switch，新 code 必须排在它 wrap 的通用哨兵**之前**）。文案必须含"发生了什么 + 下一步能做什么"。
13. **时间一律 UTC 落 `stage_entered_at`**（同 `manualMove` 的 `now.UTC()`）；`review_due_at` 用 RFC3339 出入。
14. **`runGoldenBatch` 的成本闸**：单卡最多 `EvidenceCardMaxSamples=200` 次 `RootCauses`；超时/超限 ⇒ `truncated=true` ⇒ 主指标**强制 `unverified`**（T-46 的立场：截断后的比率只是下界，下界不能判达标）。

---

## 九、依赖包

**无新增第三方依赖**（Go 侧只用既有标准库 + 已有依赖）：

```
- go 1.x 标准库: crypto/sha256, encoding/hex, encoding/json, sort, strings, time
- github.com/go-chi/chi/v5@v5.x   : 路由（既有）
- gorm.io/gorm@v1.x + gorm.io/gorm/clause : 既有（ON CONFLICT DO NOTHING / UPDATE）
- 首次出现：无
```

`crypto/sha256` + `encoding/hex` 已在 `model/mechops/ai_eval.go` 用过（`hashParams`）—— **指纹折叠直接复用它的形状**（`sha256` 前 16 字节，hex 32 字符），不引入新算法、不引入新长度。

---

## 十、验收项 → 怎么证明

| 验收原文 | 证明方法（**可复制的命令**） | 通过判据 | 反例（必须一起跑） |
| --- | --- | --- | --- |
| **金标集 500/200/300** | `go test ./internal/manager/biz/mechops/ -run TestT48GoldenScaleThreeStates`<br>curl：`curl -s -H "Authorization: Bearer $T" $HOST/v1/mechops/ai-eval/golden-cases \| jq .facets` | 三个 facet 的 `target` 恰为 **500 / 200 / 300**（逐值断言，不是范围）；录满 500/200/300 条后三个 `verdict` 都是 `pass`；`actual` 分别是 `CountAlertLabels` / `CountEvalCases('rootcause')` / `CountUnattributedEvalCases` 的**实测值**（不是入参回显） | **空库**：三个 facet 全是 `verdict=unverified` + `reason=no_golden_set`（**一个 `pass` 都不许有**）；`actual=199` → `rootcause_cases` 是 `fail` + `metric_below_target`（不是 pass，也不是 unverified —— 门槛 200 是够/不够的分界） |
| **无证据卡不得上线** | `go test ./internal/manager/biz/mechops/ -run TestT48PromoteBlockedWithoutEvidenceCard`<br>curl：`curl -s -o /dev/null -w '%{http_code}' -X POST $HOST/v1/mechops/ai-eval/models/rootcause.quality.v1/stage -d '{"action":"promote","reason":"t"}'` | 409 + `details.code=mechops.evidence_card_required` + `details.block_reason ∈ {no_evidence_card, evidence_card_stale, evidence_card_expired, evidence_card_unverified, golden_set_incomplete}`；**409 后再 `GET /ai-eval/models`，`stage` 仍是 `shadow`**（门禁不是提示）；表驱动覆盖 §4.3 判定表的 **14 行**，每行断言 `Next` 与 `Reason` | 三种 409 必须都能造出来：① 无卡；② 卡在但改过 `params_json`（`params_hash` 变了 → `stale`）；③ 卡在但 `review_due_at` 已过（`expired`）。另：**非 A 角色**（D/S/V）调 promote → **403**（权限），且 403 与 409 **不混**（403 不带 `block_reason`） |
| **回退成功率 100% 且 ≤30s 生效** | `go test ./internal/manager/biz/mechops/ -run 'TestT48Rollback.*'`<br>curl 计时：`time curl -s -X POST …/stage -d '{"action":"rollback","reason":"质量回归"}'`，紧接着 `curl -s …/ai-eval/merge/shadow \| jq .model` | **成功率**：分母 = 起点 ∈ `{canary, active, shadow}` 的回退请求，分子 = 200 **且** 响应 `readback.stage=="shadow" && readback.enabled==false`；断言 `numerator == denominator` 并**把两个数打印出来**（`t.Logf("回退 %d/%d")`）<br>**≤30s**：断言响应 `took_ms < 30000`，且**同一个测试里立刻再发一次报表请求**，读到 `stage=shadow, enabled=false, degraded=true` —— 这是"下一次请求即生效"的机读形式（无缓存、无 TTL，已核 `GetAnomalyModel` 每请求直读 DB） | ① `retired` 起点 → **409 `stage_terminal`**，且**明确不计入分母**（测试里单独把它计入"拒绝"桶）；② `shadow` 起点回退 → **200 幂等**（`already_in_target:true`）计成功；③ 回退后 `GET /ai-eval/models` 的 `gate.can_promote=false` 且 `block_reason=no_evidence_card`（卡被新 `stage_entered_at` 作废 —— 回退之后**必须重新攒影子两周**，不许"退一下马上又上"） |
| **指标可复现** | `go test ./internal/manager/biz/mechops/ -run TestT48EvidenceCardIdempotentUnderSameFingerprint` | 同一份金标 + 同一 `params_hash` 连续调两次 `POST evidence-cards`：<br>① 两次的 `fingerprint` **逐字符相等**；② `golden_digest` 相等；③ 第二次 `idempotent=true` 且 `written=0`；④ `card_id` / `run_no` 相等（**没有第二张卡**）；⑤ 卡的 `readings` 两次逐字段相等 | ① **改一条金标案例的 `resource_id`** → `golden_digest` 变 → 新卡（`idempotent=false`）—— 说明指纹**真的在**看金标，不是只看参数；② **改 `params_json` 一个数** → `params_hash` + `model_version` 变 → 新卡，且旧卡的 `verdict` 不变（append-only，历史成绩不被改写）；③ 同一份金标但 `truncated=true`（样本截断）→ 主指标 `unverified`，**不许 pass** |

**另外两条必须一起跑的回归**（不属验收原文，但会打红就说明破了前序任务的判定）：
```
go test ./internal/manager/biz/mechops/ -run TestQAS3D       # T-46/T-47 的 QA 独立验证（除 1 处白名单改写）
go test ./internal/pkg/mechopsperm/... ./internal/iam/...     # 键面 45 / 126 条 p 行 / RouteKeys 44 / 欠账 1
go test ./tests/mechops/acceptance/...                        # 44/45 字面量
```

---

## 十一、兼容与回滚

### 11.1 唯一必须改写的 T-47 断言（**改写，不是删除**）

`internal/manager/server/mechops/qa_s3d_ai_eval_routes_test.go:245-252` 现在是：

```go
// 全 routes.go 里不许出现任何 /ai-eval/ 的写方法注册。
for _, ln := range strings.Split(string(rsrc), "\n") {
    if !strings.Contains(ln, "/ai-eval/") { continue }
    if strings.Contains(ln, "POST") || strings.Contains(ln, "PATCH") || strings.Contains(ln, "DELETE") {
        t.Errorf("routes.go 给 /ai-eval/ 注册了写方法：%s", ...)
    }
}
```

**改成白名单**（守住的东西没变，只是从"禁止"升级为"只允许这四条且必须过门禁"）：

```go
// T-48：写路由**只能**是这四条，且守卫键必须是 mechops:governance:write
// （A-only）。"只读面"这条断言不是被删掉了，它变成了"写面白名单"。
wantWrites := map[string]string{
    "POST /ai-eval/golden-cases":                        "mechops:governance:write",
    "POST /ai-eval/models/{code}/evidence-cards":         "mechops:governance:write",
    "POST /ai-eval/models/{code}/stage":                  "mechops:governance:write",
}
// 循环：/ai-eval/ 段里所有非 GET 的注册行必须命中上面三项（键也要逐字相等）；
// 命中不了 → t.Errorf("未知的 /ai-eval/ 写路由，先登记再挂")
// 另外：assert 没有任何 /ai-eval/ 路由用 mechops:alerts:list 之外的读键承载写方法
```

**同一文件里另外两条断言不用改，会自动保持绿**（这是本设计的结构性红利）：
- `B. 键面冻结`：`KeyCount=45 / RouteKeys=44 / 欠账=1` 一个都没动（复用 `governance:write`，它是 `RouteKeys` 去重集合里的既有成员）→ **零改动**。
- `C. 只读面`：`TestQAS3DHandlerHasNoWriteOrAuditAction`（读 `handler_ai_eval.go`）与 `TestQAS3DEndpointsAreGetOnly`（对 `/ai-eval/merge/shadow` 与 `/ai-eval/root-cause/quality` 两个**具体路径**发 POST）→ T-48 的 handler 在新文件、新路径不同 ⇒ **零改动**。

`TestQAS3DShadowStageIsTheOnlyStage`（读 `ai_eval_uc.go`）同样**零改动**：T-48 的写路径全在 `ai_eval_gate_uc.go`，往 `ai_eval_uc.go` 只加 `Degraded`/`DegradeReason` 两个字段与 `modelDegraded(model)` 一处调用（不含禁用串）。

### 11.2 兼容

| 面 | 兼容性 |
| --- | --- |
| 表 | **0 张新表、0 列新列** ⇒ 滚动发布安全，`AutoMigrate` 无事可做，`mechopsTableCount`(41) 与 5 处字面量不动 |
| 键 / 矩阵 | **0 个新键** ⇒ `KeyCount`(45)、`ExpectedPolicies()`(126 行)、`iam` 的 `TestSeededPoliciesMatchMatrix`、`tests/mechops/acceptance` 的 44/45 字面量**全部不动** |
| 响应 | 既有两条报表端点**只增字段**（`model.degraded` / `model.degrade_reason`）；新增 7 条端点不影响既有契约 |
| 数据 | `eval` / `eval_case` 两个 subject_type 在 T-46 就已进闭集，**没有一条既有查询会被它们影响**：`CountEvalCases` 按 kind JOIN（`model_id=0` 看不见）、`CountAnomalyResultDays` 按 `subject_type` 过滤（两个 `*_day` 不受影响）、`ListAnomalyResults` 的调用方都带 `SubjectType` |
| 产品库"永无金标集"那条 QA 测试 | `TestQAS3DProductDBNeverHasGoldenSet` 建的是**自己的新库**，录过金标的部署不受影响 ⇒ 保持绿 |
| 菜单 / 前端 | 0 改动（T-54 三页没有 AI 评测页；本任务验收给 curl + go test） |

### 11.3 回滚（T-48 自身出问题怎么退）

| 层 | 退法 | 影响 |
| --- | --- | --- |
| 代码 | `routes.go` 删 6 行 + 删 3 个 audit action 的 re-export ⇒ 7 条端点 404，其余一字不动 | 既有 45 键、41 表、两条报表端点**零影响** |
| 数据 | `eval` / `eval_case` 行**留在库里**（append-only，不删）。它们不影响任何既有读数，只会让 `golden_set.cases > 0` ⇒ `top5` 从 `unverified` 变成真读数。**这是可接受的**：金标集是资产不是配置 | 若必须回到"未验证"交付态：**不要删行**（删了就没有可复算的基线），改成不录即可 |
| 线上行为 | 任意模型随时 `POST stage {action:"rollback"}` —— 一条 UPDATE，下一请求即生效 | ≤30s，见 §十 |

---

## 十二、风险与待明确

| # | 风险 / 待明确 | 默认处置 | 归属 |
| --- | --- | --- | --- |
| **D-1** | **待业务决策**：`mechops:governance:write` 承载评测台写动作，是否接受"批准规则 stage"与"批准 AI 模型上线"共用一把钥匙 | 默认**接受**（语义同为"批准上线"、同发 A、同一条路由族治理）。若产品/安全要求分钥 ⇒ 扩第 46 键 `mechops:ai:eval`，代价清单见 §1.1-Q2（改 9 处字面量 + 126→127 行 + T-51 手册） | **业务 + 安全**（T-48 开工前确认一次即可，默认值已可开工） |
| **D-2** | **待业务决策**：500/200/300 里的 **300 条知识问答挂在 `model_id=0`**（无模型归属的金标资产），因为 `kind` 闭集只有 2 值且加第三个会打红 T-46 的 store 断言 | 默认执行方案 C（§2.4）。若要求"问答金标必须有模型归属" ⇒ 需要 T-46 追加第三行模型种子（动 `allAnomalyKinds` + 2 个测试文件），属独立小任务 | **业务** |
| **D-3** | **待业务决策**：`GoldenMinKnowledgeQA = 300`（§7.2 只给了 300 这一个数，我没有为它编一个更低的门槛）；告警面门槛沿用 T-46 的 200 | 默认 300/200。若产品希望"300 是目标、200 是门槛"，改一个常量（注释里已写清代价） | **产品** |
| R-1 | `merge` 模型的卡那一列恒为 `unverified/unknown_metric`（§2.5-①） | **接受并显式登记**。卡的判定读 `payload.card`，门禁不读那一列。补一行 `(merge, eval_case)` 口径会打红 `ai_eval_uc_test.go:665` 的表驱动断言 ⇒ 不做 | 已登记 |
| R-2 | `canary_sites` 是**空语义**（两条 AI 线只算度量、不生效，没有按中心的行为差异） | 只做 `≤CanaryMaxSites(2)` 的形状校验与披露。**不假装**"按中心灰度生效"。真正的按中心生效要有在线消费方，属独立任务 | 已登记（§2.5-②） |
| R-3 | 回退的"生效"面只有 元数据 + 读路径；**worker 的 1h 拍不构成"未生效"** | worker 只写 `*_day` 观测行，不产生任何对外生效的 AI 行为，所以"≤30s"的证明面不含 worker 停。**不能**把"≤30s"读成"worker ≤30s 停拍" | 已登记（§五-2 注） |
| R-4 | 不做 CSV 导入端点：500/200/300 只能逐条 / 批量 JSON 录 | 批量接口 200 条/次，200 条根因案例 = 1 次请求；300 条问答走知识条目单个端点（每条一次）。**没有"从 CSV 灌 300 条"的入口**。若运营要求 CSV ⇒ 增量，不影响 P0 | 已登记 |
| R-5 | `runGoldenBatch` 要跑最多 200 次 `RootCauses`，单请求可能到分钟级 | 单卡硬上限 `EvidenceCardMaxSamples=200`；超时/截断 ⇒ `truncated=true` ⇒ **主指标强制 unverified**（T-46 立场）。卡可以分次出，但"同一份金标出多张卡"会被指纹幂等挡住 ⇒ 需要先调 `params`（`model_version+1`） | 已登记 |
| R-6 | `mechops_anomaly_results` 的行数从"每模型每天 1 行"变成"+ 500/200/300 金标行 + 若干卡行" | 量级仍可忽略（千行级）。T-46 §5-② 已登记"`eval_case` 行变多再评估保留期"，本期**仍然不加保留期** | 沿用登记 |
| R-7 | 卡是"快照"，`case_readings[]` 会随金标增长而变长 | 单卡最多 200 条明细 ≈ 20KB，可接受。**明细不进任何比率的分母**（比率在出卡那一刻算完并冻结） | 已登记 |
| R-8 | 证据卡门禁只查"参数版本匹配"，不查"金标有没有变过" | 若金标集在出卡**之后**被改（新录 / 改标准答案），旧卡的 `golden_digest` 会与新 `golden_digest` 不同 ⇒ `GET /ai-eval/models` 的 `gate` 段带 `card_golden_stale: true`（**警告，不拦**）。拦会让"录一条新金标"变成"把已上线的模型打回未验证"，代价过大 | 显式设计：**警告不拦**（`block_reason` 不带它） |
| 待明确（非阻塞） | `merge` 的卡读数取自"最近 24h/7d 窗口"还是"金标窗口" | 默认取 **model 的既有报表通路**：`mergeShadow(最近 24h)` → `compression / p1 / mis_merge` 三段；`alert_labels` 的 500 条用 `CountAlertLabels(全量)` 单独给规模。两套窗口的差异在卡的 `note` 里写明 | 由实现按此落地，不必等确认 |

---

## 附：开工前 3 分钟自检（给工程师）

```bash
# 1) 键面 / 表数 / 路由键 —— 三个数必须一个都没变
go test ./internal/pkg/mechopsperm/... -run 'TestKeySurfaceIsFortyFive|TestGrantsMatchFrozenCounts'
go test ./internal/manager/data/mechops/store/ -run TestAnomalyTablesRegistered

# 2) 会被你打红的两条（改前先看它们盯的是什么）
go test ./internal/manager/server/mechops/ -run TestQAS3DHandlerHasNoWriteOrAuditAction   # 只要 handler 放新文件就绿
go test ./internal/manager/biz/mechops/ -run TestQAS3DShadowStageIsTheOnlyStage            # 只要代码放新文件就绿
go test ./internal/manager/server/mechops/ -run TestQAS3DEndpointsAreGetOnly               # 只要不改那两条路径就绿
go test ./internal/manager/server/mechops/ -run TestQAS3D 2>&1 | tail -30                   # 唯一要改写的是白名单那一条

# 3) 复用键只发 A（这是 Q2 裁决的地基）
grep -n "mechops:governance:write" internal/pkg/mechopsperm/roles.go  # 只应命中注释（S 的"Deliberately absent"行）
```
