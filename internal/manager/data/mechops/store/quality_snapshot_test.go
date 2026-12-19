package store

import (
	"context"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// T-17 / B5-Q2：/collect/quality 的快照聚合
//
// 这组用例钉的是 SQL 本身：CASE WHEN 的状态计数与 GORM 的列名映射
// （unknown_count → UnknownCount）都只在真库上才会暴露写错。biz 层的用例用
// fake 喂数据，测不到这两件事。
//
// B5-Q2 之后这里**只**验证状态计数（resources / degraded / offline / unknown）：
// 四个失败原因计数已经不在这条 SQL 里了 —— 它们原来按
// `status_current.reason_code` 分桶，而那个词表（offline_timeout /
// sample_timeout / health_degraded / debounce_wait / event_*）与四值失败原因
// 永不相交，因此恒为 0（47 实测 target 侧 timeout 8 / collect_failed 1 /
// auth_failed 1 / offline 1，报表全 0）。失败原因的归约按资源在 biz 层做
// （quality_uc.go 的 failurePick / betterFailure），用例在
// internal/manager/biz/mechops/quality_uc_test.go 里。
// ---------------------------------------------------------------------------

func seedQualityResource(t *testing.T, repo *Repo, code, section, rtype string) *mechops.Resource {
	t.Helper()
	r := &mechops.Resource{
		ResourceCode: code, Name: code, ResourceType: rtype,
		SiteID: 1, SiteCode: "SITE-1", SectionCode: section, Dom: "dom-a",
		Status: mechops.StatusUnknown, Reachability: mechops.ReachabilityUnknown,
		Health: mechops.HealthUnknown, Availability: mechops.AvailabilityUnknown,
		LabelsJSON: "{}", PropsJSON: "{}", Enabled: true,
		LifecycleState: mechops.LifecycleInService,
	}
	if err := repo.CreateResource(context.Background(), r); err != nil {
		t.Fatalf("seed resource %s: %v", code, err)
	}
	return r
}

func seedStatus(t *testing.T, repo *Repo, resourceID uint64, status, reason string) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	sc := &mechops.StatusCurrent{
		ResourceID: resourceID, Status: status,
		Reachability: mechops.ReachabilityReachable,
		Health:       mechops.HealthHealthy,
		Availability: mechops.AvailabilityAvailable,
		ReasonCode:   reason,
		Source:       mechops.SourceEdgeSample,
		ObservedAt:   now, LastChangeAt: now,
	}
	if status == mechops.StatusUnknown {
		sc.Reachability = mechops.ReachabilityUnknown
		sc.Health = mechops.HealthUnknown
		sc.Availability = mechops.AvailabilityUnknown
	}
	ok, err := repo.UpsertCurrent(context.Background(), sc, 0)
	if err != nil || !ok {
		t.Fatalf("upsert status for %d: ok=%v err=%v", resourceID, ok, err)
	}
}

func TestQualitySnapshotCountsStatusSplitPerBucket(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	// 同一个路段、同一类型下放四台设备：1 台 offline + 3 台 degraded。
	// 状态机的 reason_code 用真实写入词表（offline_timeout / sample_timeout /
	// health_degraded）—— B5-Q2 之前正是这些值与四值失败原因永不相交，才让
	// failure_counts 恒为 0。
	a := seedQualityResource(t, repo, "RSU-A", "SEC-1", "rsu")
	b := seedQualityResource(t, repo, "RSU-B", "SEC-1", "rsu")
	c := seedQualityResource(t, repo, "RSU-C", "SEC-1", "rsu")
	d := seedQualityResource(t, repo, "RSU-D", "SEC-1", "rsu")
	seedStatus(t, repo, a.ID, mechops.StatusOffline, "offline_timeout")
	seedStatus(t, repo, b.ID, mechops.StatusDegraded, "sample_timeout")
	seedStatus(t, repo, c.ID, mechops.StatusDegraded, "collect_failed")
	seedStatus(t, repo, d.ID, mechops.StatusDegraded, "health_degraded")
	// 第五台停在 unknown：验证 unknown_count 的列名映射。GORM 对映射不上的
	// 列是静默忽略，写错只会得到 0，不会报错——必须有一条数据钉住它。
	u := seedQualityResource(t, repo, "RSU-U", "SEC-1", "rsu")
	seedStatus(t, repo, u.ID, mechops.StatusUnknown, "")

	// 另一个路段、另一类型：一条健康记录（四值全 0），用于验证它不会把
	// 上一桶的数字稀释或合并。
	e := seedQualityResource(t, repo, "CAM-A", "SEC-2", "camera")
	seedStatus(t, repo, e.ID, mechops.StatusOnline, "sample_ok")

	rows, err := repo.QualitySnapshot(ctx, "", "")
	if err != nil {
		t.Fatalf("QualitySnapshot: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("buckets = %d, want 2: %+v", len(rows), rows)
	}

	byKey := map[string]biz.QualitySnapshotRow{}
	for _, r := range rows {
		byKey[r.SectionCode+"/"+r.ResourceType] = r
	}
	rsu, ok := byKey["SEC-1/rsu"]
	if !ok {
		t.Fatalf("missing SEC-1/rsu bucket: %+v", rows)
	}
	if rsu.Resources != 5 {
		t.Fatalf("resources = %d, want 5", rsu.Resources)
	}
	if rsu.Offline != 1 || rsu.Degraded != 3 || rsu.UnknownCount != 1 {
		t.Fatalf("status split = offline %d / degraded %d / unknown %d, want 1/3/1",
			rsu.Offline, rsu.Degraded, rsu.UnknownCount)
	}
	cam, ok := byKey["SEC-2/camera"]
	if !ok {
		t.Fatalf("missing SEC-2/camera bucket: %+v", rows)
	}
	if cam.Resources != 1 || cam.Offline != 0 || cam.Degraded != 0 {
		t.Fatalf("camera bucket = %+v", cam)
	}
}

// TestQualitySnapshotNoLongerProducesReasonCounts 钉住 B5-Q2 的**删除**：
// 这条 SQL 不再按 status_current.reason_code 产出失败原因计数（那四列恒为 0，
// 已移到 biz 层按资源归约）。谁把它加回来，这里会立刻红。
func TestQualitySnapshotNoLongerProducesReasonCounts(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	r := seedQualityResource(t, repo, "RSU-A", "SEC-1", "rsu")
	// 故意写一个与四值失败原因同名的 reason_code：旧 SQL 会把它算成 1，
	// 而新口径下这四列已经不存在，报表的 failure_counts 只能来自 collect_targets。
	seedStatus(t, repo, r.ID, mechops.StatusOffline, biz.FailureOffline)

	rows, err := repo.QualitySnapshot(ctx, "", "")
	if err != nil {
		t.Fatalf("QualitySnapshot: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("buckets = %d, want 1", len(rows))
	}
	if rows[0].Offline != 1 || rows[0].Resources != 1 {
		t.Fatalf("status split lost: %+v", rows[0])
	}
	// QualitySnapshotRow 里已没有 Reason* 字段（编译期证明），这里再确认一遍
	// 这条 SQL 没有把 reason_code 混进任何其它计数。
	if rows[0].Degraded != 0 || rows[0].UnknownCount != 0 {
		t.Fatalf("other counters polluted: %+v", rows[0])
	}
}

func TestQualitySnapshotFilters(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	a := seedQualityResource(t, repo, "RSU-A", "SEC-1", "rsu")
	b := seedQualityResource(t, repo, "CAM-A", "SEC-2", "camera")
	seedStatus(t, repo, a.ID, mechops.StatusOnline, "sample_ok")
	seedStatus(t, repo, b.ID, mechops.StatusOnline, "sample_ok")

	rows, err := repo.QualitySnapshot(ctx, "SEC-2", "")
	if err != nil {
		t.Fatalf("QualitySnapshot(section): %v", err)
	}
	if len(rows) != 1 || rows[0].SectionCode != "SEC-2" {
		t.Fatalf("section filter leaked: %+v", rows)
	}

	rows, err = repo.QualitySnapshot(ctx, "", "rsu")
	if err != nil {
		t.Fatalf("QualitySnapshot(type): %v", err)
	}
	if len(rows) != 1 || rows[0].ResourceType != "rsu" {
		t.Fatalf("type filter leaked: %+v", rows)
	}
}

// 退役资源不进快照：退役设备的 reason_code 停在被退役那一刻，
// 把它算进"当前失败"会让质量报表永远显示一批修不好的设备。
func TestQualitySnapshotSkipsDeletedResources(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	a := seedQualityResource(t, repo, "RSU-A", "SEC-1", "rsu")
	seedStatus(t, repo, a.ID, mechops.StatusOffline, biz.FailureOffline)

	if err := repo.DeleteResource(ctx, a.ID); err != nil {
		t.Fatalf("delete resource: %v", err)
	}
	rows, err := repo.QualitySnapshot(ctx, "", "")
	if err != nil {
		t.Fatalf("QualitySnapshot: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("deleted resource still counted: %+v", rows)
	}
}
