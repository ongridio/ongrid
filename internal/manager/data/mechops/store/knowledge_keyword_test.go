package store

// ---------------------------------------------------------------------------
// T-45 关键词检索（降级档）的存储侧验证
//
// 这一档存在的理由是"Qdrant 挂了不能等于知识库不能用"，所以它必须能独立工作：
// 不依赖向量、不依赖 index_state、只看正文三字段。
//
// 三件在实现里最容易做错的事：
//
//	① 只 LIKE title（"栏杆机不落杆"搜不到"栏杆不落杆"这种正文描述）；
//	② 忘了过滤 status（把草稿当成答案给出去 = 未经审核的内容被当成处置依据）；
//	③ 按 resource_type 过滤时把**通用条目**（resource_type=''）也排除了
//	   —— 那恰好是最该被复用的知识。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"strings"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// seedKeywordEntry 建一条已发布条目（可指定三段正文与设备类型）。
func seedKeywordEntry(t *testing.T, repo *Repo, title, symptom, cause, resourceType string) *mechops.KnowledgeEntry {
	t.Helper()
	ctx := context.Background()
	in := biz.KnowledgeCreate{
		Title:          title,
		Symptom:        symptom,
		Cause:          cause,
		ActionsJSON:    mechops.MarshalStringList([]string{"断电复位"}),
		ConditionsJSON: mechops.MarshalStringList([]string{}),
		TagsJSON:       mechops.MarshalStringList([]string{}),
		ResourceType:   resourceType,
		CreatedBy:      7,
	}
	e, err := repo.CreateEntryTx(ctx, in)
	if err != nil {
		t.Fatalf("create %q: %v", title, err)
	}
	if _, err := repo.PublishEntryTx(ctx, e.EntryCode, biz.KnowledgePublish{ReviewedBy: 1}); err != nil {
		t.Fatalf("publish %q: %v", title, err)
	}
	return e
}

// TestKnowledgeKeywordMatchesThreeFields 钉住"LIKE 三字段"（title / symptom / cause）。
func TestKnowledgeKeywordMatchesThreeFields(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	byTitle := seedKeywordEntry(t, repo, "栏杆机不落杆", "车过不停", "限位开关失效", "")
	bySymptom := seedKeywordEntry(t, repo, "车道设备异常", "栏杆机抬杆后不落", "控制板死机", "")
	byCause := seedKeywordEntry(t, repo, "车道设备异常二", "车辆无法通行", "栏杆机继电器粘连", "")
	other := seedKeywordEntry(t, repo, "摄像机离线", "取流失败", "网络不通", "")

	rows, err := repo.SearchPublishedKeyword(ctx, []string{"栏杆机"}, biz.KnowledgeQuery{}, 200)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	got := map[string]bool{}
	for _, row := range rows {
		got[row.EntryCode] = true
	}
	for _, want := range []*mechops.KnowledgeEntry{byTitle, bySymptom, byCause} {
		if !got[want.EntryCode] {
			t.Fatalf("%q 没被搜到：三字段里任何一个命中都算候选", want.Title)
		}
	}
	if got[other.EntryCode] {
		t.Fatal("无关条目被搜到了：谓词变成了 OR 一切")
	}
}

// TestKnowledgeKeywordExcludesDraftAndArchived 钉住"只取 published"。
//
// 草稿被关键词搜出来 = **未经审核的内容被当成处置依据**，这是本期最严重的
// 一类静默缺陷（没有任何报错、没有任何日志）。
func TestKnowledgeKeywordExcludesDraftAndArchived(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	published := seedKeywordEntry(t, repo, "已发布的栏杆机经验", "不落杆", "限位开关", "")

	draft, err := repo.CreateEntryTx(ctx, biz.KnowledgeCreate{
		Title: "草稿的栏杆机经验", Symptom: "不落杆", Cause: "限位开关",
		ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]", CreatedBy: 7,
	})
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	archived := seedKeywordEntry(t, repo, "归档的栏杆机经验", "不落杆", "限位开关", "")
	if _, err := repo.ArchiveEntryTx(ctx, archived.EntryCode, biz.KnowledgeArchive{
		ArchivedBy: 1, ArchiveReason: "设备已退网",
	}); err != nil {
		t.Fatalf("archive: %v", err)
	}

	rows, err := repo.SearchPublishedKeyword(ctx, []string{"栏杆机"}, biz.KnowledgeQuery{}, 200)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	for _, row := range rows {
		if row.EntryCode == draft.EntryCode {
			t.Fatal("草稿被关键词检索命中：未经审核的内容会被当成处置依据")
		}
		if row.EntryCode == archived.EntryCode {
			t.Fatal("归档条目被关键词检索命中：已下架的知识必须不可检索")
		}
	}
	if len(rows) != 1 || rows[0].EntryCode != published.EntryCode {
		t.Fatalf("命中 %d 条, want 只有 %q", len(rows), published.EntryCode)
	}
}

// TestKnowledgeKeywordResourceTypeIncludesUniversal 钉住"通用条目也命中"。
//
// `resource_type=”` 表示"适用所有设备类型"。按类型过滤时把它排除掉，会让
// "摄像机离线"查不到任何通用经验 —— 而那恰恰是最该被复用的知识。
func TestKnowledgeKeywordResourceTypeIncludesUniversal(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	universal := seedKeywordEntry(t, repo, "通用：栏杆机复位", "不落杆", "限位", "")
	exact := seedKeywordEntry(t, repo, "摄像机本体：离线", "取流失败", "网络", "camera")
	_ = exact

	rows, err := repo.SearchPublishedKeyword(ctx, []string{"栏杆机"},
		biz.KnowledgeQuery{ResourceType: "camera"}, 200)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(rows) != 1 || rows[0].EntryCode != universal.EntryCode {
		t.Fatalf("按 camera 过滤时命中 %d 条, want 通用条目 %q 仍然可见", len(rows), universal.EntryCode)
	}

	// 指定了别的类型时，只属于 camera 的条目不该出现。
	rows, err = repo.SearchPublishedKeyword(ctx, []string{"离线"},
		biz.KnowledgeQuery{ResourceType: "server"}, 200)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	for _, row := range rows {
		if row.ResourceType == "camera" {
			t.Fatalf("按 server 过滤时把 camera 专属条目 %q 也返回了", row.Title)
		}
	}
}

// TestKnowledgeKeywordScanLimit 钉住扫描上限（不静默截断的边界）。
//
// 上限只决定"最多看多少候选"，最终只取 top3 —— 但它是把"一条宽泛查询把全库读进
// 内存"这条路径封死的唯一手段，所以必须真的生效。
func TestKnowledgeKeywordScanLimit(t *testing.T) {
	t.Parallel()
	db := knowledgeTestDB(t)
	repo := New(db)
	ctx := context.Background()

	const total = mechops.KeywordScanLimit + 15
	for i := 0; i < total; i++ {
		seedKeywordEntry(t, repo,
			fmt.Sprintf("栏杆机经验 #%03d", i), "不落杆", "限位开关", "")
	}
	rows, err := repo.SearchPublishedKeyword(ctx, []string{"栏杆机"}, biz.KnowledgeQuery{}, 0)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(rows) != mechops.KeywordScanLimit {
		t.Fatalf("扫描行数 = %d, want %d（KeywordScanLimit）", len(rows), mechops.KeywordScanLimit)
	}
	// 显式 limit 覆盖默认值。
	rows, err = repo.SearchPublishedKeyword(ctx, []string{"栏杆机"}, biz.KnowledgeQuery{}, 7)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(rows) != 7 {
		t.Fatalf("显式 limit=7 时行数 = %d", len(rows))
	}
}

// TestKnowledgeTermsStripWildcards 是跨方言那条纪律的证据。
//
// 剥掉 `%` / `_` 而不是用 `ESCAPE` 子句：MySQL 与 SQLite 对 `ESCAPE '\\'` 的
// 字面量处理不同，而这条查询两个方言都要跑。剥掉通配符对中文关键词检索没有
// 语义损失，换来的是"一个 `%` 不会在 MySQL 上悄悄变成匹配一切"。
func TestKnowledgeTermsStripWildcards(t *testing.T) {
	t.Parallel()
	raw := "  栏杆机  %   不落杆___  栏杆机 "
	terms := knowledgeTerms(raw)
	if len(terms) != 2 {
		t.Fatalf("terms = %v, want 2 个（剥空 + 去重）", terms)
	}
	if terms[0] != "栏杆机" || terms[1] != "不落杆" {
		t.Fatalf("terms = %v, want [栏杆机 不落杆]", terms)
	}
	for _, term := range terms {
		if strings.ContainsAny(term, "%_\\") {
			t.Fatalf("term %q 仍含 LIKE 通配符", term)
		}
	}
	if got := knowledgeTerms("   "); got != nil {
		t.Fatalf("空白查询的 terms = %v, want nil", got)
	}
}
