package mechops

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// FR-203 目标可达性探测（P1-2 / P1-3 假阴性）
//
// 三条断言对应 QA 在 47 上观察到的三种假阴性：
//
//	① http_probe 跟随 301 撞上自签证书 → x509 报错 → reachable=false
//	② 非 http 协议一律 dial :161（摄像机/Modbus/exporter 在 161 上没有服务）
//	③ "无法合理探测"的协议（串口干接点）也必须给一句能看懂的 error，而不是
//	   瞎 dial 出一个"设备不在"的结论
// ---------------------------------------------------------------------------

// TestProbeEndpointDoesNotFollowRedirectToSelfSignedHTTPS 是 ①：
// 3xx 本身已经是"网络路径存在"的证据，跟随它只会撞到设备自签证书上。
func TestProbeEndpointDoesNotFollowRedirectToSelfSignedHTTPS(t *testing.T) {
	t.Parallel()

	tlsTarget := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer tlsTarget.Close()

	// 301 → 自签 https。默认的 http.DefaultClient 会跟过去，然后 x509 报错。
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, tlsTarget.URL+r.URL.Path, http.StatusMovedPermanently)
	}))
	defer redirector.Close()

	profile := &mechops.CollectProfile{Protocol: mechops.ProtocolHTTPProbe, SpecJSON: `{"path":"/health"}`}
	endpoint := strings.TrimPrefix(redirector.URL, "http://")

	if err := probeEndpoint(context.Background(), profile, endpoint, 3*time.Second); err != nil {
		t.Fatalf("301→自签 https 被判成不可达（假阴性回归）：%v", err)
	}
}

// TestProbeEndpointNeverFollowsRedirects 把"不跟随重定向"这条钉死。
//
// 上一个用例单独还不够：传输层已经 InsecureSkipVerify，跟随 301 到自签 https
// 也会成功，于是"到底有没有跟随"在那条用例里观察不到。这里把重定向目标指向
// 一个**必然连不上**的地址（127.0.0.1:1）：只要客户端跟了过去，结果就是
// connection refused。
func TestProbeEndpointNeverFollowsRedirects(t *testing.T) {
	t.Parallel()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/dead", http.StatusFound)
	}))
	defer redirector.Close()

	profile := &mechops.CollectProfile{Protocol: mechops.ProtocolHTTPProbe, SpecJSON: `{"path":"/health"}`}
	endpoint := strings.TrimPrefix(redirector.URL, "http://")
	if err := probeEndpoint(context.Background(), profile, endpoint, 3*time.Second); err != nil {
		t.Fatalf("302 被跟随了（探测只断可达，不跟跳转）：%v", err)
	}
}

// TestProbeEndpointHTTPStatusRules 钉住"哪些 HTTP 状态算可达"。
func TestProbeEndpointHTTPStatusRules(t *testing.T) {
	t.Parallel()
	cases := []struct {
		status  int
		wantErr bool
	}{
		{http.StatusOK, false},
		{http.StatusFound, false},
		{http.StatusUnauthorized, false}, // 有响应 = 路径通
		{http.StatusNotFound, false},
		{http.StatusInternalServerError, true},
		{http.StatusBadGateway, true},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
		}))
		profile := &mechops.CollectProfile{Protocol: mechops.ProtocolHTTPProbe, SpecJSON: `{"path":"/health"}`}
		err := probeEndpoint(context.Background(), profile, strings.TrimPrefix(srv.URL, "http://"), 3*time.Second)
		srv.Close()
		if tc.wantErr && err == nil {
			t.Errorf("status %d 应判不可达", tc.status)
		}
		if !tc.wantErr && err != nil {
			t.Errorf("status %d 应判可达，得到 %v", tc.status, err)
		}
	}
}

// TestProbeEndpointUsesProtocolPort 是 ②：非 http 协议不再一律 dial :161。
func TestProbeEndpointUsesProtocolPort(t *testing.T) {
	t.Parallel()
	addr, port := openLocalListener(t)

	// onvif + spec_json.port：模型里"端口覆盖"的通道。
	profile := &mechops.CollectProfile{
		Protocol: mechops.ProtocolONVIF,
		SpecJSON: fmt.Sprintf(`{"port":%d}`, port),
	}
	if err := probeEndpoint(context.Background(), profile, "127.0.0.1", 3*time.Second); err != nil {
		t.Fatalf("onvif 目标（spec_json.port=%d，监听 %s）应可达：%v", port, addr, err)
	}

	// endpoint 自带端口时不再拼默认端口（听 10203 这类高位端口的 target）。
	profile2 := &mechops.CollectProfile{Protocol: mechops.ProtocolModbusTCP, SpecJSON: `{}`}
	if err := probeEndpoint(context.Background(), profile2, addr, 3*time.Second); err != nil {
		t.Fatalf("endpoint 自带端口的 modbus 目标应可达：%v", err)
	}
}

// TestProbeEndpointDefaultPortsArePerProtocol 钉住协议默认端口表本身：
// 这张表错了，上面的用例（走 spec 覆盖）仍会通过，而生产照旧假阴性。
func TestProbeEndpointDefaultPortsArePerProtocol(t *testing.T) {
	t.Parallel()
	want := map[string]int{
		mechops.ProtocolSNMP:      161,
		mechops.ProtocolModbusTCP: 502,
		mechops.ProtocolONVIF:     80,
		mechops.ProtocolAgentProm: 9100,
		mechops.ProtocolGB28181:   5060,
		mechops.ProtocolHTTPProbe: 80,
	}
	for protocol, port := range want {
		got, ok := protocolDefaultPort[protocol]
		if !ok {
			t.Errorf("协议 %q 没有默认探测端口", protocol)
			continue
		}
		if got != port {
			t.Errorf("协议 %q 默认端口 = %d，want %d", protocol, got, port)
		}
	}

	// onvif 走默认端口时 dial 的是 :80（摄像机 10.6.54.253:80 的真实验收口径）。
	// 本机没有 80 端口的服务时必然失败，失败信息里必须能看见 :80 —— 那正是
	// "没有再 dial 161" 的证据。
	profile := &mechops.CollectProfile{Protocol: mechops.ProtocolONVIF, SpecJSON: `{}`}
	err := probeEndpoint(context.Background(), profile, "127.0.0.1", 500*time.Millisecond)
	if err != nil && !strings.Contains(err.Error(), ":80") {
		t.Fatalf("onvif 默认端口应拨 :80，实际错误：%v", err)
	}
}

// TestProbeEndpointRefusesUnprobeableProtocol 是 ③：说清楚"这个协议没法从
// manager 探"，而不是给出一个看起来像"设备离线"的 false。
func TestProbeEndpointRefusesUnprobeableProtocol(t *testing.T) {
	t.Parallel()
	profile := &mechops.CollectProfile{Protocol: mechops.ProtocolSerialDryContact, SpecJSON: `{}`}
	err := probeEndpoint(context.Background(), profile, "127.0.0.1", time.Second)
	if err == nil {
		t.Fatal("serial_drycontact 没有 IP 端点，必须给出明确 error")
	}
	if !strings.Contains(err.Error(), "serial_drycontact") {
		t.Fatalf("error 应点名协议，实际：%v", err)
	}

	// 未知协议且没有 spec_json.port：同样给明确 error，不猜端口。
	unknown := &mechops.CollectProfile{Protocol: "vendor_specific", SpecJSON: `{}`}
	if err := probeEndpoint(context.Background(), unknown, "127.0.0.1", time.Second); err == nil {
		t.Fatal("未知协议没有默认端口时不能瞎 dial")
	}
}

// TestProbeEndpointClosedPortIsUnreachable 守住反例：探测真的会区分通/不通，
// 否则上面几条"应可达"全是空断言。
func TestProbeEndpointClosedPortIsUnreachable(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // 端口从此确定是关闭的
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("split %q: %v", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("atoi %q: %v", portStr, err)
	}
	profile := &mechops.CollectProfile{Protocol: mechops.ProtocolONVIF, SpecJSON: fmt.Sprintf(`{"port":%d}`, port)}
	if err := probeEndpoint(context.Background(), profile, "127.0.0.1", 500*time.Millisecond); err == nil {
		t.Fatalf("关闭的端口 %d 必须判不可达", port)
	}
}

// TestHasExplicitPortHandlesIPv6 钉住"endpoint 自带的端口"的判定：
// 用 strings.Contains(":") 会把 IPv6 字面量误判成"已经有端口"。
func TestHasExplicitPortHandlesIPv6(t *testing.T) {
	t.Parallel()
	cases := map[string]bool{
		"10.6.54.253":    false,
		"10.6.54.253:80": true,
		"[::1]:80":       true,
		"[::1]":          false,
		"::1":            false,
		"camera-01":      false,
	}
	for endpoint, want := range cases {
		if got := hasExplicitPort(endpoint); got != want {
			t.Errorf("hasExplicitPort(%q) = %v，want %v", endpoint, got, want)
		}
	}
}

// openLocalListener opens a TCP listener on a random loopback port.
func openLocalListener(t *testing.T) (addr string, port int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	hostPort := ln.Addr().String()
	_, p, err := net.SplitHostPort(hostPort)
	if err != nil {
		t.Fatalf("split %q: %v", hostPort, err)
	}
	n := 0
	for _, ch := range p {
		n = n*10 + int(ch-'0')
	}
	return hostPort, n
}
