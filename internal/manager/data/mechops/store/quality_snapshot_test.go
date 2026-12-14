package store

import (
	"context"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// T-17：/collect/quality 的快照聚合
//
// 这组用例钉的是 SQL 本身：CASE WHEN 的四值计数与 GORM 的列名映射
// （unknown_cnt → UnknownCount）都只在真库上才会暴露写错。biz 层的用例用
// fake 喂数据，测不到这两件事。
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

func TestQualitySnapshotCountsFourReasonsPerBucket(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	// 同一个路段、同一类型下放四台设备，各命中一个失败原因：
	// 若 SQL 把四值合并成"失败数"，这里会看到 4 而不是 1/1/1/1。
	a := seedQualityResource(t, repo, "RSU-A", "SEC-1", "rsu")
	b := seedQualityResource(t, repo, "RSU-B", "SEC-1", "rsu")
	c := seedQualityResource(t, repo, "RSU-C", "SEC-1", "rsu")
	d := seedQualityResource(t, repo, "RSU-D", "SEC-1", "rsu")
	seedStatus(t, repo, a.ID, mechops.StatusOffline, biz.FailureOffline)
	seedStatus(t, repo, b.ID, mechops.StatusDegraded, biz.FailureCollectFailed)
	seedStatus(t, repo, c.ID, mechops.StatusDegraded, biz.FailureTimeout)
	seedStatus(t, repo, d.ID, mechops.StatusDegraded, biz.FailureAuthFailed)
	// 第五台停在 unknown：验证 unknown_cnt 的列名映射。GORM 对映射不上的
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
	if rsu.ReasonOffline != 1 || rsu.ReasonCollectFailed != 1 || rsu.ReasonTimeout != 1 || rsu.ReasonAuthFailed != 1 {
		t.Fatalf("four reasons collapsed: off=%d cf=%d to=%d auth=%d",
			rsu.ReasonOffline, rsu.ReasonCollectFailed, rsu.ReasonTimeout, rsu.ReasonAuthFailed)
	}

	cam, ok := byKey["SEC-2/camera"]
	if !ok {
		t.Fatalf("missing SEC-2/camera bucket: %+v", rows)
	}
	if cam.Resources != 1 || cam.Offline != 0 || cam.Degraded != 0 {
		t.Fatalf("camera bucket = %+v", cam)
	}
	if cam.ReasonOffline+cam.ReasonCollectFailed+cam.ReasonTimeout+cam.ReasonAuthFailed != 0 {
		t.Fatalf("healthy bucket must not carry failure counts: %+v", cam)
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
