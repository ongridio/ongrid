package mechops

// ---------------------------------------------------------------------------
// T-45 索引 worker（FR-602 的数据侧）
//
// **谁写索引：mechops 自己的 worker，不是平台的 auto_sync。**
//
// `internal/manager/biz/knowledge/auto_sync.go` 是"按 repo 注册表拉 git 再走
// 文件"，它的输入是 knowledge_repos 行。mechops 条目没有 repo、没有 git、
// 没有文件 —— 挂上去等于给一个域伪造它不认识的数据结构。
//
// 关键约束：**写路径永不调用 Qdrant**（publish / archive / PATCH 只改 DB 的
// index_state + next_index_at）。这也正是"索引失败可重试且不丢条目"的前提：
// 条目在 MySQL，索引只是投影。
//
// 不丢条目的四道保险：
//
//	① 条目本体在 MySQL，索引是投影；
//	② **failed 不阻止该条目在关键词模式下被检索到**（检索侧不按 index_state
//	   过滤）—— 这是"索引失败"最容易被做成"条目消失"的地方；
//	③ 退避无次数上限（一次长时间不可用之后，运维修好 Qdrant，条目会在 6 小时内
//	   自动补上，不需要人工重发全部条目）；
//	④ 有手动 reindex（next_index_at = NULL，"我马上要"）。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// RunKnowledgeIndexLoop 是知识索引循环（30s 一拍）。
//
// 它必须与其它有状态 worker 同组（advisory lock 内）：两个实例同时索引同一条
// 会产生"先删后写"的交错 —— A 删完、B 删完、A 写、B 写，最终结果是同一批
// point 被写两遍（幂等）但 `index_state` 会被两次 UPDATE 竞争；更糟的是
// **清理**与**索引**并发会让一条刚发布的条目被另一实例的清理轮删掉。
func (s *Service) RunKnowledgeIndexLoop(ctx context.Context) error {
	if s.dep.KnowledgeRepo == nil {
		return fmt.Errorf("%w: mechops.knowledge_not_wired", errs.ErrNotWiredYet)
	}
	// 集合与载荷索引在这里建一次（幂等）。放在循环之前而不是每一拍：
	// 它是两次 HTTP 往返，而 30s 一拍的循环要跑一整天。
	if s.dep.KnowledgeIndex != nil {
		if err := s.dep.KnowledgeIndex.Ensure(ctx); err != nil {
			// 不 return：Ensure 失败最常见的原因是"Qdrant 还没起来"，而那正是
			// 退避重试要覆盖的场景。下一拍的 Upsert 会拿到同样的错误并如实记进
			// index_error（可见，非静默）。
			s.log.Warn("mechops: knowledge index ensure failed", "err", err)
		}
	} else {
		s.log.Info("mechops: knowledge index not wired (no embedding key) — entries stay keyword-searchable only")
	}
	// 启动即跑一拍：新部署/重启之后不必等 30s 才把积压的条目补上。
	if _, _, _, err := s.IndexKnowledgeOnce(ctx); err != nil {
		s.log.Warn("mechops: knowledge index pass failed", "err", err)
	}
	ticker := time.NewTicker(mechops.KnowledgeIndexTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if _, _, _, err := s.IndexKnowledgeOnce(ctx); err != nil {
				s.log.Warn("mechops: knowledge index pass failed", "err", err)
			}
		}
	}
}

// IndexKnowledgeOnce 跑一拍索引（§6.2 的六步）。
//
// 返回三个计数供测试与日志使用（indexed / failed / purged）。
//
// 六步的顺序**不能调换**：先清理再索引，否则"上一轮刚归档的条目"会在本轮被
// 重新写进向量库（它已经不在 ListIndexWork 的谓词里，但 point 还在）。
func (s *Service) IndexKnowledgeOnce(ctx context.Context) (indexed, failed, purged int, err error) {
	if s.dep.KnowledgeRepo == nil {
		return 0, 0, 0, fmt.Errorf("%w: mechops.knowledge_not_wired", errs.ErrNotWiredYet)
	}
	if s.dep.KnowledgeIndex == nil {
		// 没有 embedder 就没有向量可写。**不报错**：这是部署形态（没配密钥），
		// 不是故障；条目仍然在库、仍然能被关键词检索到。
		return 0, 0, 0, nil
	}
	now := time.Now()

	// ② 扫待清理：status 已不是 published，但索引里还有它的 point。
	//    先做这一步，见上面的顺序说明。
	purgeRows, pErr := s.dep.KnowledgeRepo.ListPurgeWork(ctx, mechops.KnowledgeIndexBatch)
	if pErr != nil {
		return 0, 0, 0, pErr
	}
	for _, row := range purgeRows {
		if err := s.dep.KnowledgeIndex.DeleteByEntry(ctx, row.EntryCode); err != nil {
			// 清理失败不算这条"索引失败"：条目的状态是对的（已下架），错的只是
			// 投影里还留着垃圾。下一拍会再试，而**检索侧的二次回查**已经保证
			// 它不会被当成答案。
			s.log.Warn("mechops: knowledge purge failed",
				"entry_code", row.EntryCode, "err", err)
			continue
		}
		// 清理完成：index_state 回到 pending 且 **indexed_at 置 NULL**。
		// 三态闭集里没有"已删除"，pending 的语义是"与索引不一致、等下一次对齐"；
		// 而 indexed_at 置 NULL 是"这次已经对齐过了"，它防止清理轮每 30s 反复
		// 选中同一批草稿（它们永远不会被索引，但会被无限次"删除"空 point）。
		if err := s.dep.KnowledgeRepo.MarkPurged(ctx, row.ID); err != nil {
			return indexed, failed, purged, err
		}
		purged++
		IncKnowledgeIndexState("purged")
	}

	// ① 扫待索引。
	rows, lErr := s.dep.KnowledgeRepo.ListIndexWork(ctx, now, mechops.KnowledgeIndexBatch)
	if lErr != nil {
		return indexed, failed, purged, lErr
	}
	for _, row := range rows {
		if err := s.indexOneEntry(ctx, row); err != nil {
			attempts := row.IndexAttempts + 1
			next := time.Now().Add(mechops.IndexBackoff(attempts))
			if mErr := s.dep.KnowledgeRepo.MarkIndexFailed(ctx, row.ID, err.Error(), attempts, next); mErr != nil {
				// 连"记失败"都写不进去：DB 层的问题，上报让循环记一条 warn。
				return indexed, failed, purged, mErr
			}
			failed++
			IncKnowledgeIndexState("failed")
			s.log.Warn("mechops: knowledge index entry failed",
				"entry_code", row.EntryCode, "attempts", attempts,
				"next_index_at", next.Format(time.RFC3339), "err", err)
			continue
		}
		if mErr := s.dep.KnowledgeRepo.MarkIndexed(ctx, row.ID, time.Now()); mErr != nil {
			return indexed, failed, purged, mErr
		}
		indexed++
		IncKnowledgeIndexState("indexed")
	}
	return indexed, failed, purged, nil
}

// indexOneEntry 把一条条目写进向量库：切段 → 先删后写。
//
// **先删后写**保证版本变更不残留旧段：改正文之后版本+1，point id 会变
// （id 里带 version），只写不删会让同一条知识在向量库里有两份互相矛盾的段落，
// 而检索会随机命中其中一份。
func (s *Service) indexOneEntry(ctx context.Context, row *mechops.KnowledgeEntry) error {
	docs := buildKnowledgeIndexDocs(row)
	if err := s.dep.KnowledgeIndex.DeleteByEntry(ctx, row.EntryCode); err != nil {
		return err
	}
	if len(docs) == 0 {
		// 四段全空（只可能来自手改库）：不写空向量，但也算成功 —— 索引与库
		// 一致了（一致地"没有内容"）。
		return nil
	}
	// 向量化放这里而不是适配器内部：适配器只搬 qdrant，**embedding 由调用方
	// 决定文本**（切段规则是本域的知识，不该下沉到 cmd 层）。
	texts := make([]string, 0, len(docs))
	for _, d := range docs {
		texts = append(texts, d.Text)
	}
	vecs, err := s.dep.KnowledgeIndex.Embed(ctx, texts)
	if err != nil {
		return err
	}
	if len(vecs) != len(docs) {
		return fmt.Errorf("knowledge index: embed returned %d vectors for %d segments", len(vecs), len(docs))
	}
	for i := range docs {
		docs[i].Vector = vecs[i]
	}
	return s.dep.KnowledgeIndex.Upsert(ctx, docs)
}

// buildKnowledgeIndexDocs 按四个固定锚点切段（空段跳过）。
//
// 切分规则是**列的边界**，不是文本解析：这也是 actions 存 JSON 数组而不是
// 自由文本的原因（处置步骤的顺序是知识的一半价值，混成一段就丢了顺序）。
//
// 嵌入文本带上标题：`标题\n段落`。标题是"这条知识讲的是什么"的浓缩，缺了它
// 单看"把栏杆机复位后确认落杆"很难召回"栏杆机不落杆"这种查询。
func buildKnowledgeIndexDocs(row *mechops.KnowledgeEntry) []KnowledgeIndexDoc {
	if row == nil {
		return nil
	}
	docs := make([]KnowledgeIndexDoc, 0, len(mechops.AllKnowledgeAnchors()))
	for _, anchor := range mechops.AllKnowledgeAnchors() {
		text := strings.TrimSpace(row.AnchorText(anchor))
		if text == "" {
			continue
		}
		docs = append(docs, KnowledgeIndexDoc{
			EntryCode:    row.EntryCode,
			Anchor:       anchor,
			Version:      row.Version,
			Title:        row.Title,
			Text:         row.Title + "\n" + text,
			FaultCode:    row.FaultCode,
			FaultFamily:  row.FaultFamily,
			ResourceType: row.ResourceType,
		})
	}
	return docs
}
