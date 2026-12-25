package main

// ---------------------------------------------------------------------------
// T-45 知识索引的向量适配器（唯一允许 import qdrantx / embedding 的 mechops
// 相关文件）
//
// 三条硬约束，每条都有一个具体的后果：
//
//  1. **独立集合 `ongrid_mechops_kb`**，不复用平台的 `ongrid_knowledge`。
//     集合名取自《产品设计与实施规划-v1.0.md:434》，是已冻结的架构决策。
//     复用平台的业务用例（`biz/knowledge.Usecase`）有三处结构性障碍：单集合
//     常量、SearchOptions 无域隔离、SearchHit 丢失段落定位；更尴尬的是
//     `ListPaths` 会无过滤地 scroll 整个集合 —— mechops 条目会出现在「组织
//     知识库」的文件夹树里（产品 A 的页面里出现产品 B 的数据）。
//  2. **复用同一个 embedder 实例**，绝不在这里 `embedding.New`：`local`
//     provider 每实例加载一份 ONNX 模型（local.go 注释："并发 Embed 用 mutex
//     串行"），两个实例 = 双份内存 + 双份加载时间。
//  3. **只搬 qdrant，不做切段**。切段规则（四段锚点）属于 biz，适配器只负责
//     "把给我的文本写进集合"与"按向量查 top-K"。
// ---------------------------------------------------------------------------

import (
	"context"
	"crypto/md5"
	"encoding/binary"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/pkg/embedding"
	"github.com/ongridio/ongrid/internal/pkg/qdrantx"
)

// knowledgeCollection 是 mechops 知识的独立向量集合。
//
// 与平台的 ongrid_knowledge 分开，两个集合的**维度必须一致**（都读
// ONGRID_EMBEDDING_DIM）：换 embedding 模型意味着两个集合都要重建。
// 维度不一致时 Qdrant 会拒绝写入并让该条目留下 index_state=failed —— 可见、
// 非静默，index_error 里就是 Qdrant 的原文。
const knowledgeCollection = "ongrid_mechops_kb"

// knowledgeIndexAdapter 实现 bizmechops.KnowledgeIndex。
type knowledgeIndexAdapter struct {
	embedder embedding.Embedder
	qdrant   *qdrantx.Client
	log      *slog.Logger

	// ensureOnce 让"建集合 + 建载荷索引"在每个进程里只发生一次。
	//
	// 它不能省：Search/Upsert 是最热的两个路径，每拍都发两次 ensure 请求是纯
	// 浪费；而只在装配期调一次又不够 —— Qdrant 可能在 manager 起来之后才
	// 重启（集合被清掉），那时第一次 Upsert 应该自愈，而不是要求运维重启。
	ensureOnce sync.Once
	ensureErr  error
}

// 编译期保证适配器满足端口（cmd 层没有别的断言点，漏一个方法只会在打二进制
// 时才暴露，而本机无法编译 cmd/ongrid —— 没有 cgo）。
var _ biz.KnowledgeIndex = (*knowledgeIndexAdapter)(nil)

// newKnowledgeIndexAdapter 构造适配器。embedder 为 nil 时返回 nil —— 调用方
// （main.go）据此**不挂载**端口，而 nil 端口在 biz 侧就是
// `degraded=embedder_unconfigured`，复用既有语义、不新增标志位。
func newKnowledgeIndexAdapter(emb embedding.Embedder, client *qdrantx.Client, log *slog.Logger) *knowledgeIndexAdapter {
	if emb == nil || client == nil {
		return nil
	}
	if log == nil {
		log = slog.Default()
	}
	return &knowledgeIndexAdapter{
		embedder: emb,
		qdrant:   client,
		log:      log.With(slog.String("comp", "mechops-knowledge-index")),
	}
}

// Ensure 建集合与两条载荷索引（幂等）。
//
// 两条载荷索引是**检索过滤**的前提：`entry_code` 用于"删掉某条知识的全部
// point"（先删后写），`anchor` 用于排障时按段落定位。没有它们，Qdrant 会对
// 未建索引的字段做全扫过滤（大数据量下明显变慢），而错误信息不会提到索引。
func (a *knowledgeIndexAdapter) Ensure(ctx context.Context) error {
	a.ensureOnce.Do(func() {
		if err := a.qdrant.EnsureCollection(ctx, knowledgeCollection, a.embedder.Dim()); err != nil {
			a.ensureErr = err
			return
		}
		for _, field := range []string{"entry_code", "anchor"} {
			if err := a.qdrant.EnsurePayloadIndex(ctx, knowledgeCollection, field, "keyword"); err != nil {
				a.ensureErr = err
				return
			}
		}
	})
	return a.ensureErr
}

// Embed 复用平台同一个 embedder 实例（见文件头第 2 条）。
func (a *knowledgeIndexAdapter) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return a.embedder.Embed(ctx, texts)
}

// Upsert 写 point。
//
// point id 由 (entry_code, anchor, version) 派生 —— **版本进 id**，所以改正文
// 之后新段落用新 id，而"先删后写"（在 biz 侧）保证旧 id 被清掉。两者缺一
// 不可：只靠 id 不带版本会覆盖同一段（看不出内容变过），只靠删不靠 id 会让
// 并发的两次索引互相踩。
func (a *knowledgeIndexAdapter) Upsert(ctx context.Context, docs []biz.KnowledgeIndexDoc) error {
	if len(docs) == 0 {
		return nil
	}
	if err := a.Ensure(ctx); err != nil {
		return err
	}
	points := make([]qdrantx.Point, 0, len(docs))
	for _, d := range docs {
		if len(d.Vector) == 0 {
			return fmt.Errorf("knowledge index: empty vector for %s#%s", d.EntryCode, d.Anchor)
		}
		points = append(points, qdrantx.Point{
			ID:     knowledgePointID(d.EntryCode, d.Anchor, d.Version),
			Vector: d.Vector,
			Payload: map[string]any{
				"entry_code":    d.EntryCode,
				"anchor":        d.Anchor,
				"version":       d.Version,
				"title":         d.Title,
				"fault_code":    d.FaultCode,
				"fault_family":  d.FaultFamily,
				"resource_type": d.ResourceType,
				// text 只是排障用的副本（真值在库里，引用取库里那份）：
				// 索引落后一版时，payload 里的 text 会与引用不一致，而这正是
				// 我们要能在 Qdrant 侧一眼看出来的东西。
				"text": d.Text,
			},
		})
	}
	return a.qdrant.Upsert(ctx, knowledgeCollection, points)
}

// DeleteByEntry 删掉某条知识的全部 point（含历史版本）。
func (a *knowledgeIndexAdapter) DeleteByEntry(ctx context.Context, entryCode string) error {
	if strings.TrimSpace(entryCode) == "" {
		return fmt.Errorf("knowledge index: entry_code is required")
	}
	if err := a.Ensure(ctx); err != nil {
		return err
	}
	return a.qdrant.DeleteByFilter(ctx, knowledgeCollection, map[string]any{"entry_code": entryCode})
}

// Search 是 top-K 向量检索，带故障码/设备类型的载荷过滤。
//
// 设备类型的过滤是 `match.any [指定的类型, ""]`：空串表示"适用所有设备类型"，
// 把它排除掉会让"摄像机离线"查不到任何通用经验 —— 而那恰恰是最该被复用的
// 知识。这与 store 的关键词检索谓词 `(resource_type = ” OR resource_type = ?)`
// 是同一口径，两侧必须一致，否则降级前后结果集不同。
func (a *knowledgeIndexAdapter) Search(ctx context.Context, vector []float32, q biz.KnowledgeIndexQuery) ([]biz.KnowledgeIndexHit, error) {
	if len(vector) == 0 {
		return nil, fmt.Errorf("knowledge index: empty query vector")
	}
	if err := a.Ensure(ctx); err != nil {
		return nil, err
	}
	must := map[string]any{}
	if q.FaultCode != "" {
		must["fault_code"] = q.FaultCode
	}
	if q.ResourceType != "" {
		must["resource_type"] = []string{q.ResourceType, ""}
	}
	hits, err := a.qdrant.Search(ctx, knowledgeCollection, vector, qdrantx.SearchOpts{
		Limit:     q.Limit,
		MustMatch: must,
	})
	if err != nil {
		return nil, err
	}
	out := make([]biz.KnowledgeIndexHit, 0, len(hits))
	for _, h := range hits {
		code := payloadString(h.Payload, "entry_code")
		if code == "" {
			// 没有 entry_code 的 point 无法回查 DB（而回查是不变量 I3 的唯一
			// 实现），留着它只会让检索结果里出现无法验证的条目。
			continue
		}
		out = append(out, biz.KnowledgeIndexHit{
			EntryCode: code,
			Anchor:    payloadString(h.Payload, "anchor"),
			Version:   payloadInt(h.Payload, "version"),
			Score:     h.Score,
		})
	}
	return out, nil
}

// knowledgePointID 把 (entry_code, anchor, version) 映射成 qdrant point id。
//
// 与平台 `docID` 同法（md5 前 8 字节 → BigEndian uint64）：同一个键永远得到
// 同一个 id（幂等 upsert），而不同版本得到不同 id（版本变更不覆盖旧段）。
func knowledgePointID(entryCode, anchor string, version int) uint64 {
	sum := md5.Sum([]byte(fmt.Sprintf("%s|%s|%d", entryCode, anchor, version)))
	return binary.BigEndian.Uint64(sum[:8])
}

// payloadString 安全地读一个字符串载荷（缺失/类型不符 → 空串）。
func payloadString(payload map[string]any, key string) string {
	if payload == nil {
		return ""
	}
	if v, ok := payload[key].(string); ok {
		return v
	}
	return ""
}

// payloadInt 安全地读一个整数载荷（Qdrant 的 JSON 数字解出来是 float64）。
func payloadInt(payload map[string]any, key string) int {
	if payload == nil {
		return 0
	}
	switch v := payload[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		return 0
	}
}
