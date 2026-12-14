package mechops

// ---------------------------------------------------------------------------
// T-45 检索端点的 HTTP 层验收（FR-602）
//
// 三件验收原文里点名的事，只能在这一层证明：
//
//	① `retrieval_mode` **显式出现**且值是闭集里的一个（前端靠它显示
//	   "关键词检索（向量库不可用）"角标）；
//	② 拒答是 **200** 且 `answer = null` —— 用 4xx 会让"没有匹配的知识"被渲染
//	   成报错，而验收要的正是"没有证据时明确说不知道"；
//	③ `min_score` 回显 —— 阈值口径变化对评测可见，不用去 diff 代码。
//
// 这里刻意用**没有向量端口**的服务（= 没配 embedding 密钥的部署形态）：
// 它是 `degraded=embedder_unconfigured` 的唯一入口，也是最容易在现场出现的
// 一档。
// ---------------------------------------------------------------------------

import (
	"encoding/json"
	"net/http"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// seedSearchableEntry 造一条可被关键词命中的已发布条目。
func seedSearchableEntry(s *knowledgeServer) *mechops.KnowledgeEntry {
	return s.repo.put(&mechops.KnowledgeEntry{
		EntryCode:      "KB-202612-0007",
		Title:          "收费车道栏杆机不落杆",
		Symptom:        "车辆通过后栏杆不落下，车过不停",
		Cause:          "栏杆机限位开关失效",
		ActionsJSON:    mechops.MarshalStringList([]string{"断电复位栏杆机", "更换限位开关"}),
		ConditionsJSON: mechops.MarshalStringList([]string{"适用于直流栏杆机"}),
		TagsJSON:       mechops.MarshalStringList([]string{"栏杆机"}),
		Status:         mechops.KnowledgeStatusPublished,
		IndexState:     mechops.KnowledgeIndexIndexed,
		Version:        3,
	})
}

// TestKnowledgeSearchDegradesExplicitly 钉住 `retrieval_mode=keyword` 显式出现。
func TestKnowledgeSearchDegradesExplicitly(t *testing.T) {
	s := newKnowledgeServer(t, biz.RoleViewer) // V 也持 knowledge:list
	seedSearchableEntry(s)

	rec := s.do(t, "GET", "/v1/mechops/knowledge/search?q=%E6%A0%8F%E6%9D%86%E6%9C%BA%20%E4%B8%8D%E8%90%BD%E6%9D%86", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var out struct {
		RetrievalMode string   `json:"retrieval_mode"`
		Degraded      string   `json:"degraded"`
		MinScore      *float64 `json:"min_score"`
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
			Snippet   string `json:"snippet"`
			URL       string `json:"url"`
			Weak      bool   `json:"weak"`
		} `json:"citations"`
		TookMS int `json:"took_ms"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if out.RetrievalMode != mechops.RetrievalModeKeyword {
		t.Fatalf("retrieval_mode = %q, want %q（前端靠它显示降级角标）",
			out.RetrievalMode, mechops.RetrievalModeKeyword)
	}
	if !mechops.IsRetrievalMode(out.RetrievalMode) {
		t.Fatalf("retrieval_mode = %q 不在二值闭集里", out.RetrievalMode)
	}
	if out.Degraded != mechops.DegradedEmbedderUnconfigured {
		t.Fatalf("degraded = %q, want %q", out.Degraded, mechops.DegradedEmbedderUnconfigured)
	}
	if out.MinScore == nil || *out.MinScore != mechops.KnowledgeMinScore {
		t.Fatalf("min_score = %v, want %v（口径必须回显）", out.MinScore, mechops.KnowledgeMinScore)
	}
	if out.Refusal.Refused {
		t.Fatalf("关键词命中却拒答：%+v", out.Refusal)
	}
	if out.Answer == nil || len(out.Answer.Sections) == 0 {
		t.Fatalf("不拒答却没有答案段落：%+v", out.Answer)
	}
	if out.Answer.Mode != mechops.AnswerModeExtractive {
		t.Fatalf("answer.mode = %q, want %q（本期唯一形态，不接 LLM）",
			out.Answer.Mode, mechops.AnswerModeExtractive)
	}
	// 引用可点击 + 与答案段落一一对应。
	if len(out.Citations) != len(out.Answer.Sections) {
		t.Fatalf("citations = %d, sections = %d（必须一一对应）",
			len(out.Citations), len(out.Answer.Sections))
	}
	for i, c := range out.Citations {
		sec := out.Answer.Sections[i]
		if c.EntryCode != sec.EntryCode || c.Anchor != sec.Anchor {
			t.Fatalf("第 %d 条引用与段落不对应", i)
		}
		if c.URL == "" || c.Snippet == "" || c.Title == "" || c.Version == 0 {
			t.Fatalf("第 %d 条引用缺字段（不可点击）：%+v", i, c)
		}
		if c.Weak {
			t.Fatalf("第 %d 条引用无端标了 weak（weak 只用于 below_threshold）", i)
		}
	}
}

// TestKnowledgeSearchRefusalIs200WithNullAnswer 钉住"拒答是 200、answer 为 null"。
func TestKnowledgeSearchRefusalIs200WithNullAnswer(t *testing.T) {
	s := newKnowledgeServer(t, biz.RoleViewer)
	seedSearchableEntry(s)

	// 一个词都不命中任何条目 → no_evidence。
	rec := s.do(t, "GET", "/v1/mechops/knowledge/search?q=%E6%A0%B8%E7%94%B5%E7%AB%99%E6%B3%84%E6%BC%8F", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("拒答的 status = %d, want 200（拒答是正常结果，不是错误）", rec.Code)
	}
	var out struct {
		RetrievalMode string `json:"retrieval_mode"`
		Refusal       struct {
			Refused bool   `json:"refused"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"refusal"`
		Answer    *json.RawMessage  `json:"answer"`
		Citations []json.RawMessage `json:"citations"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if !out.Refusal.Refused || out.Refusal.Reason != mechops.RefusalNoEvidence {
		t.Fatalf("refusal = %+v, want no_evidence", out.Refusal)
	}
	if out.Refusal.Message == "" {
		t.Fatal("拒答没有 message：必须给下一步（去工单复盘里提候选）")
	}
	if out.Answer != nil {
		t.Fatalf("拒答时 answer = %s, want null（非 null 在前端就是「有答案」）", *out.Answer)
	}
	if len(out.Citations) != 0 {
		t.Fatalf("no_evidence 时 citations = %d 条, want 0", len(out.Citations))
	}
	if out.RetrievalMode != mechops.RetrievalModeKeyword {
		t.Fatalf("retrieval_mode = %q（拒答也要标档位）", out.RetrievalMode)
	}
}

// TestKnowledgeSearchEmptyQueryDegradesGracefully 钉住空查询不 500。
//
// 一个空 `q` 在关键词档没有词可匹配（返回 0 命中 → 拒答），在向量档则会在
// embed 之前被拦成 400。两条都不该是 500：用户点了一下搜索框就回车是最常见的
// 误操作。
func TestKnowledgeSearchEmptyQueryDegradesGracefully(t *testing.T) {
	s := newKnowledgeServer(t, biz.RoleViewer)
	seedSearchableEntry(s)
	rec := s.do(t, "GET", "/v1/mechops/knowledge/search?q=", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（空查询按「没有证据」处理，body=%s）",
			rec.Code, rec.Body.String())
	}
}

// TestKnowledgeHitsEndpointIncrements 钉住 `POST .../hits`（§6.5：读路径不写库）。
func TestKnowledgeHitsEndpointIncrements(t *testing.T) {
	s := newKnowledgeServer(t, biz.RoleViewer)
	seedSearchableEntry(s)
	for i := 1; i <= 2; i++ {
		rec := s.do(t, "POST", "/v1/mechops/knowledge/entries/KB-202612-0007/hits", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次 hits status = %d（body=%s）", i, rec.Code, rec.Body.String())
		}
		var body struct {
			HitCount int `json:"hit_count"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body.HitCount != i {
			t.Fatalf("第 %d 次后 hit_count = %d, want %d", i, body.HitCount, i)
		}
	}
}
