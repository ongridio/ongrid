package store

// ---------------------------------------------------------------------------
// T-44 / T-45 知识条目（FR-601/602，mechops_knowledge_entries 是第 37 张表）
//
// 本文件是那个端口背后唯一的 GORM 实现。六条纪律，每条都在下游有个后果：
//
//  1. **事务只在本文件的复合方法里**（CreateEntryTx / UpdateEntryTx /
//     PublishEntryTx / ArchiveEntryTx / RestoreEntryTx）。biz 不 import gorm，
//     也看不见 Transaction（AGENTS.md + .go-arch-lint.yml）。
//  2. **写路径永不调用 Qdrant**。发布 / 归档 / 改正文只改 index_state 与
//     next_index_at；一切外部调用在 biz 的索引 worker 里。这不是性能考虑，是
//     结构性的：否则"向量库抖动"会变成"管理员发不出去知识"。
//  3. **正文变更（IsContentField）连带清空审核证据并退回 draft**，且在**同一个
//     UPDATE** 里完成。分两步会留下一个"published 且正文已变"的瞬间，而并发的
//     检索会读到它并当真。
//  4. **唯一冲突一律走 uniqueViolation**（→ errs.ErrConflict）。调用方据此回查
//     既有行拼 409 的 details —— 所以这里不能把冲突吞成 500。
//  5. **跨方言三禁**：不在 SQL 里解析 JSON、不用方言函数、不用 CAST。
//     review_json 的候选只能在 Go 侧解析 —— 这正是审核队列必须"索引窗口 +
//     LIMIT 收窄扫描"的原因。
//  6. **检索路径的 DB 写 = 0**（IncHitCount 由独立端点调用，不在这条路径上）。
//
// 关于 LIKE 的转义：本文件**剥掉**查询词里的 `%` / `_` / `\` 而不是用
// `ESCAPE` 子句。理由是跨方言 —— SQLite 与 MySQL 对 `ESCAPE '\\'` 的字面量
// 处理不同（MySQL 要双写反斜杠，SQLite 不要），而这条查询会在两个方言上都跑。
// 剥掉通配符对中文关键词检索没有任何语义损失（没有人的故障描述里靠 `%` 表达
// 意思），换来的是一个不会在 MySQL 上悄悄变成"匹配一切"的谓词。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// 编译期保证 *Repo 实现 T-44 的端口（bootstrap 把同一个 *Repo 交给所有消费方；
// 少一个方法只会在打二进制时才暴露，而没有 cgo 的机器根本打不出 manager）。
var _ biz.KnowledgeRepo = (*Repo)(nil)

const (
	// knowledgeCodePrefix 是知识编码的业务前缀：KB-YYYYMM-####。
	knowledgeCodePrefix = "KB-"
	// knowledgeLikeMaxTerms 是 LIKE 谓词最多展开的查询词数。
	//
	// 6 是"一句话里真正有区分度的词"的经验上限。不设上限时一句长描述会展开
	// 出几十个 `(title LIKE ? OR symptom LIKE ? OR cause LIKE ?)` 三元组，
	// 参数个数与 SQL 长度一起膨胀，而多出来的词全是"的 / 了 / 一台"这类噪声。
	knowledgeLikeMaxTerms = 6
)

// ---------------------------------------------------------------------------
// 建
// ---------------------------------------------------------------------------

// CreateEntryTx 在**一个事务**里取号并建行。
//
// 取号放事务内（而不是先取号再建）：先取号意味着"号被占了但行没建成"的窗口
// —— 三次重试之后号会跳号，而用户看到的是"KB-202612-0005 不存在但我建不了
// 第 5 条"。与 order_no / take_code 同一手法。
func (r *Repo) CreateEntryTx(ctx context.Context, in biz.KnowledgeCreate) (*mechops.KnowledgeEntry, error) {
	var out mechops.KnowledgeEntry
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now()
		code, err := nextKnowledgeCode(tx, now)
		if err != nil {
			return err
		}
		e := &mechops.KnowledgeEntry{
			EntryCode:        code,
			Title:            in.Title,
			FaultCode:        in.FaultCode,
			FaultFamily:      in.FaultFamily,
			ResourceType:     in.ResourceType,
			Symptom:          in.Symptom,
			Cause:            in.Cause,
			ActionsJSON:      in.ActionsJSON,
			ConditionsJSON:   in.ConditionsJSON,
			TagsJSON:         in.TagsJSON,
			Status:           mechops.KnowledgeStatusDraft,
			IndexState:       mechops.KnowledgeIndexPending,
			NextIndexAt:      &now,
			SourceOrderID:    in.SourceOrderID,
			SourceReviewedAt: in.SourceReviewedAt,
			CreatedBy:        in.CreatedBy,
			CreatedByName:    in.CreatedByName,
			Version:          0,
		}
		if in.Published {
			// POST 带 review 的路径：建行 + 写审核证据在同一个事务里。
			// 分两步会留下"草稿存在但没发出去"的中间态，而那个中间态在前端
			// 看起来就是"我提交了但没生效"。
			by := in.ReviewedBy
			e.Status = mechops.KnowledgeStatusPublished
			e.ReviewedBy = &by
			e.ReviewedByName = in.ReviewedByName
			e.ReviewedAt = &now
			e.PublishedAt = &now
			e.SelfReviewed = by != 0 && by == in.CreatedBy
			e.Version = 1
		}
		if err := tx.Create(e).Error; err != nil {
			return uniqueViolation(err)
		}
		out = *e
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// nextKnowledgeCode 取下一个 KB-YYYYMM-#### 号。
//
// 用 MAX 而不是 COUNT：COUNT 在软删之后会重复发号（删了 #3，COUNT 又回到 2，
// 下一条又拿 #3），而 uk_kb_code 会因此 409 —— 表现为"删了一条之后再也建不出
// 新的"。**扫描不排除已软删的行**（Unscoped）：号必须单调，不能被回收。
func nextKnowledgeCode(tx *gorm.DB, now time.Time) (string, error) {
	prefix := knowledgeCodePrefix + now.Format("200601") + "-"
	var maxCode string
	if err := tx.Unscoped().Model(&mechops.KnowledgeEntry{}).
		Where("entry_code LIKE ?", prefix+"%").
		Select("COALESCE(MAX(entry_code), '')").
		Scan(&maxCode).Error; err != nil {
		return "", fmt.Errorf("mechops: knowledge code lookup: %w", err)
	}
	seq := 1
	if len(maxCode) > len(prefix) {
		var n int
		if _, err := fmt.Sscanf(strings.TrimPrefix(maxCode, prefix), "%d", &n); err == nil && n >= seq {
			seq = n + 1
		}
	}
	return fmt.Sprintf("%s%04d", prefix, seq), nil
}

// ---------------------------------------------------------------------------
// 读
// ---------------------------------------------------------------------------

// GetEntryByCode 按业务键取**活行**（未软删）。
//
// 不过滤 delete_marker 会让它返回一条已软删的行，于是 409 的文案会写出
// "被「某条」占用" —— 而软删之后同一个编码是允许重建的（uk_kb_code 末列是
// delete_marker）。两条路只有一条能在软删后走通。
func (r *Repo) GetEntryByCode(ctx context.Context, code string) (*mechops.KnowledgeEntry, error) {
	var out mechops.KnowledgeEntry
	if err := r.ctx(ctx).Where("entry_code = ? AND delete_marker = 0", code).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "knowledge entry")
	}
	return &out, nil
}

// ListEntries 是 GET /knowledge/entries 的分页读。
//
// 排序 **id DESC**（最新在前）而不是 updated_at DESC：分页游标与列表顺序必须
// 是同一个东西，而 updated_at 会随着编辑变动 —— 用它排序时"第 2 页"会在两次
// 刷新之间漏行/重行（symptom_list 的既有教训）。
func (r *Repo) ListEntries(ctx context.Context, q biz.KnowledgeQuery) ([]*mechops.KnowledgeEntry, int64, error) {
	q.Page.Normalize()
	base := func() *gorm.DB {
		db := r.ctx(ctx).Model(&mechops.KnowledgeEntry{}).Where("delete_marker = 0")
		if q.Status != "" {
			db = db.Where("status = ?", q.Status)
		}
		if q.FaultCode != "" {
			db = db.Where("fault_code = ?", q.FaultCode)
		}
		if q.ResourceType != "" {
			db = db.Where("(resource_type = '' OR resource_type = ?)", q.ResourceType)
		}
		if q.SelfReviewed != nil {
			db = db.Where("self_reviewed = ?", *q.SelfReviewed)
		}
		for i, term := range knowledgeTerms(q.Q) {
			like := "%" + term + "%"
			clause := "(title LIKE ? OR symptom LIKE ? OR cause LIKE ?)"
			if i == 0 {
				db = db.Where(clause, like, like, like)
			} else {
				db = db.Or(clause, like, like, like)
			}
		}
		return db
	}
	var total int64
	if err := base().Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []*mechops.KnowledgeEntry
	if err := base().Order("id DESC").
		Offset(q.Page.Offset()).Limit(q.Page.PageSize).
		Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// GetPublishedByCodes 是检索侧的**二次回查**（不变量 I3 的唯一实现）。
//
// 归档之后 30s 内向量库里还有那条 point，只靠 worker 清理会给出一个已下架的
// 答案 —— "知识库里有一条已经不用的处置办法"比不回答危险。所以检索的每一步
// 命中都必须回到这张表确认 status='published'。
func (r *Repo) GetPublishedByCodes(ctx context.Context, codes []string) ([]*mechops.KnowledgeEntry, error) {
	if len(codes) == 0 {
		return nil, nil
	}
	var rows []*mechops.KnowledgeEntry
	if err := r.ctx(ctx).
		Where("entry_code IN ? AND status = ? AND delete_marker = 0", codes, mechops.KnowledgeStatusPublished).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// CountUnindexedPublished 数"已发布但索引还没跟上"的条目。
//
// 它是 `degraded=index_lagging` 的判据。**没有它"发布后 30s 内检索"必现假拒答**
// —— 而验收现场的第一件事就是发一条再去搜。一次 COUNT 比"等 worker 跑一轮"
// 便宜得多，所以这里不做缓存。
func (r *Repo) CountUnindexedPublished(ctx context.Context) (int64, error) {
	var n int64
	err := r.ctx(ctx).Model(&mechops.KnowledgeEntry{}).
		Where("status = ? AND index_state <> ? AND delete_marker = 0",
			mechops.KnowledgeStatusPublished, mechops.KnowledgeIndexIndexed).
		Count(&n).Error
	return n, err
}

// SearchPublishedKeyword 是关键词档的候选读（SQL LIKE 三字段）。
//
// 它返回**候选**而不是结果：打分（标题命中 / 正文命中词数）在 Go 侧做，
// 因为"至少 1 个词命中标题，或 ≥2 个词命中正文"这条替换条件是语义判断，
// 写进 SQL 会变成跨方言的字符串函数拼盘。
//
// resource_type 的过滤是"等值 **或** 空串"：空串表示"适用所有类型"，
// 按类型过滤时把通用条目排除掉会让"摄像机离线"查不到任何通用经验 ——
// 而那恰恰是最该被复用的知识。
func (r *Repo) SearchPublishedKeyword(ctx context.Context, terms []string, q biz.KnowledgeQuery, limit int) ([]*mechops.KnowledgeEntry, error) {
	if limit <= 0 {
		limit = mechops.KeywordScanLimit
	}
	cleaned := knowledgeTerms(strings.Join(terms, " "))
	db := r.ctx(ctx).Model(&mechops.KnowledgeEntry{}).
		Where("status = ? AND delete_marker = 0", mechops.KnowledgeStatusPublished)
	if q.FaultCode != "" {
		db = db.Where("fault_code = ?", q.FaultCode)
	}
	if q.ResourceType != "" {
		db = db.Where("(resource_type = '' OR resource_type = ?)", q.ResourceType)
	}
	if len(cleaned) > 0 {
		// 词与词之间是 **OR**：一个词命中就算候选，最终由 Go 侧的打分决定
		// 它够不够格（AND 会让"栏杆机 不落杆"只能命中同时写了这两段的条目，
		// 而真实现场描述往往只说其中一半）。
		conds := make([]string, 0, len(cleaned))
		args := make([]any, 0, len(cleaned)*3)
		for _, term := range cleaned {
			conds = append(conds, "(title LIKE ? OR symptom LIKE ? OR cause LIKE ?)")
			like := "%" + term + "%"
			args = append(args, like, like, like)
		}
		db = db.Where("("+strings.Join(conds, " OR ")+")", args...)
	}
	var rows []*mechops.KnowledgeEntry
	if err := db.Order("id DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// knowledgeTerms 把一段查询切成"可直接进 LIKE 的词"。
//
// 三件事：去重、剥掉 SQL 通配符（见文件头的说明）、限制个数。**不做同义词
// 扩展、不做分词库**：中文故障描述的词边界靠空白与标点，而引入分词器意味着
// 一份额外依赖 + 一份额外词典，收益要等 T-48 的金标集才看得见。
func knowledgeTerms(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		switch r {
		case ' ', '\t', '\n', '\r', ',', '，', '、', ';', '；', '/', '|', '(', ')', '（', '）', '?', '？', '!', '！':
			return true
		}
		return false
	})
	out := make([]string, 0, len(fields))
	seen := make(map[string]struct{}, len(fields))
	for _, f := range fields {
		term := strings.NewReplacer("%", "", "_", "", "\\", "").Replace(strings.TrimSpace(f))
		if term == "" {
			continue
		}
		if _, dup := seen[term]; dup {
			continue
		}
		seen[term] = struct{}{}
		out = append(out, term)
		if len(out) >= knowledgeLikeMaxTerms {
			break
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// 改
// ---------------------------------------------------------------------------

// UpdateEntryTx 改白名单列；正文变更时**在同一个 UPDATE 里**退回 draft 并清空
// 审核证据。
//
// 为什么审核证据必须一起清：`published` 条目改了正文却仍是 published，那么
// "已发布内容都经过审核"这句话就是假的 —— 审核证据（reviewed_by）还挂在行上，
// 而它审的不是这一版（I1 的另一面）。
//
// 为什么 index_state 一律置 pending：正文变了要重切段，元数据（resource_type /
// fault_family / tags）变了也要改向量载荷 —— 两者都必须重写投影。不置 pending
// 的话，"改完设备类型之后按新类型搜不到"这条缺陷会一直存在到有人手动 reindex。
func (r *Repo) UpdateEntryTx(ctx context.Context, code string, p biz.KnowledgePatch) (*mechops.KnowledgeEntry, error) {
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		var cur mechops.KnowledgeEntry
		if err := tx.Where("entry_code = ? AND delete_marker = 0", code).First(&cur).Error; err != nil {
			return notFoundOr(err, "knowledge entry")
		}
		now := time.Now()
		cols := map[string]any{
			"updated_at":    now,
			"index_state":   mechops.KnowledgeIndexPending,
			"next_index_at": now,
			"index_error":   "",
		}
		if p.Title != nil {
			cols["title"] = *p.Title
		}
		if p.FaultCode != nil {
			cols["fault_code"] = *p.FaultCode
		}
		if p.FaultFamily != nil {
			cols["fault_family"] = *p.FaultFamily
		}
		if p.ResourceType != nil {
			cols["resource_type"] = *p.ResourceType
		}
		if p.Symptom != nil {
			cols["symptom"] = *p.Symptom
		}
		if p.Cause != nil {
			cols["cause"] = *p.Cause
		}
		if p.ActionsJSON != nil {
			cols["actions_json"] = *p.ActionsJSON
		}
		if p.ConditionsJSON != nil {
			cols["conditions_json"] = *p.ConditionsJSON
		}
		if p.TagsJSON != nil {
			cols["tags_json"] = *p.TagsJSON
		}
		if p.ContentChanged && cur.Status == mechops.KnowledgeStatusPublished {
			// 正文变更 ⇒ 隐式下架 + 审核证据作废（一次 UPDATE 里完成）。
			cols["status"] = mechops.KnowledgeStatusDraft
			cols["reviewed_by"] = nil
			cols["reviewed_by_name"] = ""
			cols["reviewed_at"] = nil
			cols["published_at"] = nil
			cols["self_reviewed"] = false
		}
		if err := tx.Model(&mechops.KnowledgeEntry{}).
			Where("entry_code = ? AND delete_marker = 0", code).
			Updates(cols).Error; err != nil {
			return uniqueViolation(err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return r.freshEntry(ctx, code)
}

// PublishEntryTx 发布：一次 UPDATE 写全审核证据。
//
// I1（published ⇒ reviewed_by/reviewed_at/published_at 非空）就是在这里成立的
// —— 三列同一次 UPDATE 写，不存在"published 了但审核人还是 NULL"的窗口。
// version 是**发布次数**（不是内容修订次数）：引用带它 = "你看到的是第 N 版"。
func (r *Repo) PublishEntryTx(ctx context.Context, code string, in biz.KnowledgePublish) (*mechops.KnowledgeEntry, error) {
	now := time.Now()
	by := in.ReviewedBy
	res := r.ctx(ctx).Model(&mechops.KnowledgeEntry{}).
		Where("entry_code = ? AND delete_marker = 0", code).
		Updates(map[string]any{
			"status":           mechops.KnowledgeStatusPublished,
			"reviewed_by":      by,
			"reviewed_by_name": in.ReviewedByName,
			"reviewed_at":      now,
			"published_at":     now,
			"self_reviewed":    in.SelfReviewed,
			"version":          gorm.Expr("version + 1"),
			"index_state":      mechops.KnowledgeIndexPending,
			"next_index_at":    now,
			"index_error":      "",
			// 归档字段一并清空：restore → draft → publish 这条链上，上一轮的
			// 归档理由不该留在一条已发布的行上。
			"archived_at":    nil,
			"archived_by":    nil,
			"archive_reason": "",
			"updated_at":     now,
		})
	if res.Error != nil {
		return nil, res.Error
	}
	return r.freshEntry(ctx, code)
}

// ArchiveEntryTx 归档：status=archived + 理由 + index_state=pending。
//
// index_state 置 pending 而不是"删 point"：写路径永不调用 Qdrant。worker 会在
// 下一拍发现 status != published 并删掉它的全部 point，而在此之前**二次回查**
// （GetPublishedByCodes）已经保证它不会被检索到。
func (r *Repo) ArchiveEntryTx(ctx context.Context, code string, in biz.KnowledgeArchive) (*mechops.KnowledgeEntry, error) {
	now := time.Now()
	by := in.ArchivedBy
	res := r.ctx(ctx).Model(&mechops.KnowledgeEntry{}).
		Where("entry_code = ? AND delete_marker = 0", code).
		Updates(map[string]any{
			"status":         mechops.KnowledgeStatusArchived,
			"archived_at":    now,
			"archived_by":    by,
			"archive_reason": in.ArchiveReason,
			"index_state":    mechops.KnowledgeIndexPending,
			"next_index_at":  now,
			"updated_at":     now,
		})
	if res.Error != nil {
		return nil, res.Error
	}
	return r.freshEntry(ctx, code)
}

// RestoreEntryTx 恢复：archived → **draft**，绝不直接回 published。
//
// 直接恢复成 published 等于给"归档再恢复"开一条免审核上线通道，
// 而归档的理由里完全可能写着"这条写错了"。
//
// 审核证据一并清空：**"回到 draft"有两条路（改正文 / 恢复归档），两边必须
// 一样干净**。不变量本身的破坏是 0（draft 不可检索，再发布时 PublishEntryTx
// 会把三列整体覆写），但一条 draft 行上挂着 reviewed_by 的意思是"这一版审过"
// —— 而它审的是被归档的那一版，也就是归档理由里说"不能用了"的那一版。
func (r *Repo) RestoreEntryTx(ctx context.Context, code string) (*mechops.KnowledgeEntry, error) {
	now := time.Now()
	res := r.ctx(ctx).Model(&mechops.KnowledgeEntry{}).
		Where("entry_code = ? AND delete_marker = 0", code).
		Updates(map[string]any{
			"status":           mechops.KnowledgeStatusDraft,
			"archived_at":      nil,
			"archived_by":      nil,
			"archive_reason":   "",
			"reviewed_by":      nil,
			"reviewed_by_name": "",
			"reviewed_at":      nil,
			"published_at":     nil,
			"self_reviewed":    false,
			"index_state":      mechops.KnowledgeIndexPending,
			"next_index_at":    now,
			"updated_at":       now,
		})
	if res.Error != nil {
		return nil, res.Error
	}
	return r.freshEntry(ctx, code)
}

// SoftDeleteEntry 软删一行（状态判定在 biz：只有 draft / archived 能删）。
func (r *Repo) SoftDeleteEntry(ctx context.Context, code string) error {
	res := r.ctx(ctx).Where("entry_code = ? AND delete_marker = 0", code).
		Delete(&mechops.KnowledgeEntry{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("%w: knowledge entry", errs.ErrNotFound)
	}
	return nil
}

// MarkIndexPending 是"我马上要"的手动重试：next_index_at 置 NULL。
//
// NULL 的语义是"立即可做"（退避表管不着它）—— 这是运维修好 Qdrant 之后不必
// 等 6 小时的那个逃生门。
func (r *Repo) MarkIndexPending(ctx context.Context, code string) (*mechops.KnowledgeEntry, error) {
	res := r.ctx(ctx).Model(&mechops.KnowledgeEntry{}).
		Where("entry_code = ? AND delete_marker = 0", code).
		Updates(map[string]any{
			"index_state":   mechops.KnowledgeIndexPending,
			"next_index_at": nil,
			"index_error":   "",
			"updated_at":    time.Now(),
		})
	if res.Error != nil {
		return nil, res.Error
	}
	return r.freshEntry(ctx, code)
}

// freshEntry 回查一行（所有写方法都用它返回"库里的样子"，而不是内存里拼的）。
func (r *Repo) freshEntry(ctx context.Context, code string) (*mechops.KnowledgeEntry, error) {
	var out mechops.KnowledgeEntry
	if err := r.ctx(ctx).Where("entry_code = ? AND delete_marker = 0", code).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "knowledge entry")
	}
	return &out, nil
}

// IncHitCount 累加"被点开"次数并返回累加后的值。
//
// 它由独立端点（POST /knowledge/entries/{code}/hits）调用，**不在检索路径上**
// —— 一条好知识每分钟被搜到几十次，在 GET /knowledge/search 里 UPDATE 会让
// 热点行变成写放大，并与 publish/archive 争锁。
func (r *Repo) IncHitCount(ctx context.Context, code string) (int, error) {
	res := r.ctx(ctx).Model(&mechops.KnowledgeEntry{}).
		Where("entry_code = ? AND delete_marker = 0", code).
		Updates(map[string]any{
			"hit_count":  gorm.Expr("hit_count + 1"),
			"updated_at": time.Now(),
		})
	if res.Error != nil {
		return 0, res.Error
	}
	if res.RowsAffected == 0 {
		return 0, fmt.Errorf("%w: knowledge entry", errs.ErrNotFound)
	}
	var row struct{ HitCount int }
	if err := r.ctx(ctx).Model(&mechops.KnowledgeEntry{}).
		Where("entry_code = ? AND delete_marker = 0", code).
		Select("hit_count").Scan(&row).Error; err != nil {
		return 0, err
	}
	return row.HitCount, nil
}

// ---------------------------------------------------------------------------
// 索引 worker 的三对方法（写状态，**不碰 Qdrant**）
// ---------------------------------------------------------------------------

// ListIndexWork 扫待索引条目。
//
// `(next_index_at IS NULL OR next_index_at <= now)`：NULL 是"立即可做"，
// 所以它必须被包含在前者里 —— 写成 `next_index_at <= now` 会让手动 reindex
// 置的 NULL 永远扫不到（那正是"按了按钮没反应"的形状）。
func (r *Repo) ListIndexWork(ctx context.Context, now time.Time, limit int) ([]*mechops.KnowledgeEntry, error) {
	if limit <= 0 {
		limit = mechops.KnowledgeIndexBatch
	}
	var rows []*mechops.KnowledgeEntry
	if err := r.ctx(ctx).
		Where("status = ? AND index_state IN ? AND (next_index_at IS NULL OR next_index_at <= ?) AND delete_marker = 0",
			mechops.KnowledgeStatusPublished,
			[]string{mechops.KnowledgeIndexPending, mechops.KnowledgeIndexFailed}, now).
		Order("next_index_at ASC, id ASC").
		Limit(limit).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// ListPurgeWork 扫待清理条目（status 已不是 published，但向量库里可能还有它的 point）。
//
// 谓词是 `indexed_at IS NOT NULL` 而不是 `index_state='indexed'`：后者会漏掉
// "归档时被置成 pending"的那一批（archive 自己就把 index_state 改成 pending 了），
// 于是 point 永久留在向量库里。详见端口注释。
func (r *Repo) ListPurgeWork(ctx context.Context, limit int) ([]*mechops.KnowledgeEntry, error) {
	if limit <= 0 {
		limit = mechops.KnowledgeIndexBatch
	}
	var rows []*mechops.KnowledgeEntry
	if err := r.ctx(ctx).
		Where("status IN ? AND indexed_at IS NOT NULL AND delete_marker = 0",
			[]string{mechops.KnowledgeStatusDraft, mechops.KnowledgeStatusArchived}).
		Order("id ASC").Limit(limit).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// MarkPurged 清理完成：index_state=pending、indexed_at=NULL。
//
// indexed_at 置 NULL 是"这次已经对齐过了"，它保证下一条清理谓词不会再选中
// 同一行（否则清理轮会永远在删同 20 条草稿的空 point）。
func (r *Repo) MarkPurged(ctx context.Context, id uint64) error {
	return r.ctx(ctx).Model(&mechops.KnowledgeEntry{}).
		Where("id = ? AND delete_marker = 0", id).
		Updates(map[string]any{
			"index_state":   mechops.KnowledgeIndexPending,
			"indexed_at":    nil,
			"index_error":   "",
			"next_index_at": nil,
			"updated_at":    time.Now(),
		}).Error
}

// MarkIndexed 索引成功。
func (r *Repo) MarkIndexed(ctx context.Context, id uint64, at time.Time) error {
	return r.ctx(ctx).Model(&mechops.KnowledgeEntry{}).
		Where("id = ? AND delete_marker = 0", id).
		Updates(map[string]any{
			"index_state":    mechops.KnowledgeIndexIndexed,
			"indexed_at":     at,
			"index_error":    "",
			"next_index_at":  nil,
			"index_attempts": 0,
			"updated_at":     at,
		}).Error
}

// MarkIndexFailed 索引失败：记次数、截断错误原文、算下一次的时刻。
//
// 错误原文截断到 512（列宽）：排障要看真实错误，但一次 4KB 的 HTML 错误页会
// 把这一行变成不可读。截断只丢尾巴，前 512 个字符已经足够识别问题。
func (r *Repo) MarkIndexFailed(ctx context.Context, id uint64, msg string, attempts int, next time.Time) error {
	if len(msg) > mechops.KnowledgeIndexErrorMax {
		msg = msg[:mechops.KnowledgeIndexErrorMax]
	}
	return r.ctx(ctx).Model(&mechops.KnowledgeEntry{}).
		Where("id = ? AND delete_marker = 0", id).
		Updates(map[string]any{
			"index_state":    mechops.KnowledgeIndexFailed,
			"index_attempts": attempts,
			"index_error":    msg,
			"next_index_at":  next,
			"updated_at":     time.Now(),
		}).Error
}

// ---------------------------------------------------------------------------
// 审核队列：读工单的 review_json（**解析在 Go 侧**）
// ---------------------------------------------------------------------------

// ListReviewCandidates 用 reviewed_at 索引窗口 + LIMIT 收窄扫描，再在 Go 侧解析
// review_json。
//
// 为什么 total 是"解析之后数出来的"而不是一条 COUNT：候选不是行，是 JSON 数组
// 里的元素，而跨方言铁律禁止在 SQL 里解析 JSON。于是"有候选的单"这个数只能
// 由 Go 数出来 —— 报 len(groups) 是诚实的（它就是这次返回的组数），而报一个
// SQL COUNT 会把"20 张单复盘了但一条候选都没提"算进队列里。
func (r *Repo) ListReviewCandidates(ctx context.Context, q biz.CandidateQuery) ([]*biz.CandidateGroup, int64, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = mechops.KnowledgeCandidateOrderLimit
	}
	db := r.ctx(ctx).Model(&mechops.WorkOrder{}).
		Where("delete_marker = 0 AND reviewed_at IS NOT NULL AND reviewed_at >= ?", q.Since)
	if q.Dom != "" {
		db = db.Where("dom = ?", q.Dom)
	}
	var orders []*mechops.WorkOrder
	if err := db.Order("reviewed_at DESC").Limit(limit).Find(&orders).Error; err != nil {
		return nil, 0, err
	}
	groups := make([]*biz.CandidateGroup, 0, len(orders))
	orderIDs := make([]uint64, 0, len(orders))
	for _, o := range orders {
		items := biz.ParseReviewKnowledgeCandidates(o.ReviewJSON)
		if len(items) == 0 {
			continue // 复盘了但没提候选：不进队列（否则队列里全是空行）
		}
		groups = append(groups, &biz.CandidateGroup{
			OrderID:    o.ID,
			OrderNo:    o.OrderNo,
			OrderTitle: o.Title,
			ReviewedAt: o.ReviewedAt,
			Candidates: items,
		})
		orderIDs = append(orderIDs, o.ID)
	}
	if len(orderIDs) == 0 {
		return groups, 0, nil
	}
	// 一次查出"这些单里哪些已经产出过知识"——uk_kb_source 是幂等锚点，
	// 而这是它在读侧的投影。
	var promoted []*mechops.KnowledgeEntry
	if err := r.ctx(ctx).
		Where("source_order_id IN ? AND delete_marker = 0", orderIDs).
		Find(&promoted).Error; err != nil {
		return nil, 0, err
	}
	byOrder := make(map[uint64]*mechops.KnowledgeEntry, len(promoted))
	for _, e := range promoted {
		if e.SourceOrderID != nil {
			byOrder[*e.SourceOrderID] = e
		}
	}
	for _, g := range groups {
		if e, ok := byOrder[g.OrderID]; ok {
			g.PromotedEntryCode = e.EntryCode
			g.PromotedEntryTitle = e.Title
			g.BlockedReason = "该工单已产出知识 " + e.EntryCode + "（同一工单最多 1 条）"
		}
	}
	return groups, int64(len(groups)), nil
}
