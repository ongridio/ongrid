# 机电运维 AI 评测金标集工具链（第 6 批）

服务 **FR-605（AI 评测台）/ FR-602（RAG）/ FR-603（告警归并）/ FR-604（根因排序）** 的数据积累：
把"金标集"从手工 curl 变成**可校验、可分批、幂等、可复现**的三步流程。

规范出处：`deliverables/PRD-001-机电运维-AI评测金标集标注规范-v1.0.md`
判定口径出处：`internal/manager/biz/mechops/ai_eval_gate_uc.go`、`internal/manager/model/mechops/ai_eval_gate.go`、
`internal/manager/biz/mechops/ai_eval_uc.go`

> **一句话原则（规范 §1）**：金标是「事实的登记」，不是「让指标好看的素材」。
> 未达门槛按 `unverified` / `fail` 交付，工具与报告都不伪造通过、不补数、不改口径。

---

## 0 目录

```
scripts/mechops/ai_eval/
├── README.md                              ← 本文件
├── golden_template_rootcause_cases.csv    ← 根因案例模板（3 行，**全是示例占位**）
├── golden_template_knowledge_qa.csv       ← 知识问答模板（3 行，**全是示例占位**）
├── make_seed_candidates.py                ← ① 从 47 现有真实数据导出「候选」（只读，不导入）
├── import_golden.py                       ← ② 校验 + 分批 + 幂等导入（支持 --dry-run）
├── eval_report.py                         ← ③ 拉三份读数 → markdown + JSON 报告
├── test_ai_eval_tools.py                  ← 自测（stdlib unittest，32 条，不联网）
└── seed/                                  ← 第 6 批实跑产物（候选 CSV + manifest + 导入回执）
    ├── golden_rootcause_cases_seed.csv
    ├── golden_knowledge_qa_candidates.csv
    ├── seed_manifest.json
    ├── import_receipt_rootcause_S0.json         ← 本次导入回执（written=8）
    └── import_receipt_rootcause_S0_replay.json  ← 同批重放回执（written=0 / skipped=8 / duplicates=8）
```

只依赖 **Python 3 标准库**（`urllib` / `csv` / `json` / `ssl`），不需要 `pip install`。

---

## 1 三步流程（含示例命令）

### ① 生成候选（只读，不写库）

```bash
python3 scripts/mechops/ai_eval/make_seed_candidates.py \
    --base-url https://10.7.30.47 \
    --email admin@ongrid.local --password '***' \
    --out scripts/mechops/ai_eval/seed --batch ACC-B6-S0
```

- 根因候选来源：`GET /alerts`（设备级 incident）→ `dedupe_key` / `labels_json.resource_id` →
  `GET /resources/{id}` 校验资源存在；
- 知识问答候选来源：`GET /knowledge/entries`（只取 `status=published`）；
- 每条都写 `status=proposed`、`note=待人工复核`；**脚本不导入、不代表金标**。

### ② 导入（先 dry-run，再正式导入）

```bash
# 只演练：校验 + 分批计划，一个写请求都不发
python3 scripts/mechops/ai_eval/import_golden.py \
    --file scripts/mechops/ai_eval/seed/golden_rootcause_cases_seed.csv \
    --facet rootcause_cases --base-url https://10.7.30.47 \
    --email admin@ongrid.local --password '***' \
    --only-confidence rule_confirmable --dry-run

# 正式导入（回执落盘归档：规范 §7 第 20 条）
python3 scripts/mechops/ai_eval/import_golden.py \
    --file ... --facet rootcause_cases ... \
    --only-confidence rule_confirmable \
    --out scripts/mechops/ai_eval/seed/import_receipt_rootcause_S0.json
```

### ③ 出评测报告

```bash
python3 scripts/mechops/ai_eval/eval_report.py \
    --base-url https://10.7.30.47 \
    --email admin@ongrid.local --password '***' \
    --days 1 --out deliverables/acc --name B6-ai-eval-report
```

窗口：默认最近 24h（`--days` / `--from` / `--to` 可改）。**超过 168h 会自动按 ≤168h 分段**
（接口硬上限，超了 400），逐段列出、不做加权合并 —— 合并后的数字接口没给，自行加权等于造数。

### 自测

```bash
python3 -m unittest discover -s scripts/mechops/ai_eval -p 'test_*.py' -v
```

---

## 2 校验规则（与 `validateGoldenItem` 逐条对齐）

| 检查 | 规则 | 服务端位置 |
|---|---|---|
| `facet` 闭集 | `alert_labels` / `rootcause_cases` / `knowledge_qa`；**`alert_labels` 拒绝录入** | `GoldenFacetSpecs`（`Importable:false`） |
| item 级 facet | 填了就必须与顶层一致 | `ImportGoldenCases` |
| `incident_id` | 走批量的条目必须非零 | `validateGoldenItem` |
| `resource_id` | 走批量的条目必须非零（标准答案 = 根因所在资源） | 同上 |
| `scoring_version` | 根因**只认 `rc-v1`**；问答空或 `qa-v1`（空会归一成 `qa-v1`）；其它值 → 400 | `RootCauseScoringVersion` / `KnowledgeQAScoringVersion` |
| `entry_code` | `knowledge_qa` 且 `expect_refusal=false` 时必填 | `validateGoldenItem` |
| `question` | `knowledge_qa` 必填 | 同上 |
| `case_id` | 同一文件内必须唯一（冲突 → 报错，**不替你丢条目**） | 规范 §7 第 19 条 |
| 批次大小 | 1..200 条/次，超了自动切批 | `GoldenImportMaxBatch=200` |

**`--only-confidence`**：按候选台账的 `confidence` 列筛（种子阶段用）。被筛掉的行**仍留在候选文件里**，
回执里写 `filtered=N` —— 筛选是"这一批只导高置信度的"，不是"把它们从台账上抹掉"。

**引用预检**（默认开，`--no-check-refs` 关）：逐条 `GET /alerts/{id}` + `GET /resources/{id}`，
查不到只 **warn** 不拦（服务端只校验非零、不校验存在性 —— 规范 §7 第 10 条登记的缺口）。
拦下来会把一次接口抖动变成"这批金标进不去"。

---

## 3 `knowledge_qa` 的分路（规范 §3.5 / 检查清单第 6 条）

批量端点 `POST /ai-eval/golden-cases` 对 **两个 facet 同一套必填检查**：
`incident_id` / `resource_id` 都得非零。纯知识问答（无告警锚点）因此**进不了批量**。工具按此分路：

| 样本形状 | 走哪个端点 | 说明 |
|---|---|---|
| `incident_id>0` 且 `resource_id>0` | 批量 `POST /ai-eval/golden-cases` | 有告警锚点的问答（"这次告警的处置该引哪条知识"） |
| 两个都 0，且有 `entry_code` | 单条 `POST /knowledge/entries/{code}/eval-cases` | 服务端校验条目 `status=published`；同条目+同问题幂等（200 `idempotent:true`） |
| 锚点只写了一半 / 拒答样本没有 `entry_code` | **不路由、不导入** | 两个端点都进不去；回执里记 `unroutable` 并打印，绝不偷偷塞进批量端点让它 400 |

---

## 4 幂等与重放

- 服务端按 `case_id` 去重：重复 → `skipped` / `duplicates++`，**不报错**（重放是运维日常动作）。
- ⚠️ **`case_id=0` 不幂等**：0 表示"由服务端顺排"，重跑一次就多出同样数量的重复金标（换了号，
  去重根本不生效）。所以：
  - **人工台账**建议自己分号（§4.6.3）；`case_id` 是 uint64，字母串进不去，业务号留在台账里；
  - **本批种子**用 `case_id = incident_id`（一条告警一条金标）：既稳定又天然一一对应，
  重放 100% 幂等（第 6 批实跑已验证：首次 `written=8`，重放 `written=0 / skipped=8 / duplicates=8`）。
- 幂等代价：**同一个 `incident_id` 只能有一条金标**（`case_id` 撞）。若将来要给同一条告警登记第二个
  标准答案，必须换 `case_id` —— 但那应当先走"作废 + 新版本"（规范 §5.6），不是加一条。

---

## 5 第 6 批（S0 种子）实跑记录（2026-12-15，47）

| 步 | 命令 | 结果 |
|---|---|---|
| 候选 | `make_seed_candidates.py --batch ACC-B6-S0` | 扫 115 条告警（page_size=200 一页取完）→ **11 条根因候选**（另 102 条按原因排除，见 `seed_manifest.json`）；2 条知识条目 → **1 条候选**（另 1 条 draft） |
| 演练 | `import_golden.py ... --only-confidence rule_confirmable --dry-run` | 8 条通过校验（3 条 `needs_review` 被筛掉），1 批、0 写请求 |
| 导入 | 同上去掉 `--dry-run` | `written=8 skipped=0 duplicates=0` |
| 重放 | 再跑一次 | `written=0 skipped=8 duplicates=8` → 幂等成立 |
| 读数 | `GET /ai-eval/golden-cases` | `rootcause_cases: actual=8 / min=200 → fail / metric_below_target` |
| 报告 | `eval_report.py --days 1` | `deliverables/acc/B6-ai-eval-report.md` + `.json` |

**候选 ≠ 金标**：`seed/golden_rootcause_cases_seed.csv` 里的 11 行全部 `status=proposed`。本批只导入了
`confidence=rule_confirmable`（规则条件直接观测该资源自身可用性 + `dedupe_key` 资源后缀与
`resource_id` 一致）的 8 条；另外 3 条 `needs_review`（`dedupe_key` 后缀与 `resource_id` 不一致）
留在候选文件里等人工复核。**正式金标仍需按规范 §4.3/§4.4 走双人 100% 复核**。

### 根因候选的筛选口径（可复核）

1. 设备级告警：`scope_type ∈ {resource, global}` 且 `parent_id` 为空
   （排除症状行 `scope_type=fa` 与证据行 `parent_id!=null`）；
2. `rule ∈ 白名单`：`mechops_camera_offline` / `mechops_tunnel_plc_offline` /
   `mechops_vms_comm_lost` / `mechops_network_unreachable` / `mechops_business_app_down`
   —— 规则条件**直接观测该资源自身可用性**，没有推断成分；
3. `labels_json.resource_id > 0`；
4. `GET /resources/{id}` 存在；
5. `dedupe_key` 资源后缀与 `resource_id` 一致（一致 → `confidence=rule_confirmable`；
   不一致 → 仍进候选但降级为 `needs_review`，`note` 里点名）。

**被排除的规则**（平台自产、不是设备故障，放进根因金标会教模型"答监控指标"）：
`mechops_collect_*`（采集健康 / 池饱和 / 降级）、`mechops_clock_skew`、`mechops_spare_discontinued`、
`mechops_symptom`；以及不在白名单里的其它规则（如 `mechops_tunnel_fire_alarm` —— 火警是事件，
"根因设备"需要人工判断，不机械入金标）。

---

## 6 注意事项

1. **`scoring_version` 不能拿来自定义批次**：根因只认 `rc-v1`（代码常量，改它 = 改验收口径，需产品+算法+QA
   书面同意）。想让种子批次与正式批次分开统计，只能靠**离线台账的 `batch` 列 + 回执 JSON**，
   落库后它们同属 `rc-v1` 一批（根因跑批按 `scoring_version` 取案例，不认 `batch`）。
2. **`case_id` 与 `incident_id` 的取舍**见 §4。种子用 `case_id=incident_id`；人工台账建议自己分号。
3. **TLS**：47 是自签证书，默认不校验证书（`--verify-tls` 可开）。生产环境请开。
4. **权限**：写端点 `POST /ai-eval/golden-cases`、`POST /knowledge/entries/{code}/eval-cases` 需
   `mechops:governance:write`（**仅 A 角色**）；读端点 `GET /ai-eval/golden-cases` 需 `mechops:alerts:list`。
   只读账号导入会 403 —— 这不是 bug。
5. **令牌有效期** 900s：脚本每次运行自己登录取新令牌，不用手工贴 token（也可 `--token` 传入）。
6. **`eval_report.py` 不做二次加工**：`null` 就是 `null`（不可计算），`unverified` 就是 `unverified`，
   `degraded=true` 必须出现在报告里（两条模型今天都是 `shadow`）。这是规范 §4.7 的硬要求。
7. **`root-cause/quality` 可能很慢**（47 上单次 1.4s–54s，取决于样本数与拓扑 BFS），超时默认 120s。
8. 报告落在 `deliverables/acc/`，**不进 git**（交付物目录不入库）；工具、模板、种子候选与回执入 git。
9. 别把模板文件里的示例行当真实数据导入 —— 模板里是明显的占位 id（`11111` / `KB-EXAMPLE-*`），
   且 `facet` 写在行里、文件级不声明，`--facet` 忘了给会直接报错（不会静默导入）。

---

## 7 已知缺口（诚实登记）

| # | 缺口 | 现状 | 影响 |
|---|---|---|---|
| 1 | `scoring_version` 不支持自定义批次 | 代码只认 `rc-v1` / `qa-v1` | 种子与正式批落库后同属一批，只能靠离线台账区分 |
| 2 | 批量端点对 `knowledge_qa` 也要求 `incident_id`/`resource_id` 非零 | 规范 §3.5 已登记 | 纯问答/拒答样本只能走单条入口；无 `entry_code` 的拒答样本**目前无入口** |
| 3 | 服务端不校验 `incident_id` / `resource_id` 存在性 | 规范 §7 第 10 条 | 工具侧 `--check-refs` 只 warn；脏 id 仍可能入库 |
| 4 | `rootcause_cases` 抽样窗口与金标可能不重叠 | `top5.cases=0` 而不是 0% | 金标要覆盖抽样窗口里的告警，命中率才有意义（报告里已如实标注） |
| 5 | 金标规模远低于门槛（8 / 200） | 数据积累问题，非工程缺陷 | FR-602/603/604/605 仍为「部分通过」，见《产品裁定 v1.0》R-08 |
