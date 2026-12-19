#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""生成机电运维 AI 评测报告（金标规模 + 根因质量 + 归并影子）。

规范出处：deliverables/PRD-001-机电运维-AI评测金标集标注规范-v1.0.md §4.7（报告六条）。

## 这份报告只做一件事：**把接口的原话搬进 markdown，不做二次加工**

三条纪律（照抄规范，也照抄代码里的口径）：
  1. **不造数**：接口给 `null` 就写 `null`（"不可计算"），不写成 0；
  2. **不改写口径**：`verdict` / `verdict_reason` 原样透出（`unverified` 就是
     `unverified`，不写"接近达标"）；
  3. **`degraded` 必须显式写出**（今天两条模型都是 shadow ⇒ 恒 true），这是产品
     设计 §7.2 的硬要求，不是可选装饰。

## 窗口

`/ai-eval/merge/shadow`、`/ai-eval/root-cause/quality` 单次窗口 **≤168h**（超则
400 —— 避免撞 5 万行扫描上限后给一个有偏比率）。所以默认窗口取最近 24h；
`--days` 超过 7 天时自动按 ≤168h 分段取数，并把每段都列出来（累计判断交给人，
不在这里做加权合并 —— 那会造出一个接口没有的数字）。

用法：

    python3 eval_report.py --base-url https://10.7.30.47 \\
        --email admin@ongrid.local --password '***' \\
        --days 1 --out ../../../deliverables/acc --name B6-ai-eval-report
"""

from __future__ import annotations

import argparse
import json
import os
import ssl
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timedelta, timezone
from typing import Any, Sequence

MAX_WINDOW_HOURS = 168  # biz/mechops: ShadowMaxWindow
DEFAULT_WINDOW_HOURS = 24

# 每面金标的产出方式（规范 §2.1 原文口径），只用于"怎么补"那一节的说明文字。
HOW_TO_FILL = {
    "alert_labels": "值班员关单时答三问（is_true / root_cause_confirmed / rework）；只数 is_true ∈ {true,false} 的行；**接口拒绝录入**（不可灌库）",
    "rootcause_cases": "`POST /ai-eval/golden-cases`；一条 incident → 一个标准答案 resource_id；需双人 100% 复核（规范 §4.4）",
    "knowledge_qa": "单条：`POST /knowledge/entries/{code}/eval-cases`（条目须 published）；批量仅用于有 incident 锚点的成批补录",
}

# 补齐路径：这几步是规范里的动作，工具不代做（第 19 条：工具不得替人改答案）。
FILL_STEPS = [
    "**抽样**（规范 §4.2）：按故障族 × 设备类型分层，每格 ≥10 条、单层 ≤40%、跨 ≥3 个月 ≥2 个中心、≥10% 反例（根因不在告警设备本身）。手工随手抓一批不算抽样。",
    "**标注**（规范 §4.3）：读证据（症状聚合 / 拓扑邻居 / 近期变更 / 工单复盘）→ 定 `resource_id`（根因所在资源，不是「报警的那台」）→ 填 `fault_code` / `scoring_version`。",
    "**复核**（规范 §4.4）：根因案例第二人 100% 复核 + 算法/QA 抽 20%；知识问答第二人 100% 复核 question 与 entry_code 是否对应 + 抽 10%；一致率 <85% 的批次不进门槛。",
    "**入库**：用本目录的 `import_golden.py` 导入（先 `--dry-run`，再正式导入并保留回执 JSON 归档）。",
    "**重跑本报告**：`eval_report.py` → 看 `verdict` 是否脱离 `metric_below_target`；未脱离就继续补，不要改口径。",
]


# ---------------------------------------------------------------------------
# HTTP
# ---------------------------------------------------------------------------


class Call:
    """一次接口调用的记录（报告里的"接口状态摘要"就是这些行）。"""

    def __init__(self, name: str, method: str, path: str) -> None:
        self.name = name
        self.method = method
        self.path = path
        self.status: int | None = None
        self.elapsed_ms = 0
        self.error = ""
        self.payload: Any = None

    def as_dict(self) -> dict:
        return {
            "name": self.name,
            "method": self.method,
            "path": self.path,
            "status": self.status,
            "elapsed_ms": self.elapsed_ms,
            "error": self.error,
        }


class Client:
    def __init__(self, base_url: str, token: str | None = None, verify_tls: bool = False, timeout: float = 120.0):
        self.api_base = base_url.rstrip("/") + "/api/v1"
        self.token = token
        self.timeout = timeout
        self._ssl = None if verify_tls else ssl._create_unverified_context()

    def get(self, name: str, path: str, params: dict | None = None) -> Call:
        call = Call(name, "GET", path)
        url = self.api_base + path
        if params:
            clean = {k: v for k, v in params.items() if v not in (None, "")}
            if clean:
                url += "?" + urllib.parse.urlencode(clean)
        headers = {"Accept": "application/json"}
        if self.token:
            headers["Authorization"] = "Bearer " + self.token
        req = urllib.request.Request(url, headers=headers, method="GET")
        started = time.time()
        try:
            with urllib.request.urlopen(req, timeout=self.timeout, context=self._ssl) as resp:
                call.status = resp.status
                raw = resp.read().decode("utf-8", "replace")
                call.payload = _maybe_json(raw)
        except urllib.error.HTTPError as exc:
            call.status = exc.code
            call.error = exc.read().decode("utf-8", "replace")[:500]
        except urllib.error.URLError as exc:
            call.status = 0
            call.error = str(exc.reason)
        call.elapsed_ms = int((time.time() - started) * 1000)
        return call

    def post(self, name: str, path: str, body: Any) -> Call:
        call = Call(name, "POST", path)
        url = self.api_base + path
        headers = {"Accept": "application/json", "Content-Type": "application/json"}
        if self.token:
            headers["Authorization"] = "Bearer " + self.token
        req = urllib.request.Request(
            url, data=json.dumps(body).encode("utf-8"), headers=headers, method="POST"
        )
        started = time.time()
        try:
            with urllib.request.urlopen(req, timeout=self.timeout, context=self._ssl) as resp:
                call.status = resp.status
                call.payload = _maybe_json(resp.read().decode("utf-8", "replace"))
        except urllib.error.HTTPError as exc:
            call.status = exc.code
            call.error = exc.read().decode("utf-8", "replace")[:500]
        except urllib.error.URLError as exc:
            call.status = 0
            call.error = str(exc.reason)
        call.elapsed_ms = int((time.time() - started) * 1000)
        return call

    def login(self, email: str, password: str) -> None:
        call = self.post("auth.login", "/auth/login", {"email": email, "password": password})
        token = (call.payload or {}).get("access_token") if isinstance(call.payload, dict) else None
        if call.status != 200 or not token:
            raise RuntimeError("登录失败：HTTP %s %s" % (call.status, call.error))
        self.token = token


def _maybe_json(raw: str) -> Any:
    raw = raw.strip()
    if not raw:
        return {}
    try:
        return json.loads(raw)
    except json.JSONDecodeError:
        return {"_raw": raw}


# ---------------------------------------------------------------------------
# 窗口
# ---------------------------------------------------------------------------


def parse_ts(text: str) -> datetime:
    """解析时间参数：unix 秒 / RFC3339 / 无时区的 ISO（按本地时区解释）。"""
    text = text.strip()
    if text.isdigit():
        return datetime.fromtimestamp(int(text), tz=timezone.utc).astimezone()
    try:
        dt = datetime.fromisoformat(text.replace("Z", "+00:00"))
    except ValueError:
        raise SystemExit("时间格式不认识：%r（用 RFC3339 或 unix 秒）" % text) from None
    if dt.tzinfo is None:
        dt = dt.astimezone()
    return dt


def build_window(days: float, from_text: str, to_text: str, now: datetime | None = None) -> tuple[datetime, datetime]:
    now = now or datetime.now().astimezone()
    to = parse_ts(to_text) if to_text else now
    if from_text:
        start = parse_ts(from_text)
    else:
        start = to - timedelta(days=days or 1)
    if not to > start:
        raise SystemExit("窗口不成立：to 必须晚于 from")
    return start, to


def split_window(start: datetime, end: datetime, max_hours: int = MAX_WINDOW_HOURS) -> list[tuple[datetime, datetime]]:
    """把窗口切成 ≤max_hours 的连续段（接口硬约束，超了 400）。"""
    segments: list[tuple[datetime, datetime]] = []
    cursor = start
    step = timedelta(hours=max_hours)
    while cursor < end:
        nxt = min(cursor + step, end)
        segments.append((cursor, nxt))
        cursor = nxt
    return segments or [(start, end)]


def rfc3339(dt: datetime) -> str:
    return dt.isoformat(timespec="seconds")


# ---------------------------------------------------------------------------
# 报告渲染（**只搬运，不加工**）
# ---------------------------------------------------------------------------


def _v(value: Any, dash: str = "—") -> str:
    """空值渲染：None → `null`（JSON 语义，不是 0，也不是破折号）。"""
    if value is None:
        return "`null`"
    if isinstance(value, bool):
        return "true" if value else "false"
    if value == "":
        return dash
    return str(value)


def render_markdown(report: dict) -> str:
    lines: list[str] = []
    a = lines.append

    a("# 机电运维 AI 评测报告（%s）" % report["name"])
    a("")
    a("- 生成时间：`%s`" % report["generated_at"])
    a("- 数据来源：`%s`" % report["base_url"])
    a("- 窗口：`%s` → `%s`（%s）" % (report["window"]["from"], report["window"]["to"], report["window"]["note"]))
    a("- 工具：`scripts/mechops/ai_eval/eval_report.py`（只搬运接口读数，不做二次加工）")
    a("- 判定口径来源：`internal/manager/model/mechops/ai_eval_gate.go`、`ai_eval.go`、`biz/mechops/ai_eval_uc.go`")
    a("")

    # ---- 0. 一句话结论（三态，不写"基本通过"）----
    a("## 0 结论（逐面三态，仅 pass / fail / unverified）")
    a("")
    a("| 面 | 读数 | verdict | verdict_reason |")
    a("|---|---|---|---|")
    g = report.get("golden_cases")
    if g:
        for f in g.get("facets", []):
            a(
                "| 金标规模 · %s | actual=%s / min=%s / target=%s | **%s** | `%s` |"
                % (f.get("facet"), _v(f.get("actual")), _v(f.get("min")), _v(f.get("target")),
                   _v(f.get("verdict")), _v(f.get("verdict_reason")))
            )
    else:
        a("| 金标规模 | 接口失败 | — | — |")
    for seg in report.get("root_cause_quality", []):
        t5 = (seg.get("payload") or {}).get("top5") or {}
        a(
            "| 根因 Top-5 命中率（%s） | cases=%s / hits=%s / hit_rate_bp=%s | **%s** | `%s` |"
            % (seg.get("label", ""), _v(t5.get("cases")), _v(t5.get("hits")), _v(t5.get("hit_rate_bp")),
               _v(t5.get("verdict")), _v(t5.get("verdict_reason")))
        )
    for seg in report.get("merge_shadow", []):
        p = seg.get("payload") or {}
        comp = p.get("compression") or {}
        a(
            "| 归并压缩比（%s） | fa_scoped_bp=%s / target=%s | **%s** | `%s` |"
            % (seg.get("label", ""), _v(comp.get("fa_scoped_bp")), _v(comp.get("target_bp")),
               _v(comp.get("verdict")), _v(comp.get("verdict_reason")))
        )
        mm = p.get("mis_merge") or {}
        a(
            "| 归并误合并率（%s） | ratio_bp=%s（labeled=%s，需 ≥%s） | **%s** | `%s` |"
            % (seg.get("label", ""), _v(mm.get("ratio_bp")), _v(mm.get("labeled_incidents")),
               _v(mm.get("min_labels")), _v(mm.get("verdict")), _v(mm.get("verdict_reason")))
        )
    a("")

    # ---- 1. 接口状态摘要 ----
    a("## 1 接口状态摘要")
    a("")
    a("| 接口 | 方法 | 路径 | HTTP | 耗时(ms) | 备注 |")
    a("|---|---|---|---|---|---|")
    for c in report["calls"]:
        a("| %s | %s | `%s` | %s | %s | %s |" % (
            c["name"], c["method"], c["path"], _v(c["status"]), _v(c["elapsed_ms"]),
            ("失败：" + c["error"][:160].replace("|", "/").replace("\n", " ")) if c["error"] else "ok",
        ))
    a("")

    # ---- 2. 金标规模 ----
    a("## 2 金标规模（`GET /ai-eval/golden-cases` 实测）")
    a("")
    if g:
        a("| facet | actual | min（证明门槛） | target（§7.2 目标） | present | verdict | verdict_reason |")
        a("|---|---|---|---|---|---|---|")
        for f in g.get("facets", []):
            a("| `%s` | %s | %s | %s | %s | **%s** | `%s` |" % (
                f.get("facet"), _v(f.get("actual")), _v(f.get("min")), _v(f.get("target")),
                _v(f.get("present")), _v(f.get("verdict")), _v(f.get("verdict_reason")),
            ))
        a("")
        a("- 合计 total = %s（三面实测条数之和，非门槛分子）" % _v(g.get("total")))
        for f in g.get("facets", []):
            if f.get("note"):
                a("- `%s` 口径：%s" % (f.get("facet"), f["note"]))
    else:
        a("接口失败，见 §1。")
    a("")

    # ---- 3. 根因质量 ----
    a("## 3 根因质量（`GET /ai-eval/root-cause/quality`）")
    a("")
    if not report.get("root_cause_quality"):
        a("接口失败，见 §1。")
    for seg in report.get("root_cause_quality", []):
        p = seg.get("payload") or {}
        a("### %s（`%s` → `%s`）" % (seg.get("label", ""), seg.get("from", ""), seg.get("to", "")))
        a("")
        if seg.get("error"):
            a("接口失败：`%s`" % seg["error"])
            a("")
            continue
        params = p.get("params") or {}
        samples = p.get("samples") or {}
        t5 = p.get("top5") or {}
        gs = p.get("golden_set") or {}
        a("| 项 | 值 |")
        a("|---|---|")
        a("| 目标 Top-5 命中率 | %s‰ |" % _v(params.get("target_top5_bp")))
        a("| samples_per_run | %s |" % _v(params.get("samples_per_run")))
        a("| min_golden_cases | %s |" % _v(params.get("min_golden_cases")))
        a("| 金标集 cases（本次可评） | %s（present=%s，scoring_version=`%s`） |" % (
            _v(gs.get("cases")), _v(gs.get("present")), _v(gs.get("scoring_version"))))
        a("| 样本 | requested=%s / evaluated=%s / failed=%s |" % (
            _v(samples.get("requested")), _v(samples.get("evaluated")), _v(samples.get("failed"))))
        a("| Top-5 | cases=%s / hits=%s / hit_rate_bp=%s |" % (
            _v(t5.get("cases")), _v(t5.get("hits")), _v(t5.get("hit_rate_bp"))))
        a("| **verdict / reason** | **%s** / `%s` |" % (_v(t5.get("verdict")), _v(t5.get("verdict_reason"))))
        a("| truncated | %s |" % _v(p.get("truncated")))
        rec = p.get("recompute") or {}
        a("| 贡献值可复算 | checked=%s / ok=%s / mismatched=%s → %s（%s） |" % (
            _v(rec.get("checked")), _v(rec.get("ok")), _v(rec.get("mismatched")),
            _v(rec.get("verdict")), _v(rec.get("verdict_reason"))))
        ev = p.get("evidence") or {}
        a("| 无出处结论 | candidates=%s / missing_evidence_rows=%s → %s（%s） |" % (
            _v(ev.get("candidates")), _v(ev.get("missing_evidence_rows")),
            _v(ev.get("verdict")), _v(ev.get("verdict_reason"))))
        a("")
        notes = p.get("notes") or []
        for n in notes:
            a("- 说明：%s" % n)
        if notes:
            a("")

    # ---- 4. 归并影子 ----
    a("## 4 归并影子（`GET /ai-eval/merge/shadow`）")
    a("")
    if not report.get("merge_shadow"):
        a("接口失败，见 §1。")
    for seg in report.get("merge_shadow", []):
        p = seg.get("payload") or {}
        a("### %s（`%s` → `%s`）" % (seg.get("label", ""), seg.get("from", ""), seg.get("to", "")))
        a("")
        if seg.get("error"):
            a("接口失败：`%s`" % seg["error"])
            a("")
            continue
        counts = p.get("counts") or {}
        comp = p.get("compression") or {}
        p1 = p.get("p1") or {}
        mm = p.get("mis_merge") or {}
        shadow = p.get("shadow") or {}
        cmp_ = p.get("comparison") or {}
        a("| 项 | 值 |")
        a("|---|---|")
        a("| counts | incidents=%s / fa_attributed=%s / fa_unassigned=%s / clusters=%s |" % (
            _v(counts.get("incidents")), _v(counts.get("fa_attributed")),
            _v(counts.get("fa_unassigned")), _v(counts.get("clusters"))))
        a("| 压缩比 | overall=%s‰ / fa_scoped=%s‰ / target=%s‰ / meets_target=%s |" % (
            _v(comp.get("overall_bp")), _v(comp.get("fa_scoped_bp")),
            _v(comp.get("target_bp")), _v(comp.get("meets_target"))))
        a("| **压缩比 verdict** | **%s** / `%s` |" % (_v(comp.get("verdict")), _v(comp.get("verdict_reason"))))
        a("| P1 不隐藏 | incidents_with_p1=%s / clusters_with_p1=%s / p1_hidden=%s → %s（%s） |" % (
            _v(p1.get("incidents_with_p1")), _v(p1.get("clusters_with_p1")),
            _v(p1.get("p1_hidden")), _v(p1.get("verdict")), _v(p1.get("verdict_reason"))))
        a("| 误合并率 | labeled_incidents=%s / labeled_clusters=%s / ratio_bp=%s / min_labels=%s |" % (
            _v(mm.get("labeled_incidents")), _v(mm.get("labeled_clusters")),
            _v(mm.get("ratio_bp")), _v(mm.get("min_labels"))))
        a("| **误合并 verdict** | **%s** / `%s` |" % (_v(mm.get("verdict")), _v(mm.get("verdict_reason"))))
        a("| 影子阶段 | stage=`%s` / elapsed_days=%s / shadow_min_days=%s / days_with_data=%s / ready_to_unwind=%s |" % (
            _v(shadow.get("stage")), _v(shadow.get("elapsed_days")), _v(shadow.get("shadow_min_days")),
            _v(shadow.get("days_with_data")), _v(shadow.get("ready_to_unwind"))))
        a("| 对照（T-18 症状收敛比） | symptom_formal_ratio_bp=%s（与压缩比口径不同，不得相加/互替） |" % _v(cmp_.get("symptom_formal_ratio_bp")))
        a("| truncated | %s |" % _v(p.get("truncated")))
        a("")
        for n in (p.get("notes") or []):
            a("- 说明：%s" % n)
        if p.get("notes"):
            a("")

    # ---- 5. 模型与 degraded ----
    a("## 5 模型与 `degraded` 显式标注")
    a("")
    models = report.get("models")
    if models and models.get("items"):
        a("| model_code | kind | stage | enabled | **degraded** | degrade_reason | 闸门阻塞 reason |")
        a("|---|---|---|---|---|---|---|")
        for m in models["items"]:
            gate = m.get("gate") or {}
            a("| `%s` | %s | %s | %s | **%s** | `%s` | `%s` |" % (
                m.get("model_code"), _v(m.get("kind")), _v(m.get("stage")), _v(m.get("enabled")),
                _v(m.get("degraded")), _v(m.get("degrade_reason")), _v(gate.get("block_reason")),
            ))
        a("")
        a("> `degraded = !(stage == \"active\" && enabled)`（`mechops.DegradedOf`）。今天两条模型都是")
        a("> `shadow` ⇒ **`degraded=true`、`degrade_reason=stage_not_active`**：AI 结论一条都没有生效。")
        a("> 这是事实，不是 bug；报告不得省略这一节。")
    else:
        a("模型列表接口失败，见 §1。")
    a("")

    # ---- 6. 距离门槛与补齐路径 ----
    a("## 6 距离门槛还差多少（规范 §6 里程碑）")
    a("")
    if g and g.get("facets"):
        a("| facet | actual | min（证明门槛） | 距 min 还差 | target（§7.2 目标） | 距 target 还差 | 产出方式 |")
        a("|---|---|---|---|---|---|---|")
        for f in g.get("facets", []):
            actual = int(f.get("actual") or 0)
            mn = int(f.get("min") or 0)
            tg = int(f.get("target") or 0)
            a("| `%s` | %d | %d | **%d** | %d | **%d** | %s |" % (
                f.get("facet"), actual, mn, max(mn - actual, 0), tg, max(tg - actual, 0),
                HOW_TO_FILL.get(f.get("facet"), "—"),
            ))
        a("")
        a("补齐的**动作**按规范执行，本工具与报告都不代做：")
        a("")
        for step in FILL_STEPS:
            a("- %s" % step)
    else:
        a("金标规模接口失败，无法计算缺口。")
    a("")

    # ---- 7. 限制声明 ----
    a("## 7 限制声明（规范 §4.7 第 5/6 条）")
    a("")
    for item in report.get("limitations", []):
        a("- %s" % item)
    a("")
    a("---")
    a("")
    a("生成工具：`scripts/mechops/ai_eval/eval_report.py`；JSON 版本与本文件同批生成（同目录同名 `.json`）。")
    a("")
    return "\n".join(lines)


def default_limitations(report: dict) -> list[str]:
    """如实写出本次读数的限制。**不写"接近达标"这类措辞。**"""
    out: list[str] = []
    g = report.get("golden_cases") or {}
    for f in g.get("facets", []):
        if f.get("verdict") != "pass":
            out.append(
                "金标面 `%s`：actual=%s < min=%s ⇒ verdict=`%s`、verdict_reason=`%s`。"
                "未达门槛一律按 `unverified` / `fail` 交付，不得表述为「基本达标」。"
                % (f.get("facet"), _v(f.get("actual")), _v(f.get("min")),
                   _v(f.get("verdict")), _v(f.get("verdict_reason")))
            )
    golden_cases_total = sum(
        (f.get("actual") or 0) for f in (g.get("facets") or []) if f.get("facet") == "rootcause_cases"
    )
    for seg in report.get("root_cause_quality", []):
        p = seg.get("payload") or {}
        t5 = p.get("top5") or {}
        gs = p.get("golden_set") or {}
        if (gs.get("cases") or 0) > 0 and (t5.get("cases") or 0) == 0:
            out.append(
                "根因 Top-5（%s）：金标集里有 %s 条根因案例，但本次被判的样本（最近 %s 条告警）里"
                "没有一条落在金标案例上 ⇒ `top5.cases=0`。这不是「命中率 0%%」，是**这批样本没法用金标评**："
                "金标要覆盖到抽样窗口里的告警，命中率才有意义。"
                % (seg.get("label", ""), _v(gs.get("cases")), _v((p.get("samples") or {}).get("requested")))
            )
        if t5.get("verdict") != "pass":
            extra = ""
            if t5.get("verdict_reason") == "truncated_window":
                extra = "（窗口被截断：`hit_rate_bp` 只是下界，下界不能判达标）"
            if t5.get("verdict_reason") == "no_samples":
                extra = "（窗口内没有可评样本：`cases=0` 不是 0% 命中率）"
            out.append(
                "根因 Top-5（%s）：verdict=`%s`、verdict_reason=`%s`%s。"
                % (seg.get("label", ""), _v(t5.get("verdict")), _v(t5.get("verdict_reason")), extra)
            )
    for seg in report.get("merge_shadow", []):
        p = seg.get("payload") or {}
        mm = p.get("mis_merge") or {}
        if mm.get("verdict") != "pass":
            out.append(
                "归并误合并率（%s）：labeled_incidents=%s，未达证明下限 %s ⇒ `%s`（%s）；"
                "该读数在补齐标注前不具备判定力。"
                % (seg.get("label", ""), _v(mm.get("labeled_incidents")), _v(mm.get("min_labels")),
                   _v(mm.get("verdict")), _v(mm.get("verdict_reason")))
            )
    if report["window"]["note"].startswith("分段"):
        out.append(
            "本次窗口超过接口硬上限 168h，已按段取数并逐段列出；**不做加权合并** —— "
            "合并后的数字接口没有给出，自行加权等于造数。"
        )
    failed = [c for c in report["calls"] if c["error"]]
    if failed:
        out.append(
            "有 %d 个接口调用失败（见 §1），相应小节读数为空 —— 不是「无问题」，是「没取到」。"
            % len(failed)
        )
    out.append(
        "`degraded=true`（两条模型均 shadow）：AI 结论未生效，本报告的全部指标仅作影子期观测。"
    )
    return out


# ---------------------------------------------------------------------------
# 组装
# ---------------------------------------------------------------------------


def collect(args: argparse.Namespace) -> dict:
    client = Client(args.base_url, token=args.token or None, verify_tls=args.verify_tls)
    if not client.token:
        if not args.email or not args.password:
            raise SystemExit("需要 --token 或 --email/--password")
        client.login(args.email, args.password)

    start, end = build_window(args.days, args.from_, args.to)
    segments = split_window(start, end)
    segmented = len(segments) > 1
    note = (
        "分段：%d 段（接口单次窗口 ≤%dh）" % (len(segments), MAX_WINDOW_HOURS)
        if segmented
        else "单段（≤%dh）" % MAX_WINDOW_HOURS
    )

    calls: list[Call] = []

    golden = client.get("golden-cases", "/mechops/ai-eval/golden-cases")
    calls.append(golden)

    models = client.get("models", "/mechops/ai-eval/models")
    calls.append(models)

    quality_segments: list[dict] = []
    for idx, (seg_from, seg_to) in enumerate(segments, start=1):
        params = {"from": rfc3339(seg_from), "to": rfc3339(seg_to)}
        if args.samples:
            params["samples"] = args.samples
        call = client.get("root-cause/quality#%d" % idx, "/mechops/ai-eval/root-cause/quality", params)
        calls.append(call)
        quality_segments.append(
            {
                "label": "段 %d/%d" % (idx, len(segments)) if segmented else "全窗口",
                "from": rfc3339(seg_from),
                "to": rfc3339(seg_to),
                "payload": call.payload if not call.error else None,
                "error": call.error,
            }
        )

    merge_segments: list[dict] = []
    for idx, (seg_from, seg_to) in enumerate(segments, start=1):
        call = client.get(
            "merge/shadow#%d" % idx,
            "/mechops/ai-eval/merge/shadow",
            {"from": rfc3339(seg_from), "to": rfc3339(seg_to)},
        )
        calls.append(call)
        merge_segments.append(
            {
                "label": "段 %d/%d" % (idx, len(segments)) if segmented else "全窗口",
                "from": rfc3339(seg_from),
                "to": rfc3339(seg_to),
                "payload": call.payload if not call.error else None,
                "error": call.error,
            }
        )

    report: dict[str, Any] = {
        "tool": "eval_report.py",
        "schema": "mechops.ai_eval.eval_report/v1",
        "name": args.name or "AI评测报告-%s" % datetime.now().strftime("%Y%m%d"),
        "generated_at": datetime.now().astimezone().isoformat(timespec="seconds"),
        "base_url": args.base_url,
        "window": {"from": rfc3339(start), "to": rfc3339(end), "note": note, "segments": len(segments)},
        "calls": [c.as_dict() for c in calls],
        "golden_cases": None if golden.error else golden.payload,
        "models": None if models.error else models.payload,
        "root_cause_quality": quality_segments,
        "merge_shadow": merge_segments,
    }
    report["limitations"] = default_limitations(report)
    return report


def build_arg_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        description="生成机电运维 AI 评测报告（markdown + json）",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog=__doc__,
    )
    p.add_argument("--base-url", default="https://10.7.30.47")
    p.add_argument("--email", default="")
    p.add_argument("--password", default="")
    p.add_argument("--token", default="")
    p.add_argument("--days", type=float, default=1.0, help="窗口天数（从 to 往前推，默认 1 天）")
    p.add_argument("--from", dest="from_", default="", help="窗口起点（RFC3339 或 unix 秒）")
    p.add_argument("--to", default="", help="窗口终点（默认 now）")
    p.add_argument("--samples", type=int, default=0, help="root-cause/quality 的 samples（正整数，留空用服务端默认）")
    p.add_argument("--out", default=".", help="输出目录")
    p.add_argument("--name", default="", help="文件名（不带后缀），默认 AI评测报告-YYYYMMDD")
    p.add_argument("--verify-tls", action="store_true")
    return p


def main(argv: Sequence[str] | None = None) -> int:
    args = build_arg_parser().parse_args(argv)
    report = collect(args)
    name = report["name"]
    md = render_markdown(report)

    os.makedirs(args.out, exist_ok=True)
    md_path = os.path.join(args.out, name + ".md")
    json_path = os.path.join(args.out, name + ".json")
    with open(md_path, "w", encoding="utf-8", newline="\n") as fh:
        fh.write(md)
    with open(json_path, "w", encoding="utf-8", newline="\n") as fh:
        json.dump(report, fh, ensure_ascii=False, indent=2)

    print("== eval_report ==")
    print("  window      : %s → %s (%s)" % (report["window"]["from"], report["window"]["to"], report["window"]["note"]))
    for c in report["calls"]:
        status = c["status"]
        flag = "ok" if not c["error"] else "FAIL"
        print("  %-24s %-6s %-42s status=%s %sms %s" % (c["name"], c["method"], c["path"], status, c["elapsed_ms"], flag))
    print("  markdown    : %s" % md_path)
    print("  json        : %s" % json_path)
    return 0


if __name__ == "__main__":
    sys.exit(main())
