package mechops

import (
	"context"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

type screenFaFake struct {
	FaRepo
	fas     []*mechops.FunctionalAsset
	members []*mechops.FaMember
	calls   int
}

func (f *screenFaFake) ListFAs(_ context.Context, q FaQuery) ([]*mechops.FunctionalAsset, int64, error) {
	return f.fas, int64(len(f.fas)), nil
}

func (f *screenFaFake) ListMembersByFAIDs(_ context.Context, ids []uint64) ([]*mechops.FaMember, error) {
	f.calls++
	return f.members, nil
}

type screenSiteFake struct {
	SiteRepo
	rows []ScreenSiteRow
}

func (f *screenSiteFake) ListScreenSites(_ context.Context, _ []string, _ string, _ int) ([]ScreenSiteRow, int64, error) {
	return f.rows, int64(len(f.rows)), nil
}

func TestScreenFAsAssemblesTunnelSixKinds(t *testing.T) {
	tunnel := uint64(9)
	types := []string{
		"tunnel", "tunnel_lighting_segment", "tunnel_ventilation_segment",
		"tunnel_fire_zone", "video_point", "event_detect_point",
	}
	faFake := &screenFaFake{}
	var members []*mechops.FaMember
	var resources []*mechops.Resource
	for i, ft := range types {
		id := uint64(i + 1)
		faFake.fas = append(faFake.fas, &mechops.FunctionalAsset{
			ID: id, FaCode: "FA-" + ft, FaType: ft, TemplateCode: ft,
			FaLevel: 2, Pattern: "device", SiteID: tunnel, SiteCode: "TUN-1",
			SectionCode: "SEC-1", State: mechops.StatusOnline, CriticalityWeight: 3,
		})
		rid := uint64(100 + i)
		members = append(members, &mechops.FaMember{
			FaID: id, ResourceID: rid, MemberRole: mechops.FaMemberRequired,
		})
		resources = append(resources, &mechops.Resource{
			ID: rid, ResourceCode: "R-1", Name: "设备", ResourceType: "tunnel_device",
			Status: mechops.StatusOnline, StakeNumber: "K12+3" + string(rune('0'+i)),
		})
	}
	faFake.members = members

	s := newQualityService(t,
		&qualityStatusFake{},
		&qualityCollectFake{},
		&qualityResourceFake{rows: resources},
		&qualityAlertFake{},
	)
	s.dep.FA = faFake
	s.dep.Sites = &screenSiteFake{rows: []ScreenSiteRow{{
		SiteID: tunnel, SiteCode: "TUN-1", NameZh: "云台山隧道", NameEn: "Yuntai Tunnel",
		SiteType: "tunnel", SectionCode: "SEC-1",
	}}}

	out, err := s.ScreenFAs(context.Background(), Scope{}, "", "")
	if err != nil {
		t.Fatalf("ScreenFAs: %v", err)
	}
	if out.Returned != 6 {
		t.Fatalf("returned = %d, want 6 (六类 FA 同屏)", out.Returned)
	}
	if faFake.calls != 1 {
		t.Fatalf("member query called %d times, want 1 (batch, not N+1)", faFake.calls)
	}
	if len(out.Sites) != 1 || out.Sites[0].SiteType != "tunnel" {
		t.Fatalf("sites = %+v, want the tunnel", out.Sites)
	}
	// 中文名从模板表取，而不是把 fa_type 原样扔给大屏。
	for _, item := range out.Items {
		if item.NameZh == item.FaType && item.FaType != "tunnel" {
			t.Fatalf("%s has no localized name", item.FaType)
		}
		if item.StakeNumber == "" {
			t.Fatalf("%s lost the stake number borrowed from its member", item.Code)
		}
		if len(item.Members) != 1 {
			t.Fatalf("%s members = %d", item.Code, len(item.Members))
		}
	}
}

func TestScreenFAsSortsMembersByRole(t *testing.T) {
	faFake := &screenFaFake{
		fas: []*mechops.FunctionalAsset{{
			ID: 1, FaCode: "FA-X", FaType: "toll_lane", TemplateCode: "toll_lane",
			Pattern: "channel", SiteCode: "TOLL-1", State: mechops.StatusDegraded,
		}},
		members: []*mechops.FaMember{
			{FaID: 1, ResourceID: 3, MemberRole: mechops.FaMemberOptional},
			{FaID: 1, ResourceID: 1, MemberRole: mechops.FaMemberRequired},
			{FaID: 1, ResourceID: 2, MemberRole: mechops.FaMemberRedundant},
		},
	}
	s := newQualityService(t, &qualityStatusFake{}, &qualityCollectFake{}, &qualityResourceFake{}, &qualityAlertFake{})
	s.dep.FA = faFake
	s.dep.Sites = &screenSiteFake{}

	out, err := s.ScreenFAs(context.Background(), Scope{}, "", "")
	if err != nil {
		t.Fatalf("ScreenFAs: %v", err)
	}
	if len(out.Items) != 1 {
		t.Fatalf("items = %d", len(out.Items))
	}
	got := []string{}
	for _, m := range out.Items[0].Members {
		got = append(got, m.Role)
	}
	want := []string{mechops.FaMemberRequired, mechops.FaMemberRedundant, mechops.FaMemberOptional}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("member order = %v, want %v（必需件在前）", got, want)
		}
	}
	// 没有资源行也要有兜底状态，不能让前端拿到空字符串去查色表。
	if out.Items[0].Members[0].Status != mechops.StatusUnknown {
		t.Fatalf("missing resource status must fall back to unknown, got %q", out.Items[0].Members[0].Status)
	}
}

func TestScreenFAsEmptyAndUnwired(t *testing.T) {
	s := newQualityService(t, &qualityStatusFake{}, &qualityCollectFake{}, &qualityResourceFake{}, &qualityAlertFake{})
	// 未接入 FA 仓储：返回空 + 说明，不是 500。
	out, err := s.ScreenFAs(context.Background(), Scope{}, "", "")
	if err != nil {
		t.Fatalf("unwired FA repo must not error: %v", err)
	}
	if out.Returned != 0 || len(out.Notes) == 0 {
		t.Fatalf("unwired payload = %+v, want empty + note", out)
	}

	// 接入了但没有任何 FA：空列表，前端据此显示「去建模」。
	s.dep.FA = &screenFaFake{}
	s.dep.Sites = &screenSiteFake{}
	out, err = s.ScreenFAs(context.Background(), Scope{}, "", "")
	if err != nil {
		t.Fatalf("ScreenFAs: %v", err)
	}
	if out.Total != 0 || out.Returned != 0 {
		t.Fatalf("empty payload = %+v", out)
	}
	if _, err := time.Parse(time.RFC3339, out.ComputedAt); err != nil {
		t.Fatalf("computed_at %q is not RFC3339: %v", out.ComputedAt, err)
	}
}
