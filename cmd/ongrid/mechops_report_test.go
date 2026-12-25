package main

// ---------------------------------------------------------------------------
// T-50 装配层验证（FR-705）
//
// 这里只验**纯函数**（scope_json 的编解码、platform kind 的双向映射、scope 到
// dom 列表的翻译）：它们是"生成端按什么分流"的全部依据，一个字符错就会让机电
// 报表落进平台采集器（生成一份看起来正常的**平台车队报告**）。
//
// 需要真 DB / 真平台的路径由 `internal/manager/server/mechops` 的 HTTP 用例与
// 47 上的联调验 —— 本机没有 cgo（onnxruntime 打不出来），所以 cmd 包只做能做的
// 那部分。
// ---------------------------------------------------------------------------

import (
	"testing"

	reportmodel "github.com/ongridio/ongrid/internal/manager/model/report"
)

// TestMechopsScopeJSONRoundTrip 验 scope_json 的编解码是**互逆**的。
//
// 为什么这条重要：`scope_json.kind` 是唯一的域标记（C-04）。写进去的 kind 与
// 读出来比对的 kind 差一个字符，生成端就会把机电报表交给平台生成器 ——
// 而平台的 `ParseScope` 对未知键静默忽略，于是它会生成一份"全域覆盖"的
// **平台车队报告**，没有任何报错。
func TestMechopsScopeJSONRoundTrip(t *testing.T) {
	cases := []struct {
		scope string
		want  string
	}{
		{"", "all"},
		{"all", "all"},
		{"dom:G3", "dom:G3"},
	}
	for _, c := range cases {
		raw := mechopsScopeJSONFor(c.scope)
		got, ok := parseMechopsScope(raw)
		if !ok {
			t.Fatalf("parseMechopsScope(%q) 说自己不是本域的行", raw)
		}
		if got != c.want {
			t.Fatalf("scope %q → %q，want %q", c.scope, got, c.want)
		}
	}
	// 平台报表的 scope_json（fleet_tags 那套）**绝不能**被认成本域。
	for _, foreign := range []string{
		"", "{}", `{"fleet_tags":["a"]}`, `{"kind":"platform","scope":"all"}`,
		`{"kind":"MECHOPS"}`, "not-json",
	} {
		if _, ok := parseMechopsScope(foreign); ok {
			t.Fatalf("parseMechopsScope(%q) 把非本域的行认成了本域", foreign)
		}
	}
}

// TestPlatformKindMappingIsInverse 验两类报表名的双向映射是互逆的。
//
// 唯一有差别的是 ad_hoc ↔ custom（平台用 custom 表示"窗口由调用方给"）。
// 不互逆的后果很具体：`period_key` 的构造规则按类型分四条，取错一条会让
// ad_hoc 的键变成"日"格式 —— 于是同一天的两次 ad_hoc 撞进同一个唯一键，
// 其中一次被误判成"同周期已有跑批"。
func TestPlatformKindMappingIsInverse(t *testing.T) {
	for _, reportType := range []string{"daily", "weekly", "monthly", "ad_hoc"} {
		platform := platformKindOfReportType(reportType)
		if got := reportTypeOfPlatformKind(platform); got != reportType {
			t.Fatalf("%s → %s → %s（不互逆）", reportType, platform, got)
		}
	}
	if got := platformKindOfReportType("ad_hoc"); got != reportmodel.KindCustom {
		t.Fatalf("ad_hoc 在平台侧应当是 custom，得到 %q", got)
	}
	// 未知 kind 返回空串 —— 调用方据此落 failed 行，而不是猜一个类型。
	if got := reportTypeOfPlatformKind("weird"); got != "" {
		t.Fatalf("未知 kind 应返回空串，得到 %q（猜一个类型会让 period_key 也猜错）", got)
	}
}

// TestScopeDomainsForPerf 验 scope_key → dom 列表的翻译（all = 不限）。
func TestScopeDomainsForPerf(t *testing.T) {
	if got := scopeDomainsForPerf(""); got != nil {
		t.Fatalf("空 scope 应当不限（nil），得到 %v", got)
	}
	if got := scopeDomainsForPerf("all"); got != nil {
		t.Fatalf("all 应当不限（nil），得到 %v", got)
	}
	got := scopeDomainsForPerf("dom:G3")
	if len(got) != 1 || got[0] != "dom:G3" {
		t.Fatalf("dom:G3 → %v", got)
	}
}

// TestBPTextOrDash 验万分比渲染（nil → "—"，不是 0.00%）。
func TestBPTextOrDash(t *testing.T) {
	if got := bpTextOrDash(nil); got != "—" {
		t.Fatalf("nil → %q，want —（0 会被读成 0%%）", got)
	}
	v := 8909
	if got := bpTextOrDash(&v); got != "89.09%" {
		t.Fatalf("8909 → %q，want 89.09%%", got)
	}
	zero := 0
	if got := bpTextOrDash(&zero); got != "0.00%" {
		t.Fatalf("0 → %q（0bp 是「确实为零」，与 nil 不同）", got)
	}
}
