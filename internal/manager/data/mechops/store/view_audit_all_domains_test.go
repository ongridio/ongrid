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
		auditRow(auditctx.ActionMechopsResourceUpdate, uitoa(resA.ID), auditctx.StatusSuccess, now.Add(-4*time.Minute)),
		// 非设备对象：resource_id 不会出现在 mechops_resources 的 id/编码列表里。
		auditRow("mechops_rule_template_update", "tpl-6", auditctx.StatusSuccess, now.Add(-3*time.Minute)),
		auditRow("mechops_fa_create", "fa-1", auditctx.StatusSuccess, now.Add(-2*time.Minute)),
		auditRow("mechops_audit_export", "export-1", auditctx.StatusSuccess, now.Add(-time.Minute)),
	}
	for _, row := range seed {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed audit row: %v", err)
		}
	}
	// 超管（Domains 为空）：全部 4 行都能列出来，非设备对象不再消失。
	rows, total, err := repo.ListInDomain(ctx, biz.AuditQuery{Page: biz.Page{Page: 1, PageSize: 50}})
	if err != nil {
		t.Fatalf("ListInDomain(all): %v", err)
	}
	if total != 4 || len(rows) != 4 {
		t.Fatalf("ListInDomain(all) = %d 行 / total %d, want 4（含非设备对象）", len(rows), total)
	}
	// 非超管（Domains 非空）：仍只返回该域设备的行（非设备对象无中心列，不放出）。
	rows, total, err = repo.ListInDomain(ctx, biz.AuditQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Domains: []string{"dom-a"},
	})
	if err != nil {
		t.Fatalf("ListInDomain(dom-a): %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("ListInDomain(dom-a) = %d 行 / total %d, want 1（只列 dom-a 的设备行）", len(rows), total)
	}
}
