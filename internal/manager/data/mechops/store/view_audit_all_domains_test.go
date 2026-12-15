package store

// DT-C2-01：/audit 与 /audit/export（ListInDomain）在超管（Domains 为空）路径上
// 不能按"设备键"收窄 —— 否则 FA/规则模板/契约/知识/导出自身等对象的留痕永远
// 列不出来（47 实测 527 行只列出 338 行）。非超管（Domains 非空）仍按可见设备
// 键过滤，保持域隔离。

import (
	"context"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
)

func TestAuditListAllDomainsIncludesNonResourceObjects(t *testing.T) {
	t.Parallel()
	db, _ := captureDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := db.AutoMigrate(&auditmodel.Log{}); err != nil {
		t.Fatalf("automigrate audit_logs: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	resA := seedResource(t, repo, "D07B-CAM-8", "dom-a", "")
	now := time.Now().Truncate(time.Second)
	seed := []*auditmodel.Log{
		auditRow(auditctx.ActionMechopsResourceUpdate, uitoa(resA.ID), auditctx.StatusSuccess, now.Add(-5*time.Minute)),
		// 非设备对象：resource_id 不会出现在 mechops_resources 的 id/编码列表里。
		auditRow("mechops_rule_template_update", "tpl-6", auditctx.StatusSuccess, now.Add(-4*time.Minute)),
		auditRow("mechops_fa_create", "fa-1", auditctx.StatusSuccess, now.Add(-3*time.Minute)),
		auditRow("mechops_audit_export", "export-1", auditctx.StatusSuccess, now.Add(-2*time.Minute)),
		// 撞号对象：备件的 resource_id 恰好等于设备主键，但 action 不是设备动作
		// → 超管列表里能看见这一行，但 dom 不能回填成这台设备的中心（DT-C2-01 附带）。
		auditRow("mechops_spare_part_create", uitoa(resA.ID), auditctx.StatusSuccess, now.Add(-time.Minute)),
	}
	for _, row := range seed {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed audit row: %v", err)
		}
	}
	// 超管（Domains 为空）：全部 5 行都能列出来，非设备对象不再消失。
	rows, total, err := repo.ListInDomain(ctx, biz.AuditQuery{Page: biz.Page{Page: 1, PageSize: 50}})
	if err != nil {
		t.Fatalf("ListInDomain(all): %v", err)
	}
	if total != 5 || len(rows) != 5 {
		t.Fatalf("ListInDomain(all) = %d 行 / total %d, want 5（含非设备对象）", len(rows), total)
	}
	for _, row := range rows {
		switch row.Action {
		case auditctx.ActionMechopsResourceUpdate:
			if row.Dom != "dom-a" {
				t.Fatalf("设备行的 dom = %q, want dom-a（超管路径也要回填设备行中心）", row.Dom)
			}
		case "mechops_spare_part_create":
			if row.Dom != "" {
				t.Fatalf("撞号备件行的 dom = %q, want 空（不能用同号设备的中心错标）", row.Dom)
			}
		}
	}
	// 非超管（Domains 非空）：仍按设备键过滤（备件撞号行也命中，属既有口径，
	// 当前 audit:list 仅 A 持有，该分支现实不可达）。
	rows, total, err = repo.ListInDomain(ctx, biz.AuditQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Domains: []string{"dom-a"},
	})
	if err != nil {
		t.Fatalf("ListInDomain(dom-a): %v", err)
	}
	if total != 2 || len(rows) != 2 {
		t.Fatalf("ListInDomain(dom-a) = %d 行 / total %d, want 2（设备行 + 撞号备件行）", len(rows), total)
	}
}
