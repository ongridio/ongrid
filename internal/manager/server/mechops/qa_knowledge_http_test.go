package mechops

// ---------------------------------------------------------------------------
// QA 独立验证：T-44 / T-45 的 **HTTP 层**（真 SQLite + 真 store + 真 biz +
// 真 chi 路由 + 真审计中间件）
//
// 为什么必须在 HTTP 层再验一遍：验收单里有五条只能在边界上成立 ——
//
//	① **引用可点击**：`citations[].url` 里的 entry_code 必须能被
//	   `GET /knowledge/entries/{code}` 真的取到，且 anchor 落在响应的 anchors
//	   里（拼不出内容的引用字符串不算通过）。
//	② **无证据拒答也是 200**：答案用 `answer: null` + `refusal{}` 表达，不是 4xx
//	   （用 4xx 会让前端把"没有匹配的知识"渲染成报错）。
//	③ **V 能读不能写 / F 有 list 键但没菜单**：键级判定在 guard 里，只能走真
//	   路由才知道 403 长什么样。
//	④ **自审留痕要进审计**：`self_reviewed` 是 payload 里的字段，而审计行由
//	   handler 在事务外写 —— 只有真的过一遍中间件才看得到那一行。
//	⑤ **调度表欠账与菜单计数**：`PendingEndpoints` 2 条 / `RouteKeys` 43 /
//	   菜单 15 条（附录 C 的 14 个页面 + h5）/ 表 41 张。
//
// 档位钉在 **off**（`ONGRID_MECHOPS_RBAC_V2=off`）：既是最常见的回滚档，也顺带
// 证明 T-51/T-52 的 off 行为没有被本次改动破坏。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	store "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// qaKnowIndex 是 HTTP 层用的向量索引替身（可编程：返回空命中 / 指定命中）。
type qaKnowIndex struct {
	hits      []biz.KnowledgeIndexHit
	upserts   int
	deletes   int
	searches  int
	searchErr error
}

func (f *qaKnowIndex) Ensure(context.Context) error { return nil }

func (f *qaKnowIndex) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{1, 0}
	}
	return out, nil
}

func (f *qaKnowIndex) Upsert(context.Context, []biz.KnowledgeIndexDoc) error {
	f.upserts++
	return nil
}

func (f *qaKnowIndex) DeleteByEntry(context.Context, string) error {
	f.deletes++
	return nil
}

func (f *qaKnowIndex) Search(context.Context, []float32, biz.KnowledgeIndexQuery) ([]biz.KnowledgeIndexHit, error) {
	f.searches++
	if f.searchErr != nil {
		return nil, f.searchErr
	}
	return f.hits, nil
}

// qaKnowAudit 收集审计行（验证"自审留痕进审计"）。
type qaKnowAudit struct{ rows []auditmodel.Log }

// qaKnowLogger 让用例日志只留 Error（降级的 Warn 会淹掉断言失败）。
func qaKnowLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

func (r *qaKnowAudit) Insert(_ context.Context, row *auditmodel.Log) error {
	r.rows = append(r.rows, *row)
	return nil
}

func (*qaKnowAudit) List(context.Context, audit.ListFilters) ([]auditmodel.Log, int64, error) {
	return nil, 0, nil
}

func (*qaKnowAudit) DeleteOlderThan(context.Context, time.Time) (int64, error) { return 0, nil }

// qaKnowStack 是一套真库 + 真 store + 真路由的 HTTP 栈。
type qaKnowStack struct {
	router  chi.Router
	db      *gorm.DB
	index   *qaKnowIndex
	auditor *qaKnowAudit
}

// qaKnowTenant 把身份写进 auth 中间件的那个槽（与生产同形）。
func qaKnowTenant(userID uint64, role string, super bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := tenantctx.WithSlot(r.Context())
			tenantctx.SetOnSlot(ctx, tenantctx.Tenant{
				UserID: userID, Email: "qa@example.test", Role: role, IsSuperuser: super,
			})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// qaNewKnowStack 装配一套栈。index 为 nil 表示"没配 embedding 密钥"。
func qaNewKnowStack(t *testing.T, role string, super bool, index biz.KnowledgeIndex) *qaKnowStack {
	t.Helper()
	// 档位钉在 off：T-51/T-52 的 off 行为不该被本次改动破坏。
	t.Setenv(mechopsperm.EnvMode, string(mechopsperm.ModeOff))
	mechopsperm.ResetModeCache()
	t.Cleanup(mechopsperm.ResetModeCache)

	name := strings.NewReplacer("/", "_", " ", "_", "-", "_").Replace(t.Name())
	dsn := fmt.Sprintf("file:qaknow_%s?mode=memory&cache=shared", name)
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if err := store.Migrate(db, false); err != nil {
		t.Fatalf("mechops Migrate: %v", err)
	}

	repo := store.New(db)
	opts := biz.Options{KnowledgeRepo: repo, KnowledgeIndex: index, Orders: repo, Log: qaKnowLogger()}
	domain := biz.New(opts)
	auditor := &qaKnowAudit{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(auditor, nil)))
	router.Use(qaKnowTenant(7001, role, super))
	New(svc.New(domain, nil)).Register(router)

	var idx *qaKnowIndex
	if index != nil {
		idx, _ = index.(*qaKnowIndex)
	}
	return &qaKnowStack{router: router, db: db, index: idx, auditor: auditor}
}

func (s *qaKnowStack) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

// qaKnowEntryBody 是一份最小的合法建单 body。
const qaKnowEntryBody = `{"title":"栏杆机不落杆","symptom":"车过不过杆","cause":"限位开关失效",` +
	`"actions":["断电复位","更换限位开关"],"conditions":["仅适用于直流栏杆机"],"tags":["栏杆机"]}`

// qaKnowCreated 是建单响应的最小视图。
type qaKnowCreated struct {
	EntryCode    string   `json:"entry_code"`
	Title        string   `json:"title"`
	Status       string   `json:"status"`
	Version      int      `json:"version"`
	SelfReviewed bool     `json:"self_reviewed"`
	Tags         []string `json:"tags"`
	Symptom      string   `json:"symptom"`
	ReviewedBy   *uint64  `json:"reviewed_by"`
	Anchors      []string `json:"anchors"`
}

// qaCreateApproved 建一条并自审发布，返回 entry_code。
func qaCreateApproved(t *testing.T, s *qaKnowStack) string {
	t.Helper()
	rec := s.do(t, "POST", "/v1/mechops/knowledge/entries", qaKnowEntryBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created qaKnowCreated
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	pub := s.do(t, "POST", "/v1/mechops/knowledge/entries/"+created.EntryCode+"/publish",
		`{"decision":"approve","note":"单管理员部署，现场已复核，同意上线"}`)
	if pub.Code != http.StatusOK {
		t.Fatalf("publish: %d %s", pub.Code, pub.Body.String())
	}
	return created.EntryCode
}

// qaSearchBody 是检索响应的测试侧视图。
type qaSearchBody struct {
	RetrievalMode string  `json:"retrieval_mode"`
	Degraded      string  `json:"degraded"`
	MinScore      float64 `json:"min_score"`
	Refusal       struct {
		Refused bool   `json:"refused"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
	} `json:"refusal"`
	Answer *struct {
		Mode     string `json:"mode"`
		Sections []struct {
			EntryCode string `json:"entry_code"`
			Anchor    string `json:"anchor"`
			Heading   string `json:"heading"`
			Text      string `json:"text"`
		} `json:"sections"`
	} `json:"answer"`
	Citations []struct {
		EntryCode string `json:"entry_code"`
		Title     string `json:"title"`
		Version   int    `json:"version"`
		Anchor    string `json:"anchor"`
		Heading   string `json:"heading"`
		Snippet   string `json:"snippet"`
		URL       string `json:"url"`
		Weak      bool   `json:"weak"`
	} `json:"citations"`
	Total int `json:"total"`
}

// ---------------------------------------------------------------------------
// ① 引用可点击：url → 详情端点真的取得到内容
// ---------------------------------------------------------------------------

// TestQACitationURLResolvesThroughDetailEndpoint 是 T-45 第二条硬验收的 HTTP 侧。
//
// 拿到 citations[].url 之后**真的按那个 code 调一次详情端点**，并比对：
//
//   - 详情 200 且 entry_code 与引用一致；
//   - anchor 出现在详情的 anchors 里（前端才定位得到段落）；
//   - 引用的 snippet 是该段正文的前缀（引用与原文同源，不是拼出来的字符串）；
//   - answer.sections 与 citations 一一对应。
func TestQACitationURLResolvesThroughDetailEndpoint(t *testing.T) {
	stack := qaNewKnowStack(t, biz.RoleAdmin, true, nil)
	code := qaCreateApproved(t, stack)

	rec := stack.do(t, "GET", "/v1/mechops/knowledge/search?q=%E6%A0%8F%E6%9D%86%E6%9C%BA%20%E4%B8%8D%E8%90%BD%E6%9D%86", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("search: %d %s", rec.Code, rec.Body.String())
	}
	var body qaSearchBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	if body.Refusal.Refused {
		t.Fatalf("刚发布的知识搜不到（拒答 %q）：acceptance 的第一件事就是「发一条再去搜」",
			body.Refusal.Reason)
	}
	if body.Answer == nil {
		t.Fatal("未拒答时 answer 不该是 null")
	}
	if body.Answer.Mode != mechops.AnswerModeExtractive {
		t.Fatalf("answer.mode = %q, want %q", body.Answer.Mode, mechops.AnswerModeExtractive)
	}
	if len(body.Citations) == 0 {
		t.Fatal("答案没有引用：抽取式答案必须有出处")
	}

	for i, c := range body.Citations {
		if !strings.HasPrefix(c.URL, "/mechops/knowledge?code=") {
			t.Fatalf("第 %d 条引用的 url 形状不对：%q", i, c.URL)
		}
		rest := strings.TrimPrefix(c.URL, "/mechops/knowledge?code=")
		hash := strings.Index(rest, "#")
		if hash < 0 {
			t.Fatalf("第 %d 条引用的 url 缺 anchor 片段：%q", i, c.URL)
		}
		urlCode, urlAnchor := rest[:hash], rest[hash+1:]
		if urlCode != c.EntryCode || urlAnchor != c.Anchor {
			t.Fatalf("第 %d 条引用 url 里的 (%q,%q) 与字段 (%q,%q) 不一致",
				i, urlCode, urlAnchor, c.EntryCode, c.Anchor)
		}
		if c.EntryCode != code {
			t.Fatalf("第 %d 条引用指向 %q，但库里只有 %q", i, c.EntryCode, code)
		}

		// ★ 真的按 url 里的 code 去详情端点取一次。
		detailRec := stack.do(t, "GET", "/v1/mechops/knowledge/entries/"+urlCode, "")
		if detailRec.Code != http.StatusOK {
			t.Fatalf("第 %d 条引用 url 里的 %q 在详情端点取不到（%d）：引用指向空气 —— %s",
				i, urlCode, detailRec.Code, detailRec.Body.String())
		}
		var detail qaKnowCreated
		if err := json.Unmarshal(detailRec.Body.Bytes(), &detail); err != nil {
			t.Fatalf("decode detail: %v", err)
		}
		if detail.EntryCode != urlCode {
			t.Fatalf("详情响应的 entry_code=%q，请求的是 %q", detail.EntryCode, urlCode)
		}
		found := false
		for _, a := range detail.Anchors {
			if a == urlAnchor {
				found = true
			}
		}
		if !found {
			t.Fatalf("详情 anchors %v 里没有 %q：前端定位不到这一段", detail.Anchors, urlAnchor)
		}
		if c.Heading == "" {
			t.Fatalf("第 %d 条引用缺 heading", i)
		}
		if c.Version != 1 {
			t.Fatalf("第 %d 条引用 version=%d，want 1（首次发布）", i, c.Version)
		}
		// 引用摘要必须是该段正文的前缀（同源，不是拼的）。
		if c.Anchor == mechops.KnowledgeAnchorSymptom && !strings.HasPrefix(detail.Symptom, strings.TrimSuffix(c.Snippet, "…")) {
			t.Fatalf("引用 snippet %q 与详情里的 symptom %q 不同源", c.Snippet, detail.Symptom)
		}
	}

	// answer.sections 与 citations 一一对应。
	type key struct{ code, anchor string }
	fromSections := map[key]int{}
	for _, s := range body.Answer.Sections {
		fromSections[key{s.EntryCode, s.Anchor}]++
	}
	fromCitations := map[key]int{}
	for _, c := range body.Citations {
		fromCitations[key{c.EntryCode, c.Anchor}]++
	}
	if len(fromSections) != len(fromCitations) {
		t.Fatalf("sections %d 个 vs citations %d 个：必须一一对应", len(fromSections), len(fromCitations))
	}
	for k, n := range fromCitations {
		if fromSections[k] != n {
			t.Fatalf("(%s,%s) 在 citations 出现 %d 次、sections 出现 %d 次", k.code, k.anchor, n, fromSections[k])
		}
	}
}

// TestQAArchivedEntryStopsAnsweringOverHTTP 验"下架之后同一个查询不再给答案"。
func TestQAArchivedEntryStopsAnsweringOverHTTP(t *testing.T) {
	stack := qaNewKnowStack(t, biz.RoleAdmin, true, nil)
	code := qaCreateApproved(t, stack)

	before := stack.do(t, "GET", "/v1/mechops/knowledge/search?q=%E6%A0%8F%E6%9D%86%E6%9C%BA", "")
	var okBody qaSearchBody
	if err := json.Unmarshal(before.Body.Bytes(), &okBody); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if okBody.Answer == nil {
		t.Fatal("发布后搜不到：样本不成立")
	}

	arch := stack.do(t, "POST", "/v1/mechops/knowledge/entries/"+code+"/archive",
		`{"reason":"该型号栏杆机已全部退网，先下架"}`)
	if arch.Code != http.StatusOK {
		t.Fatalf("archive: %d %s", arch.Code, arch.Body.String())
	}

	after := stack.do(t, "GET", "/v1/mechops/knowledge/search?q=%E6%A0%8F%E6%9D%86%E6%9C%BA", "")
	if after.Code != http.StatusOK {
		t.Fatalf("拒答必须是 200（用 4xx 会让前端把「没有匹配的知识」渲染成报错）：%d", after.Code)
	}
	var body qaSearchBody
	if err := json.Unmarshal(after.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.Refusal.Refused || body.Refusal.Reason != mechops.RefusalNoEvidence {
		t.Fatalf("下架后仍作答：refused=%v reason=%q", body.Refusal.Refused, body.Refusal.Reason)
	}
	if body.Answer != nil {
		t.Fatal("下架后 answer 必须是 null")
	}
	if strings.TrimSpace(body.Refusal.Message) == "" {
		t.Fatal("拒答缺 message")
	}
	// 库里根本没有这个关键词了 ⇒ 也没有线索。
	if len(body.Citations) != 0 {
		t.Fatalf("no_evidence 却给了 %d 条引用", len(body.Citations))
	}
}

// ---------------------------------------------------------------------------
// ② index_lagging：刚发布就搜，不该是假拒答
// ---------------------------------------------------------------------------

// TestQAIndexLaggingOverHTTPIsNotAFalseRefusal 验"发布后立刻搜"这条现场路径。
//
// 装了 embedder（向量档可用）但向量库还没有这条（index_state=pending）：
// 响应必须是 retrieval_mode=keyword + degraded=index_lagging，并且**给出答案**
// —— 假拒答是验收现场的第一颗雷。
func TestQAIndexLaggingOverHTTPIsNotAFalseRefusal(t *testing.T) {
	idx := &qaKnowIndex{} // 向量 0 命中
	stack := qaNewKnowStack(t, biz.RoleAdmin, true, idx)
	qaCreateApproved(t, stack) // 发布后 index_state=pending（写路径不碰向量库）

	rec := stack.do(t, "GET", "/v1/mechops/knowledge/search?q=%E6%A0%8F%E6%9D%86%E6%9C%BA", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("search: %d %s", rec.Code, rec.Body.String())
	}
	var body qaSearchBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Degraded != mechops.DegradedIndexLagging {
		t.Fatalf("degraded = %q, want %q", body.Degraded, mechops.DegradedIndexLagging)
	}
	if body.RetrievalMode != mechops.RetrievalModeKeyword {
		t.Fatalf("retrieval_mode = %q, want keyword", body.RetrievalMode)
	}
	if body.Refusal.Refused {
		t.Fatalf("刚发布就搜给了假拒答（reason=%q）—— 这正是 index_lagging 要避免的事",
			body.Refusal.Reason)
	}
	if body.Answer == nil || len(body.Answer.Sections) == 0 {
		t.Fatal("降级后应给出关键词档的答案")
	}
	if body.MinScore != mechops.KnowledgeMinScore {
		t.Fatalf("min_score 回显 %v，want %v（口径变化要对评测可见）", body.MinScore, mechops.KnowledgeMinScore)
	}
	// 检索不该写索引（读路径无副作用）。
	if idx.upserts != 0 || idx.deletes != 0 {
		t.Fatalf("检索路径写索引了：upserts=%d deletes=%d", idx.upserts, idx.deletes)
	}
}

// TestQAKeywordSearchDegradedReasonIsExplicit 验"没配密钥"要在响应里说清楚。
func TestQAKeywordSearchDegradedReasonIsExplicit(t *testing.T) {
	stack := qaNewKnowStack(t, biz.RoleAdmin, true, nil)
	qaCreateApproved(t, stack)

	rec := stack.do(t, "GET", "/v1/mechops/knowledge/search?q=%E6%A0%8F%E6%9D%86%E6%9C%BA", "")
	var body qaSearchBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.RetrievalMode != mechops.RetrievalModeKeyword {
		t.Fatalf("retrieval_mode = %q, want keyword", body.RetrievalMode)
	}
	if body.Degraded != mechops.DegradedEmbedderUnconfigured {
		t.Fatalf("degraded = %q, want %q（没配密钥与依赖挂了必须能区分）",
			body.Degraded, mechops.DegradedEmbedderUnconfigured)
	}
	if !mechops.IsDegradedReason(body.Degraded) {
		t.Fatalf("degraded=%q 不在 4 值闭集里", body.Degraded)
	}
}

// ---------------------------------------------------------------------------
// ③ 权限：V 能读不能写；F 有 list 键但没菜单
// ---------------------------------------------------------------------------

// TestQAViewerCanReadKnowledgeButCannotWrite 验"knowledge:write 只给 A"。
func TestQAViewerCanReadKnowledgeButCannotWrite(t *testing.T) {
	stack := qaNewKnowStack(t, biz.RoleViewer, false, nil)

	// 读：五角色全给 knowledge:list。
	for _, path := range []string{
		"/v1/mechops/knowledge/entries",
		"/v1/mechops/knowledge/entries?status=draft",
	} {
		if rec := stack.do(t, "GET", path, ""); rec.Code != http.StatusOK {
			t.Fatalf("viewer GET %s = %d，want 200（V 有 knowledge:list）—— %s",
				path, rec.Code, rec.Body.String())
		}
	}
	if rec := stack.do(t, "GET", "/v1/mechops/knowledge/entries?status=bogus", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("status 越界 = %d，want 400（**不静默当「不过滤」**）", rec.Code)
	}
	if rec := stack.do(t, "GET", "/v1/mechops/knowledge/search?q=x", ""); rec.Code != http.StatusOK {
		t.Fatalf("viewer 检索 = %d，want 200", rec.Code)
	}

	// 写：只有 A。
	writes := []struct {
		method, path, body string
	}{
		{"POST", "/v1/mechops/knowledge/entries", qaKnowEntryBody},
		{"PATCH", "/v1/mechops/knowledge/entries/KB-202612-0001", `{"title":"x"}`},
		{"DELETE", "/v1/mechops/knowledge/entries/KB-202612-0001", ""},
		{"POST", "/v1/mechops/knowledge/entries/KB-202612-0001/publish", `{"decision":"approve","note":"x"}`},
		{"POST", "/v1/mechops/knowledge/entries/KB-202612-0001/archive", `{"reason":"x"}`},
		{"POST", "/v1/mechops/knowledge/entries/KB-202612-0001/restore", ""},
		{"POST", "/v1/mechops/knowledge/entries/KB-202612-0001/reindex", ""},
	}
	for _, w := range writes {
		rec := stack.do(t, w.method, w.path, w.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("viewer %s %s = %d，want 403（knowledge:write 只给 A）—— %s",
				w.method, w.path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "forbidden") {
			t.Fatalf("403 body 缺 forbidden 码：%s", rec.Body.String())
		}
	}
	// `POST .../hits` 用 list 键：V 能点开引用并累加。
	rec := stack.do(t, "POST", "/v1/mechops/knowledge/entries/KB-202612-9999/hits", "")
	if rec.Code == http.StatusForbidden {
		t.Fatalf("viewer POST /hits 403 —— 它的语义是「我读了这条」，必须用 list 键")
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("对不存在的条目 POST /hits = %d，want 404（编码是业务键）", rec.Code)
	}
}

// TestQAFieldHasListKeyButNoMenuEntry 验"两件事同时成立"。
//
// F 持有 mechops:knowledge:list（现场要能搜知识），但被侧栏白名单裁掉（F 的
// 菜单只留设备卡 / 我的工单 / 巡检执行）。两件事必须同时在 /permissions/me 里
// 成立 —— 只验一边就会得出相反的错误结论。
func TestQAFieldHasListKeyButNoMenuEntry(t *testing.T) {
	domain := biz.New(biz.Options{Log: qaKnowLogger()})
	// off 档 + 单值 Role：F 的判定走 roleAllows（与生产 off 档逐字节相同）。
	sc := biz.Scope{UserID: 4100, UserName: "现场技师", Role: biz.RoleField, RBACMode: "off"}

	view, err := domain.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("permissions me: %v", err)
	}
	// 第一件事：objs 里有 knowledge:list。
	hasList := false
	for _, o := range view.Objs {
		if o == "mechops:knowledge:list" {
			hasList = true
		}
		if o == "mechops:knowledge:write" {
			t.Fatalf("F 的 objs 里出现了 mechops:knowledge:write —— 写键只给 A")
		}
	}
	if !hasList {
		t.Fatalf("F 的 objs 里没有 mechops:knowledge:list（现场要能搜知识）：%v", view.Objs)
	}
	// 第二件事：菜单里没有 /mechops/knowledge。
	for _, item := range view.Menu {
		if item.Path == "/mechops/knowledge" {
			t.Fatalf("F 的菜单里有 knowledge（%+v）—— 侧栏白名单没生效", item)
		}
	}
	// 白名单只该留三件事：这是"F 的菜单只留三件事"这条既有裁定的守卫。
	if len(view.Menu) != 3 {
		keys := make([]string, 0, len(view.Menu))
		for _, item := range view.Menu {
			keys = append(keys, item.Key)
		}
		t.Fatalf("F 的菜单 = %v（%d 条），want 恰好 3 条（h5 / orders / inspection）", keys, len(view.Menu))
	}
	// 反向：V 看得到入口，且能看到读按钮但看不到写按钮。
	vsc := biz.Scope{UserID: 4200, UserName: "只读账号", Role: biz.RoleViewer, RBACMode: "off"}
	vView, err := domain.PermissionsMe(context.Background(), vsc)
	if err != nil {
		t.Fatalf("permissions me (V): %v", err)
	}
	found := false
	for _, item := range vView.Menu {
		if item.Path != "/mechops/knowledge" {
			continue
		}
		found = true
		if item.ObjAct != "mechops:knowledge:list" {
			t.Fatalf("菜单 knowledge 的 obj_act = %q，want mechops:knowledge:list（入口可见==页面打得开）",
				item.ObjAct)
		}
		if !item.CanRead {
			t.Fatal("V 看得到 knowledge 入口但 can_read=false（菜单会说谎）")
		}
		if item.CanWrite {
			t.Fatal("V 的 knowledge can_write=true —— 写按钮只该给 A")
		}
	}
	if !found {
		t.Fatal("V 的菜单里没有 knowledge：V 有 knowledge:list 却看不到入口")
	}
	// A 应同时 can_read 与 can_write。
	asc := biz.Scope{UserID: 4300, UserName: "管理员", Role: biz.RoleAdmin, RBACMode: "off"}
	aView, err := domain.PermissionsMe(context.Background(), asc)
	if err != nil {
		t.Fatalf("permissions me (A): %v", err)
	}
	for _, item := range aView.Menu {
		if item.Path == "/mechops/knowledge" && !item.CanWrite {
			t.Fatal("A 的 knowledge can_write=false（A 是唯一有 knowledge:write 的角色）")
		}
	}
}

// ---------------------------------------------------------------------------
// ④ 自审留痕：审计行带 self_reviewed；?self_reviewed=true 可筛
// ---------------------------------------------------------------------------

// TestQASelfReviewAuditRowCarriesTheFlag 验 R-2 的第三半：审计带该标记。
func TestQASelfReviewAuditRowCarriesTheFlag(t *testing.T) {
	stack := qaNewKnowStack(t, biz.RoleAdmin, true, nil)
	code := qaCreateApproved(t, stack)

	var publishRow *auditmodel.Log
	for i := range stack.auditor.rows {
		row := stack.auditor.rows[i]
		if row.Action == auditmodel.ActionMechopsKnowledgePublish && row.ResourceID == code {
			publishRow = &stack.auditor.rows[i]
			break
		}
	}
	if publishRow == nil {
		actions := make([]string, 0, len(stack.auditor.rows))
		for _, r := range stack.auditor.rows {
			actions = append(actions, r.Action+":"+r.ResourceID)
		}
		t.Fatalf("没有 publish 的审计行（已记录：%v）", actions)
	}
	if !strings.Contains(publishRow.PayloadJSON, `"self_reviewed":true`) {
		t.Fatalf("审计行没带 self_reviewed 标记：%s（裁决 R-2：审计里也要查得到）", publishRow.PayloadJSON)
	}
	if !strings.Contains(publishRow.PayloadJSON, `"note"`) {
		t.Fatalf("审计行没带审核意见：%s", publishRow.PayloadJSON)
	}
	if !strings.Contains(publishRow.PayloadJSON, `"decision":"approve"`) {
		t.Fatalf("审计行没带 decision：%s", publishRow.PayloadJSON)
	}
}

// TestQASelfReviewNoteBypassIsReachableOverHTTP 是 QA 发现的**缺陷二**的边界证据。
//
// 同一份内容（重建一条）走两条路的结果必须一致：
//
//	draft → POST .../publish {approve, note:""}  → 400（已有校验，正确）
//	POST /entries {review:{approve, note:""}}    → 201 / published / self_reviewed=true（**免检**）
//
// R-2 的「自审必须留痕」不该因为入口不同而失效。
func TestQASelfReviewNoteBypassIsReachableOverHTTP(t *testing.T) {
	stack := qaNewKnowStack(t, biz.RoleAdmin, true, nil)

	rec := stack.do(t, "POST", "/v1/mechops/knowledge/entries",
		`{"title":"栏杆机不落杆","symptom":"车过不停","cause":"限位开关失效","actions":["断电复位"],`+
			`"review":{"decision":"approve","note":""}}`)
	var out qaKnowCreated
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code == http.StatusCreated && out.Status == mechops.KnowledgeStatusPublished && out.SelfReviewed {
		t.Fatalf("POST /knowledge/entries 带 review{approve, note:\"\"} → %d，条目已发布且 "+
			"self_reviewed=true：R-2 的自审留痕被整条绕过（%s version=%d）",
			rec.Code, out.EntryCode, out.Version)
	}
	// 对照：带一句像样的意见时，这条路照设计必须走得通。
	ok := stack.do(t, "POST", "/v1/mechops/knowledge/entries",
		`{"title":"费显不亮","symptom":"屏幕全黑","cause":"电源模块失效","actions":["更换电源模块"],`+
			`"review":{"decision":"approve","note":"建单时已核对现场，可以直接发布"}}`)
	if ok.Code != http.StatusCreated {
		t.Fatalf("带合法 note 的建单发布 = %d，want 201 —— %s", ok.Code, ok.Body.String())
	}
	var okOut qaKnowCreated
	if err := json.Unmarshal(ok.Body.Bytes(), &okOut); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if okOut.Status != mechops.KnowledgeStatusPublished || !okOut.SelfReviewed {
		t.Fatalf("带合法 note 的建单发布没生效：status=%s self_reviewed=%v",
			okOut.Status, okOut.SelfReviewed)
	}
}

// TestQASelfReviewedScreeningOverHTTP 验 `?self_reviewed=true` 筛查 + 严格解析。
func TestQASelfReviewedScreeningOverHTTP(t *testing.T) {
	stack := qaNewKnowStack(t, biz.RoleAdmin, true, nil)
	selfCode := qaCreateApproved(t, stack) // created_by == reviewed_by == 7001

	// 再建一条草稿（不带 review ⇒ 不是自审上线）。
	rec := stack.do(t, "POST", "/v1/mechops/knowledge/entries",
		`{"title":"费显不亮","symptom":"屏幕全黑","cause":"电源模块失效","actions":["更换电源模块"]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create draft: %d %s", rec.Code, rec.Body.String())
	}

	rec = stack.do(t, "GET", "/v1/mechops/knowledge/entries?self_reviewed=true", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("self_reviewed=true: %d %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Items []qaKnowCreated `json:"items"`
		Total int64           `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(list.Items) != 1 || list.Items[0].EntryCode != selfCode {
		t.Fatalf("?self_reviewed=true 返回 %d 条（total=%d），want 只有那条自审的 %s",
			len(list.Items), list.Total, selfCode)
	}
	if !list.Items[0].SelfReviewed {
		t.Fatal("筛出来的条目 self_reviewed=false")
	}

	// 严格解析：拼错的值要 400，不能静默当 false（那是审计筛选项）。
	if rec := stack.do(t, "GET", "/v1/mechops/knowledge/entries?self_reviewed=yes", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("?self_reviewed=yes = %d，want 400（静默当 false 会让审计看错清单）", rec.Code)
	}
	// `?since=` 同理严格。
	if rec := stack.do(t, "GET", "/v1/mechops/knowledge/candidates?since=昨天", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("?since=昨天 = %d，want 400（静默忽略会把「只看这周」变成「扫了 30 天」）", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 偏差 ②④ 的 HTTP 侧：tags 落库 + 候选两条路 + 409 的 details
// ---------------------------------------------------------------------------

// TestQATagsRoundTripOverHTTP 验偏差 ② 在边界上成立（POST 与 PATCH 两条）。
func TestQATagsRoundTripOverHTTP(t *testing.T) {
	stack := qaNewKnowStack(t, biz.RoleAdmin, true, nil)

	rec := stack.do(t, "POST", "/v1/mechops/knowledge/entries",
		`{"title":"栏杆机不落杆","symptom":"车过不过杆","cause":"限位开关失效",`+
			`"actions":["断电复位"],"tags":["栏杆机","电气","栏杆机","  "]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created qaKnowCreated
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(created.Tags) != 2 || created.Tags[0] != "栏杆机" || created.Tags[1] != "电气" {
		t.Fatalf("建单后 tags = %v，want 去空去重保序的 [栏杆机 电气]", created.Tags)
	}

	// PATCH tags 之后从详情读回。
	patch := stack.do(t, "PATCH", "/v1/mechops/knowledge/entries/"+created.EntryCode,
		`{"tags":["机械","限位开关"]}`)
	if patch.Code != http.StatusOK {
		t.Fatalf("patch tags: %d %s", patch.Code, patch.Body.String())
	}
	detail := stack.do(t, "GET", "/v1/mechops/knowledge/entries/"+created.EntryCode, "")
	var got qaKnowCreated
	if err := json.Unmarshal(detail.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if len(got.Tags) != 2 || got.Tags[0] != "机械" || got.Tags[1] != "限位开关" {
		t.Fatalf("详情读回的 tags = %v，PATCH 没落库（接受了却丢掉＝静默数据丢失）", got.Tags)
	}
}

// TestQAPublishedEditResetsToDraftOverHTTP 验响应里的 requires_review / review_reset。
func TestQAPublishedEditResetsToDraftOverHTTP(t *testing.T) {
	stack := qaNewKnowStack(t, biz.RoleAdmin, true, nil)
	code := qaCreateApproved(t, stack)

	rec := stack.do(t, "PATCH", "/v1/mechops/knowledge/entries/"+code,
		`{"symptom":"车过不过杆，杆体停在水平位"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Status         string  `json:"status"`
		ReviewedBy     *uint64 `json:"reviewed_by"`
		Version        int     `json:"version"`
		SelfReviewed   bool    `json:"self_reviewed"`
		RequiresReview bool    `json:"requires_review"`
		ReviewReset    bool    `json:"review_reset"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Status != mechops.KnowledgeStatusDraft {
		t.Fatalf("status = %q, want draft", body.Status)
	}
	if body.ReviewedBy != nil || body.SelfReviewed {
		t.Fatalf("审核证据没清：reviewed_by=%v self_reviewed=%v", body.ReviewedBy, body.SelfReviewed)
	}
	if !body.RequiresReview || !body.ReviewReset {
		t.Fatalf("requires_review=%v review_reset=%v，want 都 true（否则前端把状态迁移渲染成失败）",
			body.RequiresReview, body.ReviewReset)
	}
	if body.Version != 1 {
		t.Fatalf("version=%d，改正文不该动发布次数", body.Version)
	}
}

// TestQACandidateSelfReviewIsJudgedBySubmittedByOverHTTP 是 Round 2 的边界验证（③）。
//
// 边界上的问题是"created_by 是谁"：`review_json.submitted_by` 覆盖之后才定。
// 两个方向都必须在 HTTP 上成立，只验一个方向会漏掉"把判据放在 created_by 还是
// 调用者身上"这个错。
//
//	方向一 submitted_by=11（别人）, 审核人=7001 ⇒ self_reviewed=false，空 note 放行
//	方向二 submitted_by=7001（自己）, 审核人=7001 ⇒ 空 note 400；带 note ⇒ self_reviewed=true
func TestQACandidateSelfReviewIsJudgedBySubmittedByOverHTTP(t *testing.T) {
	stack := qaNewKnowStack(t, biz.RoleAdmin, true, nil)
	reviewed := time.Now().Add(-2 * time.Hour).Truncate(time.Second)

	seedOrder := func(id uint64, no string, submittedBy int) {
		order := &mechops.WorkOrder{
			ID: id, OrderNo: no, Dom: "dom:G3", Title: "栏杆机不落杆",
			Status: mechops.OrderResolved, LevelCode: mechops.LevelP2,
			ReviewedAt:      &reviewed,
			ReviewJSON:      fmt.Sprintf(`{"knowledge_candidates":[{"title":"栏杆机不落杆处置","body":"车过不过杆","tags":["栏杆机"],"submitted_by":%d}]}`, submittedBy),
			ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}",
		}
		if err := stack.db.Create(order).Error; err != nil {
			t.Fatalf("seed order %d: %v", id, err)
		}
	}

	// 方向一：别人提的稿，A 采纳 + 空 note。
	seedOrder(9101, "WO-202612-9101", 11)
	rec := stack.do(t, "POST", "/v1/mechops/knowledge/entries",
		`{"cause":"限位开关失效","actions":["断电复位"],`+
			`"source":{"order_id":9101,"candidate_index":0},`+
			`"review":{"decision":"approve","note":""}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("别人提、A 批 + 空 note = %d，want 201（这一条不该要求 note）—— %s",
			rec.Code, rec.Body.String())
	}
	var other qaKnowCreated
	if err := json.Unmarshal(rec.Body.Bytes(), &other); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if other.SelfReviewed {
		t.Fatalf("submitted_by=11、审核人=7001，却落 self_reviewed=true（别人提的稿被记成自审）")
	}
	if other.Status != mechops.KnowledgeStatusPublished {
		t.Fatalf("status = %q, want published", other.Status)
	}

	// 方向二：自己提的稿，A 采纳 + 空 note ⇒ 400。
	seedOrder(9102, "WO-202612-9102", 7001)
	rec2 := stack.do(t, "POST", "/v1/mechops/knowledge/entries",
		`{"cause":"限位开关失效","actions":["断电复位"],`+
			`"source":{"order_id":9102,"candidate_index":0},`+
			`"review":{"decision":"approve","note":""}}`)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("自己提、自己批 + 空 note = %d，want 400（自审留痕被绕过）—— %s",
			rec2.Code, rec2.Body.String())
	}

	// 方向二 + 合法 note ⇒ 201 / published / self_reviewed=true。
	seedOrder(9103, "WO-202612-9103", 7001)
	rec3 := stack.do(t, "POST", "/v1/mechops/knowledge/entries",
		`{"cause":"限位开关失效","actions":["断电复位"],`+
			`"source":{"order_id":9103,"candidate_index":0},`+
			`"review":{"decision":"approve","note":"自己提的稿，现场复核后同意发布"}}`)
	if rec3.Code != http.StatusCreated {
		t.Fatalf("自己提、自己批 + 合法 note = %d，want 201 —— %s", rec3.Code, rec3.Body.String())
	}
	var own qaKnowCreated
	if err := json.Unmarshal(rec3.Body.Bytes(), &own); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !own.SelfReviewed {
		t.Fatal("自己提、自己批，self_reviewed=false —— 留痕标记错了方向")
	}
}

// TestQACreateFromCandidateOverHTTP 验偏差 ④：带与不带 source.candidate_index 两条路。
func TestQACreateFromCandidateOverHTTP(t *testing.T) {
	stack := qaNewKnowStack(t, biz.RoleAdmin, true, nil)

	reviewed := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	order := &mechops.WorkOrder{
		ID: 8801, OrderNo: "WO-202612-8801", Dom: "dom:G3", Title: "栏杆机不落杆",
		Status: mechops.OrderResolved, LevelCode: mechops.LevelP2,
		ReviewedAt: &reviewed,
		ReviewJSON: `{"knowledge_candidates":[` +
			`{"title":"栏杆机不落杆处置","body":"车过不过杆","tags":["栏杆机"],"submitted_by":9001},` +
			`{"title":"栏杆机异响处置","body":"杆体摩擦","tags":["机械"],"submitted_by":9001}]}`,
		ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}",
	}
	if err := stack.db.Create(order).Error; err != nil {
		t.Fatalf("seed order: %v", err)
	}

	// 路径 A：带 source.candidate_index。
	recA := stack.do(t, "POST", "/v1/mechops/knowledge/entries",
		`{"cause":"限位开关失效","actions":["断电复位"],"source":{"order_id":8801,"candidate_index":0}}`)
	if recA.Code != http.StatusCreated {
		t.Fatalf("带 candidate_index 建单 = %d，want 201 —— %s", recA.Code, recA.Body.String())
	}
	var a qaKnowCreated
	if err := json.Unmarshal(recA.Body.Bytes(), &a); err != nil {
		t.Fatalf("decode A: %v", err)
	}
	if a.Title != "栏杆机不落杆处置" {
		t.Fatalf("采纳候选的 title = %q，应取候选标题", a.Title)
	}

	// 路径 B：不带 candidate_index（从复盘摘录）。
	recB := stack.do(t, "POST", "/v1/mechops/knowledge/entries",
		`{"title":"手工摘录一条","symptom":"s","cause":"c","actions":["a"],"source":{"order_id":8801}}`)
	// 同一工单第二条 ⇒ 409 knowledge_order_taken（uk_kb_source），details 给既有 entry_code。
	if recB.Code != http.StatusConflict {
		t.Fatalf("同一工单第二条 = %d，want 409 —— %s", recB.Code, recB.Body.String())
	}
	var errBody struct {
		Code    string `json:"code"`
		Details struct {
			EntryCode string `json:"entry_code"`
		} `json:"details"`
	}
	if err := json.Unmarshal(recB.Body.Bytes(), &errBody); err != nil {
		t.Fatalf("decode err: %v", err)
	}
	if errBody.Code != "mechops.knowledge_order_taken" {
		t.Fatalf("code = %q，want mechops.knowledge_order_taken（mapError 顺序写错就会退化成 mechops.conflict）",
			errBody.Code)
	}
	if errBody.Details.EntryCode != a.EntryCode {
		t.Fatalf("details.entry_code = %q，want 既有那条 %q（不给我就没法去改那一条）",
			errBody.Details.EntryCode, a.EntryCode)
	}

	// 另一张单验"不带 candidate_index"能独立走通（手工摘录）。
	order2 := &mechops.WorkOrder{
		ID: 8802, OrderNo: "WO-202612-8802", Dom: "dom:G3", Title: "费显不亮",
		Status: mechops.OrderResolved, LevelCode: mechops.LevelP2, ReviewedAt: &reviewed,
		ReviewJSON: `{}`, ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}",
	}
	if err := stack.db.Create(order2).Error; err != nil {
		t.Fatalf("seed order2: %v", err)
	}
	recC := stack.do(t, "POST", "/v1/mechops/knowledge/entries",
		`{"title":"费显不亮处置","symptom":"屏幕全黑","cause":"电源模块失效","actions":["更换电源模块"],"source":{"order_id":8802}}`)
	if recC.Code != http.StatusCreated {
		t.Fatalf("不带 candidate_index 的 source 建单 = %d，want 201 —— %s", recC.Code, recC.Body.String())
	}

	// 路径 D：title 与候选不一致 ⇒ 409 knowledge_candidate_stale。
	recD := stack.do(t, "POST", "/v1/mechops/knowledge/entries",
		`{"title":"有人手改过的标题","cause":"c","actions":["a"],"source":{"order_id":8801,"candidate_index":0}}`)
	if recD.Code != http.StatusConflict {
		t.Fatalf("title 与候选不一致 = %d，want 409 —— %s", recD.Code, recD.Body.String())
	}
	if !strings.Contains(recD.Body.String(), "mechops.knowledge_candidate_stale") {
		t.Fatalf("code 不是 knowledge_candidate_stale：%s", recD.Body.String())
	}
	if !strings.Contains(recD.Body.String(), "candidates") {
		t.Fatalf("candidate_stale 的 details 没带当前候选列表：%s", recD.Body.String())
	}

	// 路径 E：未复盘的工单 ⇒ 409 knowledge_source_not_reviewed。
	unreviewed := &mechops.WorkOrder{
		ID: 8803, OrderNo: "WO-202612-8803", Dom: "dom:G3", Title: "还没复盘",
		Status: mechops.OrderProcessing, LevelCode: mechops.LevelP2,
		ReviewJSON: "{}", ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}",
	}
	if err := stack.db.Create(unreviewed).Error; err != nil {
		t.Fatalf("seed order3: %v", err)
	}
	recE := stack.do(t, "POST", "/v1/mechops/knowledge/entries",
		`{"title":"x","symptom":"y","cause":"z","actions":["w"],"source":{"order_id":8803}}`)
	if recE.Code != http.StatusConflict {
		t.Fatalf("未复盘的来源 = %d，want 409 —— %s", recE.Code, recE.Body.String())
	}
	if !strings.Contains(recE.Body.String(), "mechops.knowledge_source_not_reviewed") {
		t.Fatalf("code 不是 knowledge_source_not_reviewed：%s", recE.Body.String())
	}
}

// TestQAStateMachine409CodesOverHTTP 验六个 409 的 code 与状态码（mapError 顺序）。
func TestQAStateMachine409CodesOverHTTP(t *testing.T) {
	stack := qaNewKnowStack(t, biz.RoleAdmin, true, nil)
	code := qaCreateApproved(t, stack)

	// 已发布的再发布 ⇒ 409 knowledge_not_draft，details 给 archive 动作。
	rec := stack.do(t, "POST", "/v1/mechops/knowledge/entries/"+code+"/publish",
		`{"decision":"approve","note":"重复发布一次试试"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("重复发布 = %d，want 409 —— %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "mechops.knowledge_not_draft") {
		t.Fatalf("code 不对：%s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "archive") {
		t.Fatalf("details 没给 archive 这个下一步动作：%s", rec.Body.String())
	}

	// 直接删已发布 ⇒ 409 knowledge_published + details 给 archive 动作。
	rec = stack.do(t, "DELETE", "/v1/mechops/knowledge/entries/"+code, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("删已发布 = %d，want 409 —— %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "mechops.knowledge_published") {
		t.Fatalf("code 不对：%s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "/archive") {
		t.Fatalf("details 没给 archive 路径：%s", rec.Body.String())
	}

	// 归档缺理由 ⇒ 400（不是 409）。
	rec = stack.do(t, "POST", "/v1/mechops/knowledge/entries/"+code+"/archive", `{"reason":""}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("归档空理由 = %d，want 400 —— %s", rec.Code, rec.Body.String())
	}

	// 归档之后归档 ⇒ 409 knowledge_not_published。
	if rec = stack.do(t, "POST", "/v1/mechops/knowledge/entries/"+code+"/archive",
		`{"reason":"第二次归档一次看看"}`); rec.Code != http.StatusOK {
		t.Fatalf("首次归档 = %d，want 200 —— %s", rec.Code, rec.Body.String())
	}
	rec = stack.do(t, "POST", "/v1/mechops/knowledge/entries/"+code+"/archive",
		`{"reason":"第二次归档一次看看"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("重复归档 = %d，want 409 —— %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "mechops.knowledge_not_published") {
		t.Fatalf("code 不对：%s", rec.Body.String())
	}

	// 未知编码 ⇒ 404（不是 400：编码是业务键）。
	rec = stack.do(t, "GET", "/v1/mechops/knowledge/entries/KB-999999-0001", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("未知编码 = %d，want 404 —— %s", rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// ⑥ 门禁计数：欠账 2 / RouteKeys 43 / 表 41 / 菜单 15
//
// （"表 37 / 菜单 20"是 T-44/T-45 那轮的旧数字；2026 按 PRD-001 附录 C 对齐后
// 实测 41 张表、15 条菜单（14 个页面 + h5），两者都由本函数下方的
// mechopsTableCount / 菜单长度断言钉住。）
// ---------------------------------------------------------------------------

// TestQAGateNumbersAfterT44T45 把这四个数字**一起**钉住。
//
// 单独钉一个数字是没用的：RouteKeys=43 与"欠账 2"是同一个等式的两端，而表数
// 与菜单数是另外两条独立的地基。一起断言才能在"加了路由却忘了划账"或"加了表
// 却忘了改 mechopsTableCount"时立刻红。
func TestQAGateNumbersAfterT44T45(t *testing.T) {
	// 路由表：注册期把守卫键记进 RouteKeys()。
	h := New(nil)
	r := chi.NewRouter()
	h.Register(r)
	h.RegisterH5(r)
	keys := RouteKeys()
	mechopsperm.SetRouteKeys(keys)

	// T-49/T-50 又把 performance:list 销掉：欠账 2 → 1、RouteKeys 43 → 44。
	// PRD-001 §2.3.2 删掉 POST /orders/{id}/actions，orders:action 进欠账表：
	// 欠账 1 → 2、RouteKeys 44 → 43（6 条新 H5 路由零新键）。
	if len(mechopsperm.PendingEndpoints) != 2 {
		t.Fatalf("PendingEndpoints = %d 条，want 2（symptoms:write + orders:action）",
			len(mechopsperm.PendingEndpoints))
	}
	if mechopsperm.PendingEndpointsMax != 2 {
		t.Fatalf("PendingEndpointsMax = %d, want 2", mechopsperm.PendingEndpointsMax)
	}
	for _, want := range []string{"mechops:symptoms:write", "mechops:orders:action"} {
		if _, ok := mechopsperm.PendingEndpoints[want]; !ok {
			t.Errorf("欠账表里少了 %q", want)
		}
	}
	if _, ok := mechopsperm.PendingEndpoints["mechops:knowledge:list"]; ok {
		t.Error("knowledge:list 还在欠账表里 —— 12 条路由已经落地了（TestPendingEndpointsAreHonest 会红）")
	}
	if got := len(mechopsperm.RouteKeySet()); got != 43 {
		t.Fatalf("RouteKeys 覆盖 %d 个键，want 43（45 − 2 欠账）", got)
	}
	if got := mechopsperm.KeyCount; got != 45 {
		t.Fatalf("键面 = %d，want 45（D-1 锁定）", got)
	}
	// knowledge 的两个键都必须在 RouteKeys 里（挂上路由才算结算）。
	for _, k := range []string{"mechops:knowledge:list", "mechops:knowledge:write"} {
		if _, ok := mechopsperm.RouteKeySet()[k]; !ok {
			t.Errorf("%q 没有任何路由在用", k)
		}
	}

	// 表 41 张 + 新表在清单里。
	if n := store.TableCount(); n != 45 {
		t.Fatalf("mechopsTableCount = %d, want 45（… FR-703 月度关账第 42 张、FR-905 归档第 43 张、FR-109 第 44/45 张）", n)
	}

	// 菜单 15 条（附录 C 的 14 个页面 + h5），且每条 ObjAct 都被某个路由用着。
	domain := biz.New(biz.Options{Log: qaKnowLogger()})
	view, err := domain.PermissionsMe(context.Background(),
		biz.Scope{UserID: 1, IsSuperuser: true})
	if err != nil {
		t.Fatalf("permissions me: %v", err)
	}
	if len(view.Menu) != 15 {
		t.Fatalf("菜单 = %d 条，want 15（PRD-001 附录 C 的 14 个页面 + 不在侧栏的 h5）", len(view.Menu))
	}
	routeKeys := mechopsperm.RouteKeySet()
	hasKnowledge := false
	for _, item := range view.Menu {
		if item.Path == "/mechops/knowledge" {
			hasKnowledge = true
		}
		if _, ok := routeKeys[item.ObjAct]; !ok {
			t.Errorf("菜单 %q 的 obj_act %q 没有任何路由在用（入口可见但页面打不开）",
				item.Key, item.ObjAct)
		}
	}
	if !hasKnowledge {
		t.Fatal("菜单里没有 /mechops/knowledge（T-45 的引用要有一个能点的界面）")
	}
}
