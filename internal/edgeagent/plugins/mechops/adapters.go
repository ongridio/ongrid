package mechops

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gosnmp/gosnmp"
)

// ---------------------------------------------------------------------------
// ICMP — reachability side evidence only (never a business metric for types
// whose protocol set excludes icmp, per SRS 3.10.1).
// ---------------------------------------------------------------------------

// ICMPAdapter performs a TCP fallback probe: raw ICMP needs CAP_NET_RAW which
// the edge container intentionally does not hold. A TCP dial on port 7/80/161
// is used as the reachability proxy and is documented as such.
type ICMPAdapter struct{}

func (a *ICMPAdapter) Key() string                   { return "icmp" }
func (a *ICMPAdapter) Protocols() []string           { return []string{ProtocolICMP} }
func (a *ICMPAdapter) Validate(map[string]any) error { return nil }

func (a *ICMPAdapter) Collect(ctx context.Context, t Target) ([]Sample, error) {
	host := hostOf(t.Endpoint)
	port := portOf(t.Spec, 161)
	d := net.Dialer{Timeout: timeoutOf(t)}
	start := time.Now()
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
	latency := float64(time.Since(start).Milliseconds())
	if err != nil {
		return []Sample{
			{Metric: metricName(t, "reachable"), Value: 0, Ts: time.Now()},
			{Metric: metricName(t, "latency_ms"), Value: latency, Ts: time.Now()},
		}, err
	}
	_ = conn.Close()
	return []Sample{
		{Metric: metricName(t, "reachable"), Value: 1, Ts: time.Now()},
		{Metric: metricName(t, "latency_ms"), Value: latency, Ts: time.Now()},
	}, nil
}

// ---------------------------------------------------------------------------
// HTTP probe — health endpoints of business apps / middleware.
// ---------------------------------------------------------------------------

// HTTPProbeAdapter issues one GET and derives health_status / latency.
type HTTPProbeAdapter struct{}

func (a *HTTPProbeAdapter) Key() string         { return "http_probe" }
func (a *HTTPProbeAdapter) Protocols() []string { return []string{ProtocolHTTPProbe} }

func (a *HTTPProbeAdapter) Validate(spec map[string]any) error {
	if p, ok := spec["path"].(string); ok && p != "" && !strings.HasPrefix(p, "/") {
		return fmt.Errorf("http_probe: path must start with /")
	}
	return nil
}

func (a *HTTPProbeAdapter) Collect(ctx context.Context, t Target) ([]Sample, error) {
	path, _ := t.Spec["path"].(string)
	if path == "" {
		path = "/healthz"
	}
	raw := t.Endpoint
	if !strings.HasPrefix(raw, "http") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(u.Path, path) {
		u.Path = strings.TrimSuffix(u.Path, "/") + path
	}
	ctx, cancel := context.WithTimeout(ctx, timeoutOf(t))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	// 设备侧 Web 入口普遍是自签证书，且 http://ip 常 301 到 https://ip
	// （例如 10.6.54.253）。默认跟随重定向并跳过证书链校验（与 manager 侧
	// probeHTTP 口径一致，见 collect_uc.go probeHTTP）；需要严格校验时在采集
	// 模板 spec_json 里显式设 "insecure_skip_verify": false。
	skipVerify := true
	if v, ok := t.Spec["insecure_skip_verify"].(bool); ok {
		skipVerify = v
	}
	tr := &http.Transport{
		//nolint:gosec // G402: 设备健康探测关注可达性，默认接受自签证书（可按 spec 关闭）
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: skipVerify},
		DisableKeepAlives: true,
	}
	client := &http.Client{Transport: tr, Timeout: timeoutOf(t)}
	defer tr.CloseIdleConnections()
	start := time.Now()
	resp, err := client.Do(req)
	latency := float64(time.Since(start).Milliseconds())
	now := time.Now()
	if err != nil {
		return []Sample{
			{Metric: metricName(t, "health_status"), Value: 0, Ts: now},
			{Metric: metricName(t, "p95_latency_ms"), Value: latency, Ts: now},
		}, err
	}
	defer resp.Body.Close()
	healthy := 0.0
	if resp.StatusCode < 400 {
		healthy = 1
	}
	samples := []Sample{
		{Metric: metricName(t, "health_status"), Value: healthy, Ts: now},
		{Metric: metricName(t, "p95_latency_ms"), Value: latency, Ts: now},
		{Metric: metricName(t, "http_error_rate"), Value: boolToPct(resp.StatusCode >= 500), Ts: now},
	}
	if healthy == 0 {
		return samples, fmt.Errorf("http_probe: status %d", resp.StatusCode)
	}
	return samples, nil
}

// ---------------------------------------------------------------------------
// SNMP — v2c / v3, driven entirely by spec (no hardcoded OIDs beyond the
// universal sysUpTime / ifOperStatus).
// ---------------------------------------------------------------------------

// SNMPAdapter reuses the existing gosnmp dependency.
type SNMPAdapter struct{}

func (a *SNMPAdapter) Key() string         { return "snmp" }
func (a *SNMPAdapter) Protocols() []string { return []string{ProtocolSNMP} }

func (a *SNMPAdapter) Validate(spec map[string]any) error {
	version, _ := spec["version"].(string)
	if version == "" {
		version = "2c"
	}
	switch version {
	case "2c", "3":
	default:
		return fmt.Errorf("snmp: version must be 2c or 3")
	}
	if version == "3" {
		if s, _ := spec["security_level"].(string); s == "" {
			return fmt.Errorf("snmp: security_level is required for v3")
		}
	}
	return nil
}

// collectOIDs is the spec-driven OID list: {"oids":[{"oid":"1.3...","metric":"if_oper_status","scale":1}]}
type snmpOID struct {
	OID    string  `json:"oid"`
	Metric string  `json:"metric"`
	Scale  float64 `json:"scale"`
}

func (a *SNMPAdapter) Collect(ctx context.Context, t Target) ([]Sample, error) {
	host := hostOf(t.Endpoint)
	port := uint16(portOf(t.Spec, 161))
	version, _ := t.Spec["version"].(string)
	community, _ := t.Spec["community"].(string)
	client := &gosnmp.GoSNMP{
		Target: host, Port: port,
		Timeout: timeoutOf(t), Retries: t.RetryMax,
		Context: ctx,
	}
	if version == "3" {
		client.Version = gosnmp.Version3
		client.SecurityModel = gosnmp.UserSecurityModel
		level, _ := t.Spec["security_level"].(string)
		switch level {
		case "noAuthNoPriv":
			client.MsgFlags = gosnmp.NoAuthNoPriv
		case "authNoPriv":
			client.MsgFlags = gosnmp.AuthNoPriv
		default:
			client.MsgFlags = gosnmp.AuthPriv
		}
		user, _ := t.Spec["username"].(string)
		authPass, _ := t.Spec["auth_password"].(string)
		privPass, _ := t.Spec["priv_password"].(string)
		client.SecurityParameters = &gosnmp.UsmSecurityParameters{
			UserName: user, AuthenticationPassphrase: authPass,
			AuthenticationProtocol: gosnmp.SHA,
			PrivacyPassphrase:      privPass, PrivacyProtocol: gosnmp.AES,
		}
	} else {
		client.Version = gosnmp.Version2c
		if community == "" {
			community = "public"
		}
		client.Community = community
	}
	if err := client.Connect(); err != nil {
		return []Sample{{Metric: metricName(t, "reachable"), Value: 0, Ts: time.Now()}}, err
	}
	defer func() { _ = client.Conn.Close() }()

	now := time.Now()
	samples := []Sample{{Metric: metricName(t, "reachable"), Value: 1, Ts: now}}
	oids := parseOIDs(t.Spec)
	if len(oids) == 0 {
		// Universal fallback: sysUpTime exists on every SNMP agent.
		oids = []snmpOID{{OID: "1.3.6.1.2.1.1.3.0", Metric: "uptime_seconds", Scale: 0.01}}
	}
	for _, o := range oids {
		packet, err := client.Get([]string{o.OID})
		if err != nil || len(packet.Variables) == 0 {
			continue
		}
		v := packet.Variables[0]
		samples = append(samples, Sample{
			Metric: metricName(t, o.Metric),
			Value:  snmpValue(v) * scaleOr(o.Scale),
			Ts:     now,
		})
	}
	return samples, nil
}

func parseOIDs(spec map[string]any) []snmpOID {
	raw, ok := spec["oids"].([]any)
	if !ok {
		return nil
	}
	out := make([]snmpOID, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		oid, _ := m["oid"].(string)
		metric, _ := m["metric"].(string)
		if oid == "" || metric == "" {
			continue
		}
		scale := 1.0
		if s, ok := m["scale"].(float64); ok && s != 0 {
			scale = s
		}
		out = append(out, snmpOID{OID: oid, Metric: metric, Scale: scale})
	}
	return out
}

func snmpValue(v gosnmp.SnmpPDU) float64 {
	switch x := v.Value.(type) {
	case uint:
		return float64(x)
	case uint32:
		return float64(x)
	case uint64:
		return float64(x)
	case int:
		return float64(x)
	case int32:
		return float64(x)
	case int64:
		return float64(x)
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}

// ---------------------------------------------------------------------------
// Agent Prom — scrape an exporter /metrics endpoint and pass through the
// mechops_* series it already exposes.
// ---------------------------------------------------------------------------

// AgentPromAdapter scrapes a Prometheus text endpoint.
type AgentPromAdapter struct{}

func (a *AgentPromAdapter) Key() string                   { return "agent_prom" }
func (a *AgentPromAdapter) Protocols() []string           { return []string{ProtocolAgentProm} }
func (a *AgentPromAdapter) Validate(map[string]any) error { return nil }

func (a *AgentPromAdapter) Collect(ctx context.Context, t Target) ([]Sample, error) {
	raw := t.Endpoint
	if !strings.HasPrefix(raw, "http") {
		raw = "http://" + raw
	}
	if !strings.Contains(raw, "/metrics") {
		raw = strings.TrimSuffix(raw, "/") + "/metrics"
	}
	ctx, cancel := context.WithTimeout(ctx, timeoutOf(t))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return []Sample{{Metric: metricName(t, "up"), Value: 0, Ts: time.Now()}}, err
	}
	defer resp.Body.Close()
	samples, perr := parsePromText(resp.Body, t)
	if perr != nil {
		return samples, perr
	}
	if len(samples) == 0 {
		return []Sample{{Metric: metricName(t, "up"), Value: 1, Ts: time.Now()}}, nil
	}
	return samples, nil
}

// ---------------------------------------------------------------------------
// Modbus TCP — minimal MBAP + FC03/FC04 client, register map from spec.
// ---------------------------------------------------------------------------

// ModbusAdapter reads holding / input registers. Byte order, data type and
// scaling all come from spec so no vendor address is hardcoded (F-04).
type ModbusAdapter struct{}

func (a *ModbusAdapter) Key() string         { return "modbus_tcp" }
func (a *ModbusAdapter) Protocols() []string { return []string{ProtocolModbusTCP} }

func (a *ModbusAdapter) Validate(spec map[string]any) error {
	if _, ok := spec["registers"]; ok {
		if _, ok := spec["registers"].([]any); !ok {
			return fmt.Errorf("modbus_tcp: registers must be an array")
		}
	}
	return nil
}

func (a *ModbusAdapter) Collect(ctx context.Context, t Target) ([]Sample, error) {
	unit := portOf(t.Spec, 1)
	if u, ok := t.Spec["unit_id"].(float64); ok && u > 0 {
		unit = uint16(u)
	}
	regs := parseRegisters(t.Spec)
	if len(regs) == 0 {
		return nil, errors.New("modbus_tcp: spec.registers is empty (vendor address table required)")
	}
	host := hostOf(t.Endpoint)
	port := portOf(t.Spec, 502)
	d := net.Dialer{Timeout: timeoutOf(t)}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
	if err != nil {
		return []Sample{{Metric: metricName(t, "reachable"), Value: 0, Ts: time.Now()}}, err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(timeoutOf(t)))
	now := time.Now()
	out := []Sample{{Metric: metricName(t, "reachable"), Value: 1, Ts: now}}
	for _, r := range regs {
		vals, err := modbusRead(conn, byte(unit), r.Function, r.Address, r.Count)
		if err != nil {
			continue
		}
		out = append(out, Sample{Metric: metricName(t, r.Metric), Value: decodeRegisters(vals, r) * scaleOr(r.Scale), Ts: now})
	}
	return out, nil
}

type modbusRegister struct {
	Address  uint16
	Count    uint16
	Function byte
	Metric   string
	Scale    float64
	Type     string
}

func parseRegisters(spec map[string]any) []modbusRegister {
	raw, ok := spec["registers"].([]any)
	if !ok {
		return nil
	}
	out := make([]modbusRegister, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		metric, _ := m["metric"].(string)
		if metric == "" {
			continue
		}
		addr, _ := m["address"].(float64)
		count := 1.0
		if c, ok := m["count"].(float64); ok && c > 0 {
			count = c
		}
		fn := byte(3)
		if f, ok := m["function"].(float64); ok && (f == 3 || f == 4) {
			fn = byte(f)
		}
		typ, _ := m["type"].(string)
		scale := 1.0
		if s, ok := m["scale"].(float64); ok && s != 0 {
			scale = s
		}
		out = append(out, modbusRegister{
			Address: uint16(addr), Count: uint16(count), Function: fn,
			Metric: metric, Scale: scale, Type: typ,
		})
	}
	return out
}

// modbusRead issues one FC03/FC04 request.
func modbusRead(conn net.Conn, unit byte, fn byte, addr, count uint16) ([]byte, error) {
	if count == 0 || count > 125 {
		return nil, fmt.Errorf("modbus: invalid count %d", count)
	}
	req := []byte{
		0x00, 0x01, 0x00, 0x00, 0x00, 0x06, unit, fn,
		byte(addr >> 8), byte(addr), byte(count >> 8), byte(count),
	}
	if _, err := conn.Write(req); err != nil {
		return nil, err
	}
	hdr := make([]byte, 9)
	if _, err := readFull(conn, hdr); err != nil {
		return nil, err
	}
	if hdr[7] != fn {
		return nil, fmt.Errorf("modbus: exception code %d", hdr[8])
	}
	n := int(hdr[8])
	body := make([]byte, n)
	if _, err := readFull(conn, body); err != nil {
		return nil, err
	}
	return body, nil
}

func readFull(conn net.Conn, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := conn.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func decodeRegisters(buf []byte, r modbusRegister) float64 {
	if len(buf) < 2 {
		return 0
	}
	switch strings.ToLower(r.Type) {
	case "int16":
		return float64(int16(uint16(buf[0])<<8 | uint16(buf[1])))
	case "uint32", "float32":
		if len(buf) < 4 {
			return 0
		}
		if strings.EqualFold(r.Type, "float32") {
			bits := uint32(buf[0])<<24 | uint32(buf[1])<<16 | uint32(buf[2])<<8 | uint32(buf[3])
			return float64(float32FromBits(bits))
		}
		return float64(uint32(buf[0])<<24 | uint32(buf[1])<<16 | uint32(buf[2])<<8 | uint32(buf[3]))
	default:
		return float64(uint16(buf[0])<<8 | uint16(buf[1]))
	}
}

// ---------------------------------------------------------------------------
// ONVIF — SOAP GetSystemDateAndTime probe (no PTZ, per 4.7.7).
// ---------------------------------------------------------------------------

// ONVIFAdapter posts a minimal WS-Security-free GetSystemDateAndTime request.
type ONVIFAdapter struct{}

func (a *ONVIFAdapter) Key() string                   { return "onvif" }
func (a *ONVIFAdapter) Protocols() []string           { return []string{ProtocolONVIF} }
func (a *ONVIFAdapter) Validate(map[string]any) error { return nil }

const onvifProbeBody = `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">
 <s:Body xmlns:tds="http://www.onvif.org/ver10/device/wsdl">
  <tds:GetSystemDateAndTime/>
 </s:Body>
</s:Envelope>`

func (a *ONVIFAdapter) Collect(ctx context.Context, t Target) ([]Sample, error) {
	endpoint := t.Endpoint
	if !strings.HasPrefix(endpoint, "http") {
		endpoint = "http://" + endpoint + "/onvif/device_service"
	}
	ctx, cancel := context.WithTimeout(ctx, timeoutOf(t))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(onvifProbeBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", `application/soap+xml; charset=utf-8`)
	start := time.Now()
	resp, err := (&http.Client{}).Do(req)
	latency := float64(time.Since(start).Milliseconds())
	now := time.Now()
	if err != nil {
		return []Sample{
			{Metric: metricName(t, "online"), Value: 0, Ts: now},
			{Metric: metricName(t, "latency_ms"), Value: latency, Ts: now},
		}, err
	}
	defer resp.Body.Close()
	ok := 0.0
	if resp.StatusCode == http.StatusOK {
		ok = 1
	}
	samples := []Sample{
		{Metric: metricName(t, "online"), Value: ok, Ts: now},
		{Metric: metricName(t, "latency_ms"), Value: latency, Ts: now},
	}
	if ok == 0 {
		return samples, fmt.Errorf("onvif: status %d", resp.StatusCode)
	}
	return samples, nil
}

// ---------------------------------------------------------------------------
// GB28181 — SIP signalling is out of scope for this iteration (2-4 person
// months per HLD 4.3). The adapter exists so the enum is complete and the
// failure is explicit rather than silent.
// ---------------------------------------------------------------------------

// GB28181Adapter reports a clear unsupported error until the SIP stack lands.
type GB28181Adapter struct{}

func (a *GB28181Adapter) Key() string         { return "gb28181" }
func (a *GB28181Adapter) Protocols() []string { return []string{ProtocolGB28181} }

func (a *GB28181Adapter) Validate(spec map[string]any) error {
	if id, _ := spec["gb28181_id"].(string); id == "" {
		return errors.New("gb28181: spec.gb28181_id is required")
	}
	return nil
}

func (a *GB28181Adapter) Collect(context.Context, Target) ([]Sample, error) {
	return nil, errors.New("gb28181: SIP signalling not implemented in this build (requires the SIP stack selected in HLD 4.3)")
}

// ---------------------------------------------------------------------------
// Serial dry contact — the DTU presents a TCP socket; the frame template is
// vendor supplied (no national standard), so it comes from spec verbatim.
// ---------------------------------------------------------------------------

// DryContactAdapter writes the probe frame and reads a response frame.
type DryContactAdapter struct{}

func (a *DryContactAdapter) Key() string         { return "serial_drycontact" }
func (a *DryContactAdapter) Protocols() []string { return []string{ProtocolSerialDryContact} }

func (a *DryContactAdapter) Validate(spec map[string]any) error {
	if f, _ := spec["probe_hex"].(string); f == "" {
		return errors.New("serial_drycontact: spec.probe_hex is required (vendor DTU frame)")
	}
	return nil
}

func (a *DryContactAdapter) Collect(ctx context.Context, t Target) ([]Sample, error) {
	probe, _ := t.Spec["probe_hex"].(string)
	metric, _ := t.Spec["metric"].(string)
	if metric == "" {
		metric = "comm_status"
	}
	payload, err := hexDecode(probe)
	if err != nil {
		return nil, err
	}
	host := hostOf(t.Endpoint)
	port := portOf(t.Spec, 4001)
	d := net.Dialer{Timeout: timeoutOf(t)}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
	now := time.Now()
	if err != nil {
		return []Sample{{Metric: metricName(t, metric), Value: 0, Ts: now}}, err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(timeoutOf(t)))
	if _, err := conn.Write(payload); err != nil {
		return []Sample{{Metric: metricName(t, metric), Value: 0, Ts: now}}, err
	}
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if err != nil {
		return []Sample{{Metric: metricName(t, metric), Value: 0, Ts: now}}, err
	}
	value := 1.0
	if expect, ok := t.Spec["expect_hex"].(string); ok && expect != "" {
		if !strings.EqualFold(strings.TrimSpace(expect), hexEncode(buf[:n])) {
			value = 0
		}
	}
	return []Sample{{Metric: metricName(t, metric), Value: value, Ts: now}}, nil
}

// ---------------------------------------------------------------------------
// shared helpers
// ---------------------------------------------------------------------------

func metricName(t Target, metric string) string {
	if strings.HasPrefix(metric, "mechops_") {
		return metric
	}
	return "mechops_" + t.ResourceType + "_" + metric
}

func timeoutOf(t Target) time.Duration {
	if t.TimeoutMS <= 0 {
		return 3 * time.Second
	}
	return time.Duration(t.TimeoutMS) * time.Millisecond
}

func hostOf(endpoint string) string {
	if strings.Contains(endpoint, "://") {
		if u, err := url.Parse(endpoint); err == nil {
			return u.Hostname()
		}
	}
	if host, _, err := net.SplitHostPort(endpoint); err == nil {
		return host
	}
	return endpoint
}

func portOf(spec map[string]any, def uint16) uint16 {
	if p, ok := spec["port"].(float64); ok && p > 0 && p < 65536 {
		return uint16(p)
	}
	return def
}

func scaleOr(v float64) float64 {
	if v == 0 {
		return 1
	}
	return v
}

func boolToPct(b bool) float64 {
	if b {
		return 100
	}
	return 0
}

func hexDecode(s string) ([]byte, error) {
	clean := strings.NewReplacer(" ", "", "-", "", ":", "").Replace(s)
	if len(clean)%2 != 0 {
		return nil, errors.New("odd hex length")
	}
	out := make([]byte, len(clean)/2)
	for i := 0; i < len(out); i++ {
		v, err := strconv.ParseUint(clean[i*2:i*2+2], 16, 8)
		if err != nil {
			return nil, err
		}
		out[i] = byte(v)
	}
	return out, nil
}

func hexEncode(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = digits[v>>4]
		out[i*2+1] = digits[v&0x0f]
	}
	return string(out)
}
