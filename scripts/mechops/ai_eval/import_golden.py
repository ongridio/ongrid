#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""导入机电运维 AI 评测金标集（rootcause_cases / knowledge_qa）。

规范出处：deliverables/PRD-001-机电运维-AI评测金标集标注规范-v1.0.md
代码出处：internal/manager/biz/mechops/ai_eval_gate_uc.go（validateGoldenItem /
ImportGoldenCases / ImportKnowledgeEvalCase）、
internal/manager/model/mechops/ai_eval_gate.go（facet 闭集 / GoldenImportMaxBatch）。

## 为什么要有这个脚本，而不是让人直接 curl

规范 §3.2 的字段校验、§3.5 的 knowledge_qa 分路、§4.6 的分批与幂等，全是
"错了会静默变成脏金标"的地方：
  * `incident_id=0` 服务端才报错 —— 但一次 200 条的批次里第 137 条错，整批 400，
    前面 136 条白等一轮；
  * `case_id=0` 会被服务端顺排 —— 重放一次就多出 200 条重复金标（换号了，
    幂等的去重根本不生效）；
  * `knowledge_qa` 走批量端点时**仍然要求 incident_id/resource_id 非零**
    （validateGoldenItem 对两个 facet 同一套必填检查），纯问答样本只能走
    `POST /knowledge/entries/{code}/eval-cases`（本脚本按此分路）。
所以：**先本地校验、再分批、并显式报告 routed / skipped / duplicates**。

只依赖 Python 3 标准库（urllib / csv / json / ssl）。

## 用法

    python3 import_golden.py --file golden_rootcause_cases.csv \\
        --facet rootcause_cases \\
        --base-url https://10.7.30.47 \\
        --email admin@ongrid.local --password '***' \\
        --dry-run

    # 确认无误后去掉 --dry-run；回执落盘便于归档（规范 §7 第 20 条）
    python3 import_golden.py --file ... --facet rootcause_cases ... \\
        --out receipt.json

退出码：0 = 全部成功（含幂等跳过）；1 = 校验失败 / 接口报错。
"""

from __future__ import annotations

import argparse
import csv
import json
import ssl
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass, field
from typing import Any, Iterable, Sequence

# ---------------------------------------------------------------------------
# 与 Go 代码逐字对齐的常量（改这里之前先看代码里的同名常量）
# ---------------------------------------------------------------------------

FACET_ALERT_LABELS = "alert_labels"
FACET_ROOTCAUSE = "rootcause_cases"
FACET_KNOWLEDGE_QA = "knowledge_qa"
FACET_CLOSED_SET = (FACET_ALERT_LABELS, FACET_ROOTCAUSE, FACET_KNOWLEDGE_QA)

# model/mechops/ai_eval_gate.go: GoldenImportMaxBatch
IMPORT_MAX_BATCH = 200
# biz/mechops/root_cause.go: RootCauseScoringVersion
ROOTCAUSE_SCORING_VERSION = "rc-v1"
# model/mechops/ai_eval_gate.go: KnowledgeQAScoringVersion
KNOWLEDGE_SCORING_VERSION = "qa-v1"

# GoldenImportItem 的字段（规范 §3.2）。**只有这些键会被发给接口。**
WIRE_FIELDS = (
    "case_id",
    "incident_id",
    "resource_id",
    "fault_code",
    "scoring_version",
    "facet",
    "entry_code",
    "question",
    "expect_refusal",
)

# 线下台账列（规范 §3.4 / §5.5）：导入前必须剥离，不进接口。
LEDGER_FIELDS = (
    "status",
    "note",
    "reviewer",
    "reviewed_at",
    "annotator",
    "annotated_at",
    "source",
    "confidence",
    "resource_code",
    "resource_name",
    "incident_rule",
    "incident_title",
    "incident_level",
    "incident_status",
    "first_fired_at",
    "dedupe_key",
    "knowledge_title",
    "knowledge_status",
    "fault_family",
    "resource_type",
    "batch",
    "batch_id",
)

BOOL_TRUE = {"true", "1", "yes", "y", "t"}
BOOL_FALSE = {"false", "0", "no", "n", "f", ""}


# ---------------------------------------------------------------------------
# 错误类型
# ---------------------------------------------------------------------------


class ApiError(RuntimeError):
    """接口调用失败（带 HTTP 状态与服务端原文，便于把 400 原文透给标注人）。"""

    def __init__(self, status: int, body: str, method: str, path: str) -> None:
        self.status = status
        self.body = body
        self.method = method
        self.path = path
        super().__init__(f"{method} {path} -> HTTP {status}: {body[:500]}")


class ValidationError(ValueError):
    """本地预检失败（**不发请求**：一次坏行不该让服务端整批 400）。"""


# ---------------------------------------------------------------------------
# HTTP 客户端（标准库）
# ---------------------------------------------------------------------------


class Client:
    """极简 API 客户端：只做登录 + JSON 调用，不做重试（重放由调用方决定）。"""

    def __init__(
        self,
        base_url: str,
        token: str | None = None,
        verify_tls: bool = False,
        timeout: float = 60.0,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.api_base = self.base_url + "/api/v1"
        self.token = token
        self.verify_tls = verify_tls
        self.timeout = timeout
        self._ssl = None if verify_tls else ssl._create_unverified_context()

    # -- 低层 --
    def call(self, method: str, path: str, body: Any | None = None) -> Any:
        url = self.api_base + path
        data = None
        headers = {"Accept": "application/json"}
        if body is not None:
            data = json.dumps(body, ensure_ascii=False).encode("utf-8")
            headers["Content-Type"] = "application/json"
        if self.token:
            headers["Authorization"] = "Bearer " + self.token
        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=self.timeout, context=self._ssl) as resp:
                raw = resp.read().decode("utf-8", "replace")
                return _maybe_json(raw)
        except urllib.error.HTTPError as exc:  # 4xx/5xx：服务端原文是契约，透出去
            raw = exc.read().decode("utf-8", "replace")
            raise ApiError(exc.code, raw, method, path) from None
        except urllib.error.URLError as exc:
            raise ApiError(0, str(exc.reason), method, path) from None

    # -- 登录 --
    def login(self, email: str, password: str) -> str:
        out = self.call("POST", "/auth/login", {"email": email, "password": password})
        token = (out or {}).get("access_token") if isinstance(out, dict) else None
        if not token:
            raise ApiError(200, f"login response has no access_token: {out!r}", "POST", "/auth/login")
        self.token = token
        return token

    # -- 业务读写 --
    def import_golden_cases(self, facet: str, items: Sequence[dict]) -> dict:
        return self.call(
            "POST",
            "/mechops/ai-eval/golden-cases",
            {"facet": facet, "items": list(items)},
        )

    def import_knowledge_eval_case(self, entry_code: str, question: str, expect_refusal: bool) -> dict:
        path = "/mechops/knowledge/entries/%s/eval-cases" % urllib.parse.quote(entry_code, safe="")
        return self.call("POST", path, {"question": question, "expect_refusal": expect_refusal})

    def get_alert(self, incident_id: int) -> Any:
        return self.call("GET", "/mechops/alerts/%d" % incident_id)

    def get_resource(self, resource_id: int) -> Any:
        return self.call("GET", "/mechops/resources/%d" % resource_id)


def _maybe_json(raw: str) -> Any:
    raw = raw.strip()
    if not raw:
        return {}
    try:
        return json.loads(raw)
    except json.JSONDecodeError:
        return {"_raw": raw}


# ---------------------------------------------------------------------------
# 读文件 → 归一化成 GoldenImportItem（**纯函数**，可单测）
# ---------------------------------------------------------------------------


def _to_int(value: Any, field_name: str, idx: int) -> int:
    if value is None:
        return 0
    if isinstance(value, bool):
        raise ValidationError("items[%d].%s 不是整数：%r" % (idx, field_name, value))
    if isinstance(value, int):
        if value < 0:
            raise ValidationError("items[%d].%s 不能为负：%d" % (idx, field_name, value))
        return value
    text = str(value).strip()
    if text == "":
        return 0
    if text.startswith("+"):
        text = text[1:]
    try:
        n = int(text)
    except ValueError:
        raise ValidationError("items[%d].%s 不是整数：%r" % (idx, field_name, value)) from None
    if n < 0:
        raise ValidationError("items[%d].%s 不能为负：%d" % (idx, field_name, n))
    return n


def _to_bool(value: Any, field_name: str, idx: int) -> bool:
    if isinstance(value, bool):
        return value
    text = str(value if value is not None else "").strip().lower()
    if text in BOOL_TRUE:
        return True
    if text in BOOL_FALSE:
        return False
    raise ValidationError(
        "items[%d].%s 只能是小写 true/false：%r（规范 §3.4）" % (idx, field_name, value)
    )


def _to_text(value: Any) -> str:
    if value is None:
        return ""
    return str(value).strip()


def read_items(path: str) -> tuple[str | None, list[dict], list[str]]:
    """读 CSV / JSON，返回 (文件里声明的 facet, 归一化后的 items, warnings)。

    接受三种形状：
      * CSV：首行是列名（UTF-8，可有 BOM）；
      * JSON 数组：`[ {...}, {...} ]`；
      * JSON 对象：`{"facet": "...", "items": [...]}`（与接口请求体同形）。
    """
    warnings: list[str] = []
    facet: str | None = None
    if path.lower().endswith(".json"):
        with open(path, "r", encoding="utf-8-sig") as fh:
            doc = json.load(fh)
        if isinstance(doc, dict):
            facet = _to_text(doc.get("facet")) or None
            raw_items = doc.get("items") or []
        elif isinstance(doc, list):
            raw_items = doc
        else:
            raise ValidationError("JSON 文件既不是数组也不是 {facet, items}：%s" % path)
    else:
        with open(path, "r", encoding="utf-8-sig", newline="") as fh:
            reader = csv.DictReader(fh)
            if reader.fieldnames is None:
                raise ValidationError("CSV 没有表头：%s" % path)
            raw_items = [dict(row) for row in reader]

    items: list[dict] = []
    for idx, raw in enumerate(raw_items):
        items.append(normalize_item(raw, idx, warnings))
    return facet, items, warnings


def normalize_item(raw: dict, idx: int, warnings: list[str] | None = None) -> dict:
    """把一行（CSV 字符串或 JSON 值）折成接口要的 9 个字段。

    台账列（LEDGER_FIELDS）被剥离并记一条 warning —— 不是错误，但要让操作人
    看见"我写的 reviewer 列没有进接口"（规范 §3.4）。
    """
    if not isinstance(raw, dict):
        raise ValidationError("items[%d] 不是对象" % idx)
    stripped = sorted(k for k in raw if k not in WIRE_FIELDS)
    if stripped and warnings is not None:
        keep = [k for k in stripped if k not in LEDGER_FIELDS]
        if keep:
            warnings.append("items[%d] 含未知列，已忽略：%s" % (idx, ", ".join(keep)))
    ledger = {k: str(raw.get(k, "")).strip() for k in LEDGER_FIELDS if k in raw}
    return {
        "case_id": _to_int(raw.get("case_id"), "case_id", idx),
        "incident_id": _to_int(raw.get("incident_id"), "incident_id", idx),
        "resource_id": _to_int(raw.get("resource_id"), "resource_id", idx),
        "fault_code": _to_text(raw.get("fault_code")),
        "scoring_version": _to_text(raw.get("scoring_version")),
        "facet": _to_text(raw.get("facet")),
        "entry_code": _to_text(raw.get("entry_code")),
        "question": _to_text(raw.get("question")),
        "expect_refusal": _to_bool(raw.get("expect_refusal"), "expect_refusal", idx),
        # 台账列留一份副本（发货时**不会**被发出去，见 wire_item）：种子阶段要用
        # confidence 之类做筛选，而接口不收这些列。
        "_ledger": ledger,
    }


def wire_item(item: dict) -> dict:
    """只取接口认的 9 个字段（规范 §3.2）。台账列 / 内部键一律不出去。"""
    return {k: item.get(k) for k in WIRE_FIELDS}


# ---------------------------------------------------------------------------
# 本地预检（镜像 validateGoldenItem + facet spec）
# ---------------------------------------------------------------------------


def check_facet(facet: str) -> None:
    """facet 闭集校验。alert_labels 明确拒绝（服务端 Importable=false）。"""
    f = (facet or "").strip()
    if f not in FACET_CLOSED_SET:
        raise ValidationError(
            "facet %r 不在闭集里（%s）" % (facet, " / ".join(FACET_CLOSED_SET))
        )
    if f == FACET_ALERT_LABELS:
        raise ValidationError(
            "facet %r 不接受录入：落在 T-21 的 mechops_alert_labels（只读），"
            "产出方式是值班员关单时答三问（规范 §2.1 / §5.3）" % f
        )


def routes_to_batch(facet: str, item: dict) -> bool:
    """这条 item 会不会走批量端点（`POST /ai-eval/golden-cases`）。

    与 plan_routes 同一判据：rootcause_cases 恒走批量；knowledge_qa 只有带
    incident/resource 锚点的才走批量（服务端对两个 facet 同一套必填检查）。
    """
    if facet == FACET_ROOTCAUSE:
        return True
    return int(item.get("incident_id") or 0) > 0 and int(item.get("resource_id") or 0) > 0


def validate_item(facet: str, item: dict, idx: int) -> None:
    """一条金标项的预检。**与 validateGoldenItem 逐条对齐**（含报错文案口径）。

    分成两段的意思是：`incident_id` / `resource_id` 的必填**只对走批量的条目**
    成立 —— 纯知识问答（无告警锚点）走单条入口，那两个字段本来就该是 0
    （`ImportKnowledgeEvalCase` 自己就把它们写成 0）。把它们一律要求非零会让
    "本可以走单条入口"的问答样本在本地就被挡住。
    """
    item_facet = (item.get("facet") or "").strip()
    if item_facet and item_facet != facet:
        raise ValidationError(
            "items[%d].facet = %r 与顶层 facet %r 不一致" % (idx, item_facet, facet)
        )
    if routes_to_batch(facet, item):
        if item.get("incident_id", 0) == 0:
            raise ValidationError(
                "items[%d].incident_id 必填（金标必须锚在一条发生过的告警上）" % idx
            )
        if item.get("resource_id", 0) == 0:
            raise ValidationError("items[%d].resource_id 必填（标准答案是根因所在资源）" % idx)
    version = (item.get("scoring_version") or "").strip()

    if facet == FACET_ROOTCAUSE:
        if version != ROOTCAUSE_SCORING_VERSION:
            raise ValidationError(
                "items[%d].scoring_version = %r，只认 %r（不同批不得混算）"
                % (idx, item.get("scoring_version"), ROOTCAUSE_SCORING_VERSION)
            )
        return

    # knowledge_qa：空会被服务端归一成 qa-v1，其它值一律 400
    if version and version != KNOWLEDGE_SCORING_VERSION:
        raise ValidationError(
            "items[%d].scoring_version = %r，只认 %r"
            % (idx, item.get("scoring_version"), KNOWLEDGE_SCORING_VERSION)
        )
    item["scoring_version"] = KNOWLEDGE_SCORING_VERSION
    if not (item.get("entry_code") or "").strip() and not item.get("expect_refusal"):
        raise ValidationError(
            "items[%d].entry_code 必填（知识问答金标要指向一个期望被引用的条目；"
            "expect_refusal=true 的拒答样本可以不填）" % idx
        )
    if not (item.get("question") or "").strip():
        raise ValidationError("items[%d].question 必填（没有问题的问答金标无法复算）" % idx)


def validate_all(facet: str, items: Sequence[dict]) -> list[dict]:
    """整批预检。任何一条不过就抛 ValidationError（带 items[i] 下标）。

    为什么不做"跳过坏行、导入好行"：金标是资产，静默跳过会让人以为那一条进去了
    （规范 §7 第 19 条：工具不得丢弃 case_id 冲突的条目，也不得替标注人改答案）。
    """
    check_facet(facet)
    if not items:
        raise ValidationError("items 不能为空")
    seen: dict[int, int] = {}
    for idx, item in enumerate(items):
        validate_item(facet, item, idx)
        cid = item.get("case_id", 0)
        if cid:
            if cid in seen:
                raise ValidationError(
                    "items[%d] 与 items[%d] 的 case_id 都是 %d：同一份文件里 case_id 必须唯一，"
                    "请修台账（本工具不替你丢条目）" % (seen[cid], idx, cid)
                )
            seen[cid] = idx
    return list(items)


# ---------------------------------------------------------------------------
# 分路（规范 §3.5 / 检查清单第 6 条）
# ---------------------------------------------------------------------------


@dataclass
class RoutePlan:
    """一次导入的路由计划。"""

    facet: str
    batch_items: list[dict] = field(default_factory=list)
    # knowledge_qa 走单条入口： (entry_code, item)
    single_items: list[dict] = field(default_factory=list)
    # 无法路由（拒答样本没有 entry_code，单条入口要求路径里有条目）
    unroutable: list[dict] = field(default_factory=list)
    notes: list[str] = field(default_factory=list)


def plan_routes(facet: str, items: Sequence[dict]) -> RoutePlan:
    """决定每条 item 走哪个端点。

    * rootcause_cases            → 批量 `POST /ai-eval/golden-cases`
    * knowledge_qa（有 incident 锚点）→ 批量端点（服务端对 incident_id/resource_id
      同样校验非零，所以**没有锚点的问答进不了批量**）
    * knowledge_qa（无锚点）      → 单条 `POST /knowledge/entries/{code}/eval-cases`
      （会校验条目 status=published，天然幂等）
    * knowledge_qa 拒答样本       → 没有 entry_code 单条入口没有路径参数可用 →
      记为 unroutable（如实报出来，不偷偷塞进批量端点让它 400）
    """
    plan = RoutePlan(facet=facet)
    if facet == FACET_ROOTCAUSE:
        plan.batch_items = list(items)
        return plan

    for item in items:
        anchored = int(item.get("incident_id") or 0) > 0 and int(item.get("resource_id") or 0) > 0
        half_anchored = (int(item.get("incident_id") or 0) > 0) != (int(item.get("resource_id") or 0) > 0)
        if anchored:
            plan.batch_items.append(item)
            continue
        if half_anchored:
            # 锚点写了一半：进批量会被服务端 400（resource_id 必填），走单条又会让
            # 一条带告警锚点的问答丢掉锚点。如实报出来，让人改台账。
            plan.unroutable.append(item)
            continue
        if (item.get("entry_code") or "").strip():
            plan.single_items.append(item)
            continue
        plan.unroutable.append(item)
    if plan.single_items:
        plan.notes.append(
            "knowledge_qa 无 incident 锚点的样本走单条入口 "
            "POST /knowledge/entries/{code}/eval-cases（批量端点对 incident_id/resource_id "
            "同样校验非零：validateGoldenItem）"
        )
    if plan.unroutable:
        plan.notes.append(
            "有 %d 条 knowledge_qa 未路由、本次**不导入**：既无完整 incident/resource 锚点"
            "（锚点写了一半也算不完整）、又无 entry_code 可走单条入口"
            "（规范 §3.5 已登记批量端点的这一处不对称）" % len(plan.unroutable)
        )
    return plan


def chunk(items: Sequence[dict], size: int = IMPORT_MAX_BATCH) -> Iterable[list[dict]]:
    """按 GoldenImportMaxBatch 切批（1..200）。"""
    if size <= 0 or size > IMPORT_MAX_BATCH:
        raise ValueError("batch size must be within 1..%d" % IMPORT_MAX_BATCH)
    for start in range(0, len(items), size):
        yield list(items[start : start + size])


# ---------------------------------------------------------------------------
# 引用预检（规范 §7 第 10 条：服务端只校验非零，不校验存在性）
# ---------------------------------------------------------------------------


def check_references(client: Client, items: Sequence[dict]) -> list[str]:
    """批量查 incident / resource 是否存在。**只产 warning，不拦导入**。

    为什么只 warn：存在性校验是服务端的缺口（规范明说了），但把"查不到"直接变成
    阻断会把一次接口抖动变成"这批金标进不去"。所以查到了就报，查不到让人自己定。
    """
    warnings: list[str] = []
    incident_cache: dict[int, str] = {}
    resource_cache: dict[int, str] = {}
    for idx, item in enumerate(items):
        iid = int(item.get("incident_id") or 0)
        if iid and iid not in incident_cache:
            try:
                client.get_alert(iid)
                incident_cache[iid] = ""
            except ApiError as exc:
                incident_cache[iid] = "HTTP %s" % exc.status if exc.status else str(exc)
        if iid and incident_cache[iid]:
            warnings.append("items[%d].incident_id=%d 查不到（%s）" % (idx, iid, incident_cache[iid]))

        rid = int(item.get("resource_id") or 0)
        if rid and rid not in resource_cache:
            try:
                client.get_resource(rid)
                resource_cache[rid] = ""
            except ApiError as exc:
                resource_cache[rid] = "HTTP %s" % exc.status if exc.status else str(exc)
        if rid and resource_cache[rid]:
            warnings.append("items[%d].resource_id=%d 查不到（%s）" % (idx, rid, resource_cache[rid]))
    return warnings


# ---------------------------------------------------------------------------
# 执行
# ---------------------------------------------------------------------------


class Receipt:
    """导入回执（规范 §7 第 20 条：batch_id / written / duplicates / next_seq 一起归档）。"""

    def __init__(self, facet: str, dry_run: bool, source_file: str) -> None:
        self.data: dict[str, Any] = {
            "tool": "import_golden.py",
            "schema": "mechops.ai_eval.golden_import_receipt/v1",
            "generated_at": time.strftime("%Y-%m-%dT%H:%M:%S%z"),
            "facet": facet,
            "dry_run": dry_run,
            "source_file": source_file,
            "totals": {
                "items": 0,
                "validated": 0,
                "batches": 0,
                "written": 0,
                "skipped": 0,
                "duplicates": 0,
                "idempotent": 0,
                "single_endpoint": 0,
                "unroutable": 0,
            },
            "batches": [],
            "single_results": [],
            "unroutable": [],
            "warnings": [],
            "notes": [],
            "errors": [],
        }

    def add(self, key: str, value: int = 1) -> None:
        self.data["totals"][key] = self.data["totals"].get(key, 0) + value

    def warn(self, msg: str) -> None:
        self.data["warnings"].append(msg)

    def note(self, msg: str) -> None:
        self.data["notes"].append(msg)

    def error(self, msg: str) -> None:
        self.data["errors"].append(msg)

    def ok(self) -> bool:
        return not self.data["errors"]


def run_import(
    client: Client | None,
    facet: str,
    items: Sequence[dict],
    dry_run: bool,
    batch_size: int,
    receipt: Receipt,
    check_refs: bool,
) -> Receipt:
    """执行（或演练）一次导入。client 为 None 时只能 dry-run。"""
    receipt.add("items", len(items))
    receipt.add("validated", len(items))

    plan = plan_routes(facet, items)
    for note in plan.notes:
        receipt.note(note)
    receipt.add("unroutable", len(plan.unroutable))
    for idx, item in enumerate(plan.unroutable):
        receipt.data["unroutable"].append(
            {
                "entry_code": item.get("entry_code", ""),
                "question": item.get("question", ""),
                "reason": "no anchor + no entry_code",
            }
        )

    if check_refs and not dry_run and client is not None:
        for msg in check_references(client, items):
            receipt.warn(msg)

    # ---- 批量端点 ----
    if plan.batch_items:
        for i, part in enumerate(chunk(plan.batch_items, batch_size), start=1):
            entry: dict[str, Any] = {"index": i, "size": len(part)}
            if dry_run:
                entry["dry_run"] = True
            else:
                try:
                    started = time.time()
                    out = client.import_golden_cases(facet, [wire_item(i) for i in part])
                    entry["elapsed_ms"] = int((time.time() - started) * 1000)
                    entry["response"] = out
                    written = int((out or {}).get("written") or 0)
                    skipped = int((out or {}).get("skipped") or 0)
                    dups = int((out or {}).get("duplicates") or 0)
                    receipt.add("written", written)
                    receipt.add("skipped", skipped)
                    receipt.add("duplicates", dups)
                except ApiError as exc:
                    entry["error"] = str(exc)
                    receipt.error("batch %d 失败：%s" % (i, exc))
            receipt.data["batches"].append(entry)
            receipt.add("batches", 1)

    # ---- 单条端点（knowledge_qa 无锚点） ----
    for item in plan.single_items:
        code = item["entry_code"]
        result: dict[str, Any] = {"entry_code": code, "question": item.get("question", "")}
        if dry_run:
            result["dry_run"] = True
            result["expect_refusal"] = bool(item.get("expect_refusal"))
            receipt.add("single_planned", 1)
        else:
            try:
                out = client.import_knowledge_eval_case(code, item["question"], bool(item.get("expect_refusal")))
                result["response"] = out
                if int((out or {}).get("idempotent") and 1 or 0):
                    receipt.add("idempotent", 1)
                else:
                    receipt.add("written", int((out or {}).get("written") or 0))
                receipt.add("single_endpoint", 1)
            except ApiError as exc:
                result["error"] = str(exc)
                receipt.error("knowledge_qa 单条 %s 失败：%s" % (code, exc))
        receipt.data["single_results"].append(result)

    return receipt


def filter_by_confidence(items: Sequence[dict], wanted: set[str]) -> tuple[list[dict], int]:
    """按候选台账的 `confidence` 列筛选（种子阶段用）。

    为什么在这里筛而不是让人手工删 CSV 行：删完就没人知道删了哪些。这里筛完会在
    回执里写 `filtered_out=N`，被筛掉的行仍留在候选文件里供人工复核 —— 筛选是
    "这一批只导高置信度的"，不是"把它们从台账上抹掉"。
    没写 confidence 列的行在给了本参数时一律被筛掉（宁可少导，不导不确定的）。
    """
    if not wanted:
        return list(items), 0
    kept: list[dict] = []
    dropped = 0
    for item in items:
        conf = str((item.get("_ledger") or {}).get("confidence", "")).strip().lower()
        if conf and conf in wanted:
            kept.append(item)
        else:
            dropped += 1
    return kept, dropped


def build_arg_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        description="导入机电运维 AI 评测金标集（rootcause_cases / knowledge_qa）",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog=__doc__,
    )
    p.add_argument("--file", required=True, help="CSV 或 JSON 文件路径")
    p.add_argument(
        "--facet",
        default="",
        help="facet（%s）；留空则取文件里声明的 facet" % " / ".join(FACET_CLOSED_SET),
    )
    p.add_argument("--base-url", default="https://10.7.30.47", help="manager 基址（不含 /api/v1）")
    p.add_argument("--email", default="", help="登录邮箱（与 --token 二选一）")
    p.add_argument("--password", default="", help="登录密码")
    p.add_argument("--token", default="", help="已有 Bearer 令牌（跳过登录）")
    p.add_argument("--dry-run", action="store_true", help="只做本地校验与分批计划，不发写请求")
    p.add_argument(
        "--batch-size",
        type=int,
        default=IMPORT_MAX_BATCH,
        help="每批条数（1..%d，默认 %d）" % (IMPORT_MAX_BATCH, IMPORT_MAX_BATCH),
    )
    p.add_argument(
        "--no-check-refs",
        action="store_true",
        help="跳过 incident/resource 存在性预检（默认开启，只产生 warning）",
    )
    p.add_argument("--verify-tls", action="store_true", help="校验证书（47 自签证书默认不校）")
    p.add_argument(
        "--only-confidence",
        default="",
        help="只导入候选台账里 confidence 为该值（可逗号分隔）的行，例如 rule_confirmable；"
        "被筛掉的行留在候选文件里供人工复核",
    )
    p.add_argument("--out", default="", help="回执 JSON 落盘路径")
    return p


def main(argv: Sequence[str] | None = None) -> int:
    args = build_arg_parser().parse_args(argv)

    try:
        file_facet, items, warnings = read_items(args.file)
    except (OSError, ValidationError, json.JSONDecodeError) as exc:
        print("[FATAL] 读文件失败：%s" % exc, file=sys.stderr)
        return 1

    facet = (args.facet or file_facet or "").strip()
    if not facet:
        print("[FATAL] 没有 facet：用 --facet 指定，或在文件里写明 facet 列", file=sys.stderr)
        return 1

    receipt = Receipt(facet, args.dry_run, args.file)
    for w in warnings:
        receipt.warn(w)

    if args.only_confidence:
        wanted = {c.strip().lower() for c in args.only_confidence.split(",") if c.strip()}
        kept, dropped = filter_by_confidence(items, wanted)
        if dropped:
            receipt.add("filtered", dropped)
            receipt.note(
                "--only-confidence=%s 筛掉 %d 条（仍留在候选文件里，待人工复核）" % (args.only_confidence, dropped)
            )
        items = kept

    try:
        validate_all(facet, items)
    except ValidationError as exc:
        print("[FATAL] 本地预检未通过：%s" % exc, file=sys.stderr)
        receipt.error(str(exc))
        _emit(receipt, args, code=1)
        return 1

    client: Client | None = None
    if not args.dry_run:
        if args.batch_size > IMPORT_MAX_BATCH:
            print("[FATAL] --batch-size 不能超过 %d" % IMPORT_MAX_BATCH, file=sys.stderr)
            return 1
        client = Client(args.base_url, token=args.token or None, verify_tls=args.verify_tls)
        if not client.token:
            if not args.email or not args.password:
                print("[FATAL] 需要 --token 或 --email/--password", file=sys.stderr)
                return 1
            try:
                client.login(args.email, args.password)
            except ApiError as exc:
                print("[FATAL] 登录失败：%s" % exc, file=sys.stderr)
                receipt.error("login failed: %s" % exc)
                _emit(receipt, args, code=1)
                return 1

    run_import(
        client,
        facet,
        items,
        dry_run=args.dry_run,
        batch_size=args.batch_size,
        receipt=receipt,
        check_refs=not args.no_check_refs,
    )
    _emit(receipt, args, code=0 if receipt.ok() else 1)
    return 0 if receipt.ok() else 1


def _emit(receipt: Receipt, args: argparse.Namespace, code: int) -> None:
    data = receipt.data
    t = data["totals"]
    print("== import_golden ==")
    print("  file        : %s" % data["source_file"])
    print("  facet       : %s" % data["facet"])
    print("  dry_run     : %s" % ("YES（未写库）" if data["dry_run"] else "NO（已写库）"))
    print("  items       : %d（校验通过 %d）" % (t["items"], t["validated"]))
    if t.get("filtered"):
        print("  filtered    : %d（被 --only-confidence 筛掉）" % t["filtered"])
    print(
        "  batch       : %d 批 / written=%d skipped=%d duplicates=%d"
        % (t["batches"], t["written"], t["skipped"], t["duplicates"])
    )
    if t["single_endpoint"] or t["idempotent"]:
        print("  单条端点    : %d 次（幂等命中 %d）" % (t["single_endpoint"], t["idempotent"]))
    if t.get("single_planned"):
        print("  单条端点    : 计划 %d 次（dry-run，未发请求）" % t["single_planned"])
    if t["unroutable"]:
        print("  未路由      : %d 条（详见回执 unroutable）" % t["unroutable"])
    for w in data["warnings"][:20]:
        print("  [warn] %s" % w)
    if len(data["warnings"]) > 20:
        print("  [warn] ... 另有 %d 条，见回执" % (len(data["warnings"]) - 20))
    for n in data["notes"]:
        print("  [note] %s" % n)
    for e in data["errors"]:
        print("  [ERROR] %s" % e, file=sys.stderr)
    if args.out:
        with open(args.out, "w", encoding="utf-8") as fh:
            json.dump(data, fh, ensure_ascii=False, indent=2)
        print("  receipt     : %s" % args.out)
    print("  exit        : %d" % code)


if __name__ == "__main__":
    sys.exit(main())
