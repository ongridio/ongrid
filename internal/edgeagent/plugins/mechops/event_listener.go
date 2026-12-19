package mechops

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/tunnel"
)

// ---------------------------------------------------------------------------
// FR-205「事件优先通道」— Edge 侧
// ---------------------------------------------------------------------------
//
// 采集轮询（sample 驱动）有去抖和阈值：一次链路 down 要等一轮采集、再等
// status 循环判成 offline 才可见。器件的 syslog / SNMP trap 是"立刻知道"
// 的那条路，本条通道把它接上：
//
//	syslog(UDP) 或 SNMPv2c Trap(UDP)  →  按源 IP 匹配 target  →  push_mechops_events
//
// Manager 侧收到后绕过 sample 去抖直接置 offline/online（event_uc.go）。
//
// **默认关闭**，且不接受 manager 下发的 spec 开关：两个监听地址只能由 Edge
// 本机环境变量给出（ONGRID_MECHOPS_EVENT_SYSLOG_ADDR /
// ONGRID_MECHOPS_EVENT_TRAP_ADDR）。理由和 ONGRID_MECHOPS_POOL_SIZE 一样 ——
// "谁可以在这个网段上朝这个端口发 trap" 是主机网络策略，不是云端的配置项：
// 让它随 spec 变化等于允许一条管理面 RPC 打开一台 Edge 的 UDP 端口。
const (
	eventSyslogAddrEnv = "ONGRID_MECHOPS_EVENT_SYSLOG_ADDR"
	eventTrapAddrEnv   = "ONGRID_MECHOPS_EVENT_TRAP_ADDR"

	// Event state vocabulary on the wire.
	eventStateOffline = "offline"
	eventStateOnline  = "online"

	// Event reason codes: they end up in mechops_status_current.reason_code, so
	// an operator reading the timeline can tell an event-driven transition from
	// a sample-driven one (sample_ok / offline_timeout / ...).
	reasonEventSyslog   = "event_syslog"
	reasonEventSNMPTrap = "event_snmp_trap"

	// SNMPv2c / SNMPv2-PDU constants used by the minimal BER decoder below.
	snmpVersionV2c     = 1
	snmpTagSequence    = 0x30
	snmpTagInteger     = 0x02
	snmpTagOctetString = 0x04
	snmpTagOID         = 0x06
	snmpPduTrapV2      = 0xA7
	snmpTagNull        = 0x05

	// Well-known OIDs the trap classifier looks at.
	oidSnmpTrapOID      = "1.3.6.1.6.3.1.1.4.1.0"
	oidSnmpTrapLinkDown = "1.3.6.1.6.3.1.1.5.3"
	oidSnmpTrapLinkUp   = "1.3.6.1.6.3.1.1.5.4"
	oidIfOperStatus     = "1.3.6.1.2.1.2.2.1.8"
	// IF-MIB ifOperStatus values (RFC 2863).
	ifOperStatusUp   = 1
	ifOperStatusDown = 2

	eventMaxDatagramBytes = 64 << 10
)

// startEventListeners opens the env-configured event sockets for one plugin
// run. With neither env var set it installs nothing and returns nil, so the
// plugin keeps its sample-only behaviour (FR-205 default off).
func (p *Plugin) startEventListeners(ctx context.Context, targets []Target) func() {
	syslogAddr := strings.TrimSpace(os.Getenv(eventSyslogAddrEnv))
	trapAddr := strings.TrimSpace(os.Getenv(eventTrapAddrEnv))
	if syslogAddr == "" && trapAddr == "" {
		return nil
	}
	l := &eventListener{plugin: p, targets: targets, log: p.log}
	var socks []*udpEventSocket
	if syslogAddr != "" {
		if sock, err := l.listenUDP(ctx, syslogAddr, "syslog", l.handleSyslogPacket); err != nil {
			p.log.Warn("mechops: event syslog listener not started",
				slog.String("env", eventSyslogAddrEnv), slog.String("addr", syslogAddr), slog.Any("err", err))
		} else {
			socks = append(socks, sock)
		}
	}
	if trapAddr != "" {
		if sock, err := l.listenUDP(ctx, trapAddr, "snmp_trap", l.handleTrapPacket); err != nil {
			p.log.Warn("mechops: event trap listener not started",
				slog.String("env", eventTrapAddrEnv), slog.String("addr", trapAddr), slog.Any("err", err))
		} else {
			socks = append(socks, sock)
		}
	}
	return func() {
		for _, s := range socks {
			s.Close()
		}
	}
}

// eventListener is the per-run event intake. targets is the parsed spec of the
// run that opened the sockets: after a reconfigure the plugin restarts and a
// fresh listener sees the new target list.
type eventListener struct {
	plugin  *Plugin
	targets []Target
	log     *slog.Logger
}

// udpEventSocket is one bound UDP socket plus an idempotent closer.
type udpEventSocket struct {
	conn net.PacketConn
	kind string
	once sync.Once
	// closed lets the read loop tell "shut down on purpose" from "the socket
	// broke": only the latter deserves a WARN, otherwise every clean Stop would
	// log an error an operator would chase.
	closed atomic.Bool
}

// Addr is the bound local address ("1.2.3.4:1514"). Tests use it to find the
// ephemeral port; logs use it to show what the plugin actually listens on.
func (s *udpEventSocket) Addr() string {
	if s == nil || s.conn == nil {
		return ""
	}
	return s.conn.LocalAddr().String()
}

// Close releases the socket. Safe to call more than once (Stop and the context
// watcher both race to close it).
func (s *udpEventSocket) Close() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		s.closed.Store(true)
		if s.conn != nil {
			_ = s.conn.Close()
		}
	})
}

// listenUDP binds one UDP socket and pumps datagrams into handle until the
// socket is closed or ctx is cancelled.
//
// A read error ends the loop instead of spinning: after Close the read returns
// an error by design, and a genuinely broken socket would otherwise burn a
// core logging the same error. The listener is re-created on the next Start
// (reconfigure), which is exactly the recovery path an operator already uses.
func (l *eventListener) listenUDP(ctx context.Context, addr, kind string, handle func(ctx context.Context, srcIP string, payload []byte)) (*udpEventSocket, error) {
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}
	sock := &udpEventSocket{conn: pc, kind: kind}
	go func() {
		<-ctx.Done()
		sock.Close()
	}()
	go func() {
		buf := make([]byte, eventMaxDatagramBytes)
		for {
			n, from, rerr := pc.ReadFrom(buf)
			if rerr != nil {
				select {
				case <-ctx.Done():
					return
				default:
				}
				if !sock.closed.Load() {
					l.log.Warn("mechops: event listener read failed",
						slog.String("kind", kind), slog.Any("err", rerr))
				}
				return
			}
			if n == 0 {
				continue
			}
			payload := make([]byte, n)
			copy(payload, buf[:n])
			handle(ctx, sourceIP(from), payload)
		}
	}()
	l.log.Info("mechops: event listener up", slog.String("kind", kind), slog.String("addr", sock.Addr()))
	return sock, nil
}

// sourceIP renders the peer address of a datagram. Returning "" (rather than
// panicking or matching everything) makes an unknown transport fail closed:
// no target matches an empty IP, so the event is dropped.
func sourceIP(from net.Addr) string {
	switch a := from.(type) {
	case *net.UDPAddr:
		if a == nil || a.IP == nil {
			return ""
		}
		return a.IP.String()
	case nil:
		return ""
	default:
		host, _, err := net.SplitHostPort(a.String())
		if err != nil {
			return strings.Trim(a.String(), "[]")
		}
		return strings.Trim(host, "[]")
	}
}

// handleSyslogPacket classifies one syslog datagram and reports the link state
// it implies, if any.
func (l *eventListener) handleSyslogPacket(ctx context.Context, srcIP string, payload []byte) {
	line := strings.TrimSpace(string(payload))
	state, ok := syslogLineState(line)
	if !ok {
		l.log.Debug("mechops: syslog line not classifiable",
			slog.String("src", srcIP), slog.String("line", truncateForLog(line, 256)))
		return
	}
	l.emit(ctx, srcIP, state, reasonEventSyslog)
}

// handleTrapPacket decodes one SNMPv2c trap datagram and reports the link
// state it implies, if any.
func (l *eventListener) handleTrapPacket(ctx context.Context, srcIP string, payload []byte) {
	vbs, err := decodeSNMPv2cTrap(payload)
	if err != nil {
		l.log.Debug("mechops: trap not decodable",
			slog.String("src", srcIP), slog.Int("bytes", len(payload)), slog.Any("err", err))
		return
	}
	state, ok := trapVarbindState(vbs)
	if !ok {
		l.log.Debug("mechops: trap carries no link state",
			slog.String("src", srcIP), slog.Int("varbinds", len(vbs)))
		return
	}
	l.emit(ctx, srcIP, state, reasonEventSNMPTrap)
}

// emit maps the source IP back to a configured target and pushes the event.
func (l *eventListener) emit(ctx context.Context, srcIP, state, reason string) {
	t, ok := matchTargetByIP(l.targets, srcIP)
	if !ok {
		l.log.Debug("mechops: event from unknown source ignored",
			slog.String("src", srcIP), slog.String("state", state), slog.String("reason", reason))
		return
	}
	if t.ResourceID == 0 {
		l.log.Warn("mechops: event target has no resource_id; dropped",
			slog.String("target", t.ID), slog.String("src", srcIP))
		return
	}
	l.plugin.pushEvent(ctx, tunnel.MechopsEventItem{
		ResourceID: t.ResourceID,
		Source:     Name,
		State:      state,
		Reason:     reason,
		TsMs:       time.Now().UnixMilli(),
	})
}

// pushEvent reports one event to the manager.
//
// Fire-and-forget on purpose: the event channel is an accelerator, not a
// delivery guarantee. A failure is logged and the listening loop continues —
// blocking here would make one dead tunnel silence every following trap, and
// the sample path still converges on the same state within its own interval.
func (p *Plugin) pushEvent(ctx context.Context, ev tunnel.MechopsEventItem) {
	if p == nil || p.pusher == nil {
		return
	}
	edgeID := p.edgeID()
	if edgeID == 0 {
		p.log.Warn("mechops: event dropped — edge_id=0 (waiting for register_edge)",
			slog.Uint64("resource_id", ev.ResourceID), slog.String("state", ev.State))
		return
	}
	pctx, cancel := context.WithTimeout(ctx, defaultPushTimeout)
	defer cancel()
	var resp tunnel.PushMechopsEventsResponse
	if err := p.pusher.Call(pctx, tunnel.MethodPushMechopsEvents, tunnel.PushMechopsEventsRequest{
		EdgeID: edgeID, Events: []tunnel.MechopsEventItem{ev},
	}, &resp); err != nil {
		p.log.Warn("mechops: event push failed",
			slog.Uint64("resource_id", ev.ResourceID),
			slog.String("state", ev.State),
			slog.String("reason", ev.Reason),
			slog.Any("err", err))
		return
	}
	p.log.Info("mechops: event pushed",
		slog.Uint64("resource_id", ev.ResourceID),
		slog.String("state", ev.State),
		slog.String("reason", ev.Reason),
		slog.Int("accepted", resp.Accepted))
}

// ---------------------------------------------------------------------------
// syslog classification
// ---------------------------------------------------------------------------

// syslogLineState reads one syslog body (RFC3164 or RFC5424 — both are plain
// text, the header is irrelevant here) and reports the link state it states.
//
// Recognised phrases (case-insensitive, and `=`, `_`, `-`, tab and repeated
// spaces all normalise to a single space before matching):
//
//	down:  ifOperStatus down / link down / linkDown
//	up:    ifOperStatus up / link up / linkUp
//
// A line that matches both is treated as unclassifiable: guessing on an
// ambiguous line is how a flap turns into a wrong status.
func syslogLineState(line string) (string, bool) {
	norm := normalizeEventText(line)
	if norm == "" {
		return "", false
	}
	down := strings.Contains(norm, "ifoperstatus down") ||
		strings.Contains(norm, "link down") ||
		strings.Contains(norm, "linkdown")
	up := strings.Contains(norm, "ifoperstatus up") ||
		strings.Contains(norm, "link up") ||
		strings.Contains(norm, "linkup")
	switch {
	case down && up:
		return "", false
	case down:
		return eventStateOffline, true
	case up:
		return eventStateOnline, true
	}
	return "", false
}

// normalizeEventText lowercases and collapses every separator that separates
// the words of a link-state phrase into a single space.
func normalizeEventText(s string) string {
	lower := strings.ToLower(s)
	repl := strings.NewReplacer("=", " ", "_", " ", "-", " ", "\t", " ", "\r", " ", "\n", " ")
	return strings.Join(strings.Fields(repl.Replace(lower)), " ")
}

// truncateForLog bounds a log field so a big datagram cannot flood the log.
func truncateForLog(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

// ---------------------------------------------------------------------------
// source IP → target mapping
// ---------------------------------------------------------------------------

// matchTargetByIP finds the configured target a datagram came from.
//
// The identity available on a trap/syslog datagram is its source IP (community
// strings and hostnames are not identities), so the mapping is "target whose
// endpoint host equals the source IP". Targets are matched in spec order; the
// first hit wins, and a target that lists several host aliases (endpoint +
// spec.host) matches on any of them.
func matchTargetByIP(targets []Target, ip string) (Target, bool) {
	ip = strings.TrimSpace(ip)
	if ip == "" {
		return Target{}, false
	}
	for _, t := range targets {
		for _, h := range targetHosts(t) {
			if h == ip {
				return t, true
			}
		}
	}
	return Target{}, false
}

// targetHosts lists the host literals a target declares. The endpoint is the
// primary source; the spec keys are accepted because several adapters carry
// the address there instead (e.g. agent_prom's `url`).
func targetHosts(t Target) []string {
	out := make([]string, 0, 3)
	if h := hostOf(t.Endpoint); h != "" {
		out = append(out, h)
	}
	for _, key := range []string{"host", "hostname", "address", "ip", "url"} {
		raw, ok := t.Spec[key]
		if !ok {
			continue
		}
		s, ok := raw.(string)
		if !ok {
			continue
		}
		h := hostOf(s)
		if h == "" || hostInList(out, h) {
			continue
		}
		out = append(out, h)
	}
	return out
}

// hostInList reports whether host already appears in list.
func hostInList(list []string, host string) bool {
	for _, v := range list {
		if v == host {
			return true
		}
	}
	return false
}

// targetHosts relies on hostOf (adapters.go) for the endpoint parsing, so the
// event mapping and the SNMP/HTTP adapters agree on "host" for every endpoint
// shape, and adds the spec-level address keys.
//
// ---------------------------------------------------------------------------
// minimal BER decoder (SNMPv2c trap only)
// ---------------------------------------------------------------------------

// trapVarbind is one decoded variable binding. Only the shapes the classifier
// needs are decoded: an OID value (snmpTrapOID.0) and an INTEGER value
// (ifOperStatus). Everything else keeps its raw bytes.
type trapVarbind struct {
	OID      string
	Tag      byte
	Int      int64
	OIDValue string
	Raw      []byte
}

// decodeSNMPv2cTrap decodes a SNMPv2c Trap-PDU datagram:
//
//	SEQUENCE { version INTEGER(1), community OCTET STRING,
//	           [7] SEQUENCE { request-id INTEGER, error-status INTEGER,
//	                           error-index INTEGER,
//	                           varbinds SEQUENCE OF SEQUENCE { OID, value } } }
//
// It is deliberately a hand-rolled, allocation-light BER reader instead of a
// gosnmp dependency: the plugin only ever needs to *read* one well-known PDU
// shape, and a full SNMP stack on the Edge would be a much larger attack and
// maintenance surface than this 100-line reader.
func decodeSNMPv2cTrap(packet []byte) ([]trapVarbind, error) {
	outer := &berReader{b: packet}
	tag, body, err := outer.readTLV()
	if err != nil {
		return nil, fmt.Errorf("trap: outer: %w", err)
	}
	if tag != snmpTagSequence {
		return nil, fmt.Errorf("trap: outer tag 0x%02x is not SEQUENCE", tag)
	}
	msg := &berReader{b: body}

	vtag, vbody, err := msg.readTLV()
	if err != nil {
		return nil, fmt.Errorf("trap: version: %w", err)
	}
	if vtag != snmpTagInteger {
		return nil, fmt.Errorf("trap: version tag 0x%02x is not INTEGER", vtag)
	}
	version, err := decodeBERInt(vbody)
	if err != nil {
		return nil, fmt.Errorf("trap: version value: %w", err)
	}
	if version != snmpVersionV2c {
		return nil, fmt.Errorf("trap: version %d is not SNMPv2c", version)
	}

	ctag, _, err := msg.readTLV()
	if err != nil {
		return nil, fmt.Errorf("trap: community: %w", err)
	}
	if ctag != snmpTagOctetString {
		return nil, fmt.Errorf("trap: community tag 0x%02x is not OCTET STRING", ctag)
	}

	ptag, pbody, err := msg.readTLV()
	if err != nil {
		return nil, fmt.Errorf("trap: pdu: %w", err)
	}
	if ptag != snmpPduTrapV2 {
		return nil, fmt.Errorf("trap: pdu tag 0x%02x is not SNMPv2-TRAP (0xa7)", ptag)
	}
	pdu := &berReader{b: pbody}
	// request-id, error-status, error-index — all present, none needed.
	for i := 0; i < 3; i++ {
		if _, _, err := pdu.readTLV(); err != nil {
			return nil, fmt.Errorf("trap: pdu header field %d: %w", i, err)
		}
	}
	ltag, lbody, err := pdu.readTLV()
	if err != nil {
		return nil, fmt.Errorf("trap: varbind list: %w", err)
	}
	if ltag != snmpTagSequence {
		return nil, fmt.Errorf("trap: varbind list tag 0x%02x is not SEQUENCE", ltag)
	}
	list := &berReader{b: lbody}
	out := make([]trapVarbind, 0, 4)
	for list.more() {
		vtag, vbody, err := list.readTLV()
		if err != nil {
			return nil, fmt.Errorf("trap: varbind: %w", err)
		}
		if vtag != snmpTagSequence {
			return nil, fmt.Errorf("trap: varbind tag 0x%02x is not SEQUENCE", vtag)
		}
		vb, err := decodeVarbind(vbody)
		if err != nil {
			return nil, err
		}
		out = append(out, vb)
	}
	return out, nil
}

// decodeVarbind decodes one SEQUENCE { OID, value }.
func decodeVarbind(body []byte) (trapVarbind, error) {
	r := &berReader{b: body}
	otag, obody, err := r.readTLV()
	if err != nil {
		return trapVarbind{}, fmt.Errorf("trap: varbind oid: %w", err)
	}
	if otag != snmpTagOID {
		return trapVarbind{}, fmt.Errorf("trap: varbind oid tag 0x%02x is not OID", otag)
	}
	vb := trapVarbind{OID: decodeBEROID(obody)}
	vtag, vbody, err := r.readTLV()
	if err != nil {
		return trapVarbind{}, fmt.Errorf("trap: varbind value: %w", err)
	}
	vb.Tag = vtag
	vb.Raw = vbody
	switch vtag {
	case snmpTagInteger:
		n, ierr := decodeBERInt(vbody)
		if ierr != nil {
			return trapVarbind{}, fmt.Errorf("trap: varbind int: %w", ierr)
		}
		vb.Int = n
	case snmpTagOID:
		vb.OIDValue = decodeBEROID(vbody)
	}
	return vb, nil
}

// trapVarbindState applies the link-state rules to a decoded varbind list.
//
//	snmpTrapOID.0 == linkDown(1.3.6.1.6.3.1.1.5.3) → offline
//	snmpTrapOID.0 == linkUp  (1.3.6.1.6.3.1.1.5.4) → online
//	ifOperStatus INTEGER 2 (down) → offline, 1 (up) → online
//
// The trap OID wins when both are present: it is what the sending agent said
// the trap is about (an ifOperStatus varbind on a coldStart trap says nothing
// about a *new* transition).
func trapVarbindState(vbs []trapVarbind) (string, bool) {
	for _, vb := range vbs {
		if vb.OID != oidSnmpTrapOID {
			continue
		}
		switch vb.OIDValue {
		case oidSnmpTrapLinkDown:
			return eventStateOffline, true
		case oidSnmpTrapLinkUp:
			return eventStateOnline, true
		}
	}
	for _, vb := range vbs {
		if vb.OID != oidIfOperStatus || vb.Tag != snmpTagInteger {
			continue
		}
		switch vb.Int {
		case ifOperStatusDown:
			return eventStateOffline, true
		case ifOperStatusUp:
			return eventStateOnline, true
		}
	}
	return "", false
}

// berReader is a cursor over a BER-encoded buffer.
type berReader struct {
	b []byte
	i int
}

// more reports whether bytes remain.
func (r *berReader) more() bool { return r.i < len(r.b) }

// readTLV returns the next tag and its content bytes. Definite lengths only —
// SNMP never uses the indefinite form.
func (r *berReader) readTLV() (byte, []byte, error) {
	if r.i >= len(r.b) {
		return 0, nil, errors.New("ber: truncated (no tag)")
	}
	tag := r.b[r.i]
	r.i++
	if r.i >= len(r.b) {
		return 0, nil, errors.New("ber: truncated (no length)")
	}
	first := r.b[r.i]
	r.i++
	length := int(first)
	if first&0x80 != 0 {
		n := int(first & 0x7f)
		if n == 0 || n > 4 {
			return 0, nil, fmt.Errorf("ber: unsupported length form 0x%02x", first)
		}
		if r.i+n > len(r.b) {
			return 0, nil, errors.New("ber: truncated (length bytes)")
		}
		length = 0
		for k := 0; k < n; k++ {
			length = length<<8 | int(r.b[r.i])
			r.i++
		}
	}
	if length < 0 || r.i+length > len(r.b) {
		return 0, nil, fmt.Errorf("ber: length %d exceeds %d remaining bytes", length, len(r.b)-r.i)
	}
	content := r.b[r.i : r.i+length]
	r.i += length
	return tag, content, nil
}

// decodeBERInt decodes a two's-complement INTEGER content.
func decodeBERInt(content []byte) (int64, error) {
	if len(content) == 0 {
		return 0, errors.New("ber: empty INTEGER")
	}
	if len(content) > 8 {
		return 0, fmt.Errorf("ber: INTEGER of %d bytes is too wide", len(content))
	}
	var n int64
	if content[0]&0x80 != 0 {
		n = -1 // sign-extend
	}
	for _, c := range content {
		n = n<<8 | int64(c)
	}
	return n, nil
}

// decodeBEROID decodes an OBJECT IDENTIFIER content into dotted decimal.
func decodeBEROID(content []byte) string {
	if len(content) == 0 {
		return ""
	}
	first := int(content[0])
	// The first byte packs the first two arcs: X*40 + Y, with X capped at 2.
	var b strings.Builder
	b.WriteString(strconv.Itoa(first / 40))
	b.WriteByte('.')
	b.WriteString(strconv.Itoa(first % 40))
	val := 0
	started := false
	for _, c := range content[1:] {
		val = val<<7 | int(c&0x7f)
		started = true
		if c&0x80 == 0 {
			b.WriteByte('.')
			b.WriteString(strconv.Itoa(val))
			val = 0
			started = false
		}
	}
	if started {
		// Truncated sub-identifier: report what we have rather than dropping
		// the whole varbind list — the OID simply won't match a known rule.
		b.WriteByte('.')
		b.WriteString(strconv.Itoa(val))
	}
	return b.String()
}
