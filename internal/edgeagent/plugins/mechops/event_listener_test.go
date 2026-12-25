package mechops

// FR-205 事件优先通道 — Edge 侧用例。
//
// 三块分别验：
//   ① syslog 文本判定（RFC3164/5424 的行都是纯文本，header 不参与判定）；
//   ② SNMPv2c Trap 的最小 BER 解码 + 判定（snmpTrapOID / ifOperStatus）；
//   ③ 源 IP → target 映射，以及"收到 datagram 之后真的发出了
//      push_mechops_events"（守门的 udp loopback 用例）。

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/edgeagent/plugins"
	"github.com/ongridio/ongrid/internal/pkg/tunnel"
)

// ---------------------------------------------------------------------------
// ① syslog 判定
// ---------------------------------------------------------------------------

func TestSyslogLineState(t *testing.T) {
	cases := []struct {
		name  string
		line  string
		state string
		ok    bool
	}{
		{
			name:  "cisco link down rfc3164",
			line:  `<189>Jan  1 00:00:00 sw1 %LINK-3-UPDOWN: Interface GigabitEthernet0/1, changed state to down (ifOperStatus=down)`,
			state: eventStateOffline, ok: true,
		},
		{
			name:  "link up rfc5424",
			line:  `<14>1 2026-01-01T00:00:00Z sw1 app - - - link up on eth1`,
			state: eventStateOnline, ok: true,
		},
		{
			name:  "ifOperStatus down with space",
			line:  `ifOperStatus down on Gi0/2`,
			state: eventStateOffline, ok: true,
		},
		{
			name:  "linkDown snmp-style text",
			line:  `%SNMP-3-TRAP: linkDown ifIndex 3`,
			state: eventStateOffline, ok: true,
		},
		{
			name:  "underscore separator",
			line:  `port 3 ifOperStatus_down`,
			state: eventStateOffline, ok: true,
		},
		{
			name:  "ambiguous line is ignored",
			line:  `link down then link up within 1s`,
			state: "", ok: false,
		},
		{
			name:  "unrelated line is ignored",
			line:  `<13>Jan  1 00:00:00 host app: reload requested`,
			state: "", ok: false,
		},
		{
			name:  "empty line",
			line:  "   ",
			state: "", ok: false,
		},
	}
	for _, tc := range cases {
		state, ok := syslogLineState(tc.line)
		if ok != tc.ok || state != tc.state {
			t.Fatalf("%s: syslogLineState = (%q,%v), want (%q,%v)", tc.name, state, ok, tc.state, tc.ok)
		}
	}
}

// ---------------------------------------------------------------------------
// ② SNMPv2c Trap 解码
// ---------------------------------------------------------------------------

func TestDecodeSNMPv2cTrapLinkDown(t *testing.T) {
	packet := buildTrapPacket(t, []byte("public"), []testVarbind{
		{oid: oidSnmpTrapOID, oidValue: oidSnmpTrapLinkDown},
		{oid: oidIfOperStatus, intValue: ifOperStatusDown, isInt: true},
	})
	vbs, err := decodeSNMPv2cTrap(packet)
	if err != nil {
		t.Fatalf("decodeSNMPv2cTrap: %v", err)
	}
	if len(vbs) != 2 {
		t.Fatalf("varbinds = %d, want 2", len(vbs))
	}
	if vbs[0].OID != oidSnmpTrapOID || vbs[0].OIDValue != oidSnmpTrapLinkDown {
		t.Fatalf("varbind[0] = %+v", vbs[0])
	}
	if vbs[1].OID != oidIfOperStatus || vbs[1].Int != ifOperStatusDown {
		t.Fatalf("varbind[1] = %+v", vbs[1])
	}
	state, ok := trapVarbindState(vbs)
	if !ok || state != eventStateOffline {
		t.Fatalf("trapVarbindState = (%q,%v), want (offline,true)", state, ok)
	}
}

func TestDecodeSNMPv2cTrapLinkUp(t *testing.T) {
	packet := buildTrapPacket(t, []byte("public"), []testVarbind{
		{oid: oidSnmpTrapOID, oidValue: oidSnmpTrapLinkUp},
	})
	vbs, err := decodeSNMPv2cTrap(packet)
	if err != nil {
		t.Fatalf("decodeSNMPv2cTrap: %v", err)
	}
	state, ok := trapVarbindState(vbs)
	if !ok || state != eventStateOnline {
		t.Fatalf("trapVarbindState = (%q,%v), want (online,true)", state, ok)
	}
}

// 没有 linkDown/linkUp 的 trap（例如 coldStart）只能靠 ifOperStatus varbind 判。
func TestTrapIfOperStatusFallback(t *testing.T) {
	const oidColdStart = "1.3.6.1.6.3.1.1.5.1"
	packet := buildTrapPacket(t, []byte("public"), []testVarbind{
		{oid: oidSnmpTrapOID, oidValue: oidColdStart},
		{oid: oidIfOperStatus, intValue: ifOperStatusUp, isInt: true},
	})
	vbs, err := decodeSNMPv2cTrap(packet)
	if err != nil {
		t.Fatalf("decodeSNMPv2cTrap: %v", err)
	}
	state, ok := trapVarbindState(vbs)
	if !ok || state != eventStateOnline {
		t.Fatalf("trapVarbindState = (%q,%v), want (online,true)（ifOperStatus=1 应判 online）", state, ok)
	}
}

func TestTrapWithoutLinkStateIsIgnored(t *testing.T) {
	const oidColdStart = "1.3.6.1.6.3.1.1.5.1"
	packet := buildTrapPacket(t, []byte("public"), []testVarbind{
		{oid: oidSnmpTrapOID, oidValue: oidColdStart},
		{oid: oidIfOperStatus, intValue: 3, isInt: true}, // testing(3)：不是 up/down
	})
	vbs, err := decodeSNMPv2cTrap(packet)
	if err != nil {
		t.Fatalf("decodeSNMPv2cTrap: %v", err)
	}
	if state, ok := trapVarbindState(vbs); ok {
		t.Fatalf("trapVarbindState = (%q,%v), want 不可判定", state, ok)
	}
}

func TestDecodeSNMPv2cTrapRejectsBadInput(t *testing.T) {
	// 非 v2c 版本
	v1 := buildTrapPacketWithVersion(t, 0, []byte("public"), []testVarbind{
		{oid: oidSnmpTrapOID, oidValue: oidSnmpTrapLinkDown},
	})
	if _, err := decodeSNMPv2cTrap(v1); err == nil {
		t.Fatal("version=0（SNMPv1）应当被拒绝：v1 trap 的 PDU 是 0xA4，不是 0xA7")
	}
	// 截断的报文
	if _, err := decodeSNMPv2cTrap([]byte{0x30, 0x20, 0x02}); err == nil {
		t.Fatal("截断报文应当报错，不能 panic 或返回空 varbind")
	}
	// 完全不是 BER
	if _, err := decodeSNMPv2cTrap([]byte("link down")); err == nil {
		t.Fatal("纯文本应当被拒绝")
	}
}

// 长格式长度（> 127 字节）必须能解：community 填长一点把整包顶过去。
func TestDecodeSNMPv2cTrapLongFormLength(t *testing.T) {
	community := []byte(strings.Repeat("c", 200))
	packet := buildTrapPacket(t, community, []testVarbind{
		{oid: oidSnmpTrapOID, oidValue: oidSnmpTrapLinkDown},
	})
	if len(packet) <= 127 {
		t.Fatalf("测试数据没有跨过短格式边界（len=%d）", len(packet))
	}
	vbs, err := decodeSNMPv2cTrap(packet)
	if err != nil {
		t.Fatalf("decodeSNMPv2cTrap(long form): %v", err)
	}
	if state, ok := trapVarbindState(vbs); !ok || state != eventStateOffline {
		t.Fatalf("trapVarbindState = (%q,%v), want (offline,true)", state, ok)
	}
}

// ---------------------------------------------------------------------------
// ③ 源 IP → target 映射
// ---------------------------------------------------------------------------

func TestMatchTargetByIP(t *testing.T) {
	targets := []Target{
		{ID: "sw-1", ResourceID: 11, Endpoint: "10.0.0.5:161"},
		{ID: "sw-2", ResourceID: 12, Endpoint: "udp://10.0.0.6:161"},
		{ID: "gw-1", ResourceID: 13, Endpoint: "http://10.0.0.7:9100/metrics"},
		{ID: "plc-1", ResourceID: 14, Endpoint: "10.0.0.8", Spec: map[string]any{"host": "10.0.0.8"}},
		{ID: "no-endpoint", ResourceID: 15},
	}
	for _, tc := range []struct {
		ip   string
		want uint64
	}{
		{"10.0.0.5", 11},
		{"10.0.0.6", 12},
		{"10.0.0.7", 13},
		{"10.0.0.8", 14},
	} {
		got, ok := matchTargetByIP(targets, tc.ip)
		if !ok {
			t.Fatalf("ip %s 没匹配到 target", tc.ip)
		}
		if got.ResourceID != tc.want {
			t.Fatalf("ip %s → resource %d, want %d", tc.ip, got.ResourceID, tc.want)
		}
	}
	if _, ok := matchTargetByIP(targets, "10.0.0.99"); ok {
		t.Fatal("未知源 IP 必须匹配失败（否则任意主机都能改状态）")
	}
	if _, ok := matchTargetByIP(targets, ""); ok {
		t.Fatal("空源 IP 必须匹配失败")
	}
}

// ---------------------------------------------------------------------------
// ③ 端到端：datagram → push_mechops_events
// ---------------------------------------------------------------------------

// eventPusher 记录 push_mechops_events 调用；其它方法一律忽略。
type eventPusher struct {
	got chan tunnel.PushMechopsEventsRequest

	mu    sync.Mutex
	other int
}

func newEventPusher() *eventPusher {
	return &eventPusher{got: make(chan tunnel.PushMechopsEventsRequest, 8)}
}

func (p *eventPusher) Call(_ context.Context, method string, req, resp any) error {
	if method != tunnel.MethodPushMechopsEvents {
		p.mu.Lock()
		p.other++
		p.mu.Unlock()
		return nil
	}
	in, ok := req.(tunnel.PushMechopsEventsRequest)
	if !ok {
		return nil
	}
	if r, ok := resp.(*tunnel.PushMechopsEventsResponse); ok {
		r.Accepted = len(in.Events)
	}
	p.got <- in
	return nil
}

func (p *eventPusher) await(t *testing.T, timeout time.Duration) tunnel.PushMechopsEventsRequest {
	t.Helper()
	select {
	case req := <-p.got:
		return req
	case <-time.After(timeout):
		t.Fatalf("%v 内没有收到 push_mechops_events", timeout)
		return tunnel.PushMechopsEventsRequest{}
	}
}

func TestSyslogListenerPushesEventForMatchingTarget(t *testing.T) {
	pusher := newEventPusher()
	plugin := New(pusher, func() uint64 { return 9 }, nil)
	// 目标 endpoint 用 loopback，这样从本机发的 datagram 源 IP 能对上。
	targets := []Target{{ID: "sw-1", ResourceID: 42, Protocol: ProtocolSNMP, Endpoint: "127.0.0.1:161"}}
	l := &eventListener{plugin: plugin, targets: targets, log: plugin.log}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sock, err := l.listenUDP(ctx, "127.0.0.1:0", "syslog", l.handleSyslogPacket)
	if err != nil {
		t.Fatalf("listenUDP: %v", err)
	}
	defer sock.Close()

	conn, err := net.Dial("udp", sock.Addr())
	if err != nil {
		t.Fatalf("dial %s: %v", sock.Addr(), err)
	}
	defer conn.Close()
	line := `<189>Jan  1 00:00:00 sw1 %LINK-3-UPDOWN: Interface Gi0/1, changed state to down (ifOperStatus=down)`
	if _, err := conn.Write([]byte(line)); err != nil {
		t.Fatalf("write: %v", err)
	}

	req := pusher.await(t, 3*time.Second)
	if req.EdgeID != 9 {
		t.Fatalf("EdgeID = %d, want 9", req.EdgeID)
	}
	if len(req.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(req.Events))
	}
	ev := req.Events[0]
	if ev.ResourceID != 42 || ev.State != eventStateOffline || ev.Reason != reasonEventSyslog {
		t.Fatalf("event = %+v, want resource 42 / offline / event_syslog", ev)
	}
	if ev.Source != Name {
		t.Fatalf("source = %q, want %q", ev.Source, Name)
	}
	if ev.TsMs <= 0 {
		t.Fatalf("ts_ms = %d, want 事件时刻（毫秒）", ev.TsMs)
	}
}

func TestSyslogListenerIgnoresUnknownSource(t *testing.T) {
	pusher := newEventPusher()
	plugin := New(pusher, func() uint64 { return 9 }, nil)
	// endpoint 指向一个不可能与 loopback 源 IP 相等的地址。
	targets := []Target{{ID: "sw-9", ResourceID: 77, Endpoint: "10.255.255.1:161"}}
	l := &eventListener{plugin: plugin, targets: targets, log: plugin.log}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sock, err := l.listenUDP(ctx, "127.0.0.1:0", "syslog", l.handleSyslogPacket)
	if err != nil {
		t.Fatalf("listenUDP: %v", err)
	}
	defer sock.Close()

	conn, err := net.Dial("udp", sock.Addr())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("link down")); err != nil {
		t.Fatalf("write: %v", err)
	}
	select {
	case req := <-pusher.got:
		t.Fatalf("未知源 IP 不该上报：%+v", req)
	case <-time.After(400 * time.Millisecond):
	}
}

func TestTrapPacketPushesEvent(t *testing.T) {
	pusher := newEventPusher()
	plugin := New(pusher, func() uint64 { return 9 }, nil)
	targets := []Target{{ID: "sw-1", ResourceID: 55, Protocol: ProtocolSNMP, Endpoint: "10.0.0.5:161"}}
	l := &eventListener{plugin: plugin, targets: targets, log: plugin.log}

	packet := buildTrapPacket(t, []byte("public"), []testVarbind{
		{oid: oidSnmpTrapOID, oidValue: oidSnmpTrapLinkDown},
	})
	l.handleTrapPacket(context.Background(), "10.0.0.5", packet)

	req := pusher.await(t, 2*time.Second)
	if len(req.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(req.Events))
	}
	ev := req.Events[0]
	if ev.ResourceID != 55 || ev.State != eventStateOffline || ev.Reason != reasonEventSNMPTrap {
		t.Fatalf("event = %+v, want resource 55 / offline / event_snmp_trap", ev)
	}
}

// 事件通道默认关闭：不设 env 时 Start 不监听任何端口（既有行为不变）。
func TestEventListenersAreOffByDefault(t *testing.T) {
	t.Setenv(eventSyslogAddrEnv, "")
	t.Setenv(eventTrapAddrEnv, "")
	p := New(nil, func() uint64 { return 1 }, nil)
	if err := p.Configure(pluginsConfigWithNoTargets()); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	p.mu.Lock()
	stop := p.stopEvents
	p.mu.Unlock()
	if stop != nil {
		p.mu.Lock()
		p.stopEvents = nil
		p.mu.Unlock()
		stop()
		t.Fatal("没有设置 env 却建了事件监听器（默认必须关闭）")
	}
	if err := p.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// 设了 env 才监听，并且 Stop 之后必须收起。
func TestEventListenersBindWhenEnvSetAndCloseOnStop(t *testing.T) {
	t.Setenv(eventSyslogAddrEnv, "127.0.0.1:0")
	t.Setenv(eventTrapAddrEnv, "")
	p := New(nil, func() uint64 { return 1 }, nil)
	if err := p.Configure(pluginsConfigWithNoTargets()); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	p.mu.Lock()
	stop := p.stopEvents
	p.mu.Unlock()
	if stop == nil {
		t.Fatal("设置了 ONGRID_MECHOPS_EVENT_SYSLOG_ADDR 却没有建监听器")
	}
	if err := p.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	p.mu.Lock()
	after := p.stopEvents
	p.mu.Unlock()
	if after != nil {
		t.Fatal("Stop 之后 stopEvents 必须被清空（否则 reconfigure 会漏 socket）")
	}
	stop() // 幂等：重复关闭不能 panic
}

// ---------------------------------------------------------------------------
// 测试用的 BER 编码器与 trap 构造器
// ---------------------------------------------------------------------------

type testVarbind struct {
	oid      string
	intValue int64
	isInt    bool
	oidValue string
}

func pluginsConfigWithNoTargets() plugins.PluginConfig {
	return plugins.PluginConfig{Spec: map[string]any{"targets": []any{}}}
}

// buildTrapPacket builds a SNMPv2c Trap-PDU datagram.
func buildTrapPacket(t *testing.T, community []byte, vbs []testVarbind) []byte {
	t.Helper()
	return buildTrapPacketWithVersion(t, snmpVersionV2c, community, vbs)
}

func buildTrapPacketWithVersion(t *testing.T, version int64, community []byte, vbs []testVarbind) []byte {
	t.Helper()
	encoded := make([][]byte, 0, len(vbs))
	for _, vb := range vbs {
		oidBytes := berTLV(snmpTagOID, testBEROID(vb.oid))
		var valBytes []byte
		switch {
		case vb.isInt:
			valBytes = berTLV(snmpTagInteger, testBERInt(vb.intValue))
		case vb.oidValue != "":
			valBytes = berTLV(snmpTagOID, testBEROID(vb.oidValue))
		default:
			valBytes = berTLV(snmpTagNull, nil)
		}
		encoded = append(encoded, berTLV(0x30, concatBytes(oidBytes, valBytes)))
	}
	vbList := berTLV(0x30, concatBytes(encoded...))
	pdu := berTLV(snmpPduTrapV2, concatBytes(
		berTLV(snmpTagInteger, testBERInt(1)), // request-id
		berTLV(snmpTagInteger, testBERInt(0)), // error-status
		berTLV(snmpTagInteger, testBERInt(0)), // error-index
		vbList,
	))
	return berTLV(0x30, concatBytes(
		berTLV(snmpTagInteger, testBERInt(version)),
		berTLV(snmpTagOctetString, community),
		pdu,
	))
}

func berTLV(tag byte, content []byte) []byte {
	l := len(content)
	if l < 0x80 {
		return concatBytes([]byte{tag, byte(l)}, content)
	}
	var lenBytes []byte
	for n := l; n > 0; n >>= 8 {
		lenBytes = append([]byte{byte(n & 0xff)}, lenBytes...)
	}
	return concatBytes([]byte{tag, byte(0x80 | len(lenBytes))}, lenBytes, content)
}

func testBERInt(v int64) []byte {
	if v >= 0 && v < 0x80 {
		return []byte{byte(v)}
	}
	var buf []byte
	for n := v; n != 0 && n != -1; n >>= 8 {
		buf = append([]byte{byte(n & 0xff)}, buf...)
	}
	return buf
}

func testBEROID(oid string) []byte {
	parts := strings.Split(oid, ".")
	nums := make([]int, 0, len(parts))
	for _, p := range parts {
		n := 0
		for _, r := range p {
			if r < '0' || r > '9' {
				return nil
			}
			n = n*10 + int(r-'0')
		}
		nums = append(nums, n)
	}
	if len(nums) < 2 {
		return nil
	}
	out := []byte{byte(nums[0]*40 + nums[1])}
	for _, n := range nums[2:] {
		if n < 0x80 {
			out = append(out, byte(n))
			continue
		}
		var tmp []byte
		for m := n; m > 0; m >>= 7 {
			tmp = append([]byte{byte(m & 0x7f)}, tmp...)
		}
		for i := 0; i < len(tmp)-1; i++ {
			tmp[i] |= 0x80
		}
		out = append(out, tmp...)
	}
	return out
}

func concatBytes(parts ...[]byte) []byte {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	out := make([]byte, 0, n)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}
