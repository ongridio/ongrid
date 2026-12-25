package store

// ---------------------------------------------------------------------------
// 设备台账关键字搜索：关键字必须同时命中名称 / 资产编号 / IP / 序列号 / 厂商 /
// 型号 / 桩号 / 点位编码，并且能按生命周期过滤。
//
// 台账页搜索框承载「这个 IP 是哪台设备」「这根序列号是哪台」的排障入口；
// 只搜 name/resource_code 时，现场手里拿着序列号、桩号或 IP 都查不到设备。
// 这里钉住整组字段 OR，同时确认 OR 没有逃逸成「全表返回」，以及
// lifecycle_state 与 status 是两个独立的过滤维度。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

func TestListResourcesKeywordMatchesIP(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	seed := func(code, name, ip, serial, vendor, model, stake, siteCode, lifecycle string) {
		t.Helper()
		res := &mechops.Resource{
			ResourceCode: code, Name: name, ResourceType: "camera",
			SiteID: 1, SiteCode: siteCode, SectionCode: "G3", Dom: "dom:G3",
			Status: mechops.StatusOnline, LifecycleState: lifecycle,
			IP: ip, SerialNo: serial, Vendor: vendor, Model: model, StakeNumber: stake,
			Enabled: true, LabelsJSON: "{}", PropsJSON: "{}",
		}
		if err := repo.CreateResource(ctx, res); err != nil {
			t.Fatalf("create %q: %v", code, err)
		}
	}
	seed("CAM-IP-001", "左洞 1# 摄像机", "10.6.54.253", "SN-AH-0001", "HUAWEI", "X2241", "K12+300", "G3-YTS-L1", "in_service")
	seed("CAM-IP-002", "右洞 2# 摄像机", "10.6.54.241", "SN-AH-0002", "HIKVISION", "DS-2CD", "K12+450", "G3-YTS-L1", "maintenance")
	seed("CAM-IP-003", "无 IP 设备", "", "", "", "", "", "G3-YTS", "retired")
	seed("CAM-IP-004", "拆除旧机", "10.6.54.253", "SN-OLD-9", "HUAWEI", "X2241", "K12+300", "G3-YTS-L1", "retired")

	q := func(keyword, lifecycle string) ([]*mechops.Resource, int64) {
		t.Helper()
		rows, total, err := repo.ListResources(ctx, biz.ResourceQuery{
			Page: biz.Page{Page: 1, PageSize: 20}, Keyword: keyword, LifecycleState: lifecycle,
		})
		if err != nil {
			t.Fatalf("ListResources(%q,%q): %v", keyword, lifecycle, err)
		}
		return rows, total
	}

	cases := []struct {
		keyword string
		want    int64
		code    string // when want == 1
	}{
		{"10.6.54.253", 2, ""},
		{"10.6.54.", 3, ""},
		{"SN-AH-0002", 1, "CAM-IP-002"},
		{"X2241", 2, ""},
		{"HIKVISION", 1, "CAM-IP-002"},
		{"K12+450", 1, "CAM-IP-002"},
		{"G3-YTS-L1", 3, ""},
		{"no-such-device-xyz", 0, ""},
	}
	for _, tc := range cases {
		rows, total := q(tc.keyword, "")
		if total != tc.want {
			t.Errorf("keyword %q total = %d, want %d", tc.keyword, total, tc.want)
		}
		if tc.code != "" && (len(rows) != 1 || rows[0].ResourceCode != tc.code) {
			t.Errorf("keyword %q rows = %v, want only %s", tc.keyword, rows, tc.code)
		}
	}

	// OR 仍受其它过滤条件约束：同一 IP 限定到不存在的类型必须是 0。
	if _, total, err := repo.ListResources(ctx, biz.ResourceQuery{
		Page: biz.Page{Page: 1, PageSize: 20}, Keyword: "10.6.54.253", ResourceType: "tunnel_device",
	}); err != nil || total != 0 {
		t.Errorf("keyword + type filter = total %d err %v, want 0", total, err)
	}

	// 生命周期过滤：retired 2 台；maintenance 1 台；与 status 维度互不替代。
	_, total := q("", "retired")
	if total != 2 {
		t.Errorf("lifecycle=retired total = %d, want 2", total)
	}
	_, total = q("", "maintenance")
	if total != 1 {
		t.Errorf("lifecycle=maintenance total = %d, want 1", total)
	}
	rows, total := q("10.6.54.253", "in_service")
	if total != 1 || len(rows) != 1 || rows[0].ResourceCode != "CAM-IP-001" {
		t.Errorf("ip + lifecycle=in_service = %d rows %v, want only CAM-IP-001", total, rows)
	}
}
