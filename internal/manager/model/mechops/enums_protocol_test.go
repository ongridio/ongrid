package mechops

import "testing"

// ---------------------------------------------------------------------------
// FR-101 / FR-906：自定义（非内置）资源类型的协议白名单（验收缺陷 D-04）
//
// 两个方向都要钉死：
//
//	正向  自定义类型 + 8 协议任一个 → 允许（否则"新建类型 + 契约"这一步就断）
//	反向  内置 13 类仍然严格受限（放开自定义不能把内置的白名单一起松开）
//	边界  自定义类型 + 闭集外的协议串 → 拒绝（8 协议闭集是硬约束）
// ---------------------------------------------------------------------------

// TestCustomResourceTypeMayBindAnyBenchmarkProtocol 是正向。
func TestCustomResourceTypeMayBindAnyBenchmarkProtocol(t *testing.T) {
	t.Parallel()
	const custom = "acc_a_type_01" // QA 在 47 上建的那个类型名
	if _, builtin := allowedProtocolsByType[custom]; builtin {
		t.Fatalf("%q 居然是内置类型，这条用例的前提不成立", custom)
	}
	for _, protocol := range AllProtocols() {
		if !ProtocolAllowed(custom, protocol) {
			t.Errorf("自定义类型 %q 不允许协议 %q（D-04：新建类型 + 契约应当可跑通）", custom, protocol)
		}
	}
	allowed := AllowedProtocols(custom)
	if len(allowed) != len(AllProtocols()) {
		t.Fatalf("AllowedProtocols(%q) 返回 %d 个协议，want %d（8 协议全集）",
			custom, len(allowed), len(AllProtocols()))
	}
	// 返回的是拷贝：调用方改它不能污染闭集。
	if len(allowed) > 0 {
		allowed[0] = "mutated"
		if AllowedProtocols(custom)[0] == "mutated" {
			t.Fatal("AllowedProtocols 返回了共享切片：调用方能污染 8 协议闭集")
		}
	}
}

// TestCustomResourceTypeRejectsUnknownProtocol 是边界：闭集外的协议串仍然拒绝。
func TestCustomResourceTypeRejectsUnknownProtocol(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"", "snmpv9", "telnet", "SNMP", "modbus"} {
		if ProtocolAllowed("acc_a_type_01", bad) {
			t.Errorf("自定义类型不该允许闭集外的协议 %q", bad)
		}
	}
}

// TestBuiltinTypesKeepTheirWhitelist 是反向：13 类一个都没被放松。
func TestBuiltinTypesKeepTheirWhitelist(t *testing.T) {
	t.Parallel()
	if len(allowedProtocolsByType) != 13 {
		t.Fatalf("内置类型 = %d 条，want 13", len(allowedProtocolsByType))
	}
	// 每一类：白名单内的允许，白名单外的（但在 8 协议闭集内）拒绝。
	for resourceType, whitelist := range allowedProtocolsByType {
		for _, protocol := range AllProtocols() {
			want := false
			for _, p := range whitelist {
				if p == protocol {
					want = true
					break
				}
			}
			if got := ProtocolAllowed(resourceType, protocol); got != want {
				t.Errorf("内置类型 %q 协议 %q：ProtocolAllowed = %v，want %v", resourceType, protocol, got, want)
			}
		}
		if got := AllowedProtocols(resourceType); len(got) != len(whitelist) {
			t.Errorf("AllowedProtocols(%q) 返回 %d 个，want %d", resourceType, len(got), len(whitelist))
		}
	}
	// 抽查两条 QA 实测过的拒绝（FR-101 的契约门禁靠它们）。
	if ProtocolAllowed("server", ProtocolModbusTCP) {
		t.Error("server 不该允许 modbus_tcp")
	}
	if ProtocolAllowed("camera", ProtocolSNMP) {
		t.Error("camera 不该允许 snmp")
	}
}
