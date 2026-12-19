package mechops

// ---------------------------------------------------------------------------
// T-45 检索 / 拒答 / 引用 / 降级 的验证（读侧）
//
// 这一部分是全篇最容易做成"看起来对"的地方，所以每条断言都对着一个具体的
// 错误形态：
//
//	① 「无证据拒答」被做成"检索没结果但照样给一段答案" —— BuildAnswer 保证
//	   `refused ⇒ answer == nil`，而 TestRefusalNeverCarriesAnswer 直接钉住它。
//	② 引用与答案段落对不上（各算一遍）—— 两者从**同一个 hits 切片**派生。
//	③ 降级没标 `retrieval_mode` —— 前端就不知道自己在看关键词结果。
//	④ 向量库挂了就把检索整个失败掉 —— 而这条降级存在的理由正是"别让 Qdrant
//	   的可用性决定知识库的可用性"。
//	⑤ 写路径顺手碰了向量库 —— 那样"Qdrant 抖动"会变成"管理员发不出去知识"。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// fakeKnowledgeIndex 是一个可编程的向量索引端口（记录调用次数，可按需失败）。
type fakeKnowledgeIndex struct {
	hits      []KnowledgeIndexHit
	searchErr error
	embedErr  error
	upserts   int
	deletes   int
	searches  int
	ensures   int
	dim       int
}

func (f *fakeKnowledgeIndex) Ensure(context.Context) error { f.ensures++; return nil }

func (f *fakeKnowledgeIndex) Embed(_ context.Context, texts []string) ([][]float32, error) {
	if f.embedErr != nil {
		return nil, f.embedErr
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{0.1, 0.2, 0.3}
	}
	return out, nil
}

func (f *fakeKnowledgeIndex) Upsert(_ context.Context, _ []KnowledgeIndexDoc) error {
	f.upserts++
	return nil
}

func (f *fakeKnowledgeIndex) DeleteByEntry(_ context.Context, _ string) error {
	f.deletes++
	return nil
}

func (f *fakeKnowledgeIndex) Search(_ context.Context, _ []float32, _ KnowledgeIndexQuery) ([]KnowledgeIndexHit, error) {
	f.searches++
	if f.searchErr != nil {
		return nil, f.searchErr
	}
	return f.hits, nil
}

// publishedEntry 造一条已发布的条目（带四段正文）。
func publishedEntry(code, title, symptom, cause string) *mechops.KnowledgeEntry {
	return &mechops.KnowledgeEntry{
		EntryCode:      code,
		Title:          title,
		Symptom:        symptom,
		Cause:          cause,
		ActionsJSON:    mechops.MarshalStringList([]string{"断电复位", "更换限位开关"}),
		ConditionsJSON: mechops.MarshalStringList([]string{"仅适用于直流栏杆机"}),
		TagsJSON:       mechops.MarshalStringList([]string{}),
		Status:         mechops.KnowledgeStatusPublished,
		IndexState:     mechops.KnowledgeIndexIndexed,
		Version:        3,
	}
}

// hitOf 造一个命中（anchor 取症状段）。
func hitOf(e *mechops.KnowledgeEntry, anchor string, score float64) knowledgeHit {
	return knowledgeHit{entry: e, anchor: anchor, score: score}
}

// ---------------------------------------------------------------------------
// ① 拒答判据（表驱动）
// ---------------------------------------------------------------------------

// TestDecideRefusal 是 §6.3 的判据表：2 模式 × 3 分支。
//
// **keyword 模式不套 0.62 阈值**是这里最要紧的一格：LIKE 命中没有相似度可言，
// 硬套一个数只是把 0.62 翻译成"分数 55 < 62"，等于"降级之后永远拒答" ——
// 而"Qdrant 挂了就彻底不能用"正是这条降级要避免的事。
func TestDecideRefusal(t *testing.T) {
	entry := publishedEntry("KB-1", "栏杆机不落杆", "车过不停", "限位开关失效")
	cases := []struct {
		name    string
		mode    string
		hits    []knowledgeHit
		refused bool
		reason  string
	}{
		{"vector 0 命中", mechops.RetrievalModeVector, nil, true, mechops.RefusalNoEvidence},
		{"vector top1 恰好等于阈值", mechops.RetrievalModeVector,
			[]knowledgeHit{hitOf(entry, "symptom", mechops.KnowledgeMinScore)}, false, ""},
		{"vector top1 略低于阈值", mechops.RetrievalModeVector,
			[]knowledgeHit{hitOf(entry, "symptom", mechops.KnowledgeMinScore-0.01)}, true, mechops.RefusalBelowThreshold},
		{"vector 高分", mechops.RetrievalModeVector,
			[]knowledgeHit{hitOf(entry, "symptom", 0.91)}, false, ""},
		{"keyword 0 命中", mechops.RetrievalModeKeyword, nil, true, mechops.RefusalNoEvidence},
		// 关键词模式的分数是"标题命中×2 + 正文命中词数"（0..10 量级），
		// 远低于 0.62。如果这里被套上阈值，降级之后会**永远拒答**。
		{"keyword 命中即算证据", mechops.RetrievalModeKeyword,
			[]knowledgeHit{hitOf(entry, "symptom", 1)}, false, ""},
	}
	for _, c := range cases {
		got := DecideRefusal(c.mode, c.hits)
		if got.Refused != c.refused || got.Reason != c.reason {
			t.Fatalf("%s: refusal = {refused:%v reason:%q}, want {refused:%v reason:%q}",
				c.name, got.Refused, got.Reason, c.refused, c.reason)
		}
		if got.Refused && got.Message == "" {
			t.Fatalf("%s: 拒答没有 message（R-C-3：报错必须给下一步）", c.name)
		}
	}
}

// TestRefusalNeverCarriesAnswer 是"拒答 = 不给答案"的结构性断言。
//
// below_threshold 仍然返回 citations（**拒答不等于隐瞒线索**），但每一条都标
// weak；而 `answer` 必须是 nil —— 一个非 nil 的 answer 在前端就是"有答案"。
func TestRefusalNeverCarriesAnswer(t *testing.T) {
	entry := publishedEntry("KB-1", "栏杆机不落杆", "车过不停", "限位开关失效")
	hits := []knowledgeHit{hitOf(entry, "symptom", 0.31), hitOf(entry, "cause", 0.28)}

	refusal := DecideRefusal(mechops.RetrievalModeVector, hits)
	if !refusal.Refused || refusal.Reason != mechops.RefusalBelowThreshold {
		t.Fatalf("refusal = %+v, want below_threshold", refusal)
	}
	answer, citations := BuildAnswer(mechops.RetrievalModeVector, hits, refusal)
	if answer != nil {
		t.Fatal("拒答时 answer 不为 nil：前端会把它当成答案渲染出来")
	}
	if len(citations) != len(hits) {
		t.Fatalf("citations = %d 条, want %d（拒答不等于隐瞒线索）", len(citations), len(hits))
	}
	for _, c := range citations {
		if !c.Weak {
			t.Fatalf("below_threshold 的引用 %s#%s 没标 weak：弱线索会被当成依据",
				c.EntryCode, c.Anchor)
		}
	}

	// no_evidence：连线索都没有。
	noEvidence := DecideRefusal(mechops.RetrievalModeVector, nil)
	answer2, citations2 := BuildAnswer(mechops.RetrievalModeVector, nil, noEvidence)
	if answer2 != nil || len(citations2) != 0 {
		t.Fatalf("no_evidence 时 answer/citations = %v/%d, want nil/0", answer2, len(citations2))
	}
}

// TestAnswerSectionsMatchCitations 钉住"两段一一对应、不多不少"。
//
// 这条由 BuildAnswer 一个函数保证（两者从同一个切片派生），所以引用准确率
// 在结构上等于 100% —— 它不需要靠评测去逼近。
func TestAnswerSectionsMatchCitations(t *testing.T) {
	e1 := publishedEntry("KB-1", "栏杆机不落杆", "车过不停", "限位开关失效")
	e2 := publishedEntry("KB-2", "栏杆机异响", "落杆时有金属摩擦声", "轴承磨损")
	hits := []knowledgeHit{
		hitOf(e1, "symptom", 0.88),
		hitOf(e1, "cause", 0.81),
		hitOf(e2, "actions", 0.74),
	}
	refusal := DecideRefusal(mechops.RetrievalModeVector, hits)
	answer, citations := BuildAnswer(mechops.RetrievalModeVector, hits, refusal)
	if answer == nil {
		t.Fatal("不拒答时 answer 为 nil")
	}
	if answer.Mode != mechops.AnswerModeExtractive {
		t.Fatalf("answer.mode = %q, want extractive（本期唯一形态）", answer.Mode)
	}
	if len(answer.Sections) != len(citations) {
		t.Fatalf("sections = %d, citations = %d（必须一一对应）",
			len(answer.Sections), len(citations))
	}
	for i := range answer.Sections {
		s, c := answer.Sections[i], citations[i]
		if s.EntryCode != c.EntryCode || s.Anchor != c.Anchor {
			t.Fatalf("第 %d 段：section(%s#%s) != citation(%s#%s)",
				i, s.EntryCode, s.Anchor, c.EntryCode, c.Anchor)
		}
		if s.Heading == "" {
			t.Fatalf("第 %d 段没有 heading（前端没有小标题可渲染）", i)
		}
		// 引用的正文必须与库里的段落逐字节同源（不是向量 payload 的快照）。
		if s.Text != hits[i].entry.AnchorText(hits[i].anchor) {
			t.Fatalf("第 %d 段的 text 不是库里的原文段落", i)
		}
		if c.Version != hits[i].entry.Version {
			t.Fatalf("第 %d 条引用的 version = %d, want %d（引用要能定位到具体版本）",
				i, c.Version, hits[i].entry.Version)
		}
		if c.URL == "" || c.Snippet == "" {
			t.Fatalf("第 %d 条引用的 url/snippet 为空（不可点击）", i)
		}
		if c.URL != "/mechops/knowledge?code="+c.EntryCode+"#"+c.Anchor {
			t.Fatalf("引用 URL = %q：必须带锚点，否则点开落不到那一段", c.URL)
		}
	}
}

// TestScore100NeverReturnsZeroForARealHit 是端口契约（§6.6）。
//
// `mergeKnowledge` 丢弃 `Score <= 0` 的候选，所以"真命中 ⇒ Score ≥ 1"。
// 这一条不做，向量相似度 0.004 会被四舍五入成 0，于是"检索命中了但根因面板
// 一条都不显示"，而日志里一切正常。
func TestScore100NeverReturnsZeroForARealHit(t *testing.T) {
	for _, score := range []float64{0, 0.001, 0.004, 0.5, 1, 1.5} {
		got := Score100(mechops.RetrievalModeVector, score)
		if got < 1 || got > 100 {
			t.Fatalf("Score100(vector, %v) = %d, want 1..100", score, got)
		}
	}
	if got := Score100(mechops.RetrievalModeVector, 0.873); got != 87 {
		t.Fatalf("Score100(vector, 0.873) = %d, want 87（四舍五入）", got)
	}
	if got := Score100(mechops.RetrievalModeKeyword, 3); got != 55 {
		t.Fatalf("Score100(keyword, 3) = %d, want 55（关键词档没有相似度，固定分）", got)
	}
}

// ---------------------------------------------------------------------------
// ② 降级四条判据
// ---------------------------------------------------------------------------

// TestEmbedderUnconfiguredIsDistinguished 钉住"没配密钥"与"依赖挂了"必须分开。
//
// 合成一个值会让值班在错的方向上排查一小时：一个去配 ONGRID_EMBEDDING_API_KEY，
// 一个去查 Qdrant。
func TestEmbedderUnconfiguredIsDistinguished(t *testing.T) {
	repo := newFakeKnowledgeRepo()
	e := repo.put(publishedEntry("KB-1", "栏杆机不落杆", "车过不停", "限位开关失效"))
	e.IndexState = mechops.KnowledgeIndexIndexed
	// index 端口为 nil = embedder 没配。
	s := newKnowledgeService(repo)
	ctx := context.Background()

	out, err := s.SearchKnowledge(ctx, Scope{UserID: 1}, KnowledgeSearchQuery{Q: "栏杆机 不落杆"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if out.RetrievalMode != mechops.RetrievalModeKeyword {
		t.Fatalf("retrieval_mode = %q, want keyword", out.RetrievalMode)
	}
	if out.Degraded != mechops.DegradedEmbedderUnconfigured {
		t.Fatalf("degraded = %q, want %q（没配密钥 ≠ 依赖挂了）",
			out.Degraded, mechops.DegradedEmbedderUnconfigured)
	}
	if out.MinScore != mechops.KnowledgeMinScore {
		t.Fatalf("min_score = %v, want %v（口径必须回显）", out.MinScore, mechops.KnowledgeMinScore)
	}
	if out.Refusal.Refused {
		t.Fatalf("关键词档命中两条词却拒答了：%+v", out.Refusal)
	}
	if len(out.Citations) == 0 {
		t.Fatal("降级命中却没有引用（引用是验收项）")
	}
}

// TestQdrantFailureDegradesToKeywordAndOpensBreaker 钉住降级 + 熔断。
//
// 没有熔断时，Qdrant 挂掉的每一次检索都要等满 3s；一个页面上 5 个请求 = 15s，
// 用户会以为整个系统挂了。
func TestQdrantFailureDegradesToKeywordAndOpensBreaker(t *testing.T) {
	repo := newFakeKnowledgeRepo()
	repo.put(publishedEntry("KB-1", "栏杆机不落杆", "车过不停", "限位开关失效"))
	index := &fakeKnowledgeIndex{searchErr: errors.New("qdrant: search: dial tcp: timeout")}
	s := New(Options{KnowledgeRepo: repo, KnowledgeIndex: index, Log: testLogger()})
	ctx := context.Background()

	out, err := s.SearchKnowledge(ctx, Scope{UserID: 1}, KnowledgeSearchQuery{Q: "栏杆机 不落杆"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if out.RetrievalMode != mechops.RetrievalModeKeyword {
		t.Fatalf("retrieval_mode = %q, want keyword（降级必须显式标出来）", out.RetrievalMode)
	}
	if out.Degraded != mechops.DegradedQdrantUnavailable {
		t.Fatalf("degraded = %q, want %q", out.Degraded, mechops.DegradedQdrantUnavailable)
	}
	// 熔断已打开：第二次检索**不该**再调向量库。
	searchesBefore := index.searches
	if _, err := s.SearchKnowledge(ctx, Scope{UserID: 1}, KnowledgeSearchQuery{Q: "栏杆机"}); err != nil {
		t.Fatalf("second search: %v", err)
	}
	if index.searches != searchesBefore {
		t.Fatalf("熔断窗口内又调了 %d 次向量检索：没有熔断时每次失败都要等满 3s",
			index.searches-searchesBefore)
	}
}

// TestIndexLaggingIsNotOptional 钉住 index_lagging。
//
// 没有它，"刚发布 30 秒内检索"是**必现**的假拒答 —— 而验收现场的第一件事
// 就是"发一条再去搜"。
func TestIndexLaggingIsNotOptional(t *testing.T) {
	repo := newFakeKnowledgeRepo()
	fresh := repo.put(publishedEntry("KB-1", "栏杆机不落杆", "车过不停", "限位开关失效"))
	fresh.IndexState = mechops.KnowledgeIndexPending // 刚发布，worker 还没跑
	index := &fakeKnowledgeIndex{hits: nil}          // 向量 0 命中
	s := New(Options{KnowledgeRepo: repo, KnowledgeIndex: index, Log: testLogger()})

	out, err := s.SearchKnowledge(context.Background(), Scope{UserID: 1},
		KnowledgeSearchQuery{Q: "栏杆机 不落杆"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if out.Degraded != mechops.DegradedIndexLagging {
		t.Fatalf("degraded = %q, want %q（否则刚发布的知识会假拒答）",
			out.Degraded, mechops.DegradedIndexLagging)
	}
	if out.RetrievalMode != mechops.RetrievalModeKeyword {
		t.Fatalf("retrieval_mode = %q, want keyword", out.RetrievalMode)
	}
	if out.Refusal.Refused {
		t.Fatalf("关键词兜住了却拒答：%+v", out.Refusal)
	}
}

// TestIndexStaleWhenHitsAreNoLongerPublished 钉住二次回查 + index_stale。
//
// 归档之后 30s 内向量库里还有 point；只靠 worker 清理会给出一个已下架的答案
// —— "知识库里有一条已经不用的处置办法"比不回答危险。
func TestIndexStaleWhenHitsAreNoLongerPublished(t *testing.T) {
	repo := newFakeKnowledgeRepo()
	archived := repo.put(publishedEntry("KB-1", "栏杆机不落杆", "车过不停", "限位开关失效"))
	archived.Status = mechops.KnowledgeStatusArchived
	// 向量库还留着它的 point（worker 没跑）。
	index := &fakeKnowledgeIndex{hits: []KnowledgeIndexHit{
		{EntryCode: "KB-1", Anchor: "symptom", Version: 3, Score: 0.93},
	}}
	s := New(Options{KnowledgeRepo: repo, KnowledgeIndex: index, Log: testLogger()})

	out, err := s.SearchKnowledge(context.Background(), Scope{UserID: 1},
		KnowledgeSearchQuery{Q: "栏杆机 不落杆"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if out.Degraded != mechops.DegradedIndexStale {
		t.Fatalf("degraded = %q, want %q（向量命中但回查全是非 published）",
			out.Degraded, mechops.DegradedIndexStale)
	}
	for _, c := range out.Citations {
		if c.EntryCode == "KB-1" {
			t.Fatal("已归档条目出现在引用里：自相矛盾（degraded=index_stale 却给了它）")
		}
	}
}

// TestVectorPathKeepsVectorMode 是"正常路径不降级"的正向断言。
func TestVectorPathKeepsVectorMode(t *testing.T) {
	repo := newFakeKnowledgeRepo()
	e := repo.put(publishedEntry("KB-1", "栏杆机不落杆", "车过不停", "限位开关失效"))
	e.IndexState = mechops.KnowledgeIndexIndexed
	index := &fakeKnowledgeIndex{hits: []KnowledgeIndexHit{
		{EntryCode: "KB-1", Anchor: "cause", Version: 3, Score: 0.88},
	}}
	s := New(Options{KnowledgeRepo: repo, KnowledgeIndex: index, Log: testLogger()})

	out, err := s.SearchKnowledge(context.Background(), Scope{UserID: 1},
		KnowledgeSearchQuery{Q: "栏杆机不落杆"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if out.RetrievalMode != mechops.RetrievalModeVector || out.Degraded != mechops.DegradedNone {
		t.Fatalf("retrieval_mode=%q degraded=%q, want vector/未降级", out.RetrievalMode, out.Degraded)
	}
	if out.Refusal.Refused {
		t.Fatalf("0.88 ≥ 0.62 却拒答：%+v", out.Refusal)
	}
	if out.Answer == nil || len(out.Answer.Sections) != 1 {
		t.Fatalf("答案段数不对：%+v", out.Answer)
	}
	if out.Answer.Sections[0].Anchor != "cause" {
		t.Fatalf("答案段落的 anchor = %q, want cause（引用要落到命中的那一段）",
			out.Answer.Sections[0].Anchor)
	}
}

// ---------------------------------------------------------------------------
// ③ 写路径永不碰向量库（结构约束）
// ---------------------------------------------------------------------------

// TestWritePathNeverTouchesIndex 是"Qdrant 抖动 → 管理员发不出去知识"这条
// 缺陷的结构性封锁。
//
// 断言方式是数调用次数：发布 / 归档 / 改正文 / 删除之后，向量端口的
// Upsert / DeleteByEntry / Search 都必须还是 0。只改 DB 的 index_state 与
// next_index_at，具体写向量是 worker 的事。
func TestWritePathNeverTouchesIndex(t *testing.T) {
	repo := newFakeKnowledgeRepo()
	index := &fakeKnowledgeIndex{}
	s := New(Options{KnowledgeRepo: repo, KnowledgeIndex: index, Log: testLogger()})
	ctx := context.Background()
	sc := Scope{UserID: 1, UserName: "李管理员"}

	e := repo.put(&mechops.KnowledgeEntry{
		Title: "写路径", Symptom: "s", Cause: "c",
		ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]", CreatedBy: 1,
	})
	if _, err := s.PublishKnowledge(ctx, sc, e.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove, Note: "自己建的，已现场验证过两次",
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	cause := "改个原因"
	if _, err := s.UpdateKnowledge(ctx, sc, e.EntryCode, &KnowledgePatchInput{Cause: &cause}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if _, err := s.PublishKnowledge(ctx, sc, e.EntryCode, &KnowledgeReviewInput{
		Decision: KnowledgeDecisionApprove, Note: "再发一次，已复核",
	}); err != nil {
		t.Fatalf("re-publish: %v", err)
	}
	if _, err := s.ArchiveKnowledge(ctx, sc, e.EntryCode, &ArchiveInput{
		Reason: "型号停产，本条不再适用",
	}); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if _, err := s.ReindexKnowledge(ctx, sc, e.EntryCode); !errors.Is(err, ErrKnowledgeNotDraft) {
		// 归档后不是 published，reindex 应当 409 —— 这条同时钉住"草稿没有
		// 可索引的内容"。
		t.Fatalf("reindex archived err = %v, want ErrKnowledgeNotDraft", err)
	}

	if index.upserts != 0 || index.deletes != 0 || index.searches != 0 {
		t.Fatalf("写路径碰了向量库：upserts=%d deletes=%d searches=%d（want 全 0）",
			index.upserts, index.deletes, index.searches)
	}
}

// ---------------------------------------------------------------------------
// ④ 索引 worker
// ---------------------------------------------------------------------------

// TestIndexFailureKeepsEntrySearchableInKeywordMode 钉住"索引失败 ≠ 条目消失"。
//
// 这是四道保险里最容易被做错的一道：检索侧**不按 index_state 过滤**，所以
// failed 的条目照样能被关键词搜到。做成"按 index_state 过滤"的话，向量库
// 抖一次，知识库看起来就空了。
func TestIndexFailureKeepsEntrySearchableInKeywordMode(t *testing.T) {
	dbRepo := newFakeKnowledgeRepo()
	e := dbRepo.put(publishedEntry("KB-1", "栏杆机不落杆", "车过不停", "限位开关失效"))
	e.IndexState = mechops.KnowledgeIndexFailed
	e.IndexError = "qdrant: upsert: http 500"
	// 没有向量端口 → 固定关键词档（模拟 fail → 降级 → 仍然可搜）。
	s := newKnowledgeService(dbRepo)

	out, err := s.SearchKnowledge(context.Background(), Scope{UserID: 1},
		KnowledgeSearchQuery{Q: "栏杆机 不落杆"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if out.Refusal.Refused || len(out.Citations) == 0 {
		t.Fatalf("索引失败的条目在关键词档搜不到了（条目消失了）：%+v", out)
	}
}

// TestIndexWorkerPurgesThenIndexes 钉住 worker 的顺序：先清理再索引。
//
// 顺序反了（先索引后清理）时，"上一轮刚归档的条目"会在本轮被重新写进向量库
// —— 因为它的 point 刚被删、状态还是 pending，而清理只处理 indexed_at 非空的
// 行。这是"归档之后还能搜到"的一条隐蔽复发路径。
func TestIndexWorkerPurgesThenIndexes(t *testing.T) {
	repo := &indexWorkerRepo{fakeKnowledgeRepo: newFakeKnowledgeRepo()}
	live := repo.put(publishedEntry("KB-LIVE", "在用的知识", "症状", "原因"))
	live.Status = mechops.KnowledgeStatusPublished
	live.IndexState = mechops.KnowledgeIndexPending
	gone := repo.put(publishedEntry("KB-GONE", "已归档的知识", "症状", "原因"))
	gone.Status = mechops.KnowledgeStatusArchived
	gone.IndexState = mechops.KnowledgeIndexPending
	gone.IndexedAt = ptrTime(gone.UpdatedAt.Add(-time.Hour)) // 曾经索引过

	index := &fakeKnowledgeIndex{}
	s := New(Options{KnowledgeRepo: repo, KnowledgeIndex: index, Log: testLogger()})

	indexed, failed, purged, err := s.IndexKnowledgeOnce(context.Background())
	if err != nil {
		t.Fatalf("index once: %v", err)
	}
	if failed != 0 {
		t.Fatalf("failed = %d, want 0", failed)
	}
	if purged != 1 {
		t.Fatalf("purged = %d, want 1（归档的那条要被清掉）", purged)
	}
	if indexed != 1 {
		t.Fatalf("indexed = %d, want 1（在用的那条要被索引）", indexed)
	}
	if index.upserts != 1 {
		t.Fatalf("upserts = %d, want 1（只写活的那条）", index.upserts)
	}
	if live.IndexState != mechops.KnowledgeIndexIndexed {
		t.Fatalf("在用条目 index_state = %q, want indexed", live.IndexState)
	}
	if gone.IndexState != mechops.KnowledgeIndexPending {
		t.Fatalf("归档条目 index_state = %q, want pending（三态闭集里没有已删除）", gone.IndexState)
	}
}

// TestIndexWorkerSchedulesBackoffOnFailure 钉住失败退避。
func TestIndexWorkerSchedulesBackoffOnFailure(t *testing.T) {
	repo := &indexWorkerRepo{fakeKnowledgeRepo: newFakeKnowledgeRepo()}
	e := repo.put(publishedEntry("KB-1", "索引会失败", "症状", "原因"))
	e.IndexState = mechops.KnowledgeIndexPending

	index := &fakeKnowledgeIndex{embedErr: errors.New("embedding: http 401: invalid api key")}
	s := New(Options{KnowledgeRepo: repo, KnowledgeIndex: index, Log: testLogger()})

	indexed, failed, _, err := s.IndexKnowledgeOnce(context.Background())
	if err != nil {
		t.Fatalf("index once: %v", err)
	}
	if indexed != 0 || failed != 1 {
		t.Fatalf("indexed=%d failed=%d, want 0/1", indexed, failed)
	}
	if e.IndexState != mechops.KnowledgeIndexFailed {
		t.Fatalf("index_state = %q, want failed（可见，非静默）", e.IndexState)
	}
	if e.IndexAttempts != 1 {
		t.Fatalf("index_attempts = %d, want 1", e.IndexAttempts)
	}
	if e.IndexError == "" {
		t.Fatal("index_error 为空：排障唯一可见面丢了")
	}
	if e.NextIndexAt == nil {
		t.Fatal("next_index_at 为空：会每一拍重试，把 Qdrant 打爆")
	}
}

// ---------------------------------------------------------------------------
// ⑤ 根因端口（T-31 冻结的契约）
// ---------------------------------------------------------------------------

// TestSuggestRootCausesMapsToPort 钉住端口映射的四个细节。
//
// 最要紧的一条：**降级成功不返回 error**。返回 error 会让 root_cause_uc 记
// DegradedKnowledgeUnavailable，于是"向量库挂了但我们用关键词查到了"被记成
// "知识不可用"，把根因算法的降级轴污染。
func TestSuggestRootCausesMapsToPort(t *testing.T) {
	repo := newFakeKnowledgeRepo()
	repo.put(publishedEntry("KB-1", "栏杆机不落杆", "车过不停", "限位开关失效"))
	// index 端口为 nil（没配密钥）→ 关键词档，**不是** error。
	s := newKnowledgeService(repo)

	cands, err := s.SuggestRootCauses(context.Background(), RootCauseKnowledgeQuery{
		IncidentID: 9, FaultCode: "", ResourceType: "", Keyword: "栏杆机 不落杆", Limit: 5,
	})
	if err != nil {
		t.Fatalf("降级成功却返回 error（会把知识不可用记进降级轴）：%v", err)
	}
	if len(cands) == 0 {
		t.Fatal("关键词命中却返回空候选")
	}
	for _, c := range cands {
		if c.Score < 1 || c.Score > 100 {
			t.Fatalf("Score = %d, want 1..100（mergeKnowledge 丢弃 Score<=0）", c.Score)
		}
		if c.Citation == "" {
			t.Fatal("Citation 为空：引用不可点击")
		}
		if c.ResourceID != 0 {
			t.Fatalf("ResourceID = %d, want 0（知识是类型级的，猜一个 id 会伪造「这台设备有历史」）",
				c.ResourceID)
		}
		if c.EntryCode != "KB-1" || c.Title == "" {
			t.Fatalf("候选字段没映射上：%+v", c)
		}
	}
}

// TestSuggestRootCausesErrorsOnlyWhenBothPathsFail 钉住"查不了 ≠ 没命中"。
func TestSuggestRootCausesErrorsOnlyWhenBothPathsFail(t *testing.T) {
	repo := &indexWorkerRepo{fakeKnowledgeRepo: newFakeKnowledgeRepo()}
	repo.searchErr = errors.New("db is down")
	s := New(Options{KnowledgeRepo: repo, Log: testLogger()})
	if _, err := s.SuggestRootCauses(context.Background(), RootCauseKnowledgeQuery{
		Keyword: "栏杆机", Limit: 5,
	}); err == nil {
		t.Fatal("两种检索都查不了却返回 nil：根因算法会把故障当成「没有相关知识」")
	}
}

// indexWorkerRepo 是一个可编程失败的 fake（覆盖 worker 与检索用到的方法）。
//
// **按 ID 操作**而不是"遍历找到第一条符合条件的"：worker 的真实语义是
// "这一行（id）索引失败了"，按条件猜目标会让用例在两条条目时静默通过。
type indexWorkerRepo struct {
	*fakeKnowledgeRepo
	searchErr error
}

func (r *indexWorkerRepo) ListIndexWork(_ context.Context, _ time.Time, _ int) ([]*mechops.KnowledgeEntry, error) {
	out := []*mechops.KnowledgeEntry{}
	for _, e := range r.entries {
		if e.Status == mechops.KnowledgeStatusPublished &&
			(e.IndexState == mechops.KnowledgeIndexPending || e.IndexState == mechops.KnowledgeIndexFailed) {
			out = append(out, e)
		}
	}
	return out, nil
}

func (r *indexWorkerRepo) ListPurgeWork(_ context.Context, _ int) ([]*mechops.KnowledgeEntry, error) {
	out := []*mechops.KnowledgeEntry{}
	for _, e := range r.entries {
		if e.Status != mechops.KnowledgeStatusPublished && e.IndexedAt != nil {
			out = append(out, e)
		}
	}
	return out, nil
}

func (r *indexWorkerRepo) MarkPurged(_ context.Context, id uint64) error {
	for _, e := range r.entries {
		if e.ID == id {
			e.IndexState = mechops.KnowledgeIndexPending
			e.IndexedAt = nil
			return nil
		}
	}
	return nil
}

func (r *indexWorkerRepo) MarkIndexed(_ context.Context, id uint64, at time.Time) error {
	e := r.byID(id)
	if e == nil {
		return nil
	}
	e.IndexState = mechops.KnowledgeIndexIndexed
	e.IndexedAt = &at
	e.IndexAttempts = 0
	e.IndexError = ""
	return nil
}

func (r *indexWorkerRepo) MarkIndexFailed(_ context.Context, id uint64, msg string, attempts int, next time.Time) error {
	e := r.byID(id)
	if e == nil {
		return nil
	}
	e.IndexState = mechops.KnowledgeIndexFailed
	e.IndexAttempts = attempts
	e.IndexError = msg
	e.NextIndexAt = &next
	return nil
}

func (r *indexWorkerRepo) byID(id uint64) *mechops.KnowledgeEntry {
	for _, e := range r.entries {
		if e.ID == id {
			return e
		}
	}
	return nil
}

func (r *indexWorkerRepo) SearchPublishedKeyword(ctx context.Context, terms []string, q KnowledgeQuery, limit int) ([]*mechops.KnowledgeEntry, error) {
	if r.searchErr != nil {
		return nil, r.searchErr
	}
	return r.fakeKnowledgeRepo.SearchPublishedKeyword(ctx, terms, q, limit)
}
