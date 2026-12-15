package mechops

// ---------------------------------------------------------------------------
// 空串容忍度钉桩（与 data/mechops/store/migrate_text_default_test.go 配对）。
//
// 背景：三列 JSON 负载（mechops_functional_assets.redundancy_rules_json /
// mechops_knowledge_entries.tags_json / mechops_technicians.skills_json）的 DB
// 级默认值被删掉了 —— MySQL 8.0 的 TEXT 列不接受字面量 DEFAULT，那正是 r15
// 启动即崩（Error 1101）的原因。默认值从此只有 Go 侧写入口给。
//
// 删掉 DB 默认值的**前提**是：万一某个写入路径没赋值、列里落的是空串，三个
// 解析方必须仍然给出"未登记 / 无组规则"这个既有语义 —— 否则这次修复会顺手
// 把"新库第一天全员未登记"变成"全员解析失败"。本文件把这条前提钉住：
//
//	ParseFAStateGroups("")         → 无组规则（n=1 兜底，不 panic、不报错）
//	KnowledgeEntry.TagsJSON=""     → 空数组（不是 nil、不是 panic）
//	ParseTechnicianSkills("")      → registered=false, invalid=false（未登记，不是"坏数据"）
// ---------------------------------------------------------------------------

import (
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// TestEmptyJSONColumnsMeanUnregistered 是"去掉 DB 默认值后语义不退化"的证明。
func TestEmptyJSONColumnsMeanUnregistered(t *testing.T) {
	t.Parallel()

	t.Run("redundancy_rules_json", func(t *testing.T) {
		// 空串与空对象等价：都是"没有组规则，用 n=1 兜底"（D-06）。
		for _, raw := range []string{"", "{}"} {
			if groups := ParseFAStateGroups(raw); len(groups) != 0 {
				t.Fatalf("ParseFAStateGroups(%q) = %v，want 空（无组规则）", raw, groups)
			}
		}
	})

	t.Run("tags_json", func(t *testing.T) {
		// 与 actions_json / conditions_json 同一形状：空串 → 空数组。
		e := &mechops.KnowledgeEntry{TagsJSON: ""}
		if tags := e.Tags(); len(tags) != 0 {
			t.Fatalf("TagsJSON=\"\" 解出 %v，want 空数组", tags)
		}
		// 写入侧给的 "[]" 同样解成空数组（两条路径结果必须一致，否则
		// "有默认值"与"没默认值"会给出两种不同的读结果）。
		e2 := &mechops.KnowledgeEntry{TagsJSON: mechops.MarshalStringList(nil)}
		if tags := e2.Tags(); len(tags) != 0 {
			t.Fatalf("MarshalStringList(nil)=%q 解出 %v，want 空数组", e2.TagsJSON, tags)
		}
	})

	t.Run("skills_json", func(t *testing.T) {
		// 未登记（空串）必须是"未登记"，不是"坏 JSON"，也不是"什么都不会"。
		if _, registered, invalid := ParseTechnicianSkills(""); registered || invalid {
			t.Fatalf("ParseTechnicianSkills(\"\") = registered=%v invalid=%v，want false/false",
				registered, invalid)
		}
		// 写入侧未登记写 "{}"：同样 registered=false、invalid=false。
		if _, registered, invalid := ParseTechnicianSkills(MarshalTechnicianSkills(TechnicianSkills{})); registered || invalid {
			t.Fatalf("ParseTechnicianSkills(\"{}\") = registered=%v invalid=%v，want false/false",
				registered, invalid)
		}
	})
}
