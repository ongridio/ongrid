#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""把 47 现有告警导出为**运营标注台账**（只读，绝不导入金标）。

与 `make_seed_candidates.py` 的关系（别把两者混了）：

| | `make_seed_candidates.py` | `export_annotation_workbook.py`（本文件） |
|---|---|---|
| 目的 | 出「金标**候选**」（只为可机械确认的样本） | 出「**标注台账**」：**全部**告警都列出 |
| 行数 | 只留候选（多数告警被丢进 manifest 计数） | 一条告警一行，**被排除的也列出来并写清排除原因** |
| 产物 | `seed/golden_rootcause_cases_seed.csv` | `alert_annotation_workbook.csv` + `_summary.json` |
| 给谁用 | 工程（下一跳是 `import_golden.py`） | **运营/值班标注人**（人工填标注列 → 复核 → 再回工程转换） |

规范出处：`deliverables/PRD-001-机电运维-AI评测金标集标注规范-v1.0.md`
§4.1（样本来源）、§4.3（标注步骤）、§4.4（双人复核）、§5.5/§7 第 5、20 条（台账可追溯 + 归档）。

## 只读保证（红线）

- 业务数据**零写入**：只调 `GET /api/v1/mechops/alerts`（分页取全）与
  `GET /api/v1/mechops/resources/{id}`（补资源名/编码/类型/站点/路段）；
- **唯一的 POST 是 `/api/v1/auth/login`**（换取 900s 令牌）。不碰
  `/ai-eval/golden-cases` —— 本脚本**没有**任何写金标的代码路径；
- 可重复执行：同一份数据重跑，内容一致（排序稳定：先等级 P1→P3，再置信度，再时间倒序）。

## 置信度口径（逐字复用 `make_seed_candidates.classify_incident`）

- `rule_confirmable`：候选 + 规则条件直接观测该资源自身可用性 + `dedupe_key` 资源后缀
  与 `resource_id` 一致（机器可确认）；
- `needs_review`：候选但 `dedupe_key` 资源后缀与 `resource_id` 不一致（`evidence_hint`
  末尾带 ⚠ 点名，必须人工复核）；
- `excluded`：不进根因金标（平台自产规则 / 症状行 / 证据行 / 不在白名单 / 非设备级 /
  `labels_json.resource_id` 缺失 / 候选但资源查不到）——**原因写在 `exclude_reason`**。
  被排除的行**留在台账里**（只是不能当根因金标），这是本脚本与 `make_seed_candidates.py`
  最重要的区别：前者是「筛剩的计数」，这里是「一条不落地列出来，并说明为什么」。

## 人工列（脚本只预填 `label_status=待标注`，其余**全部留空**）

`annotator` / `label_resource_id` / `label_fault_code` / `evidence_ref` / `label_status` /
`reviewer` / `review_result` / `review_note` / `imported_case_id`

⚠️ 脚本**不替人填答案**（规范 §7 第 19 条：不得自动修正标注人的 `resource_id`）：
`candidate_*` 两列只是「机器建议」，运营要独立判断；分歧时以人工列 `label_*` 为准。

## 两种运行模式

1. **导出**（默认，在线只读）：

        python3 export_annotation_workbook.py --base-url https://10.7.30.47 \\
            --email admin@ongrid.local --password '***' \\
            --out deliverables/acc/ops/alert_annotation_workbook.csv \\
            --summary deliverables/acc/ops/alert_annotation_workbook_summary.json

2. **转换**（离线；运营填完标 + 复核通过后，转成 `import_golden.py` 吃得下的 CSV）：

        python3 export_annotation_workbook.py \\
            --convert-workbook deliverables/acc/ops/alert_annotation_workbook.csv \\
            --convert-out seed/golden_rootcause_cases_from_workbook.csv

   门槛：`review_result` 通过（pass/通过/ok）**且** `label_resource_id > 0` **且**
   `label_fault_code` 非空 —— 缺一不进（计数写在转换摘要里）。
"""

from __future__ import annotations

import argparse
import csv
import json
import os
import sys
from datetime import datetime
from typing import Any, Iterable, Sequence

_HERE = os.path.dirname(os.path.abspath(__file__))
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)

# 复用候选导出口径（Client / 分页 / 置信度与排除逻辑）：
# 一处口径两处用，避免"台账说能当金标、候选脚本说不能"这种自相矛盾。
import make_seed_candidates as seed  # noqa: E402

# ---------------------------------------------------------------------------
# 列与常量（改列 = 改运营台账，必须同步 README 与作业包）
# ---------------------------------------------------------------------------

WORKBOOK_VERSION = "wb-v1"

# 31 列，顺序即 CSV 表头顺序（UTF-8 BOM）。
WORKBOOK_COLUMNS = [
    # —— A 告警事实面（只读，来自 47）——
    "incident_id",
    "rule_key",
    "title",
    "severity",
    "level_code",
    "status",
    "resource_id",
    "resource_code",
    "resource_name",
    "resource_type",
    "fa_id",
    "site_code",
    "section_code",
    "first_fired_at",
    "last_fired_at",
    "event_count",
    "evidence_hint",
    "source_tag",
    # —— B 机器候选面（脚本生成；candidate_* 只是建议，不是答案）——
    "candidate_label_resource_id",
    "candidate_fault_code",
    "confidence",
    "exclude_reason",
    # —— C 人工标注面（脚本留空，除 label_status）——
    "annotator",
    "label_resource_id",
    "label_fault_code",
    "evidence_ref",
    "label_status",
    # —— D 复核面（脚本留空）——
    "reviewer",
    "review_result",
    "review_note",
    "imported_case_id",
]

# 人工填写列（导出时留空）。label_status 是唯一被预填的列。
HUMAN_COLUMNS = (
    "annotator",
    "label_resource_id",
    "label_fault_code",
    "evidence_ref",
    "label_status",
    "reviewer",
    "review_result",
    "review_note",
    "imported_case_id",
)

CONF_RULE_CONFIRMABLE = "rule_confirmable"
CONF_NEEDS_REVIEW = "needs_review"
CONF_EXCLUDED = "excluded"
CONFIDENCE_ORDER = (CONF_RULE_CONFIRMABLE, CONF_NEEDS_REVIEW, CONF_EXCLUDED)
_CONFIDENCE_RANK = {name: i for i, name in enumerate(CONFIDENCE_ORDER)}

LABEL_STATUS_PENDING = "待标注"

SOURCE_FIXTURE = "fixture"
SOURCE_PROD = "prod"

DEFAULT_FIXTURE_PREFIX = "ACC-"
DEFAULT_BASE_URL = "https://10.7.30.47"
DEFAULT_EMAIL = "admin@ongrid.local"
DEFAULT_PASSWORD = "ongrid@2026"
DEFAULT_OUT = os.path.join("deliverables", "acc", "ops", "alert_annotation_workbook.csv")

# 告警已经关掉的状态（`--open-only` 时排除；默认全量导出，含已关闭）。
CLOSED_STATUSES = ("resolved", "closed")

# 候选行拿不到资源时的排除原因（与 make_seed_candidates 的计数口径对齐）。
RESOURCE_MISSING_REASON = "候选但 GET /resources/{id} 查不到该资源（机器无法确认归属）"

# 转换模式：人工复核通过的判据（小写比对）+ 落库后的固定取值。
REVIEW_PASS_TOKENS = ("pass", "passed", "ok", "通过", "approved", "y", "yes", "是")
HUMAN_CONFIDENCE = "human_reviewed"  # 人工复核通过的行统一标这个 confidence
HUMAN_ROW_STATUS = "confirmed"       # 台账 status（不进接口）

ENDPOINTS_READ = (
    "GET /api/v1/mechops/alerts?page=&page_size=",
    "GET /api/v1/mechops/resources/{id}",
)
ENDPOINT_LOGIN = "POST /api/v1/auth/login"


class ConversionError(ValueError):
    """转换模式下的输入错误（缺列 / 文件读不了）。"""


# ---------------------------------------------------------------------------
# 纯函数（可单测，不联网）
# ---------------------------------------------------------------------------


def resource_id_of(incident: dict) -> int:
    """告警标签里的 `resource_id`（拿不到就是 0）。"""
    labels = seed.parse_labels(incident.get("labels_json"))
    try:
        return int(labels.get("resource_id") or 0)
    except (TypeError, ValueError):
        return 0


def annotations_summary(incident: dict) -> str:
    """`annotations_json.summary`（告警注解里唯一对标注人有用的那一条）。"""
    ann = seed.parse_labels(incident.get("annotations_json"))
    text = ann.get("summary") or ann.get("description") or ""
    return str(text).strip()


def is_fixture(incident: dict, resource: dict | None, prefix: str) -> str:
    """判断告警来源：夹具（`fixture`）还是生产（`prod`）。

    判据：`prefix` 非空，且告警标题/规则条件或资源编码/名称/站点/路段里**任一**
    以该前缀开头（47 验收环境统一用 `ACC-`）。判断不了就归 `prod` ——
    宁可高估生产数据，也不要拿夹具冒充生产。
    """
    token = (prefix or "").strip()
    if not token:
        return SOURCE_PROD
    texts: list[str] = [
        str(incident.get("title") or ""),
        str(incident.get("summary") or ""),
        str(incident.get("description") or ""),
    ]
    if resource:
        texts.extend(
            [
                str(resource.get("resource_code") or ""),
                str(resource.get("name") or ""),
                str(resource.get("site_code") or ""),
                str(resource.get("section_code") or ""),
            ]
        )
    for text in texts:
        if text.strip().startswith(token):
            return SOURCE_FIXTURE
    return SOURCE_PROD


def evidence_hint(incident: dict, resource_id: int, *, mismatch_suffix: str = "") -> str:
    """标注人"该去哪儿读证据"的一句话（规范 §4.3 第 2/3 步的入口清单）。

    只拼指引，不代替人读证据；`mismatch_suffix` 非空时追加一条 ⚠ 复核提示。
    """
    incident_id = _safe_int(incident.get("id"))
    parts: list[str] = []

    condition = str(incident.get("summary") or incident.get("description") or "").strip()
    if condition:
        parts.append("规则条件：%s" % condition)
    note = annotations_summary(incident)
    if note:
        parts.append("注解：%s" % note)

    parts.append(
        "证据：GET /api/v1/mechops/alerts/%d（详情）"
        "；GET /api/v1/mechops/diagnosis/investigation/%d（处置快照）"
        "；GET /api/v1/mechops/diagnosis/root-causes?incident_id=%d（根因 Top-5）"
        % (incident_id, incident_id, incident_id)
    )
    if resource_id > 0:
        parts.append(
            "GET /api/v1/mechops/diagnosis/impact?resource_id=%d（影响面）" % resource_id
        )
    if mismatch_suffix:
        parts.append(
            "⚠ dedupe_key 资源后缀(%s) 与 resource_id(%d) 不一致，请重点复核"
            % (mismatch_suffix, resource_id)
        )
    return "；".join(parts)


def build_workbook_row(
    incident: dict,
    resource: dict | None,
    *,
    fixture_prefix: str = DEFAULT_FIXTURE_PREFIX,
) -> dict:
    """一条 incident → 台账一行（人工列除 `label_status` 外全部留空）。"""
    rid = resource_id_of(incident)
    rule = str(incident.get("rule") or "").strip()
    dedupe_key = str(incident.get("dedupe_key") or "")
    suffix = seed.dedupe_suffix(dedupe_key)

    verdict, reason = seed.classify_incident(incident)
    mismatch = ""
    if verdict == "candidate":
        if resource is None:
            confidence = CONF_EXCLUDED
            exclude_reason = RESOURCE_MISSING_REASON
        else:
            if suffix == str(rid):
                confidence = CONF_RULE_CONFIRMABLE
            else:
                confidence = CONF_NEEDS_REVIEW
                mismatch = suffix or "<空>"
            exclude_reason = ""
    else:
        confidence = CONF_EXCLUDED
        exclude_reason = reason

    is_candidate = confidence in (CONF_RULE_CONFIRMABLE, CONF_NEEDS_REVIEW)

    row: dict[str, Any] = {
        "incident_id": _safe_int(incident.get("id")),
        "rule_key": rule,
        "title": str(incident.get("title") or ""),
        "severity": str(incident.get("severity") or ""),
        "level_code": str(incident.get("level_code") or ""),
        "status": str(incident.get("status") or ""),
        "resource_id": rid if rid > 0 else "",
        "resource_code": str((resource or {}).get("resource_code") or ""),
        "resource_name": str((resource or {}).get("name") or ""),
        "resource_type": str((resource or {}).get("resource_type") or ""),
        "fa_id": incident.get("fa_id") or "",
        "site_code": str((resource or {}).get("site_code") or ""),
        "section_code": str((resource or {}).get("section_code") or ""),
        "first_fired_at": str(incident.get("first_fired_at") or ""),
        "last_fired_at": str(incident.get("last_fired_at") or ""),
        "event_count": _safe_int(incident.get("event_count")),
        "evidence_hint": evidence_hint(incident, rid, mismatch_suffix=mismatch),
        "source_tag": is_fixture(incident, resource, fixture_prefix),
        # 机器建议（不是答案）：只有候选行才给，被排除行留空
        "candidate_label_resource_id": str(rid) if is_candidate and rid > 0 else "",
        "candidate_fault_code": rule if is_candidate else "",
        "confidence": confidence,
        "exclude_reason": exclude_reason,
        # 人工列
        "annotator": "",
        "label_resource_id": "",
        "label_fault_code": "",
        "evidence_ref": "",
        "label_status": LABEL_STATUS_PENDING,
        "reviewer": "",
        "review_result": "",
        "review_note": "",
        "imported_case_id": "",
    }
    return row


def build_workbook_rows(
    incidents: Iterable[dict],
    resources_by_id: dict[int, dict | None],
    *,
    fixture_prefix: str = DEFAULT_FIXTURE_PREFIX,
) -> list[dict]:
    """批量构造台账行并做稳定排序（等级 → 置信度 → 时间倒序 → id）。"""
    rows = [
        build_workbook_row(
            incident,
            resources_by_id.get(resource_id_of(incident)),
            fixture_prefix=fixture_prefix,
        )
        for incident in incidents
    ]
    return sort_workbook_rows(rows)


def sort_workbook_rows(rows: Sequence[dict]) -> list[dict]:
    """排序：等级 P1→P3 → 置信度（rule_confirmable → needs_review → excluded）→
    时间倒序（新的在上）→ incident_id 升序。

    用三次**稳定**排序实现"部分升序、时间降序"，避免在自定义 key 里混升降序
    （字符串时间戳没法取负）。
    """
    by_id = sorted(rows, key=lambda r: _safe_int(r.get("incident_id")))
    by_time = sorted(
        by_id,
        key=lambda r: str(r.get("first_fired_at") or ""),
        reverse=True,
    )
    return sorted(
        by_time,
        key=lambda r: (
            str(r.get("level_code") or "P9"),
            _CONFIDENCE_RANK.get(str(r.get("confidence") or ""), len(CONFIDENCE_ORDER)),
        ),
    )


def summarize_workbook(
    rows: Sequence[dict],
    *,
    base_url: str,
    total_reported: int,
    scanned: int,
    include_closed: bool,
    fixture_prefix: str,
    resource_errors: dict[str, int] | None = None,
    generated_at: str | None = None,
) -> dict:
    """台账摘要（给运营看分布，给复验看口径）。计数全部由行导出，不写估算值。"""
    generated = generated_at or datetime.now().astimezone().isoformat(timespec="seconds")

    confidence_counts = {name: 0 for name in CONFIDENCE_ORDER}
    exclude_reasons: dict[str, int] = {}
    source_counts = {SOURCE_FIXTURE: 0, SOURCE_PROD: 0}
    status_counts: dict[str, int] = {}
    rule_counts: dict[str, int] = {}
    level_counts: dict[str, int] = {}
    pending = 0

    for row in rows:
        confidence = str(row.get("confidence") or "")
        confidence_counts[confidence] = confidence_counts.get(confidence, 0) + 1

        reason = str(row.get("exclude_reason") or "").strip()
        if reason:
            exclude_reasons[reason] = exclude_reasons.get(reason, 0) + 1

        source = str(row.get("source_tag") or SOURCE_PROD)
        source_counts[source] = source_counts.get(source, 0) + 1

        status = str(row.get("status") or "<空>")
        status_counts[status] = status_counts.get(status, 0) + 1

        rule = str(row.get("rule_key") or "<空>")
        rule_counts[rule] = rule_counts.get(rule, 0) + 1

        level = str(row.get("level_code") or "<空>")
        level_counts[level] = level_counts.get(level, 0) + 1

        if str(row.get("label_status") or "") == LABEL_STATUS_PENDING:
            pending += 1

    closed = sum(n for st, n in status_counts.items() if st in CLOSED_STATUSES)

    return {
        "generated_at": generated,
        "base_url": base_url,
        "workbook_version": WORKBOOK_VERSION,
        "endpoints": list(ENDPOINTS_READ) + [ENDPOINT_LOGIN],
        "read_only": True,
        "columns": list(WORKBOOK_COLUMNS),
        "column_count": len(WORKBOOK_COLUMNS),
        "fixture_prefix": fixture_prefix,
        "rows_total": len(rows),
        "alerts": {
            "total_reported": total_reported,
            "scanned": scanned,
            "exported": len(rows),
            "include_closed": bool(include_closed),
            "closed_in_export": closed,
            "by_status": _sorted_counts(status_counts),
            "by_level": _sorted_counts(level_counts),
            "by_rule": _sorted_counts(rule_counts),
            "resource_fetch_errors": dict(resource_errors or {}),
        },
        "confidence": confidence_counts,
        "exclude_reasons": _sorted_counts(exclude_reasons),
        "exclude_reason_top": _sorted_counts(exclude_reasons, limit=5),
        "source_tag": source_counts,
        "label_status": {LABEL_STATUS_PENDING: pending},
        "notes": [
            "只读导出：仅 GET /api/v1/mechops/alerts、GET /api/v1/mechops/resources/{id}；"
            "唯一非 GET 是 POST /api/v1/auth/login（换令牌）。不写金标、不写任何业务数据。",
            "台账列出**全部**告警（含被排除项）：excluded 行不能当根因金标，原因见 exclude_reason。",
            "candidate_label_resource_id / candidate_fault_code 是机器建议，不是答案；"
            "人工答案写在 label_resource_id / label_fault_code（脚本不预填、不修正）。",
            "人工列除 label_status=待标注 外全部留空；复核通过后由转换模式生成可导入 CSV，"
            "再走 import_golden.py（先 --dry-run）。",
        ],
    }


def write_workbook_csv(path: str, rows: Sequence[dict]) -> None:
    """写台账 CSV：**UTF-8 BOM**（Excel 双击不乱码），列顺序即 WORKBOOK_COLUMNS。"""
    parent = os.path.dirname(os.path.abspath(path))
    if parent:
        os.makedirs(parent, exist_ok=True)
    with open(path, "w", encoding="utf-8-sig", newline="") as fh:
        writer = csv.DictWriter(fh, fieldnames=list(WORKBOOK_COLUMNS), extrasaction="ignore")
        writer.writeheader()
        for row in rows:
            writer.writerow({k: _cell(row.get(k, "")) for k in WORKBOOK_COLUMNS})


def read_workbook_csv(path: str) -> list[dict]:
    """读台账 CSV（吃掉 BOM；缺列直接报错，绝不"看着像空就跳过"）。"""
    try:
        with open(path, "r", encoding="utf-8-sig", newline="") as fh:
            reader = csv.DictReader(fh)
            header = reader.fieldnames or []
            missing = [c for c in ("incident_id", "label_resource_id", "label_fault_code", "review_result") if c not in header]
            if missing:
                raise ConversionError(
                    "台账 CSV 缺必要列 %s（表头=%s）——是不是拿错了文件？" % (missing, header)
                )
            rows: list[dict] = []
            for raw in reader:
                rows.append({(k or "").strip(): _text(v) for k, v in raw.items() if k})
            return rows
    except FileNotFoundError:
        raise ConversionError("找不到台账文件：%s" % path) from None


def review_passed(value: Any) -> bool:
    """复核结论是否"通过"（pass / 通过 / ok …）。空值 = 未复核 = 不通过。"""
    return str(value or "").strip().lower() in REVIEW_PASS_TOKENS


def workbook_to_import_rows(
    rows: Sequence[dict],
    *,
    batch: str = "ACC-B6-S0",
    source: str = "alert_annotation_workbook",
) -> tuple[list[dict], dict, list[str]]:
    """台账行 → `import_golden.py` 吃得下的根因金标行（`ROOTCAUSE_COLUMNS`）。

    门槛（缺一不进，**不替人补答案**）：
      1. `incident_id > 0`；
      2. `review_result` 为通过（双人复核已过，规范 §4.4）；
      3. `label_resource_id > 0`（人工定的根因所在资源）；
      4. `label_fault_code` 非空（人工填的规则模板 code）。

    返回 (import_rows, skipped_counts, warnings)。
    `case_id = incident_id`：一条告警一条金标 → 重放幂等（与 S0 种子同一策略）。
    """
    out: list[dict] = []
    skipped: dict[str, int] = {}
    warnings: list[str] = []

    def skip(reason: str) -> None:
        skipped[reason] = skipped.get(reason, 0) + 1

    for row in rows:
        incident_id = _safe_int(row.get("incident_id"))
        label_resource_id = _safe_int(row.get("label_resource_id"))
        label_fault_code = str(row.get("label_fault_code") or "").strip()
        review_result = str(row.get("review_result") or "").strip()
        label_status = str(row.get("label_status") or "").strip()

        if incident_id <= 0:
            skip("incident_id 缺失或为 0")
            continue
        if not review_passed(review_result):
            skip("复核未通过/未复核（review_result=%s）" % (review_result or "<空>"))
            continue
        if label_resource_id <= 0:
            skip("label_resource_id 未填或为 0")
            continue
        if not label_fault_code:
            skip("label_fault_code 未填")
            continue

        if label_status == LABEL_STATUS_PENDING:
            warnings.append(
                "incident %d：label_status 仍是「待标注」但 review_result 已通过，请核对台账是否漏改"
                % incident_id
            )

        annotator = str(row.get("annotator") or "").strip() or "<未填>"
        reviewer = str(row.get("reviewer") or "").strip() or "<未填>"
        review_note = str(row.get("review_note") or "").strip()
        evidence_ref = str(row.get("evidence_ref") or "").strip()

        note_bits = [
            "人工标注 + 复核通过（台账转换）",
            "标注人=%s" % annotator,
            "复核人=%s" % reviewer,
            "复核结论=%s" % review_result,
        ]
        if evidence_ref:
            note_bits.append("证据=%s" % evidence_ref)
        if review_note:
            note_bits.append("备注=%s" % review_note)

        out.append(
            {
                "facet": "rootcause_cases",
                "case_id": incident_id,
                "incident_id": incident_id,
                "resource_id": label_resource_id,
                "fault_code": label_fault_code,
                "scoring_version": seed.ROOTCAUSE_SCORING_VERSION,
                "entry_code": "",
                "question": "",
                "expect_refusal": "false",
                "status": HUMAN_ROW_STATUS,
                "note": "；".join(note_bits),
                "confidence": HUMAN_CONFIDENCE,
                "resource_code": str(row.get("resource_code") or ""),
                "resource_name": str(row.get("resource_name") or ""),
                "incident_rule": str(row.get("rule_key") or ""),
                "incident_title": str(row.get("title") or ""),
                "incident_level": str(row.get("level_code") or ""),
                "incident_status": str(row.get("status") or ""),
                "first_fired_at": str(row.get("first_fired_at") or ""),
                "dedupe_key": "",
                "batch": batch,
                "source": source,
            }
        )
    return out, skipped, warnings


# ---------------------------------------------------------------------------
# 取数（在线，只读）
# ---------------------------------------------------------------------------


def fetch_resources_for(
    client: Any,
    incidents: Sequence[dict],
) -> tuple[dict[int, dict | None], dict[str, int]]:
    """按需 `GET /resources/{id}` 补资源名/编码/站点/路段。失败不抛：记错误计数。

    返回 (resource_id → resource 或 None, 错误原因 → 次数)。
    """
    cache: dict[int, dict | None] = {}
    errors: dict[str, int] = {}
    for incident in incidents:
        rid = resource_id_of(incident)
        if rid <= 0 or rid in cache:
            continue
        try:
            cache[rid] = client.call("GET", "/mechops/resources/%d" % rid)
        except seed.ApiError as exc:
            cache[rid] = None
            key = "resource 查不到（HTTP %s）" % exc.status
            errors[key] = errors.get(key, 0) + 1
    return cache, errors


def is_closed(incident: dict) -> bool:
    return str(incident.get("status") or "").strip().lower() in CLOSED_STATUSES


# ---------------------------------------------------------------------------
# 命令行
# ---------------------------------------------------------------------------


def build_arg_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        description="导出 47 告警标注台账（只读，不导入金标）",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog=__doc__,
    )
    p.add_argument("--base-url", default=DEFAULT_BASE_URL, help="manager 基址（不含 /api/v1）")
    p.add_argument("--email", default=DEFAULT_EMAIL, help="登录邮箱（与 --token 二选一）")
    p.add_argument("--password", default=DEFAULT_PASSWORD, help="登录密码（验收环境默认值，生产请显式传）")
    p.add_argument("--token", default="", help="已有 Bearer 令牌（跳过登录）")
    p.add_argument("--out", default=DEFAULT_OUT, help="台账 CSV 输出路径（默认 %s）" % DEFAULT_OUT)
    p.add_argument("--summary", default="", help="摘要 JSON 输出路径（可选；建议与 CSV 同目录）")
    p.add_argument(
        "--fixture-prefix",
        default=DEFAULT_FIXTURE_PREFIX,
        help="夹具前缀（用于 source_tag：命中记 fixture，否则 prod；默认 ACC-）",
    )
    p.add_argument(
        "--include-closed",
        dest="include_closed",
        action="store_true",
        default=True,
        help="包含已关闭（resolved/closed）告警（默认开启：台账要全量）",
    )
    p.add_argument(
        "--open-only",
        dest="include_closed",
        action="store_false",
        help="只导未关闭告警（覆盖 --include-closed）",
    )
    p.add_argument("--page-size", type=int, default=200, help="分页大小（默认 200）")
    p.add_argument("--max-pages", type=int, default=50, help="最多翻多少页（默认 50，防跑飞）")
    p.add_argument("--verify-tls", action="store_true", help="校验证书（47 自签证书默认不校）")
    # 转换模式（离线，不联网）
    p.add_argument("--convert-workbook", default="", help="转换模式：读入已填写的台账 CSV（不联网）")
    p.add_argument("--convert-out", default="", help="转换模式：可导入 CSV 输出路径")
    p.add_argument("--convert-batch", default="ACC-B6-S0", help="转换模式：写进台账 batch 列的值")
    p.add_argument("--convert-summary", default="", help="转换模式：转换摘要 JSON 输出路径（可选）")
    return p


def run_convert(args: argparse.Namespace) -> int:
    """离线转换：台账 CSV → 可导入 CSV（+ 转换摘要）。"""
    if not args.convert_out:
        print("[FATAL] --convert-workbook 需要同时给 --convert-out", file=sys.stderr)
        return 1
    try:
        rows = read_workbook_csv(args.convert_workbook)
    except ConversionError as exc:
        print("[FATAL] %s" % exc, file=sys.stderr)
        return 1

    import_rows, skipped, warnings = workbook_to_import_rows(
        rows, batch=args.convert_batch, source="alert_annotation_workbook"
    )
    out_parent = os.path.dirname(os.path.abspath(args.convert_out))
    if out_parent:
        os.makedirs(out_parent, exist_ok=True)
    seed.write_csv(args.convert_out, seed.ROOTCAUSE_COLUMNS, import_rows)

    summary = {
        "generated_at": datetime.now().astimezone().isoformat(timespec="seconds"),
        "mode": "convert",
        "source_workbook": args.convert_workbook,
        "convert_out": args.convert_out,
        "rows_read": len(rows),
        "rows_importable": len(import_rows),
        "skipped": _sorted_counts(skipped),
        "warnings": warnings[:50],
        "warning_count": len(warnings),
        "gate": "review_result 通过 且 label_resource_id>0 且 label_fault_code 非空",
        "confidence_written": HUMAN_CONFIDENCE,
        "scoring_version": seed.ROOTCAUSE_SCORING_VERSION,
        "note": "本模式只做格式转换：不联网、不导入。转换出的 CSV 仍需 "
                "`import_golden.py --facet rootcause_cases --dry-run` 预检后再正式导入。",
    }
    if args.convert_summary:
        _write_json(args.convert_summary, summary)

    print("== export_annotation_workbook（convert 模式，离线）==")
    print("  workbook : %s（%d 行）" % (args.convert_workbook, len(rows)))
    print("  importable: %d 行 → %s" % (len(import_rows), args.convert_out))
    for reason, n in summary["skipped"].items():
        print("    skip %3d × %s" % (n, reason))
    if warnings:
        print("  ⚠ warnings: %d 条（label_status 仍为待标注但复核已通过）" % len(warnings))
    print("  下一步  : python3 import_golden.py --file %s --facet rootcause_cases "
          "--only-confidence %s --dry-run" % (args.convert_out, HUMAN_CONFIDENCE))
    return 0


def main(argv: Sequence[str] | None = None) -> int:
    args = build_arg_parser().parse_args(argv)

    if args.convert_workbook:
        return run_convert(args)

    client = seed.Client(args.base_url, token=args.token or None, verify_tls=args.verify_tls)
    if not client.token:
        if not args.email or not args.password:
            print("[FATAL] 需要 --token 或 --email/--password", file=sys.stderr)
            return 1
        try:
            client.login(args.email, args.password)
        except seed.ApiError as exc:
            print("[FATAL] 登录失败：%s" % exc, file=sys.stderr)
            return 1

    try:
        incidents, total_reported = seed.fetch_all(
            client, "/mechops/alerts", page_size=args.page_size, max_pages=args.max_pages
        )
    except seed.ApiError as exc:
        print("[FATAL] 取告警失败：%s" % exc, file=sys.stderr)
        return 1

    scanned = len(incidents)
    if not args.include_closed:
        incidents = [it for it in incidents if not is_closed(it)]

    try:
        resources, resource_errors = fetch_resources_for(client, incidents)
    except seed.ApiError as exc:  # 理论上不会抛（内部已兜），兜底不静默
        print("[FATAL] 取资源失败：%s" % exc, file=sys.stderr)
        return 1

    rows = build_workbook_rows(incidents, resources, fixture_prefix=args.fixture_prefix)
    write_workbook_csv(args.out, rows)

    summary = summarize_workbook(
        rows,
        base_url=args.base_url,
        total_reported=total_reported,
        scanned=scanned,
        include_closed=args.include_closed,
        fixture_prefix=args.fixture_prefix,
        resource_errors=resource_errors,
    )
    summary["file"] = {"path": args.out, "rows": len(rows)}
    if args.summary:
        _write_json(args.summary, summary)

    print("== export_annotation_workbook（只读导出）==")
    print("  alerts   : total=%d scanned=%d exported=%d" % (total_reported, scanned, len(rows)))
    print("  confidence: " + " / ".join("%s=%d" % (k, summary["confidence"].get(k, 0)) for k in CONFIDENCE_ORDER))
    for reason, n in summary["exclude_reason_top"].items():
        print("    exclude %3d × %s" % (n, reason))
    print("  source   : fixture=%d prod=%d" % (
        summary["source_tag"].get(SOURCE_FIXTURE, 0), summary["source_tag"].get(SOURCE_PROD, 0)))
    print("  csv      : %s（%d 行，UTF-8 BOM，%d 列）" % (args.out, len(rows), len(WORKBOOK_COLUMNS)))
    if args.summary:
        print("  summary  : %s" % args.summary)
    print("  ⚠ 只读导出：未写任何 47 数据、未导入金标；人工列（除 label_status）全部留空")
    return 0


# ---------------------------------------------------------------------------
# 小工具
# ---------------------------------------------------------------------------


def _safe_int(value: Any) -> int:
    try:
        return int(value or 0)
    except (TypeError, ValueError):
        return 0


def _cell(value: Any) -> Any:
    """CSV 单元格：None → ""；bool 写 true/false；其余原样。"""
    if value is None:
        return ""
    if isinstance(value, bool):
        return "true" if value else "false"
    return value


def _text(value: Any) -> str:
    return "" if value is None else str(value)


def _sorted_counts(counts: dict[str, int], limit: int | None = None) -> dict[str, int]:
    """按次数倒序、同次数按 key 升序（输出稳定，便于 diff）。"""
    items = sorted(counts.items(), key=lambda kv: (-kv[1], kv[0]))
    if limit is not None:
        items = items[:limit]
    return {k: v for k, v in items}


def _write_json(path: str, payload: dict) -> None:
    parent = os.path.dirname(os.path.abspath(path))
    if parent:
        os.makedirs(parent, exist_ok=True)
    with open(path, "w", encoding="utf-8", newline="\n") as fh:
        json.dump(payload, fh, ensure_ascii=False, indent=2)


if __name__ == "__main__":
    sys.exit(main())
