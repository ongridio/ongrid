package store

// ---------------------------------------------------------------------------
// DT-C-03 的存储层验证：企微 userid → 平台用户（真 SQLite，不是替身）
//
// 六组断言，全部只在这一层能证：
//
//	① H5IdentityByWeComUserID 命中的是**这个** user_id 与档案名（映射不是猜的）
//	② 查不到 → (零值, false, nil)：调用方据此 403，而不是 500
//	③ 软删行（delete_marker != 0）不参与匹配：离聘的人不该还能登录
//	④ wecom_user_id 归一化（大小写/空白）：SQLite 是逐字节比较，不归一化就查不到
//	⑤ 同一个 userid 绑了两行 → **报错**（拒绝登录），不"随便挑一个"
//	⑥ UpdateTechnician 真的把 wecom_user_id 写下去了（Select 白名单漏列 = 静默丢字段）
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// bindTechWeCom 建一条带企微 userid 的技术员档案。
func bindTechWeCom(t *testing.T, repo *Repo, userID uint64, name, wecomID string, siteID uint64) *mechops.Technician {
	t.Helper()
	now := time.Now()
	row := &mechops.Technician{
		UserID: userID, Name: name, WeComUserID: wecomID,
		TeamCode: "TEAM-1", HomeSiteID: siteID, SkillsJSON: "{}",
		OnDuty: true, OnDutyUpdatedAt: &now,
	}
	if err := repo.CreateTechnician(context.Background(), row); err != nil {
		t.Fatalf("create technician %d: %v", userID, err)
	}
	return row
}

func TestH5IdentityByWeComUserIDMapsToPlatformUser(t *testing.T) {
	t.Parallel()
	db := technicianDB(t)
	repo := technicianFixture(t, db)
	bindTechWeCom(t, repo, 4242, "张三", "zhangsan", 2)

	id, ok, err := repo.H5IdentityByWeComUserID(context.Background(), "zhangsan")
	if err != nil || !ok {
		t.Fatalf("lookup ok=%v err=%v, want ok", ok, err)
	}
	if id.UserID != 4242 {
		t.Fatalf("UserID = %d, want 4242（档案上的 user_id，不是技术员表主键）", id.UserID)
	}
	if id.UserName != "张三" {
		t.Fatalf("UserName = %q, want 档案名 张三（水印工号取这一列）", id.UserName)
	}
	// 企微侧原文由 ExchangeCode 填，store 这一层不掺和。
	if id.WeComUserID != "" {
		t.Fatalf("WeComUserID = %q, want 空串（由 service 侧填企微原文）", id.WeComUserID)
	}
}

func TestH5IdentityByWeComUserIDUnknownIsNotAnError(t *testing.T) {
	t.Parallel()
	db := technicianDB(t)
	repo := technicianFixture(t, db)
	bindTechWeCom(t, repo, 4242, "张三", "zhangsan", 2)

	// 查不到 = "这个人没有平台账号"，不是数据库故障：两者在 HTTP 层是 403 与 5xx。
	if _, ok, err := repo.H5IdentityByWeComUserID(context.Background(), "lisi"); ok || err != nil {
		t.Fatalf("lookup ok=%v err=%v, want (false, nil)", ok, err)
	}
	// 空 userid 永远不映射：否则 wecom_user_id='' 的行会变成"谁都能登"。
	if _, ok, err := repo.H5IdentityByWeComUserID(context.Background(), "   "); ok || err != nil {
		t.Fatalf("空 userid ok=%v err=%v, want (false, nil)", ok, err)
	}
}

func TestH5IdentityIgnoresSoftDeletedTechnician(t *testing.T) {
	t.Parallel()
	db := technicianDB(t)
	repo := technicianFixture(t, db)
	row := bindTechWeCom(t, repo, 4242, "张三", "zhangsan", 2)

	if err := db.Exec(`UPDATE mechops_technicians SET delete_marker = 1 WHERE id = ?`, row.ID).Error; err != nil {
		t.Fatalf("soft delete: %v", err)
	}
	if _, ok, err := repo.H5IdentityByWeComUserID(context.Background(), "zhangsan"); ok || err != nil {
		t.Fatalf("软删档案仍能登录（ok=%v err=%v）—— 离聘的人不该还能进现场端", ok, err)
	}
}

func TestH5IdentityNormalizesWeComUserID(t *testing.T) {
	t.Parallel()
	db := technicianDB(t)
	repo := technicianFixture(t, db)
	// 写侧用带大小写与空白的形式落库，读侧用另一种大小写查 —— 两边都必须落到同一个键。
	bindTechWeCom(t, repo, 4242, "张三", biz.NormalizeWeComUserID("  ZhangSan "), 2)

	for _, in := range []string{"zhangsan", "ZhangSan", " ZHANGSAN "} {
		id, ok, err := repo.H5IdentityByWeComUserID(context.Background(), in)
		if err != nil || !ok || id.UserID != 4242 {
			t.Fatalf("lookup(%q) = (%+v, %v, %v), want 4242（归一化后应命中同一条）", in, id, ok, err)
		}
	}
}

func TestH5IdentityRefusesAmbiguousWeComBinding(t *testing.T) {
	t.Parallel()
	db := technicianDB(t)
	repo := technicianFixture(t, db)
	first := bindTechWeCom(t, repo, 4242, "张三", "zhangsan", 2)
	second := bindTechWeCom(t, repo, 5252, "李四", "zhangsan", 2)

	_, ok, err := repo.H5IdentityByWeComUserID(context.Background(), "zhangsan")
	if ok {
		t.Fatal("同一个 userid 绑了两行却登录成功了：谁能登录这件事不能\"随便挑一个\"")
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want errs.ErrConflict（重复绑定是配置冲突，不是 403）", err)
	}
	// 报文里要带两条 id：运维照着它就能改掉其中一条（只说"重复了"得自己翻库）。
	msg := err.Error()
	for _, want := range []string{itoa(first.ID), itoa(second.ID)} {
		if !contains(msg, want) {
			t.Errorf("错误文案没带技术员 id %s：%s", want, msg)
		}
	}
}

// TestUpdateTechnicianPersistsWeComUserID 钉住 Select 白名单：
// UpdateTechnician 用的是 Select(...) + struct，漏列一列就是"接口 200 但库里没变"。
func TestUpdateTechnicianPersistsWeComUserID(t *testing.T) {
	t.Parallel()
	db := technicianDB(t)
	repo := technicianFixture(t, db)
	row := createTech(t, repo, 4242, "张三", 2, true, "{}")

	if row.WeComUserID != "" {
		t.Fatalf("新建档案的 wecom_user_id = %q, want 空串（默认值）", row.WeComUserID)
	}
	row.WeComUserID = "zhangsan"
	if err := repo.UpdateTechnician(context.Background(), row); err != nil {
		t.Fatalf("UpdateTechnician: %v", err)
	}
	got, err := repo.GetTechnician(context.Background(), row.ID)
	if err != nil {
		t.Fatalf("GetTechnician: %v", err)
	}
	if got.WeComUserID != "zhangsan" {
		t.Fatalf("wecom_user_id = %q, want zhangsan（UpdateTechnician 的 Select 白名单漏了这一列）", got.WeComUserID)
	}
	// 解除绑定（空串）也要写得下去 —— 指针/零值语义在 Select 模式下才成立。
	got.WeComUserID = ""
	if err := repo.UpdateTechnician(context.Background(), got); err != nil {
		t.Fatalf("UpdateTechnician（清空）: %v", err)
	}
	after, err := repo.GetTechnician(context.Background(), row.ID)
	if err != nil {
		t.Fatalf("GetTechnician: %v", err)
	}
	if after.WeComUserID != "" {
		t.Fatalf("清空后 wecom_user_id = %q, want 空串", after.WeComUserID)
	}
}

// TestListTechniciansCarriesWeComUserID 钉住行投影（technicianColumns）：
// 花名册是运维看见"这个人绑没绑企微"的唯一入口。
func TestListTechniciansCarriesWeComUserID(t *testing.T) {
	t.Parallel()
	db := technicianDB(t)
	repo := technicianFixture(t, db)
	bindTechWeCom(t, repo, 4242, "张三", "zhangsan", 2)

	rows, total, err := repo.ListTechnicians(context.Background(), biz.TechnicianQuery{
		Page: biz.Page{Page: 1, PageSize: 10},
	})
	if err != nil {
		t.Fatalf("ListTechnicians: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("rows=%d total=%d, want 1/1", len(rows), total)
	}
	if rows[0].WeComUserID != "zhangsan" {
		t.Fatalf("行投影里的 wecom_user_id = %q, want zhangsan（technicianColumns 漏了这一列）",
			rows[0].WeComUserID)
	}
}

// --- 两个小工具（避免为两个字符串断言引第三个依赖） ---

func contains(s, sub string) bool { return strings.Contains(s, sub) }

func itoa(v uint64) string { return strconv.FormatUint(v, 10) }
