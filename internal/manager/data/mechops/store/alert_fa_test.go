package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertstore "github.com/ongridio/ongrid/internal/manager/data/alert/store"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// T-02 验收：UpsertIncidents 的两列写入（SQLite 集成，真库真 SQL）。
//
//	① 有归属 → fa_id 有值、fault_family 等于映射值
//	② 无归属 → fa_id 为 NULL 且不报错
//	③ 设备移出 FA 后下一拍 → fa_id 变回 NULL（自愈）
//	④ 反查失败（Resolved=false）→ 旧值保留、告警仍写入
//	⑤ fault_family 永不落空串
//	⑥ DedupeKey 不被改写（去重语义一个字符不动）

// newLedgerDB opens an isolated SQLite DB carrying BOTH schemas: the mechops
// one (FA tables the reverse lookup joins) and the alert one (alert_incidents
// the write path inserts into). Both are AutoMigrate entry points, so this is
// exactly the boot sequence the manager runs.
func newLedgerDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("mechops Migrate: %v", err)
	}
	if err := alertstore.Migrate(db); err != nil {
		t.Fatalf("alert store Migrate: %v", err)
	}
	return db
}

// readIncidentFa 直接读库，绕开 gorm 的结构体映射：断言的是列里真实的值，
// 而不是某一层投影后的值。
func readIncidentFa(t *testing.T, db *gorm.DB, dedupeKey string) (*uint64, string) {
	t.Helper()
	var row struct {
		FaID        *uint64 `gorm:"column:fa_id"`
		FaultFamily string  `gorm:"column:fault_family"`
	}
	res := db.Raw("SELECT fa_id, fault_family FROM alert_incidents WHERE dedupe_key = ?", dedupeKey).Scan(&row)
	if res.Error != nil {
		t.Fatalf("read incident: %v", res.Error)
	}
	if res.RowsAffected == 0 {
		t.Fatalf("incident %q 不在库里", dedupeKey)
	}
	return row.FaID, row.FaultFamily
}

func seedFaMember(t *testing.T, db *gorm.DB, faID, resourceID uint64, enabled bool) {
	t.Helper()
	var existing mechops.FunctionalAsset
	err := db.Where("id = ?", faID).First(&existing).Error
	switch {
	case err == nil:
		// 同一个 FA 挂第二个成员：不重复建实体。
	case errors.Is(err, gorm.ErrRecordNotFound):
		fa := &mechops.FunctionalAsset{
			FaCode: "FA-" + uitoa(faID), FaType: "lane", Pattern: mechops.FaPatternChannel,
			FaLevel: 1, SectionCode: "S01", Dom: "dom:1", Enabled: enabled,
		}
		fa.ID = faID
		if err := db.Create(fa).Error; err != nil {
			t.Fatalf("create FA %d: %v", faID, err)
		}
		// GORM 会把"零值且带 default:true"的 bool 从 INSERT 列表里省掉，于是
		// Enabled:false 落库变成 DDL 默认值 true（与 alert.go UpsertMirrorRule
		// 的注释里同一个坑）。要造一台"停用的 FA"必须显式再更新一次。
		if !enabled {
			if err := db.Model(&mechops.FunctionalAsset{}).Where("id = ?", faID).
				Update("enabled", false).Error; err != nil {
				t.Fatalf("disable FA %d: %v", faID, err)
			}
		}
	default:
		t.Fatalf("lookup FA %d: %v", faID, err)
	}
	m := &mechops.FaMember{FaID: faID, ResourceID: resourceID, MemberRole: "required", Weight: 1}
	if err := db.Create(m).Error; err != nil {
		t.Fatalf("create member: %v", err)
	}
}

// TestUpsertIncidentsWritesFaColumns 覆盖 ①②⑤⑥。
func TestUpsertIncidentsWritesFaColumns(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	seedFaMember(t, db, 12, 3101, true)
	now := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	// ① 有归属
	key := biz.DedupeKey("server_unreachable", 3101)
	faID := uint64(12)
	writes, err := repo.UpsertIncidents(context.Background(), []*biz.IncidentUpsert{{
		DedupeKey: key, RuleKey: "mechops_server_unreachable", RuleName: "服务器不可达",
		Severity: "critical", LevelCode: "P2", ResourceID: 3101, Title: "服务器不可达",
		Summary: "probe failed", LabelsJSON: `{"resource_id":"3101"}`, FiredAt: now,
		FaScope: biz.FaAttribution{Resolved: true, FaID: &faID, Family: biz.FaultFamilyUnreachable},
	}})
	if err != nil {
		t.Fatalf("UpsertIncidents: %v", err)
	}
	if len(writes) != 1 || !writes[0].Created {
		t.Fatalf("writes = %+v, want 1 created", writes)
	}
	gotFa, gotFamily := readIncidentFa(t, db, key)
	if gotFa == nil || *gotFa != 12 {
		t.Fatalf("fa_id = %v, want 12", gotFa)
	}
	if gotFamily != biz.FaultFamilyUnreachable {
		t.Fatalf("fault_family = %q, want %q", gotFamily, biz.FaultFamilyUnreachable)
	}
	// ⑥ 去重键原样落库
	if writes[0].Row.DedupeKey != key {
		t.Fatalf("dedupe_key = %q, want %q", writes[0].Row.DedupeKey, key)
	}
	if key != "mechops:server_unreachable:3101" {
		t.Fatalf("DedupeKey 格式变了：%q", key)
	}

	// ② 无归属（设备不属于任何 FA）→ fa_id NULL 且不报错
	key2 := biz.DedupeKey("camera_offline", 4100)
	if _, err := repo.UpsertIncidents(context.Background(), []*biz.IncidentUpsert{{
		DedupeKey: key2, RuleKey: "mechops_camera_offline", Severity: "warning", LevelCode: "P2",
		ResourceID: 4100, Title: "摄像机离线", LabelsJSON: `{"resource_id":"4100"}`, FiredAt: now,
		FaScope: biz.FaAttribution{Resolved: true, FaID: nil, Family: biz.FaultFamilyUnreachable},
	}}); err != nil {
		t.Fatalf("UpsertIncidents 无归属不该报错: %v", err)
	}
	gotFa2, gotFamily2 := readIncidentFa(t, db, key2)
	if gotFa2 != nil {
		t.Fatalf("无归属行的 fa_id = %v, want NULL", *gotFa2)
	}
	if gotFamily2 != biz.FaultFamilyUnreachable {
		t.Fatalf("无归属行的 fault_family = %q, want %q（族与归属是两件事）", gotFamily2, biz.FaultFamilyUnreachable)
	}

	// ⑤ 族传空串 → 落 other，绝不落 ''（这是"新代码永不写空串"的落库断言）
	key3 := biz.DedupeKey("collect_health", 5100)
	if _, err := repo.UpsertIncidents(context.Background(), []*biz.IncidentUpsert{{
		DedupeKey: key3, RuleKey: "mechops_collect_health", Severity: "info", LevelCode: "P3",
		ResourceID: 5100, Title: "采集延迟", LabelsJSON: `{"resource_id":"5100"}`, FiredAt: now,
		FaScope: biz.FaAttribution{Resolved: true, Family: ""},
	}}); err != nil {
		t.Fatalf("UpsertIncidents: %v", err)
	}
	if _, family := readIncidentFa(t, db, key3); family != biz.FaultFamilyOther {
		t.Fatalf("空族落库 = %q, want %q", family, biz.FaultFamilyOther)
	}
}

// TestUpsertIncidentsHealsFaIDBackToNull 覆盖 ③：设备被移出 FA 之后，下一拍
// 必须把 fa_id 写回 NULL，否则报表会永远把它算进那个 FA 的收敛比。
func TestUpsertIncidentsHealsFaIDBackToNull(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	seedFaMember(t, db, 12, 3101, true)
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	key := biz.DedupeKey("network_unreachable", 3101)

	faID := uint64(12)
	if _, err := repo.UpsertIncidents(ctx, []*biz.IncidentUpsert{{
		DedupeKey: key, RuleKey: "mechops_network_unreachable", Severity: "warning",
		LevelCode: "P2", ResourceID: 3101, Title: "交换机不可达",
		LabelsJSON: `{"resource_id":"3101"}`, FiredAt: now,
		FaScope: biz.FaAttribution{Resolved: true, FaID: &faID, Family: biz.FaultFamilyUnreachable},
	}}); err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if got, _ := readIncidentFa(t, db, key); got == nil || *got != 12 {
		t.Fatalf("第一拍 fa_id = %v, want 12", got)
	}

	// 运营把设备移出功能体
	if err := db.Where("fa_id = ? AND resource_id = ?", 12, 3101).Delete(&mechops.FaMember{}).Error; err != nil {
		t.Fatalf("delete member: %v", err)
	}
	// 下一拍：反查成功但查不到归属
	if _, err := repo.UpsertIncidents(ctx, []*biz.IncidentUpsert{{
		DedupeKey: key, RuleKey: "mechops_network_unreachable", Severity: "warning",
		LevelCode: "P2", ResourceID: 3101, Title: "交换机不可达",
		LabelsJSON: `{"resource_id":"3101"}`, FiredAt: now.Add(10 * time.Second),
		FaScope: biz.FaAttribution{Resolved: true, FaID: nil, Family: biz.FaultFamilyUnreachable},
	}}); err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	if got, _ := readIncidentFa(t, db, key); got != nil {
		t.Fatalf("移出 FA 后 fa_id = %v, want NULL（自愈失败会让报表永久多算一个归属）", *got)
	}
}

// TestUpsertIncidentsKeepsColumnsWhenLookupFailed 覆盖 ④：反查失败时两列都
// 不写（保留旧值），告警本身照常更新 —— 一次 fa_members 抖动不该让一批真告警
// 消失，也不该把好数据洗成 NULL。
func TestUpsertIncidentsKeepsColumnsWhenLookupFailed(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	seedFaMember(t, db, 12, 3101, true)
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	key := biz.DedupeKey("vms_comm_lost", 3101)

	faID := uint64(12)
	if _, err := repo.UpsertIncidents(ctx, []*biz.IncidentUpsert{{
		DedupeKey: key, RuleKey: "mechops_vms_comm_lost", Severity: "warning",
		LevelCode: "P2", ResourceID: 3101, Title: "情报板通信中断",
		LabelsJSON: `{"resource_id":"3101"}`, FiredAt: now,
		FaScope: biz.FaAttribution{Resolved: true, FaID: &faID, Family: biz.FaultFamilyUnreachable},
	}}); err != nil {
		t.Fatalf("first upsert: %v", err)
	}

	// 第二拍反查失败：Resolved=false（零值），Family 也是空串
	writes, err := repo.UpsertIncidents(ctx, []*biz.IncidentUpsert{{
		DedupeKey: key, RuleKey: "mechops_vms_comm_lost", Severity: "warning",
		LevelCode: "P2", ResourceID: 3101, Title: "情报板通信中断",
		LabelsJSON: `{"resource_id":"3101"}`, FiredAt: now.Add(10 * time.Second),
	}})
	if err != nil {
		t.Fatalf("反查失败不该影响告警写入: %v", err)
	}
	if len(writes) != 1 || writes[0].Row.EventCount != 2 {
		t.Fatalf("告警必须照常更新，writes = %+v", writes)
	}
	gotFa, gotFamily := readIncidentFa(t, db, key)
	if gotFa == nil || *gotFa != 12 {
		t.Fatalf("反查失败后 fa_id = %v, want 12（旧值保留）", gotFa)
	}
	if gotFamily != biz.FaultFamilyUnreachable {
		t.Fatalf("反查失败后 fault_family = %q, want 保留旧值 %q", gotFamily, biz.FaultFamilyUnreachable)
	}
	// 返回给调用方的投影也要跟上（不能只改库不改内存对象）。
	if writes[0].Row.FaID == nil || *writes[0].Row.FaID != 12 {
		t.Fatalf("返回行 fa_id = %v, want 12", writes[0].Row.FaID)
	}
}

// TestFaIDsOfResourcesSemantics 覆盖反查口径：多归属取 MIN、停用/软删的 FA 与
// 成员不产生归属、缺 key = 无归属。
func TestFaIDsOfResourcesSemantics(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()

	seedFaMember(t, db, 12, 3101, true) // 活跃 FA
	seedFaMember(t, db, 7, 3101, true)  // 同一设备也属于 7 号 → 取 MIN = 7
	seedFaMember(t, db, 9, 4100, false) // FA 停用 → 不产生归属
	seedFaMember(t, db, 11, 5100, true) // 成员随后软删 → 不产生归属
	if err := db.Where("fa_id = ? AND resource_id = ?", 11, 5100).Delete(&mechops.FaMember{}).Error; err != nil {
		t.Fatalf("soft delete member: %v", err)
	}

	got, err := repo.FaIDsOfResources(ctx, []uint64{3101, 4100, 5100, 9999})
	if err != nil {
		t.Fatalf("FaIDsOfResources: %v", err)
	}
	if got[3101] != 7 {
		t.Errorf("多归属资源 3101 → %d, want 7（MIN(fa_id)）", got[3101])
	}
	if _, ok := got[4100]; ok {
		t.Errorf("停用 FA 不该产生归属，got %d", got[4100])
	}
	if _, ok := got[5100]; ok {
		t.Errorf("软删成员不该产生归属，got %d", got[5100])
	}
	if _, ok := got[9999]; ok {
		t.Error("不存在的资源不该出现在结果里（缺 key = 无归属）")
	}

	// 空输入不查库，返回空 map（不是 nil，调用方可以放心下标取）。
	empty, err := repo.FaIDsOfResources(ctx, nil)
	if err != nil {
		t.Fatalf("empty input: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("空输入 → %v, want 空 map", empty)
	}
}

// TestE2EFaAttributionToIncidentColumns 是"反查 → 写库"的整链：用真实的
// FaIDsOfResources 算出的 map 去驱动 UpsertIncidents，断言两列同时正确。
// 单测各自都绿但口径不一致（比如 JOIN 条件写错）时，只有这条会红。
func TestE2EFaAttributionToIncidentColumns(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	seedFaMember(t, db, 3, 6200, true)

	attr, err := repo.FaIDsOfResources(ctx, []uint64{6200})
	if err != nil {
		t.Fatalf("FaIDsOfResources: %v", err)
	}
	faID, ok := attr[6200]
	if !ok {
		t.Fatal("6200 应归属到 3 号 FA")
	}
	key := biz.DedupeKey("tunnel_plc_offline", 6200)
	if _, err := repo.UpsertIncidents(ctx, []*biz.IncidentUpsert{{
		DedupeKey: key, RuleKey: "mechops_tunnel_plc_offline", Severity: "critical",
		LevelCode: "P1", ResourceID: 6200, Title: "隧道 PLC 离线",
		LabelsJSON: `{"resource_id":"6200"}`, FiredAt: time.Now().UTC(),
		FaScope: biz.FaAttribution{
			Resolved: true, FaID: &faID,
			Family: biz.FaultFamilyOfTemplate("tunnel_plc_offline"),
		},
	}}); err != nil {
		t.Fatalf("UpsertIncidents: %v", err)
	}
	gotFa, gotFamily := readIncidentFa(t, db, key)
	if gotFa == nil || *gotFa != 3 {
		t.Fatalf("fa_id = %v, want 3", gotFa)
	}
	if gotFamily != biz.FaultFamilyUnreachable {
		t.Fatalf("fault_family = %q, want %q", gotFamily, biz.FaultFamilyUnreachable)
	}
}
