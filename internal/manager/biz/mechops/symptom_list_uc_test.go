package mechops

// T-23 验收（biz 侧）：GET /symptoms 的用例口径。
//
// 覆盖四件要在 biz 层钉住的事（store 侧测 SQL 属性、server 侧测 HTTP 面）：
//
//	① 级别解析：投影表 → labels → **P3 兜底**（不是空串，也不是"猜 P1"）
//	② status 默认 open；闭集外的值 → invalid（biz 是唯一能被程序直接调用的入口）
//	③ page_size 上限 100：超过是 invalid，不是静默夹紧
//	④ 域过滤 fail-closed：非超级用户 + 空域集合 → Domains = [""]（什么也看不见）
//
// 空结果是正常状态：([], 0, nil)，不是错误、不是 nil 切片。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// fakeSymptomListRepo 只实现 ListSymptoms，其余留给嵌入的 nil 接口。
type fakeSymptomListRepo struct {
	SymptomRepo
	rows  []SymptomListRow
	total int64
	err   error
	calls int
	lastQ SymptomQuery
}

func (f *fakeSymptomListRepo) ListSymptoms(_ context.Context, q SymptomQuery) ([]SymptomListRow, int64, error) {
	f.calls++
	f.lastQ = q
	if f.err != nil {
		return nil, 0, f.err
	}
	total := f.total
	if total == 0 {
		total = int64(len(f.rows))
	}
	return f.rows, total, nil
}

func newListService(repo SymptomRepo) *Service {
	return New(Options{Symptoms: repo})
}

var listBase = time.Date(2026, 12, 12, 8, 0, 0, 0, time.Local)

// TestListSymptomsLevelFallsBackToP3 覆盖 ①。
//
// 三行分别走三条路：投影表的 level_code、labels 的 mechops_level、两者都没有。
// 第三条必须是 P3 —— 空串会让前端渲染出一个没有徽标的行，看起来像"这条症状
// 没有级别"，而真相是"投影还没追上"。
func TestListSymptomsLevelFallsBackToP3(t *testing.T) {
	repo := &fakeSymptomListRepo{rows: []SymptomListRow{
		{ID: 1, FaID: 12, LevelCode: "P1", LabelsJSON: `{"mechops_level":"P4"}`},
		{ID: 2, FaID: 12, LevelCode: "", LabelsJSON: `{"mechops_level":"P2"}`},
		{ID: 3, FaID: 12, LevelCode: "", LabelsJSON: `{"resource_id":"3101"}`},
	}}
	items, total, err := newListService(repo).ListSymptoms(context.Background(),
		Scope{IsSuperuser: true}, SymptomQuery{FaID: 12})
	if err != nil {
		t.Fatalf("ListSymptoms: %v", err)
	}
	if total != 3 || len(items) != 3 {
		t.Fatalf("total/len = %d/%d, want 3/3", total, len(items))
	}
	if items[0].Level != "P1" {
		t.Fatalf("行 1 level = %q, want P1（投影表优先于 labels）", items[0].Level)
	}
	if items[1].Level != "P2" {
		t.Fatalf("行 2 level = %q, want P2（labels 兜底）", items[1].Level)
	}
	if items[2].Level != SymptomLevelFallback {
		t.Fatalf("行 3 level = %q, want %q（取不到不许留空串）",
			items[2].Level, SymptomLevelFallback)
	}
}

// TestListSymptomsDefaultsAndShape 覆盖 ② 与"空结果不是错误"。
func TestListSymptomsDefaultsAndShape(t *testing.T) {
	repo := &fakeSymptomListRepo{rows: []SymptomListRow{{
		ID: 7, FaID: 12, FaultFamily: FaultFamilyUnreachable, Status: "ack",
		LevelCode: "P1", Title: "功能体症状 · unreachable",
		FirstFiredAt: listBase, LastFiredAt: listBase.Add(10 * time.Minute),
		EventCount: 6, EvidenceCount: 6,
	}}}
	items, _, err := newListService(repo).ListSymptoms(context.Background(),
		Scope{IsSuperuser: true}, SymptomQuery{FaID: 12})
	if err != nil {
		t.Fatalf("ListSymptoms: %v", err)
	}
	if repo.lastQ.Status != SymptomStatusOpen {
		t.Fatalf("默认 status = %q, want open", repo.lastQ.Status)
	}
	if repo.lastQ.Page.Page != 1 || repo.lastQ.Page.PageSize != SymptomListDefaultPageSize {
		t.Fatalf("默认 page/page_size = %d/%d, want 1/%d",
			repo.lastQ.Page.Page, repo.lastQ.Page.PageSize, SymptomListDefaultPageSize)
	}
	item := items[0]
	if item.EvidenceCount != 6 || item.EventCount != 6 {
		t.Fatalf("evidence/event = %d/%d, want 6/6", item.EvidenceCount, item.EventCount)
	}
	// status 原样回写（两态投影只影响过滤，不改写原始状态）。
	if item.Status != "ack" {
		t.Fatalf("status = %q, want ack", item.Status)
	}
	// 未恢复 → resolved_at 是 null，不是零值时间。
	if item.ResolvedAt != nil {
		t.Fatalf("resolved_at = %v, want nil", *item.ResolvedAt)
	}
	// 时间带本地偏移输出（不做 UTC 归一化，见 formatSymptomTime 的注释）。
	if !strings.Contains(item.LastFiredAt, "+") && !strings.HasSuffix(item.LastFiredAt, "Z") {
		t.Fatalf("last_fired_at = %q, want 带偏移的 RFC3339", item.LastFiredAt)
	}

	// 空结果：([], 0, nil)。
	items, total, err := newListService(&fakeSymptomListRepo{}).ListSymptoms(context.Background(),
		Scope{IsSuperuser: true}, SymptomQuery{FaID: 999})
	if err != nil {
		t.Fatalf("空结果不该报错: %v", err)
	}
	if total != 0 || len(items) != 0 || items == nil {
		t.Fatalf("空结果 = %d/%d（nil=%v）, want 0/0 且非 nil 切片", total, len(items), items == nil)
	}
}

// TestListSymptomsRejectsBadQuery 覆盖 ② ③：校验必须早于查询。
func TestListSymptomsRejectsBadQuery(t *testing.T) {
	cases := []SymptomQuery{
		{Status: "ack"}, // 不是查询参数的取值
		{Page: Page{Page: 1, PageSize: SymptomListMaxPageSize + 1}},
	}
	for _, q := range cases {
		repo := &fakeSymptomListRepo{}
		_, _, err := newListService(repo).ListSymptoms(context.Background(), Scope{IsSuperuser: true}, q)
		if err == nil {
			t.Fatalf("q=%+v 应被拒", q)
		}
		if !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("q=%+v 的 err = %v, want ErrInvalid", q, err)
		}
		if repo.calls != 0 {
			t.Fatalf("q=%+v 校验失败仍查了库（%d 次）", q, repo.calls)
		}
	}
}

// TestListSymptomsDomainFilterFailsClosed 覆盖 ④。
func TestListSymptomsDomainFilterFailsClosed(t *testing.T) {
	repo := &fakeSymptomListRepo{}
	// 非超级用户、无域 → fail-closed 的 [""]。
	if _, _, err := newListService(repo).ListSymptoms(context.Background(),
		Scope{UserID: 7, Role: "operator"}, SymptomQuery{FaID: 12}); err != nil {
		t.Fatalf("ListSymptoms: %v", err)
	}
	if len(repo.lastQ.Domains) != 1 || repo.lastQ.Domains[0] != "" {
		t.Fatalf("Domains = %v, want [\"\"]（fail-closed）", repo.lastQ.Domains)
	}

	// 有域 → 原样下传。
	repo = &fakeSymptomListRepo{}
	if _, _, err := newListService(repo).ListSymptoms(context.Background(),
		Scope{UserID: 7, Role: "operator", Domains: []string{"dom:1"}},
		SymptomQuery{FaID: 12}); err != nil {
		t.Fatalf("ListSymptoms: %v", err)
	}
	if len(repo.lastQ.Domains) != 1 || repo.lastQ.Domains[0] != "dom:1" {
		t.Fatalf("Domains = %v, want [dom:1]", repo.lastQ.Domains)
	}

	// 超级用户 → 不过滤（nil）。
	repo = &fakeSymptomListRepo{}
	if _, _, err := newListService(repo).ListSymptoms(context.Background(),
		Scope{IsSuperuser: true}, SymptomQuery{FaID: 12}); err != nil {
		t.Fatalf("ListSymptoms: %v", err)
	}
	if len(repo.lastQ.Domains) != 0 {
		t.Fatalf("Domains = %v, want 空（超级用户不过滤）", repo.lastQ.Domains)
	}
}

// TestListSymptomsNotWired 确认端口没接时报 not-wired（handler 会映射成 501），
// 而不是给一个空列表 —— 空列表看起来像"这个功能体没有症状"。
func TestListSymptomsNotWired(t *testing.T) {
	_, _, err := New(Options{}).ListSymptoms(context.Background(), Scope{IsSuperuser: true}, SymptomQuery{})
	if !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("err = %v, want ErrNotWiredYet", err)
	}
}
