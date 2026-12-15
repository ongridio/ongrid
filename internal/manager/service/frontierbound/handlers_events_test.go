package frontierbound

// FR-205 事件优先通道 — manager 侧 handler 用例。
//
// 三件事必须成立：
//   ① 端口是**可选**的：mechops 域没装配（nil）时 Install 不注册
//      push_mechops_events —— 旧部署的行为一个字节都不变；
//   ② 装配了就必须注册，并且把 EdgeID 归一到认证态（transport id → canonical
//      edge id），body 里的 edge_id 只是声明，与认证态冲突就报错；
//   ③ accepted 原样回给 Edge。

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/singchia/geminio"

	edgebiz "github.com/ongridio/ongrid/internal/manager/biz/edge"
	"github.com/ongridio/ongrid/internal/pkg/tunnel"
)

type fakeMechopsEventIngester struct {
	gotEdgeID uint64
	gotEvents []tunnel.MechopsEventItem
	calls     int
	accepted  int
	wantErr   error
}

func (f *fakeMechopsEventIngester) IngestMechopsEvents(_ context.Context, edgeID uint64, events []tunnel.MechopsEventItem) (int, error) {
	f.calls++
	f.gotEdgeID = edgeID
	f.gotEvents = events
	if f.wantErr != nil {
		return 0, f.wantErr
	}
	return f.accepted, nil
}

// installEventHandlers 装好 handler，并把 transport 7 绑定到 canonical edge 21
// （生产里这条绑定由 register_edge 建立）。
func installEventHandlers(t *testing.T, ingester MechopsEventIngester) (*fakeService, *Client, geminio.RPC) {
	t.Helper()
	fs := newFakeService()
	c := newWithService(fs, slog.Default())
	c.bindEdgeTransport(7, 21)
	w := Wiring{
		EdgeAuthn:            (&edgebiz.AccessKeyAuthenticator{}),
		EdgeUC:               (&edgebiz.Usecase{}),
		MetricIngester:       &fakeMetricIngester{},
		DeviceResolver:       &fakeDeviceResolver{},
		MechopsEventIngester: ingester,
		Log:                  slog.Default(),
	}
	if err := Install(context.Background(), c, w); err != nil {
		t.Fatalf("Install: %v", err)
	}
	rpc, ok := fs.rpcs[tunnel.MethodPushMechopsEvents]
	if !ok {
		t.Fatalf("%s 没有注册（装配了 ingester 就必须注册）", tunnel.MethodPushMechopsEvents)
	}
	return fs, c, rpc
}

func TestInstallSkipsMechopsEventsWhenIngesterIsNil(t *testing.T) {
	fs := newFakeService()
	c := newWithService(fs, slog.Default())
	w := Wiring{
		EdgeAuthn:      (&edgebiz.AccessKeyAuthenticator{}),
		EdgeUC:         (&edgebiz.Usecase{}),
		MetricIngester: &fakeMetricIngester{},
		Log:            slog.Default(),
	}
	if err := Install(context.Background(), c, w); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if _, ok := fs.rpcs[tunnel.MethodPushMechopsEvents]; ok {
		t.Fatalf("%s 在 ingester 为 nil 时不该注册（可选端口）", tunnel.MethodPushMechopsEvents)
	}
}

func TestPushMechopsEventsIngestsAndReportsAccepted(t *testing.T) {
	ing := &fakeMechopsEventIngester{accepted: 1}
	_, _, rpc := installEventHandlers(t, ing)

	body, err := json.Marshal(tunnel.PushMechopsEventsRequest{
		EdgeID: 21,
		Events: []tunnel.MechopsEventItem{{
			ResourceID: 42, Source: "mechops", State: "offline", Reason: "event_syslog", TsMs: 1700000000000,
		}},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	rsp := &fakeResp{}
	rpc(context.Background(), &fakeReq{data: body, clientID: 7}, rsp)
	if rsp.err != nil {
		t.Fatalf("push_mechops_events: %v", rsp.err)
	}
	if ing.calls != 1 {
		t.Fatalf("ingest 调用次数 = %d, want 1", ing.calls)
	}
	// transport 7 → canonical edge 21：写入域层的必须是 canonical id。
	if ing.gotEdgeID != 21 {
		t.Fatalf("edgeID = %d, want 21（transport id 必须归一到认证态）", ing.gotEdgeID)
	}
	if len(ing.gotEvents) != 1 || ing.gotEvents[0].ResourceID != 42 {
		t.Fatalf("events = %+v", ing.gotEvents)
	}
	var out tunnel.PushMechopsEventsResponse
	if err := json.Unmarshal(rsp.data, &out); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if out.Accepted != 1 {
		t.Fatalf("accepted = %d, want 1", out.Accepted)
	}
}

// body 里的 edge_id 是声明：与认证态冲突必须报错，不能"取一个能用的"。
func TestPushMechopsEventsRejectsEdgeIDMismatch(t *testing.T) {
	ing := &fakeMechopsEventIngester{accepted: 1}
	_, _, rpc := installEventHandlers(t, ing)

	body, err := json.Marshal(tunnel.PushMechopsEventsRequest{
		EdgeID: 999,
		Events: []tunnel.MechopsEventItem{{ResourceID: 42, State: "offline"}},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	rsp := &fakeResp{}
	rpc(context.Background(), &fakeReq{data: body, clientID: 7}, rsp)
	if rsp.err == nil {
		t.Fatal("edge_id 冲突必须报错")
	}
	if ing.calls != 0 {
		t.Fatalf("冲突事件仍然进了域层：calls = %d", ing.calls)
	}
}

// 未完成 register_edge（canonical edge = 0）时不确认，也不写库。
func TestPushMechopsEventsUnregisteredEdgeAcceptsNothing(t *testing.T) {
	ing := &fakeMechopsEventIngester{accepted: 1}
	_, _, rpc := installEventHandlers(t, ing)

	body, err := json.Marshal(tunnel.PushMechopsEventsRequest{
		Events: []tunnel.MechopsEventItem{{ResourceID: 42, State: "offline"}},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	rsp := &fakeResp{}
	// transport 1234 没有任何绑定。
	rpc(context.Background(), &fakeReq{data: body, clientID: 1234}, rsp)
	if rsp.err != nil {
		t.Fatalf("未注册的 edge 不该报错（回 Accepted=0 让 Edge 不重试）：%v", rsp.err)
	}
	if ing.calls != 0 {
		t.Fatalf("未注册 edge 的事件仍然进了域层：calls = %d", ing.calls)
	}
	var out tunnel.PushMechopsEventsResponse
	if err := json.Unmarshal(rsp.data, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Accepted != 0 {
		t.Fatalf("accepted = %d, want 0", out.Accepted)
	}
}
