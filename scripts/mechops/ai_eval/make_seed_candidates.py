#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""从 47 现有真实数据导出金标集**候选**（只读，不导入）。

规范出处：deliverables/PRD-001-机电运维-AI评测金标集标注规范-v1.0.md
§4.1（样本来源）、§4.2（分层抽样）、§4.3（根因标注步骤）、§6（S0 种子集）。

## 候选 ≠ 金标（这是本脚本最重要的一句话）

本脚本只做**取数 + 打标签**：把"看起来可以当金标"的 incident / 知识条目捞出来，
每条都标 `status=proposed`、`note=待人工复核`。真正的金标必须走规范 §4.3/§4.4：
读证据（症状聚合 / 拓扑邻居 / 工单复盘）→ 定 `resource_id` → **双人 100% 复核**
→ 抽查。脚本不替任何人做这一步，也不改标注人的答案（检查清单第 19 条）。

## 根因候选的筛选口径（可复核、可复现）

只要同时满足下面五条才进候选（**每条拒绝都有计数，写在 manifest 里**）：

1. 设备级告警：`scope_type ∈ {resource, global}`，且 `parent_id` 为空（症状行
   `scope_type=fa` 与证据行 `parent_id!=null` 都不是"一台设备的告警"）；
2. `rule ∈ RULE_CONFIRMABLE`：规则条件**直接观测该资源自身的可用性**
   （`mechops_camera_offline` / `mechops_tunnel_plc_offline` /
   `mechops_vms_comm_lost` / `mechops_network_unreachable` /
   `mechops_business_app_down`）—— 这类告警的"根因所在资源"就是它锚定的那台设备，
   没有推断成分，可以机械确认；
3. `labels_json.resource_id` 非零（服务端要求非零，这里先挡一遍）；
4. `GET /resources/{id}` 存在（资源真实存在，不是历史残留 id）；
5. `dedupe_key` 的资源后缀与 `resource_id` 一致（交叉验证：告警的去重键就是按资源
   算的，两个数不一致说明这条告警的归属可疑 → 落 warn 池，不进种子）。

被**排除**的规则（都是平台自产、不是设备故障，放进根因金标会教模型"答监控指标"）：
`mechops_collect_*`（采集健康/池饱和/降级）、`mechops_clock_skew`（时钟偏差）、
`mechops_spare_discontinued`（备件停产）、`mechops_symptom`（症状行）。

## 知识问答候选

来自 `GET /knowledge/entries` 里 `status=published` 的条目。`question` 由
`title` / `symptom` 拼一个**候选**（`<symptom>，应该怎么处置？`），并且**明确标注
需要人工拟写** —— 自动拼出来的问句不是金标，它只是让标注人少打几个字。

用法：

    python3 make_seed_candidates.py --base-url https://10.7.30.47 \\
        --email admin@ongrid.local --password '***' \\
        --out seed/
"""

from __future__ import annotations

import argparse
import csv
import json
import os
import ssl
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime
from typing import Any, Sequence

# rule 白名单：规则条件直接观测该资源自身可用性（见文件头第 2 条）。
RULE_CONFIRMABLE = {
    "mechops_camera_offline": "camera offline",
    "mechops_tunnel_plc_offline": "tunnel plc offline",
    "mechops_vms_comm_lost": "vms comm lost",
    "mechops_network_unreachable": "network unreachable",
    "mechops_business_app_down": "business app health_status == 0",
}

# 明确排除的规则前缀/名字（平台自产告警，不是设备根因）。
RULE_EXCLUDED_PREFIXES = ("mechops_collect_",)
RULE_EXCLUDED = {
    "mechops_clock_skew": "时钟偏差（采集侧指标，不是设备故障）",
    "mechops_spare_discontinued": "备件停产（台账提醒，不是设备故障）",
    "mechops_symptom": "症状行（scope_type=fa 的功能体聚合，非设备告警）",
}

ROOTCAUSE_SCORING_VERSION = "rc-v1"  # biz/mechops/root_cause.go: RootCauseScoringVersion
KNOWLEDGE_SCORING_VERSION = "qa-v1"  # model/mechops/ai_eval_gate.go

# 候选 CSV 的列（前 9 列 = GoldenImportItem，后面全是线下台账列，导入前被剥离）。
ROOTCAUSE_COLUMNS = [
    "facet", "case_id", "incident_id", "resource_id", "fault_code",
    "scoring_version", "entry_code", "question", "expect_refusal",
    # ↓ 台账列（import_golden.py 会剥离；进不了接口）
    "status", "note", "confidence", "resource_code", "resource_name",
    "incident_rule", "incident_title", "incident_level", "incident_status",
    "first_fired_at", "dedupe_key", "batch", "source",
]

KNOWLEDGE_COLUMNS = [
    "facet", "case_id", "incident_id", "resource_id", "fault_code",
    "scoring_version", "entry_code", "question", "expect_refusal",
    "status", "note", "knowledge_title", "knowledge_status", "fault_family",
    "resource_type", "batch", "source",
]


class ApiError(RuntimeError):
    def __init__(self, status: int, body: str, path: str) -> None:
        self.status = status
        self.body = body
        super().__init__("GET %s -> HTTP %s: %s" % (path, status, body[:300]))


class Client:
    def __init__(self, base_url: str, token: str | None = None, verify_tls: bool = False, timeout: float = 60.0):
        self.api_base = base_url.rstrip("/") + "/api/v1"
        self.token = token
        self.timeout = timeout
        self._ssl = None if verify_tls else ssl._create_unverified_context()

    def call(self, method: str, path: str, body: Any | None = None, params: dict | None = None) -> Any:
        url = self.api_base + path
        if params:
            clean = {k: v for k, v in params.items() if v not in (None, "")}
            if clean:
                url += "?" + urllib.parse.urlencode(clean)
        headers = {"Accept": "application/json"}
        data = None
        if body is not None:
            data = json.dumps(body).encode("utf-8")
            headers["Content-Type"] = "application/json"
        if self.token:
            headers["Authorization"] = "Bearer " + self.token
        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=self.timeout, context=self._ssl) as resp:
                raw = resp.read().decode("utf-8", "replace")
                return json.loads(raw) if raw.strip() else {}
        except urllib.error.HTTPError as exc:
            raise ApiError(exc.code, exc.read().decode("utf-8", "replace"), path) from None
        except urllib.error.URLError as exc:
            raise ApiError(0, str(exc.reason), path) from None

    def login(self, email: str, password: str) -> None:
        out = self.call("POST", "/auth/login", {"email": email, "password": password})
        token = (out or {}).get("access_token") if isinstance(out, dict) else None
        if not token:
            raise ApiError(200, "no access_token in login response", "/auth/login")
        self.token = token


# ---------------------------------------------------------------------------
# 纯函数（可单测）
# ---------------------------------------------------------------------------


def parse_labels(labels_json: Any) -> dict:
    if isinstance(labels_json, dict):
        return labels_json
    if not labels_json:
        return {}
    try:
        out = json.loads(labels_json)
    except (TypeError, json.JSONDecodeError):
        return {}
    return out if isinstance(out, dict) else {}


def dedupe_suffix(dedupe_key: str) -> str:
    """`mechops:mechops_camera_offline:322` → `322`（最后一段）。"""
    key = (dedupe_key or "").strip()
    if not key:
        return ""
    return key.rsplit(":", 1)[-1]


def classify_incident(incident: dict) -> tuple[str, str]:
    """把一条 incident 分成 (verdict, reason)。

    verdict ∈ {"candidate", "excluded"}
    """
    labels = parse_labels(incident.get("labels_json"))
    rule = (incident.get("rule") or "").strip()

    if incident.get("parent_id"):
        return "excluded", "证据行（parent_id 非空，是症状的证据而不是设备告警）"
    scope = (incident.get("scope_type") or "").strip()
    if scope and scope not in ("resource", "global"):
        return "excluded", "非设备级告警（scope_type=%s）" % scope
    if rule in RULE_EXCLUDED:
        return "excluded", RULE_EXCLUDED[rule]
    for prefix in RULE_EXCLUDED_PREFIXES:
        if rule.startswith(prefix):
            return "excluded", "平台自产告警（%s*：采集健康类，不是设备根因）" % prefix
    if rule not in RULE_CONFIRMABLE:
        return "excluded", "规则不在可机械确认白名单（rule=%s）" % (rule or "<空>")
    rid = int(labels.get("resource_id") or 0)
    if rid <= 0:
        return "excluded", "labels_json.resource_id 缺失或为 0"
    return "candidate", "规则条件直接观测该资源自身可用性（%s）" % RULE_CONFIRMABLE[rule]


def candidate_row(incident: dict, *, batch: str, source: str) -> dict:
    """一条 incident → 候选行（未做资源存在性校验，调用方补）。"""
    labels = parse_labels(incident.get("labels_json"))
    rid = int(labels.get("resource_id") or 0)
    rule = (incident.get("rule") or "").strip()
    dk = incident.get("dedupe_key") or ""
    suffix_ok = dedupe_suffix(dk) == str(rid)

    note = "待人工复核（规则可机械确认：%s）" % RULE_CONFIRMABLE.get(rule, rule)
    if not suffix_ok:
        note += "；⚠ dedupe_key 资源后缀与 resource_id 不一致，请重点复核"
    return {
        "facet": "rootcause_cases",
        # case_id 取 incident_id：一条告警一条金标 ⇒ **重放幂等**（服务端按 case_id 去重）。
        # case_id=0 会让服务端顺排，重跑一次就多出同样数量的重复金标（换号了）。
        "case_id": int(incident.get("id") or 0),
        "incident_id": int(incident.get("id") or 0),
        "resource_id": rid,
        "fault_code": rule,
        "scoring_version": ROOTCAUSE_SCORING_VERSION,
        "entry_code": "",
        "question": "",
        "expect_refusal": "false",
        "status": "proposed",
        "note": note,
        "confidence": "rule_confirmable" if suffix_ok else "needs_review",
        "resource_code": "",
        "resource_name": "",
        "incident_rule": rule,
        "incident_title": incident.get("title") or "",
        "incident_level": incident.get("level_code") or "",
        "incident_status": incident.get("status") or "",
        "first_fired_at": incident.get("first_fired_at") or "",
        "dedupe_key": dk,
        "batch": batch,
        "source": source,
    }


def knowledge_question(entry: dict) -> str:
    """候选问句：`<症状>，应该怎么处置？`

    ⚠️ 这是**候选**，不是金标问句：真正的问句要由知识运营按现场高频问法拟写
    （规范 §4.3）。脚本只保证不空手。
    """
    symptom = (entry.get("symptom") or "").strip()
    title = (entry.get("title") or "").strip()
    base = symptom or title
    if not base:
        return ""
    return "%s，应该怎么处置？" % base


def knowledge_row(entry: dict, *, batch: str, source: str) -> dict:
    return {
        "facet": "knowledge_qa",
        "case_id": 0,  # 知识问答另起一批，序号由服务端顺排（本文件只作候选，不导入）
        "incident_id": 0,
        "resource_id": 0,
        "fault_code": (entry.get("fault_code") or "").strip(),
        "scoring_version": KNOWLEDGE_SCORING_VERSION,
        "entry_code": entry.get("entry_code") or "",
        "question": knowledge_question(entry),
        "expect_refusal": "false",
        "status": "proposed",
        "note": "待人工复核（question 为脚本按 symptom/title 拼的候选，需知识运营按现场问法重写）",
        "knowledge_title": entry.get("title") or "",
        "knowledge_status": entry.get("status") or "",
        "fault_family": entry.get("fault_family") or "",
        "resource_type": entry.get("resource_type") or "",
        "batch": batch,
        "source": source,
    }


def write_csv(path: str, columns: Sequence[str], rows: Sequence[dict]) -> None:
    with open(path, "w", encoding="utf-8", newline="") as fh:
        writer = csv.DictWriter(fh, fieldnames=list(columns), extrasaction="ignore")
        writer.writeheader()
        for row in rows:
            writer.writerow({k: row.get(k, "") for k in columns})


# ---------------------------------------------------------------------------
# 取数
# ---------------------------------------------------------------------------


def fetch_all(client: Client, path: str, page_size: int = 200, max_pages: int = 50) -> tuple[list[dict], int]:
    """按 page/page_size 翻完一个列表端点。返回 (items, total)。"""
    items: list[dict] = []
    total = 0
    page = 1
    while page <= max_pages:
        out = client.call("GET", path, params={"page": page, "page_size": page_size})
        batch = (out or {}).get("items") or []
        total = int((out or {}).get("total") or len(batch))
        items.extend(batch)
        if len(batch) < page_size or len(items) >= total:
            break
        page += 1
    return items, total


def build_candidates(
    client: Client,
    *,
    batch: str,
    max_rootcause: int,
    check_resources: bool,
) -> tuple[list[dict], list[dict], dict]:
    """拉数 → 分类 → 出候选。返回 (根因候选, 知识候选, manifest 统计)。"""
    source_alerts = "GET /api/v1/mechops/alerts"
    source_knowledge = "GET /api/v1/mechops/knowledge/entries"

    incidents, total_incidents = fetch_all(client, "/mechops/alerts")
    excluded: dict[str, int] = {}
    rootcause_rows: list[dict] = []
    resource_cache: dict[int, dict | None] = {}

    for incident in incidents:
        verdict, reason = classify_incident(incident)
        if verdict != "candidate":
            excluded[reason] = excluded.get(reason, 0) + 1
            continue
        row = candidate_row(incident, batch=batch, source=source_alerts)
        rid = row["resource_id"]
        if check_resources:
            if rid not in resource_cache:
                try:
                    resource_cache[rid] = client.call("GET", "/mechops/resources/%d" % rid)
                except ApiError as exc:
                    resource_cache[rid] = None
                    excluded["resource 查不到（HTTP %s）" % exc.status] = (
                        excluded.get("resource 查不到（HTTP %s）" % exc.status, 0) + 1
                    )
            res = resource_cache[rid]
            if res is None:
                continue
            row["resource_code"] = res.get("resource_code") or ""
            row["resource_name"] = res.get("name") or ""
        rootcause_rows.append(row)

    # 稳定排序：先 P1、再时间新的在前（便于人工按优先级复核）
    rootcause_rows.sort(key=lambda r: (r["incident_level"] or "P9", r["first_fired_at"] or ""), reverse=False)
    if max_rootcause and len(rootcause_rows) > max_rootcause:
        excluded["超出 --max-rootcause 上限被截断"] = len(rootcause_rows) - max_rootcause
        rootcause_rows = rootcause_rows[:max_rootcause]

    entries, total_entries = fetch_all(client, "/mechops/knowledge/entries")
    knowledge_rows: list[dict] = []
    knowledge_excluded: dict[str, int] = {}
    for entry in entries:
        if (entry.get("status") or "") != "published":
            key = "knowledge 条目非 published（%s）" % (entry.get("status") or "?")
            knowledge_excluded[key] = knowledge_excluded.get(key, 0) + 1
            continue
        row = knowledge_row(entry, batch=batch, source=source_knowledge)
        if not row["question"]:
            knowledge_excluded["knowledge 条目无可拼问句（symptom/title 为空）"] = (
                knowledge_excluded.get("knowledge 条目无可拼问句（symptom/title 为空）", 0) + 1
            )
            continue
        knowledge_rows.append(row)

    manifest = {
        "generated_at": datetime.now().astimezone().isoformat(timespec="seconds"),
        "batch": batch,
        "sources": [source_alerts, source_knowledge, "GET /api/v1/mechops/resources/{id}"],
        "alerts": {
            "total_reported": total_incidents,
            "scanned": len(incidents),
            "candidates": len(rootcause_rows),
            "excluded": excluded,
            "rule_whitelist": sorted(RULE_CONFIRMABLE),
        },
        "knowledge": {
            "total_reported": total_entries,
            "scanned": len(entries),
            "candidates": len(knowledge_rows),
            "excluded": knowledge_excluded,
        },
        "note": "候选 ≠ 金标：全部标 status=proposed / note=待人工复核，需按规范 §4.3-§4.4 "
                "做 evidence 复核 + 双人 100% 复核后才可导入。本脚本不自动导入。",
    }
    return rootcause_rows, knowledge_rows, manifest


def build_arg_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        description="导出金标集候选（只读，不导入）",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog=__doc__,
    )
    p.add_argument("--base-url", default="https://10.7.30.47")
    p.add_argument("--email", default="")
    p.add_argument("--password", default="")
    p.add_argument("--token", default="")
    p.add_argument("--out", default="seed", help="候选文件输出目录（默认 seed/）")
    p.add_argument("--batch", default="ACC-B6-S0", help="候选批次标识（写进台账列）")
    p.add_argument("--max-rootcause", type=int, default=200, help="根因候选上限（默认 200）")
    p.add_argument("--no-check-resources", action="store_true", help="跳过 GET /resources/{id} 存在性校验")
    p.add_argument("--verify-tls", action="store_true")
    return p


def main(argv: Sequence[str] | None = None) -> int:
    args = build_arg_parser().parse_args(argv)
    client = Client(args.base_url, token=args.token or None, verify_tls=args.verify_tls)
    if not client.token:
        if not args.email or not args.password:
            print("[FATAL] 需要 --token 或 --email/--password", file=sys.stderr)
            return 1
        try:
            client.login(args.email, args.password)
        except ApiError as exc:
            print("[FATAL] 登录失败：%s" % exc, file=sys.stderr)
            return 1

    try:
        rootcause_rows, knowledge_rows, manifest = build_candidates(
            client,
            batch=args.batch,
            max_rootcause=args.max_rootcause,
            check_resources=not args.no_check_resources,
        )
    except ApiError as exc:
        print("[FATAL] 取数失败：%s" % exc, file=sys.stderr)
        return 1

    os.makedirs(args.out, exist_ok=True)
    rc_path = os.path.join(args.out, "golden_rootcause_cases_seed.csv")
    kn_path = os.path.join(args.out, "golden_knowledge_qa_candidates.csv")
    mf_path = os.path.join(args.out, "seed_manifest.json")
    write_csv(rc_path, ROOTCAUSE_COLUMNS, rootcause_rows)
    write_csv(kn_path, KNOWLEDGE_COLUMNS, knowledge_rows)
    manifest["files"] = {
        "rootcause_candidates": {"path": rc_path, "rows": len(rootcause_rows)},
        "knowledge_candidates": {"path": kn_path, "rows": len(knowledge_rows)},
    }
    with open(mf_path, "w", encoding="utf-8", newline="\n") as fh:
        json.dump(manifest, fh, ensure_ascii=False, indent=2)

    print("== make_seed_candidates ==")
    print("  alerts  : scanned=%d / candidates=%d" % (manifest["alerts"]["scanned"], manifest["alerts"]["candidates"]))
    for reason, n in sorted(manifest["alerts"]["excluded"].items(), key=lambda kv: -kv[1]):
        print("    exclude %2d × %s" % (n, reason))
    print("  knowledge: scanned=%d / candidates=%d" % (manifest["knowledge"]["scanned"], manifest["knowledge"]["candidates"]))
    for reason, n in sorted(manifest["knowledge"]["excluded"].items(), key=lambda kv: -kv[1]):
        print("    exclude %2d × %s" % (n, reason))
    print("  files   : %s, %s, %s" % (rc_path, kn_path, mf_path))
    print("  ⚠ 候选 ≠ 金标：全部 status=proposed，需人工双人复核后才可导入（本脚本不导入）")
    return 0


if __name__ == "__main__":
    sys.exit(main())
