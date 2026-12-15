package mechops

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestHTTPProbeAdapterAcceptsSelfSignedRedirect 对应 2026-12-16 复验 S-02：
// 设备 Web 入口 http://ip 301 到 https://ip（自签证书）时，http_probe 不能因为
// x509 校验失败把真实可达的设备判成 collect_failed。
func TestHTTPProbeAdapterAcceptsSelfSignedRedirect(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer tlsSrv.Close()

	// httptest TLS server 的 URL 是 https://127.0.0.1:port；rewrite 成
	// http://127.0.0.1:port 再 301 到它的 https 地址，模拟真实摄像机行为。
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := strings.Replace(tlsSrv.URL, "https://", "https://", 1) + r.URL.Path
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	}))
	defer plainSrv.Close()

	a := &HTTPProbeAdapter{}
	// 1) 直连自签 HTTPS
	samples, err := a.Collect(context.Background(), Target{
		ID: "t-tls", ResourceID: 1, ResourceType: "camera", Protocol: ProtocolHTTPProbe,
		AdapterKey: "http_probe", Endpoint: tlsSrv.URL, TimeoutMS: 3000,
		Spec: map[string]any{"path": "/healthz"},
	})
	if err != nil {
		t.Fatalf("直连自签 HTTPS 应当采集成功，got err=%v", err)
	}
	if len(samples) == 0 || samples[0].Value != 1 {
		t.Fatalf("health_status 应为 1，samples=%+v", samples)
	}
	// 2) HTTP 301 → 自签 HTTPS（10.6.54.253:80 的真实形态）
	if _, err := a.Collect(context.Background(), Target{
		ID: "t-redirect", ResourceID: 2, ResourceType: "camera", Protocol: ProtocolHTTPProbe,
		AdapterKey: "http_probe", Endpoint: strings.Replace(plainSrv.URL, "http://", "", 1), TimeoutMS: 3000,
		Spec: map[string]any{"path": "/healthz"},
	}); err != nil {
		t.Fatalf("301→自签 HTTPS 应当采集成功，got err=%v", err)
	}
}

// TestHTTPProbeAdapterHonoursStrictVerify 显式关闭跳过校验时仍应校验证书，
// 保证“默认宽松 + 可收紧”的配置面真实存在。
func TestHTTPProbeAdapterHonoursStrictVerify(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer tlsSrv.Close()

	a := &HTTPProbeAdapter{}
	_, err := a.Collect(context.Background(), Target{
		ID: "t-strict", ResourceID: 3, ResourceType: "camera", Protocol: ProtocolHTTPProbe,
		AdapterKey: "http_probe", Endpoint: tlsSrv.URL, TimeoutMS: 3000,
		Spec: map[string]any{"path": "/healthz", "insecure_skip_verify": false},
	})
	if err == nil {
		t.Fatal("insecure_skip_verify=false 时自签证书应被拒绝，却采集成功了")
	}
}
