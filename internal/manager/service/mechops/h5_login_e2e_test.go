package mechops

// ---------------------------------------------------------------------------
// DT-C-03 的端到端回归：**配了企微就能登录**
//
// 缺陷的形态是"装配层没接"（`NewWeComOAuth` 之后没人调 resolver），所以只测
// resolver 的纯函数还不够 —— 这里把 production 的真实装配链整条跑一遍：
//
//	sqlite → store.Migrate → *store.Repo（读 mechops_technicians.wecom_user_id）
//	       → DirectoryResolver（bootstrap 里那一行）
//	       → WeComOAuth.ExchangeCode（企微 HTTP 用 httptest 顶）
//
// 变红的方式就是缺陷本来的样子：resolver 没接 / 没查对列 / 归一化漏了 → 403。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	mechopsstore "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

var e2eDBSeq int64

// h5LoginRepo 开一个真 sqlite 库、迁移 mechops 表、种一条带企微 userid 的
// 技术员档案，返回 store 端口（= production 里 bootstrap 交给 DirectoryResolver 的东西）。
func h5LoginRepo(t *testing.T, wecomUserID string, platformUserID uint64, name string) *mechopsstore.Repo {
	t.Helper()
	dsn := fmt.Sprintf("file:h5_login_e2e_%d?mode=memory&cache=shared", atomic.AddInt64(&e2eDBSeq, 1))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if err := mechopsstore.Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// 驻地站点是技术员档案的必填引用（录入 / 派单都靠它推 dom）。
	site := &mechops.Site{
		ID: 1, SiteCode: "SEC-1", NameZh: "一中心", SiteType: mechops.SiteTypeSection,
		SectionCode: "SEC-1", Dom: "dom-a", Enabled: true, PropsJSON: "{}",
	}
	if err := db.Create(site).Error; err != nil {
		t.Fatalf("seed site: %v", err)
	}
	repo := mechopsstore.New(db)
	now := time.Now()
	tech := &mechops.Technician{
		UserID: platformUserID, Name: name,
		WeComUserID: bizmechops.NormalizeWeComUserID(wecomUserID),
		TeamCode:    "TEAM-1", HomeSiteID: 1, SkillsJSON: "{}",
		OnDuty: true, OnDutyUpdatedAt: &now,
	}
	if err := repo.CreateTechnician(context.Background(), tech); err != nil {
		t.Fatalf("seed technician: %v", err)
	}
	return repo
}

// weComStub 是企微侧的最小替身：gettoken + getuserinfo 固定回一个 userid。
func weComStub(t *testing.T, userID string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/cgi-bin/gettoken") {
			_, _ = w.Write([]byte(`{"errcode":0,"access_token":"tok-e2e","expires_in":7200}`))
			return
		}
		_, _ = w.Write([]byte(`{"errcode":0,"userid":"` + userID + `"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestH5LoginEndToEndWithTechnicianBinding 是 DT-C-03 的正向验收：
// 档案上绑了企微 userid → 这个人从 H5 登录能拿到平台身份（不再是恒 403）。
func TestH5LoginEndToEndWithTechnicianBinding(t *testing.T) {
	repo := h5LoginRepo(t, "ZhangSan", 4242, "张三")
	srv := weComStub(t, "ZhangSan")

	wecom := NewWeComOAuth(WeComSettings{
		CorpID: "corp", Secret: "s", AgentID: "1", BaseURL: srv.URL,
	}).WithResolver(DirectoryResolver(repo))

	id, err := wecom.ExchangeCode(context.Background(), "code-1")
	if err != nil {
		t.Fatalf("ExchangeCode: %v（DT-C-03 的形态就是这里 403 h5_identity_unmapped）", err)
	}
	if id.UserID != 4242 {
		t.Fatalf("UserID = %d, want 4242（档案上的平台用户 id）", id.UserID)
	}
	if id.UserName != "张三" {
		t.Fatalf("UserName = %q, want 档案名 张三（H5 水印工号取这一列）", id.UserName)
	}
	if id.WeComUserID != "ZhangSan" {
		t.Fatalf("WeComUserID = %q, want 企微原文 ZhangSan（只用于审计排查）", id.WeComUserID)
	}
}

// TestH5LoginEndToEndWithoutBindingIsForbidden：没绑定的企微成员仍然 403
// （这是 fail-closed，不是缺陷）—— 顺便证明"能登录"确实是靠这条映射拿到的。
func TestH5LoginEndToEndWithoutBindingIsForbidden(t *testing.T) {
	repo := h5LoginRepo(t, "zhangsan", 4242, "张三")
	srv := weComStub(t, "lisi") // 档案里没有这个人

	wecom := NewWeComOAuth(WeComSettings{
		CorpID: "corp", Secret: "s", AgentID: "1", BaseURL: srv.URL,
	}).WithResolver(DirectoryResolver(repo))

	if _, err := wecom.ExchangeCode(context.Background(), "code-1"); !errorsIsForbidden(err) {
		t.Fatalf("err = %v, want errs.ErrForbidden（h5_identity_unmapped）", err)
	}
}

// TestH5LoginEndToEndResolverNotWiredIsForbidden：装配漏了 resolver 就是老缺陷
// 的样子（恒 403）。这条用例把"缺陷形态"钉在这里，避免以后又被当成正常。
func TestH5LoginEndToEndResolverNotWiredIsForbidden(t *testing.T) {
	srv := weComStub(t, "zhangsan")
	wecom := NewWeComOAuth(WeComSettings{
		CorpID: "corp", Secret: "s", AgentID: "1", BaseURL: srv.URL,
	}) // 没有 WithResolver(...)
	if _, err := wecom.ExchangeCode(context.Background(), "code-1"); !errorsIsForbidden(err) {
		t.Fatalf("err = %v, want errs.ErrForbidden", err)
	}
}

func errorsIsForbidden(err error) bool {
	return errors.Is(err, errs.ErrForbidden)
}
