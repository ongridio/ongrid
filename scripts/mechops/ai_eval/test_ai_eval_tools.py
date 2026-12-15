#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""金标集工具链的自测（stdlib unittest，不联网）。

跑法：

    python3 -m unittest discover -s scripts/mechops/ai_eval -p 'test_*.py' -v

覆盖的是"错了会静默变成脏金标"的那几处：
  * 字段归一 / 台账列剥离 / 布尔字面量；
  * validateGoldenItem 的镜像校验（缺 incident_id、错误 scoring_version、
    knowledge_qa 的 entry_code/question 规则、case_id 文件内冲突）；
  * knowledge_qa 分路（有锚点 → 批量；无锚点 → 单条；拒答无 entry_code → 不可路由）；
  * 分批（≤200）；
  * dry-run 回执（不发请求、计数如实）；
  * 幂等计数（服务端 skipped/duplicates 累加，不当错误）。
"""

from __future__ import annotations

import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import eval_report  # noqa: E402
import import_golden as ig  # noqa: E402
import make_seed_candidates as seed  # noqa: E402


class FakeClient:
    """记录调用；按需返回服务端响应形状。"""

    def __init__(self, duplicate_every: bool = False) -> None:
        self.calls: list[tuple[str, object]] = []
        self.duplicate_every = duplicate_every

    def import_golden_cases(self, facet, items):
        self.calls.append(("batch", (facet, list(items))))
        if self.duplicate_every:
            return {"facet": facet, "written": 0, "skipped": len(items), "duplicates": len(items), "next_seq": 99}
        return {"facet": facet, "written": len(items), "skipped": 0, "duplicates": 0, "next_seq": len(items) + 1}

    def import_knowledge_eval_case(self, entry_code, question, expect_refusal):
        self.calls.append(("single", (entry_code, question, expect_refusal)))
        return {"case_id": 7, "entry_code": entry_code, "seq": 7, "facet": "knowledge_qa", "written": 1, "idempotent": False}

    def get_alert(self, incident_id):
        return {"incident": {"id": incident_id}}

    def get_resource(self, resource_id):
        return {"id": resource_id}


class ReadAndNormalizeTest(unittest.TestCase):
    def test_template_rootcause_file_parses(self):
        here = os.path.dirname(os.path.abspath(__file__))
        facet, items, warnings = ig.read_items(os.path.join(here, "golden_template_rootcause_cases.csv"))
        self.assertEqual(facet, None)  # 模板里 facet 是列，不是文件级声明
        self.assertEqual(len(items), 3)
        self.assertEqual(items[0]["incident_id"], 11111)
        self.assertEqual(items[0]["resource_id"], 222)
        self.assertEqual(items[0]["fault_code"], "mechops_camera_offline")
        self.assertEqual(items[0]["scoring_version"], "rc-v1")
        self.assertFalse(items[0]["expect_refusal"])
        self.assertEqual(warnings, [])

    def test_template_knowledge_file_parses(self):
        here = os.path.dirname(os.path.abspath(__file__))
        _, items, _ = ig.read_items(os.path.join(here, "golden_template_knowledge_qa.csv"))
        self.assertEqual(len(items), 3)
        self.assertEqual(items[0]["entry_code"], "KB-EXAMPLE-0001")
        self.assertEqual(items[0]["scoring_version"], "qa-v1")
        # 拒答样本：expect_refusal=true 且没有 entry_code
        self.assertTrue(items[2]["expect_refusal"])
        self.assertEqual(items[2]["entry_code"], "")

    def test_ledger_columns_are_stripped_with_warning(self):
        warnings: list[str] = []
        item = ig.normalize_item(
            {
                "incident_id": "322",
                "resource_id": "1",
                "scoring_version": "rc-v1",
                "status": "proposed",
                "note": "待人工复核",
                "reviewer": "张三",
                "some_unknown_col": "x",
            },
            0,
            warnings,
        )
        # 接口字段 + 一份内部台账副本（_ledger 永不上线，见 wire_item）
        self.assertEqual(set(item.keys()), set(ig.WIRE_FIELDS) | {"_ledger"})
        self.assertEqual(sorted(ig.wire_item(item).keys()), sorted(ig.WIRE_FIELDS))
        self.assertNotIn("_ledger", ig.wire_item(item))
        self.assertEqual(item["_ledger"].get("reviewer"), "张三")
        self.assertEqual(item["incident_id"], 322)
        self.assertTrue(any("some_unknown_col" in w for w in warnings))
        # 台账列本身不报 unknown（规范要求保留它们在线下台账里）
        self.assertFalse(any("reviewer" in w for w in warnings))

    def test_bool_literals(self):
        self.assertTrue(ig._to_bool("true", "expect_refusal", 0))
        self.assertFalse(ig._to_bool("false", "expect_refusal", 0))
        self.assertFalse(ig._to_bool("", "expect_refusal", 0))
        with self.assertRaises(ig.ValidationError):
            ig._to_bool("yes-no", "expect_refusal", 0)


class ValidateTest(unittest.TestCase):
    def _base(self, **over):
        item = {
            "case_id": 0, "incident_id": 358, "resource_id": 2,
            "fault_code": "mechops_camera_offline", "scoring_version": "rc-v1",
            "facet": "", "entry_code": "", "question": "", "expect_refusal": False,
        }
        item.update(over)
        return item

    def test_rootcause_ok(self):
        ig.validate_all("rootcause_cases", [self._base()])

    def test_missing_incident_id(self):
        with self.assertRaises(ig.ValidationError) as ctx:
            ig.validate_all("rootcause_cases", [self._base(incident_id=0)])
        self.assertIn("incident_id 必填", str(ctx.exception))

    def test_missing_resource_id(self):
        with self.assertRaises(ig.ValidationError) as ctx:
            ig.validate_all("rootcause_cases", [self._base(resource_id=0)])
        self.assertIn("resource_id 必填", str(ctx.exception))

    def test_wrong_scoring_version_is_rejected_not_rewritten(self):
        with self.assertRaises(ig.ValidationError) as ctx:
            ig.validate_all("rootcause_cases", [self._base(scoring_version="rc-seed-v1")])
        self.assertIn("只认 'rc-v1'", str(ctx.exception))

    def test_item_facet_mismatch(self):
        with self.assertRaises(ig.ValidationError):
            ig.validate_all("rootcause_cases", [self._base(facet="knowledge_qa")])

    def test_alert_labels_is_refused(self):
        with self.assertRaises(ig.ValidationError) as ctx:
            ig.validate_all("alert_labels", [self._base()])
        self.assertIn("不接受录入", str(ctx.exception))

    def test_unknown_facet(self):
        with self.assertRaises(ig.ValidationError):
            ig.validate_all("whatever", [self._base()])

    def test_duplicate_case_id_in_file_raises(self):
        items = [self._base(case_id=7), self._base(case_id=7)]
        with self.assertRaises(ig.ValidationError) as ctx:
            ig.validate_all("rootcause_cases", items)
        self.assertIn("case_id 都是 7", str(ctx.exception))

    def test_knowledge_requires_question_and_entry_code(self):
        with self.assertRaises(ig.ValidationError) as ctx:
            ig.validate_all(
                "knowledge_qa",
                [self._base(incident_id=0, resource_id=0, scoring_version="qa-v1", entry_code="", question="q?")],
            )
        self.assertIn("entry_code 必填", str(ctx.exception))

        with self.assertRaises(ig.ValidationError) as ctx2:
            ig.validate_all(
                "knowledge_qa",
                [self._base(incident_id=0, resource_id=0, scoring_version="qa-v1", entry_code="KB-1", question="")],
            )
        self.assertIn("question 必填", str(ctx2.exception))

    def test_knowledge_refusal_needs_no_entry_code(self):
        items = [
            self._base(
                incident_id=0, resource_id=0, scoring_version="qa-v1",
                entry_code="", question="帮我查限行尾号", expect_refusal=True,
            )
        ]
        ig.validate_all("knowledge_qa", items)

    def test_knowledge_batch_anchor_rule_only_applies_to_batch_route(self):
        # 批量端点对 knowledge_qa 同样校验 incident_id/resource_id 非零
        # （validateGoldenItem）；无锚点的问答走单条入口，那两个字段本来就该是 0。
        anchored = self._base(incident_id=9, resource_id=8, scoring_version="qa-v1", entry_code="KB-1", question="q?")
        self.assertTrue(ig.routes_to_batch("knowledge_qa", anchored))
        ig.validate_all("knowledge_qa", [anchored])

        # 锚点只写了一半（incident_id 有、resource_id 没有）：不算完整锚点 →
        # 不进批量（否则服务端整批 400），也不进单条（会丢掉告警锚点）→ 明确不路由。
        half = self._base(incident_id=9, resource_id=0, scoring_version="qa-v1", entry_code="KB-1", question="q?")
        self.assertFalse(ig.routes_to_batch("knowledge_qa", half))
        plan = ig.plan_routes("knowledge_qa", [half])
        self.assertEqual(plan.batch_items, [])
        self.assertEqual(plan.single_items, [])
        self.assertEqual(len(plan.unroutable), 1)

        # 完全无锚点 → 单条入口 → 不要求 incident_id/resource_id
        pure = self._base(incident_id=0, resource_id=0, scoring_version="qa-v1", entry_code="KB-1", question="q?")
        ig.validate_all("knowledge_qa", [pure])
        self.assertEqual(len(ig.plan_routes("knowledge_qa", [pure]).single_items), 1)

    def test_empty_scoring_version_normalized_to_qa_v1(self):
        items = [
            self._base(
                incident_id=0, resource_id=0, scoring_version="", entry_code="KB-1", question="q?", expect_refusal=False
            )
        ]
        ig.validate_all("knowledge_qa", items)
        self.assertEqual(items[0]["scoring_version"], "qa-v1")


class ConfidenceFilterTest(unittest.TestCase):
    def test_filter_keeps_only_wanted_and_counts_dropped(self):
        items = [
            {"incident_id": 1, "_ledger": {"confidence": "rule_confirmable"}},
            {"incident_id": 2, "_ledger": {"confidence": "needs_review"}},
            {"incident_id": 3, "_ledger": {}},  # 没有 confidence 列 → 给了参数就筛掉
        ]
        kept, dropped = ig.filter_by_confidence(items, {"rule_confirmable"})
        self.assertEqual([i["incident_id"] for i in kept], [1])
        self.assertEqual(dropped, 2)

    def test_no_filter_keeps_everything(self):
        items = [{"incident_id": 1, "_ledger": {}}]
        kept, dropped = ig.filter_by_confidence(items, set())
        self.assertEqual(len(kept), 1)
        self.assertEqual(dropped, 0)


class RoutingTest(unittest.TestCase):
    def test_rootcause_goes_to_batch(self):
        plan = ig.plan_routes("rootcause_cases", [{"incident_id": 1, "resource_id": 2}])
        self.assertEqual(len(plan.batch_items), 1)
        self.assertEqual(plan.single_items, [])

    def test_knowledge_splits_by_anchor(self):
        items = [
            {"incident_id": 5, "resource_id": 6, "entry_code": "", "question": "q?"},   # 有锚点 → 批量
            {"incident_id": 0, "resource_id": 0, "entry_code": "KB-1", "question": "q?"},  # 无锚点 → 单条
            {"incident_id": 0, "resource_id": 0, "entry_code": "", "question": "q?", "expect_refusal": True},
        ]
        plan = ig.plan_routes("knowledge_qa", items)
        self.assertEqual(len(plan.batch_items), 1)
        self.assertEqual(len(plan.single_items), 1)
        self.assertEqual(len(plan.unroutable), 1)
        self.assertTrue(any("拒绝" in n or "不导入" in n for n in plan.notes))

    def test_chunk_respects_server_limit(self):
        items = [{"i": i} for i in range(450)]
        parts = list(ig.chunk(items, ig.IMPORT_MAX_BATCH))
        self.assertEqual([len(p) for p in parts], [200, 200, 50])
        with self.assertRaises(ValueError):
            list(ig.chunk(items, 201))


class DryRunReceiptTest(unittest.TestCase):
    def test_dry_run_sends_nothing_and_counts_truthfully(self):
        items = [
            {"case_id": 0, "incident_id": i, "resource_id": i + 1, "fault_code": "x",
             "scoring_version": "rc-v1", "facet": "", "entry_code": "", "question": "", "expect_refusal": False}
            for i in range(1, 6)
        ]
        receipt = ig.Receipt("rootcause_cases", dry_run=True, source_file="t.csv")
        client = FakeClient()
        ig.run_import(client, "rootcause_cases", items, dry_run=True, batch_size=200,
                      receipt=receipt, check_refs=False)
        self.assertEqual(client.calls, [])  # dry-run 一个写请求都不发
        t = receipt.data["totals"]
        self.assertEqual(t["items"], 5)
        self.assertEqual(t["batches"], 1)
        self.assertEqual(t["written"], 0)
        self.assertEqual(receipt.data["batches"][0]["size"], 5)
        self.assertTrue(receipt.ok())

    def test_import_accumulates_written_and_duplicates(self):
        items = [
            {"case_id": 0, "incident_id": i, "resource_id": i + 1, "fault_code": "x",
             "scoring_version": "rc-v1", "facet": "", "entry_code": "", "question": "", "expect_refusal": False}
            for i in range(1, 6)
        ]
        receipt = ig.Receipt("rootcause_cases", dry_run=False, source_file="t.csv")
        ig.run_import(FakeClient(), "rootcause_cases", items, dry_run=False, batch_size=2,
                      receipt=receipt, check_refs=False)
        t = receipt.data["totals"]
        self.assertEqual(t["batches"], 3)          # 5 条 / 每批 2 → 3 批
        self.assertEqual(t["written"], 5)

        # 重放：同号 → 服务端 skipped/duplicates，不是错误
        receipt2 = ig.Receipt("rootcause_cases", dry_run=False, source_file="t.csv")
        ig.run_import(FakeClient(duplicate_every=True), "rootcause_cases", items, dry_run=False,
                      batch_size=5, receipt=receipt2, check_refs=False)
        t2 = receipt2.data["totals"]
        self.assertEqual(t2["written"], 0)
        self.assertEqual(t2["skipped"], 5)
        self.assertEqual(t2["duplicates"], 5)
        self.assertTrue(receipt2.ok())  # duplicates 不是错误（规范 §7 第 8 条）

    def test_knowledge_single_endpoint_is_used(self):
        items = [{"case_id": 0, "incident_id": 0, "resource_id": 0, "fault_code": "",
                  "scoring_version": "qa-v1", "facet": "", "entry_code": "KB-1",
                  "question": "q?", "expect_refusal": False}]
        receipt = ig.Receipt("knowledge_qa", dry_run=False, source_file="t.csv")
        client = FakeClient()
        ig.run_import(client, "knowledge_qa", items, dry_run=False, batch_size=200,
                      receipt=receipt, check_refs=False)
        self.assertEqual([c[0] for c in client.calls], ["single"])
        self.assertEqual(receipt.data["totals"]["written"], 1)
        self.assertEqual(receipt.data["totals"]["single_endpoint"], 1)


class SeedCandidateTest(unittest.TestCase):
    def test_rule_whitelist_candidate(self):
        incident = {
            "id": 322, "rule": "mechops_camera_offline", "title": "摄像机离线",
            "level_code": "P1", "status": "resolved", "scope_type": "resource",
            "labels_json": '{"resource_id":"1"}', "dedupe_key": "acc-b:sym:1",
            "first_fired_at": "2026-12-15T16:07:32+08:00",
        }
        verdict, reason = seed.classify_incident(incident)
        self.assertEqual(verdict, "candidate", reason)
        row = seed.candidate_row(incident, batch="ACC-B6-S0", source="GET /api/v1/mechops/alerts")
        self.assertEqual(row["case_id"], 322)     # 用 incident_id 保证重放幂等
        self.assertEqual(row["resource_id"], 1)
        self.assertEqual(row["scoring_version"], "rc-v1")
        self.assertEqual(row["status"], "proposed")
        self.assertIn("待人工复核", row["note"])
        # dedupe 后缀 1 != resource_id 1 → 一致，置信度 rule_confirmable
        self.assertEqual(row["confidence"], "rule_confirmable")

    def test_platform_generated_rules_are_excluded(self):
        for rule, needle in (
            ("mechops_collect_health", "平台自产"),
            ("mechops_collect_pool_saturated", "平台自产"),
            ("mechops_clock_skew", "时钟偏差"),
            ("mechops_spare_discontinued", "备件停产"),
            ("mechops_tunnel_fire_alarm", "白名单"),
        ):
            incident = {
                "id": 1, "rule": rule, "scope_type": "resource",
                "labels_json": '{"resource_id":"9"}', "dedupe_key": "x:y:9",
            }
            verdict, reason = seed.classify_incident(incident)
            self.assertEqual(verdict, "excluded", rule)
            self.assertIn(needle, reason, "%s 的排除理由应当可读：%s" % (rule, reason))

    def test_evidence_and_symptom_rows_are_excluded(self):
        base = {"id": 1, "rule": "mechops_camera_offline", "labels_json": '{"resource_id":"9"}'}
        verdict, reason = seed.classify_incident(dict(base, scope_type="resource", parent_id=5))
        self.assertEqual(verdict, "excluded")
        self.assertIn("证据行", reason)
        verdict2, reason2 = seed.classify_incident(dict(base, scope_type="fa"))
        self.assertEqual(verdict2, "excluded")
        self.assertIn("非设备级", reason2)

    def test_dedupe_suffix_mismatch_downgrades_confidence(self):
        incident = {
            "id": 326, "rule": "mechops_vms_comm_lost", "scope_type": "resource",
            "labels_json": '{"resource_id":"3"}', "dedupe_key": "acc-b:sym:5",
        }
        row = seed.candidate_row(incident, batch="b", source="s")
        self.assertEqual(row["confidence"], "needs_review")
        self.assertIn("dedupe_key", row["note"])

    def test_knowledge_question_candidate(self):
        row = seed.knowledge_row(
            {"entry_code": "KB-1", "status": "published", "title": "摄像机离线处置",
             "symptom": "摄像机离线", "fault_code": "camera_offline"},
            batch="b", source="s",
        )
        self.assertEqual(row["question"], "摄像机离线，应该怎么处置？")
        self.assertEqual(row["status"], "proposed")
        self.assertEqual(row["scoring_version"], "qa-v1")
        self.assertIn("待人工复核", row["note"])


class ReportHelperTest(unittest.TestCase):
    def test_window_default_is_one_day(self):
        from datetime import datetime, timedelta

        now = datetime(2026, 12, 15, 22, 0, 0).astimezone()
        start, end = eval_report.build_window(1, "", "", now=now)
        self.assertEqual(end, now)
        self.assertEqual(end - start, timedelta(days=1))

    def test_window_over_168h_is_split(self):
        from datetime import datetime, timedelta

        end = datetime(2026, 12, 15, 0, 0, 0).astimezone()
        start = end - timedelta(days=14)
        segs = eval_report.split_window(start, end)
        self.assertEqual(len(segs), 2)  # 14 天 / 每段 ≤7 天 → 2 段
        for seg_from, seg_to in segs:
            self.assertLessEqual((seg_to - seg_from).total_seconds(), 168 * 3600)
        self.assertEqual(segs[0][0], start)
        self.assertEqual(segs[-1][1], end)

    def test_report_renders_null_not_zero_and_keeps_unverified(self):
        report = {
            "name": "T",
            "generated_at": "2026-12-15T22:00:00+08:00",
            "base_url": "https://x",
            "window": {"from": "a", "to": "b", "note": "单段（≤168h）"},
            "calls": [{"name": "golden-cases", "method": "GET", "path": "/mechops/ai-eval/golden-cases",
                       "status": 200, "elapsed_ms": 12, "error": ""}],
            "golden_cases": {
                "total": 3,
                "facets": [
                    {"facet": "rootcause_cases", "actual": 11, "min": 200, "target": 200,
                     "present": True, "verdict": "fail", "verdict_reason": "metric_below_target", "note": "n"},
                ],
            },
            "models": {"items": [{"model_code": "rootcause.quality.v1", "kind": "rootcause",
                                  "stage": "shadow", "enabled": True, "degraded": True,
                                  "degrade_reason": "stage_not_active", "gate": {"block_reason": "x"}}]},
            "root_cause_quality": [
                {"label": "全窗口", "from": "a", "to": "b", "error": "",
                 "payload": {"params": {"target_top5_bp": 800}, "samples": {"requested": 50, "evaluated": 50, "failed": 0},
                             "top5": {"cases": 0, "hits": 0, "hit_rate_bp": None, "verdict": "unverified",
                                      "verdict_reason": "truncated_window"},
                             "golden_set": {"cases": 0, "present": False, "scoring_version": "rc-v1"},
                             "recompute": {"checked": 58, "ok": 58, "mismatched": 0, "verdict": "pass", "verdict_reason": "ok"},
                             "evidence": {"candidates": 58, "missing_evidence_rows": 0, "verdict": "pass",
                                          "verdict_reason": "ok"},
                             "truncated": True, "notes": []}},
            ],
            "merge_shadow": [],
            "limitations": [],
        }
        report["limitations"] = eval_report.default_limitations(report)
        md = eval_report.render_markdown(report)
        self.assertIn("`null`", md)                 # hit_rate_bp=null 必须写成 null
        self.assertIn("unverified", md)
        self.assertIn("fail", md)
        self.assertIn("`metric_below_target`", md)
        self.assertIn("degraded", md)
        self.assertIn("**true**", md)               # degraded=true 显式写出
        self.assertNotIn("大约达标", md)
        self.assertNotIn("接近", md)


if __name__ == "__main__":
    unittest.main()
